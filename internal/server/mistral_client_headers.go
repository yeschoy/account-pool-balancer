package server

import (
	"net/http"
	"sort"
	"strings"

	"account-pool-balancer/internal/config"
)

var defaultSessionHeaderCandidates = func() map[string]bool {
	m := make(map[string]bool, len(parentHeaders)+len(sessionHeaders)+2)
	for _, name := range parentHeaders {
		m[strings.ToLower(name)] = true
	}
	for _, header := range sessionHeaders {
		m[strings.ToLower(header.name)] = true
	}
	m["x-prompt-cache-key"] = true
	m["prompt-cache-key"] = true
	return m
}()

func isSessionHeaderCandidate(cfg *config.Config, name string) bool {
	if defaultSessionHeaderCandidates[strings.ToLower(name)] {
		return true
	}
	for _, extra := range cfg.Routing.SessionHeaders {
		if len(extra) == len(name) && strings.EqualFold(extra, name) {
			return true
		}
	}
	return false
}

// sessionHeaderCandidates reports the state of every header this gateway would
// accept as a session identity. It is small and safe to log for any provider,
// so a request that fell back to the conversation fingerprint can show whether
// the client sent a session header at all.
func sessionHeaderCandidates(cfg *config.Config, h http.Header) map[string]string {
	states := map[string]string{}
	for name, values := range h {
		if !isSessionHeaderCandidate(cfg, name) {
			continue
		}
		state := "invalid"
		var value string
		if len(values) > 0 {
			value = values[0]
		}
		if strings.TrimSpace(value) == "" {
			state = "empty"
		} else if _, ok := validValue(value); ok {
			state = "valid"
		}
		states[name] = state
	}
	return states
}

// This is the client -> Balancer boundary, before outbound header rewriting.
// Summary diagnostics remain available when body/detail logging is disabled.
// The operator explicitly permits original session/cache headers in this
// administrator-only projection. Credentials still use the shared masking.
func mistralClientRequestHeaders(cfg *config.Config, h http.Header) (map[string][]string, map[string]string, bool) {
	private := maskHeaders(cfg, h)
	names := make([]string, 0, len(h))
	for name := range h {
		names = append(names, name)
	}
	sort.Strings(names)
	out, states := make(map[string][]string, len(names)), map[string]string{}
	remaining, truncated := 8192, false
	for _, name := range names {
		if len(out) >= 64 || len(name) > remaining {
			truncated = true
			break
		}
		remaining -= len(name)
		values := private[name]
		if isSessionHeaderCandidate(cfg, name) {
			state := "invalid"
			var value string
			if orig := h[name]; len(orig) > 0 {
				value = orig[0]
			}
			if strings.TrimSpace(value) == "" {
				state = "empty"
			} else if _, ok := validValue(value); ok {
				state = "valid"
			}
			states[name] = state
		}
		out[name] = make([]string, 0, min(len(values), 4))
		for i, value := range values {
			if i >= 4 || remaining == 0 {
				truncated = true
				break
			}
			bounded := clip(value, min(512, remaining))
			truncated = truncated || len(bounded) < len(value)
			remaining -= len(bounded)
			out[name] = append(out[name], bounded)
		}
	}
	return out, states, truncated
}
