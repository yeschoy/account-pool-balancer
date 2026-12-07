package pool

// demoteLocked stably moves accounts at the bound-session cap, then
// deprioritized ones, behind the rest of a new session's order. Admission
// still walks the whole order, so a full pool falls back instead of refusing.
func (p *Pool) demoteLocked(cands []candidate, order []int, req Request) {
	tier := func(i int) int {
		id := cands[i].a.ID
		switch {
		case req.MaxBoundSessions > 0 && p.bindingCounts[id] >= req.MaxBoundSessions:
			return 2
		case req.Deprioritized[id]:
			return 1
		}
		return 0
	}
	moved := false
	for _, i := range order {
		if tier(i) != 0 {
			moved = true
			break
		}
	}
	if !moved {
		return
	}
	out := make([]int, 0, len(order))
	for t := 0; t <= 2; t++ {
		for _, i := range order {
			if tier(i) == t {
				out = append(out, i)
			}
		}
	}
	copy(order, out)
}
