package pool

import (
	"container/heap"
	"container/list"
	"time"

	"account-pool-balancer/internal/config"
)

type bindingExpiry []*binding

func (h bindingExpiry) Len() int           { return len(h) }
func (h bindingExpiry) Less(i, j int) bool { return h[i].expiresAt.Before(h[j].expiresAt) }
func (h bindingExpiry) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].expiryIndex = i
	h[j].expiryIndex = j
}
func (h *bindingExpiry) Push(v any) { b := v.(*binding); b.expiryIndex = len(*h); *h = append(*h, b) }
func (h *bindingExpiry) Pop() any {
	a := *h
	b := a[len(a)-1]
	a[len(a)-1] = nil
	*h = a[:len(a)-1]
	b.expiryIndex = -1
	return b
}

func removeBindingExpiry(h *bindingExpiry, b *binding) { heap.Remove(h, b.expiryIndex) }

func (p *Pool) budgetLocked(b *binding) *list.List {
	switch {
	case b.vipPool && p.vipCapacity > 0:
		return p.vipLRU
	case b.mistralPool && !b.vipPool && p.mistralCapacity > 0:
		return p.mistralLRU
	case b.goPool && p.goCapacity > 0:
		return p.goLRU
	case b.tcmaasPool && p.tcmaasCapacity > 0:
		return p.tcmaasLRU
	}
	return p.sharedLRU
}

// budgetFullLocked reports whether a new binding of this kind has no room.
func (p *Pool) budgetFullLocked(vip bool) bool {
	b := binding{mistralPool: true, vipPool: vip}
	switch l := p.budgetLocked(&b); l {
	case p.vipLRU:
		return l.Len() >= p.vipCapacity
	case p.mistralLRU:
		return l.Len() >= p.mistralCapacity
	default:
		return l.Len() >= maxBindings
	}
}

func (p *Pool) addBindingLocked(b *binding, back bool) {
	budget := p.budgetLocked(b)
	if back {
		p.bindings[b.key] = p.lru.PushBack(b)
		b.budgetElement = budget.PushBack(b)
	} else {
		p.bindings[b.key] = p.lru.PushFront(b)
		b.budgetElement = budget.PushFront(b)
	}
	heap.Push(&p.expiry, b)
	if b.cache {
		p.cacheBindings++
	} else {
		p.bindingCounts[b.accountID]++
	}
}

func (p *Pool) moveBindingLocked(b *binding) {
	p.lru.MoveToFront(p.bindings[b.key])
	p.budgetLocked(b).MoveToFront(b.budgetElement)
	heap.Fix(&p.expiry, b.expiryIndex)
}

// Bound pruning work on inference. Admin/export can finish pruning so their
// current counts are exact without scanning every retained binding.
func (p *Pool) expireBindingsLocked(now time.Time, limit int) {
	for n := 0; len(p.expiry) > 0 && !now.Before(p.expiry[0].expiresAt) && (limit <= 0 || n < limit); n++ {
		p.deleteBindingLocked(p.expiry[0].key)
	}
}

// ConfigureBindings is called only by startup/config publication, never by an
// in-flight request's old Config snapshot. Migration preserves recency and does
// not cancel leases or change strict owner semantics.
func (p *Pool) ConfigureBindings(cfg *config.Config) {
	capacity, vip := 0, 0
	if cfg.Mistral.BindingCapacity != nil {
		capacity = *cfg.Mistral.BindingCapacity
	}
	if cfg.MistralVIP.BindingCapacity != nil {
		vip = *cfg.MistralVIP.BindingCapacity
	}
	goCap := cfg.OpenCode.EffectiveGoBindingCapacity()
	tcmaasCap := cfg.TencentCloudMaaS.EffectiveBindingCapacity()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.bindingConfig != nil && cfg.Revision < p.bindingConfig.Revision {
		return
	}
	p.bindingConfig = cfg
	if capacity == p.mistralCapacity && vip == p.vipCapacity && goCap == p.goCapacity && tcmaasCap == p.tcmaasCapacity {
		return
	}
	// Returning to the legacy budget may discard this pool's entries, never
	// make its former independent entries evict another pool's strict owners.
	if p.mistralCapacity > 0 && capacity == 0 {
		for p.sharedLRU.Len()+p.mistralLRU.Len() > maxBindings && p.mistralLRU.Len() > 0 {
			p.deleteBindingLocked(p.mistralLRU.Back().Value.(*binding).key)
		}
	}
	if p.vipCapacity > 0 && vip == 0 {
		for p.sharedLRU.Len()+p.vipLRU.Len() > maxBindings && p.vipLRU.Len() > 0 {
			p.deleteBindingLocked(p.vipLRU.Back().Value.(*binding).key)
		}
	}
	if p.goCapacity > 0 && goCap == 0 {
		for p.sharedLRU.Len()+p.goLRU.Len() > maxBindings && p.goLRU.Len() > 0 {
			p.deleteBindingLocked(p.goLRU.Back().Value.(*binding).key)
		}
	}
	if p.tcmaasCapacity > 0 && tcmaasCap == 0 {
		for p.sharedLRU.Len()+p.tcmaasLRU.Len() > maxBindings && p.tcmaasLRU.Len() > 0 {
			p.deleteBindingLocked(p.tcmaasLRU.Back().Value.(*binding).key)
		}
	}
	p.mistralCapacity, p.vipCapacity, p.goCapacity, p.tcmaasCapacity = capacity, vip, goCap, tcmaasCap
	p.sharedLRU.Init()
	p.mistralLRU.Init()
	p.vipLRU.Init()
	p.goLRU.Init()
	p.tcmaasLRU.Init()
	for el := p.lru.Front(); el != nil; el = el.Next() {
		b := el.Value.(*binding)
		b.budgetElement = p.budgetLocked(b).PushBack(b)
	}
	p.expireBindingsLocked(p.now(), 0)
	p.trimBindingsLocked()
}

// BindingCapacityFor reports either a pool's independent session allowance or
// the unchanged shared allowance. It is never per-account capacity.
func (p *Pool) BindingCapacityFor(provider string) (int, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if provider == config.ProviderMistral && p.mistralCapacity > 0 {
		return p.mistralCapacity, true
	}
	if provider == config.ProviderMistralVIP && p.vipCapacity > 0 {
		return p.vipCapacity, true
	}
	if provider == config.ProviderOpenCodeGo && p.goCapacity > 0 {
		return p.goCapacity, true
	}
	if provider == config.ProviderTencentCloudMaaS && p.tcmaasCapacity > 0 {
		return p.tcmaasCapacity, true
	}
	return maxBindings, false
}

func (p *Pool) SharedBindingCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.expireBindingsLocked(p.now(), 0)
	return p.sharedLRU.Len()
}
