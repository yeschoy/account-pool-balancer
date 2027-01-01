package server

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync/atomic"

	"account-pool-balancer/internal/config"
)

var (
	reSecretBearer     = regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._~+/=-]+`)
	reSecretSkAmr      = regexp.MustCompile(`sk-amr-[A-Za-z0-9_-]+`)
	reSecretVelaCtrl   = regexp.MustCompile(`vela_ctrl_[A-Za-z0-9_-]+`)
	reSecretSk         = regexp.MustCompile(`sk-[A-Za-z0-9_-]{16,}`)
	reSecretRv         = regexp.MustCompile(`\brv_[A-Za-z0-9_-]{16,}`)
	reSecretThk        = regexp.MustCompile(`\bthk_[A-Za-z0-9._~+/=-]+`)
	reSecretMstrl      = regexp.MustCompile(`\bmstrl_[A-Za-z0-9._~+/=-]+`)
	reSecretFk         = regexp.MustCompile(`fk-[A-Za-z0-9_-]{8,}`)
	reSecretProxyURL   = regexp.MustCompile(`(?i)(socks5h?|https?)://[^\s"'/@]+:[^\s"'/@]+@[^\s"']+`)
	reSecretBetterAuth = regexp.MustCompile(`__Secure-better-auth\.session_token=[^;\s"]+`)
)

const maxPrefixHints = 24

type replacerCache struct {
	accounts *config.Account
	count    int
	revision int64
	r        *strings.Replacer // nil: no account secrets to replace
	// Unique 4-byte prefixes of every secret in r when there are at most
	// maxPrefixHints of them. If none appear in text, r.Replace is a no-op
	// and we skip its full-string copy allocation.
	prefixes []string
}

var lastReplacer atomic.Pointer[replacerCache]

// accountReplacer returns the cached replacer and prefix hints for cfg's
// account secrets, rebuilt only when the config snapshot changes.
func accountReplacerCache(cfg *config.Config) *replacerCache {
	if cfg == nil {
		return nil
	}
	var first *config.Account
	if len(cfg.Accounts) > 0 {
		first = &cfg.Accounts[0]
	}
	if c := lastReplacer.Load(); c != nil && c.accounts == first && c.count == len(cfg.Accounts) && c.revision == cfg.Revision {
		return c
	}
	seenVal := make(map[string]struct{}, len(cfg.Accounts)*2)
	seenPfx := make(map[string]struct{}, 8)
	var pairs []string
	var prefixes []string
	tooManyPrefixes := false
	for _, a := range cfg.Accounts {
		for _, v := range []string{a.RuntimeKey, a.ControlKey, a.ProxyURL} {
			if len(v) < 8 {
				continue
			}
			if _, dup := seenVal[v]; dup {
				continue
			}
			seenVal[v] = struct{}{}
			pairs = append(pairs, v, "[REDACTED]")
			if !tooManyPrefixes {
				pfx := v[:4]
				if _, ok := seenPfx[pfx]; !ok {
					seenPfx[pfx] = struct{}{}
					prefixes = append(prefixes, pfx)
					if len(prefixes) > maxPrefixHints {
						tooManyPrefixes = true
						prefixes = nil
					}
				}
			}
		}
	}
	c := &replacerCache{accounts: first, count: len(cfg.Accounts), revision: cfg.Revision, prefixes: prefixes}
	if len(pairs) > 0 {
		c.r = strings.NewReplacer(pairs...)
	}
	lastReplacer.Store(c)
	return c
}

// containsASCIIFold reports whether s contains the ASCII-lowercase needle
// without allocating a lowercased copy of s, using SIMD IndexByte jumps.
func containsASCIIFold(s, needle string) bool {
	n := len(needle)
	if n == 0 || len(s) < n {
		return false
	}
	lo := needle[0]
	hi := lo
	if lo >= 'a' && lo <= 'z' {
		hi = lo - ('a' - 'A')
	}
	checkAt := func(idx int) bool {
		if idx+n > len(s) {
			return false
		}
		for j := 1; j < n; j++ {
			b := s[idx+j]
			if b >= 'A' && b <= 'Z' {
				b += 'a' - 'A'
			}
			if b != needle[j] {
				return false
			}
		}
		return true
	}
	for off := 0; off+n <= len(s); {
		sub := s[off:]
		iLo := strings.IndexByte(sub, lo)
		iHi := -1
		if hi != lo {
			iHi = strings.IndexByte(sub, hi)
		}
		var step int
		switch {
		case iLo < 0 && iHi < 0:
			return false
		case iLo < 0:
			step = iHi
		case iHi < 0:
			step = iLo
		default:
			step = min(iLo, iHi)
		}
		pos := off + step
		if checkAt(pos) {
			return true
		}
		off = pos + 1
	}
	return false
}

// redactSecrets replaces every known account key and proxy URL and every
// credential-looking token in text.
func redactSecrets(cfg *config.Config, text string) string {
	if text == "" {
		return text
	}
	if c := accountReplacerCache(cfg); c != nil && c.r != nil {
		if len(c.prefixes) == 0 {
			text = c.r.Replace(text)
		} else {
			for _, pfx := range c.prefixes {
				if strings.Contains(text, pfx) {
					text = c.r.Replace(text)
					break
				}
			}
		}
	}
	// Gate groups of secret patterns behind single SIMD IndexByte checks on
	// rare separator bytes ('-', '_', '@') and SIMD-accelerated ASCII fold for
	// "bearer", avoiding both full-string ToLower copies and unrelated scans.
	if strings.IndexByte(text, '-') >= 0 {
		if strings.Contains(text, "sk-") {
			if strings.Contains(text, "sk-amr-") {
				text = reSecretSkAmr.ReplaceAllString(text, "[REDACTED]")
			}
			text = reSecretSk.ReplaceAllString(text, "[REDACTED]")
		}
		if strings.Contains(text, "fk-") {
			text = reSecretFk.ReplaceAllString(text, "[REDACTED]")
		}
	}
	if strings.IndexByte(text, '_') >= 0 {
		if strings.Contains(text, "vela_ctrl_") {
			text = reSecretVelaCtrl.ReplaceAllString(text, "[REDACTED]")
		}
		if strings.Contains(text, "rv_") {
			text = reSecretRv.ReplaceAllString(text, "[REDACTED]")
		}
		if strings.Contains(text, "thk_") {
			text = reSecretThk.ReplaceAllString(text, "[REDACTED]")
		}
		if strings.Contains(text, "mstrl_") {
			text = reSecretMstrl.ReplaceAllString(text, "[REDACTED]")
		}
		if strings.Contains(text, "__Secure-better-auth.session_token=") {
			text = reSecretBetterAuth.ReplaceAllString(text, "[REDACTED]")
		}
	}
	if strings.IndexByte(text, '@') >= 0 && strings.Contains(text, "://") {
		text = reSecretProxyURL.ReplaceAllString(text, "[REDACTED]")
	}
	if containsASCIIFold(text, "bearer") {
		text = reSecretBearer.ReplaceAllString(text, "[REDACTED]")
	}
	return text
}

// errorReason is the redacted, bounded reason an error log keeps: a JSON
// body itself (16 KiB at most), anything else only its size.
func errorReason(cfg *config.Config, body []byte, contentType string) (reason string, truncated bool) {
	if len(body) == 0 {
		return "empty error body", false
	}
	trim := strings.TrimSpace(string(body))
	isJSON := json.Valid([]byte(trim))
	if !isJSON && (strings.HasPrefix(trim, "data:") || strings.HasPrefix(trim, "event:")) {
		isJSON = true // a failing SSE event: keep it, it is the provider's own error text
	}
	if !isJSON {
		return fmt.Sprintf("non-JSON error body (%s, %d bytes)", strings.SplitN(contentType, ";", 2)[0], len(body)), false
	}
	r := redactSecrets(cfg, trim)
	if len(r) > 16<<10 {
		return clip(r, 16<<10), true
	}
	return r, false
}
