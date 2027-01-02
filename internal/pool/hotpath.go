package pool

import (
	"time"

	"account-pool-balancer/internal/config"
	"account-pool-balancer/internal/quota"
)

type healthTotal struct {
	ring              *HealthRing
	minute            int64
	success, degraded int
}

// Only the current owner is needed on a healthy Mistral session hit, including
// reject and wait-overflow waiting on the busy bound owner without scanning
// every candidate in the group under Pool.mu. Invalidation and overflow stay
// on the full path.
func (p *Pool) mistralHitLocked(cfg *config.Config, req Request, forceOverflow bool, now time.Time) (*Lease, error, bool) {
	if !cfg.Routing.Sticky || req.RequireBinding || req.Affinity == "" || req.CacheAffinity != "" {
		return nil, nil, false
	}
	b := p.getBindingLocked(req.Affinity, now)
	if b == nil || !b.mistral || req.Excluded[b.accountID] {
		return nil, nil, false
	}
	a, ok := cfg.Account(b.accountID)
	if !ok || !config.IsMistralFamily(a.Provider) || a.Group != req.Group || !p.validMistralBinding(cfg, b, req.ClientKeyID) || p.unavailableLocked(cfg, a, req.Model, now) != "" || p.healthExcludedLocked(cfg, a.ID, now) {
		return nil, nil, false
	}
	if admitted, by, retry := p.admitLocked(cfg, a, now); admitted {
		b.expiresAt = now.Add(ttl(cfg, b.explicit))
		p.touchBindingLocked(b)
		p.moveBindingLocked(b)
		result := "hit"
		if !b.confirmed {
			result = "provisional"
		}
		return p.bindingLeaseLocked(cfg, a, Decision{AccountID: a.ID, Reason: "binding", BindingResult: result, Candidates: 1}, b), nil, true
	} else {
		switch {
		case req.PreserveBinding || cfg.Routing.OnBindingBusy == "reject":
			return nil, &CapacityError{BlockedBy: by, RetryAfter: retry, accountID: a.ID}, true
		case cfg.Routing.OnBindingBusy == "wait-overflow" && !forceOverflow:
			return nil, &CapacityError{BlockedBy: "binding", RetryAfter: retry, accountID: a.ID}, true
		}
	}
	return nil, nil, false
}

// openCodeGoHitLocked handles O(1) sticky-session hits (including busy wait /
// reject on the bound owner) and stateless cache-affinity hits for OpenCode Go
// without scanning every account in the group under Pool.mu. Invalidation,
// policy-paused reporting, overflow and busy-fallback stay on the full path.
func (p *Pool) openCodeGoHitLocked(cfg *config.Config, req Request, forceOverflow bool, now time.Time) (*Lease, error, bool) {
	poolProvider := cfg.GroupPool(req.Group)
	if !cacheAffinityProvider(poolProvider) {
		return nil, nil, false
	}
	sticky := (cfg.Routing.Sticky || req.RequireBinding) && req.Affinity != ""
	if sticky {
		b := p.getBindingLocked(req.Affinity, now)
		if b == nil || b.cache || req.Excluded[b.accountID] {
			return nil, nil, false
		}
		a, ok := cfg.Account(b.accountID)
		if !ok || a.Provider != poolProvider || a.Group != req.Group || p.unavailableLocked(cfg, a, req.Model, now) != "" || p.healthExcludedLocked(cfg, a.ID, now) {
			return nil, nil, false
		}
		if req.RequireBinding && b.source != "" && b.source != quota.ResponseBindingSource(cfg, a) {
			return nil, &BindingError{Reason: "credential or proxy changed"}, true
		}
		if admitted, by, ra := p.admitLocked(cfg, a, now); admitted {
			b.expiresAt = now.Add(ttl(cfg, b.explicit))
			p.touchBindingLocked(b)
			p.moveBindingLocked(b)
			d := Decision{AccountID: a.ID, Reason: "binding", BindingResult: "hit", Candidates: 1}
			if !b.confirmed {
				d.BindingResult = "provisional"
			}
			if req.CacheAffinity != "" {
				d.CacheResult = "session-preferred"
			}
			return p.bindingLeaseLocked(cfg, a, d, b), nil, true
		} else {
			switch {
			case req.PreserveBinding || req.RequireBinding || cfg.Routing.OnBindingBusy == "reject":
				return nil, &CapacityError{BlockedBy: by, RetryAfter: ra, accountID: a.ID}, true
			case cfg.Routing.OnBindingBusy == "wait-overflow" && !forceOverflow:
				return nil, &CapacityError{BlockedBy: "binding", RetryAfter: ra, accountID: a.ID}, true
			}
			return nil, nil, false
		}
	}
	if req.CacheAffinity != "" {
		b := p.getBindingLocked(req.CacheAffinity, now)
		if b == nil || !b.cache || req.Excluded[b.accountID] {
			return nil, nil, false
		}
		a, ok := cfg.Account(b.accountID)
		if !ok || a.Provider != poolProvider || a.Group != req.Group || b.cacheSource != cacheSourceFor(cfg, a) || p.unavailableLocked(cfg, a, req.Model, now) != "" || p.healthExcludedLocked(cfg, a.ID, now) {
			return nil, nil, false
		}
		if admitted, _, _ := p.admitLocked(cfg, a, now); admitted {
			d := Decision{
				AccountID:     a.ID,
				Reason:        "cache-affinity",
				BindingResult: "not-applicable",
				CacheResult:   "hit",
				Candidates:    1,
				Order:         []string{a.ID},
			}
			return p.leaseLocked(cfg, a, d, true), nil, true
		}
	}
	return nil, nil, false
}

func (p *Pool) bindingLeaseLocked(cfg *config.Config, a config.Account, d Decision, b *binding) *Lease {
	l := p.leaseLocked(cfg, a, d, false)
	if !b.confirmed {
		l.bindKey, l.bindGen, l.provisional = b.key, b.generation, true
	}
	return l
}

type waiterTicket struct {
	ch        chan struct{}
	accountID string // non-empty when waiting specifically for one busy bound account
}

type groupWaiters struct {
	changed chan struct{}
	queue   []waiterTicket
	count   int
}

func (w *groupWaiters) enqueue(accountID string) waiterTicket {
	t := waiterTicket{ch: make(chan struct{}, 1), accountID: accountID}
	w.queue = append(w.queue, t)
	return t
}

func (w *groupWaiters) remove(t waiterTicket) {
	for i, cur := range w.queue {
		if cur.ch == t.ch {
			w.queue = append(w.queue[:i], w.queue[i+1:]...)
			return
		}
	}
}

func (w *groupWaiters) wakeAll() {
	for _, t := range w.queue {
		select {
		case t.ch <- struct{}{}:
		default:
		}
	}
	w.queue = w.queue[:0]
	if w.changed != nil {
		close(w.changed)
		w.changed = make(chan struct{})
	}
}

// wakeReleased wakes at most one matching waiter when accountID releases a
// lease, preventing thundering-herd lock contention under wait-overflow / full
// concurrency. Legacy waiters watching w.changed directly (tests) are still
// notified.
func (w *groupWaiters) wakeReleased(accountID string) {
	if len(w.queue) > 0 {
		if accountID != "" {
			for i, t := range w.queue {
				if t.accountID == accountID {
					w.queue = append(w.queue[:i], w.queue[i+1:]...)
					select {
					case t.ch <- struct{}{}:
					default:
					}
					return
				}
			}
		}
		for i, t := range w.queue {
			if t.accountID == "" {
				w.queue = append(w.queue[:i], w.queue[i+1:]...)
				select {
				case t.ch <- struct{}{}:
				default:
				}
				return
			}
		}
		return
	}
	if w.changed != nil {
		close(w.changed)
		w.changed = make(chan struct{})
	}
}

func (p *Pool) notifyGroupLocked(group string) {
	if w := p.waiters[group]; w != nil {
		w.wakeAll()
	}
}

func (p *Pool) notifyAccountReleasedLocked(group, accountID string) {
	if w := p.waiters[group]; w != nil {
		w.wakeReleased(accountID)
	}
}
