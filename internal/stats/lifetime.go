package stats

import "time"

// CacheTally is a cache-rate numerator/denominator pair. The JSON keys match
// Bucket's cp/ck/ckr so the console computes both rates the same way.
type CacheTally struct {
	Prompt   int64 `json:"cp,omitempty"`
	Cached   int64 `json:"ck,omitempty"`
	Requests int64 `json:"ckr,omitempty"`
}

func (t *CacheTally) add(prompt, cached int64) {
	t.Prompt += prompt
	t.Cached += cached
	t.Requests++
}

// maxLifetimeModels bounds the per-model tallies: model names come from
// clients. Requests for further models still count in the scope total.
const maxLifetimeModels = 500

// LifetimeScope is the never-expiring cache tally of one view: everything, or
// one provider. Since is the earliest request counted.
type LifetimeScope struct {
	Since    time.Time             `json:"since,omitzero"`
	Total    CacheTally            `json:"total"`
	Models   map[string]CacheTally `json:"models,omitempty"`
	Accounts map[string]CacheTally `json:"accounts,omitempty"`
}

func (sc *LifetimeScope) add(at time.Time, account, model string, prompt, cached int64) {
	if sc.Since.IsZero() || at.Before(sc.Since) {
		sc.Since = at.UTC()
	}
	sc.Total.add(prompt, cached)
	if account != "" {
		if sc.Accounts == nil {
			sc.Accounts = map[string]CacheTally{}
		}
		t := sc.Accounts[account]
		t.add(prompt, cached)
		sc.Accounts[account] = t
	}
	if model != "" {
		if sc.Models == nil {
			sc.Models = map[string]CacheTally{}
		}
		if t, ok := sc.Models[model]; ok || len(sc.Models) < maxLifetimeModels {
			t.add(prompt, cached)
			sc.Models[model] = t
		}
	}
}

func (sc *LifetimeScope) clone() LifetimeScope {
	out := LifetimeScope{Since: sc.Since, Total: sc.Total, Models: map[string]CacheTally{}, Accounts: map[string]CacheTally{}}
	for k, v := range sc.Models {
		out.Models[k] = v
	}
	for k, v := range sc.Accounts {
		out.Accounts[k] = v
	}
	return out
}

// Lifetime is the cumulative cache-rate tally. Unlike the 24h rings it never
// expires and has no reset; it counts the same measured requests (input and
// cached tokens both reported) with the same prompt definition.
type Lifetime struct {
	All       LifetimeScope             `json:"all"`
	Providers map[string]*LifetimeScope `json:"providers,omitempty"`
}

func NewLifetime() *Lifetime { return &Lifetime{Providers: map[string]*LifetimeScope{}} }

// Add counts one measured request. provider "" counts only in All.
func (l *Lifetime) Add(at time.Time, provider, account, model string, prompt, cached int64) {
	l.All.add(at, account, model, prompt, cached)
	if provider == "" {
		return
	}
	if l.Providers == nil {
		l.Providers = map[string]*LifetimeScope{}
	}
	sc := l.Providers[provider]
	if sc == nil {
		sc = &LifetimeScope{}
		l.Providers[provider] = sc
	}
	sc.add(at, account, model, prompt, cached)
}

func (l *Lifetime) clone() *Lifetime {
	out := &Lifetime{All: l.All.clone(), Providers: map[string]*LifetimeScope{}}
	for p, sc := range l.Providers {
		c := sc.clone()
		out.Providers[p] = &c
	}
	return out
}

// HasLifetime reports whether the cumulative tally exists. A missing one (a
// first start, or metadata written before it existed) is seeded once from the
// retained request logs with SetLifetime before traffic is served.
func (s *Stats) HasLifetime() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lifetime != nil
}

// SetLifetime installs a seeded tally. Requests recorded meanwhile are kept.
func (s *Stats) SetLifetime(l *Lifetime) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lifetime != nil {
		merge(l, s.lifetime)
	}
	s.lifetime = l
}

func merge(dst, src *Lifetime) {
	mergeScope := func(d, s *LifetimeScope) {
		if !s.Since.IsZero() && (d.Since.IsZero() || s.Since.Before(d.Since)) {
			d.Since = s.Since
		}
		d.Total.Prompt += s.Total.Prompt
		d.Total.Cached += s.Total.Cached
		d.Total.Requests += s.Total.Requests
		for _, pair := range []struct{ d, s *map[string]CacheTally }{{&d.Models, &s.Models}, {&d.Accounts, &s.Accounts}} {
			for k, v := range *pair.s {
				if *pair.d == nil {
					*pair.d = map[string]CacheTally{}
				}
				t := (*pair.d)[k]
				t.Prompt += v.Prompt
				t.Cached += v.Cached
				t.Requests += v.Requests
				(*pair.d)[k] = t
			}
		}
	}
	mergeScope(&dst.All, &src.All)
	for p, sc := range src.Providers {
		if dst.Providers == nil {
			dst.Providers = map[string]*LifetimeScope{}
		}
		if dst.Providers[p] == nil {
			dst.Providers[p] = &LifetimeScope{}
		}
		mergeScope(dst.Providers[p], sc)
	}
}

// LifetimeFor is the cumulative tally of one provider ("" for everything).
func (s *Stats) LifetimeFor(provider string) LifetimeScope {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lifetime == nil {
		return LifetimeScope{}
	}
	if provider == "" {
		return s.lifetime.All.clone()
	}
	if sc := s.lifetime.Providers[provider]; sc != nil {
		return sc.clone()
	}
	return LifetimeScope{}
}
