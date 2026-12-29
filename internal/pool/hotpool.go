package pool

import (
	"sort"
	"time"

	"account-pool-balancer/internal/config"
	"account-pool-balancer/internal/routes"
)

func (p *Pool) rpmLoadLocked(id string, now time.Time) int {
	w := p.rpm[id]
	if w == nil {
		return 0
	}
	w.prune(now)
	return len(w.stamps) + w.reservations
}

func (p *Pool) hotPoolSaturatedLocked(cfg *config.Config, a config.Account, now time.Time) bool {
	maxConc, maxRPM := p.limitsLocked(a)
	active := p.active[a.ID]
	if maxConc > 0 && active >= maxConc {
		return true
	}
	if cfg.Routing.HotPoolMaxConcurrency > 0 && active >= cfg.Routing.HotPoolMaxConcurrency {
		return true
	}
	if maxRPM > 0 || cfg.Routing.HotPoolMaxRPM > 0 {
		load := p.rpmLoadLocked(a.ID, now)
		if maxRPM > 0 && load >= maxRPM {
			return true
		}
		if cfg.Routing.HotPoolMaxRPM > 0 && load >= cfg.Routing.HotPoolMaxRPM {
			return true
		}
	}
	return false
}

// orderCandidatesLocked orders unbound candidates. When HotPoolSize is set,
// unbound requests stay inside the first HotPoolSize healthy candidates
// (ordered by priority, then config order) and only expand into standby
// candidates one by one once every hot candidate reaches its concurrency or
// RPM threshold. Already-bound sticky sessions never enter this function.
func (p *Pool) orderCandidatesLocked(cfg *config.Config, strategy, group string, cands []candidate, seats []routes.Seat, cursor int64, now time.Time) []int {
	params := routes.Params{
		LowShare:   cfg.Routing.LowShare,
		SpentShare: cfg.Routing.SpentShare,
		Cursor:     cursor,
	}
	hotN := cfg.Routing.HotPoolSize
	if hotN <= 0 || hotN >= len(cands) {
		return routes.Order(strategy, group, seats, params)
	}

	base := make([]int, len(cands))
	singlePrio := true
	firstPrio := seats[0].Priority
	for i := range cands {
		base[i] = i
		if seats[i].Priority != firstPrio {
			singlePrio = false
		}
	}
	if !singlePrio {
		sort.SliceStable(base, func(i, j int) bool {
			return seats[base[i]].Priority < seats[base[j]].Priority
		})
	}

	orderSubset := func(subset []int) []int {
		if len(subset) <= 1 {
			return subset
		}
		subSeats := make([]routes.Seat, len(subset))
		for k, idx := range subset {
			subSeats[k] = seats[idx]
		}
		rel := routes.Order(strategy, group, subSeats, params)
		out := make([]int, len(subset))
		for k, r := range rel {
			out[k] = subset[r]
		}
		return out
	}

	hot := base[:hotN]
	standby := base[hotN:]

	hotReady := make([]int, 0, len(hot))
	hotBusy := make([]int, 0, len(hot))
	for _, idx := range hot {
		if p.hotPoolSaturatedLocked(cfg, *cands[idx].a, now) {
			hotBusy = append(hotBusy, idx)
		} else {
			hotReady = append(hotReady, idx)
		}
	}

	out := make([]int, 0, len(cands))
	if len(hotReady) > 0 {
		out = append(out, orderSubset(hotReady)...)
		out = append(out, orderSubset(hotBusy)...)
		out = append(out, standby...)
		return out
	}

	// All initial hot accounts are saturated: expand incrementally through
	// standby accounts in deterministic order so the active working set grows
	// by one account at a time and contracts automatically as load drops.
	standbyReady := make([]int, 0, len(standby))
	standbyBusy := make([]int, 0, len(standby))
	for _, idx := range standby {
		if p.hotPoolSaturatedLocked(cfg, *cands[idx].a, now) {
			standbyBusy = append(standbyBusy, idx)
		} else {
			standbyReady = append(standbyReady, idx)
		}
	}
	out = append(out, standbyReady...)
	out = append(out, orderSubset(hotBusy)...)
	out = append(out, standbyBusy...)
	return out
}
