package config

import "fmt"

// IsRetiredPool reports pools whose code has been removed. Existing production
// config.json files may still contain disabled switches or stale entries for
// these pools; Normalize drops them instead of rejecting startup.
func IsRetiredPool(p string) bool {
	switch p {
	case "liner", "telnyx", "x50", "altapi", "perch":
		return true
	}
	return false
}

// PoolSwitches is sparse for backwards compatibility: missing means enabled.
// It never changes an account's own Enabled flag or removes business data.
func (c *Config) PoolEnabled(provider string) bool {
	if c == nil {
		return false
	}
	v, ok := c.PoolSwitches[provider]
	return !ok || v
}
func ManagedPools() []string         { return append([]string(nil), Providers...) }
func KnownManagedPool(p string) bool { return KnownProvider(p) }
func (c *Config) normalizePoolSwitches() error {
	for p := range c.PoolSwitches {
		if IsRetiredPool(p) {
			delete(c.PoolSwitches, p)
			continue
		}
		if !KnownManagedPool(p) {
			return fmt.Errorf("poolSwitches: unknown pool %q", p)
		}
	}
	return nil
}
