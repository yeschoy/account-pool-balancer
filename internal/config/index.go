package config

// Derived indexes belong to an immutable published snapshot. They are neither
// serialized nor shared with Clone's mutable update copy. Provider views share
// them because their account/credential slices and upstream sources are equal.
type configIndex struct {
	accountCount int
	accounts     map[string]int
	groups       map[string]int
	byGroup      map[string][]int
	clients      map[string]int
	clientHashes map[string]int
	imports      map[string]int
	sources      map[string]accountSource
}

type accountSource struct {
	provider, key, proxy, base, hash string
}

func (c *Config) buildIndex() {
	x := &configIndex{
		accountCount: len(c.Accounts),
		accounts:     make(map[string]int, len(c.Accounts)),
		groups:       map[string]int{},
		byGroup:      map[string][]int{},
		clients:      make(map[string]int, len(c.ClientKeys)),
		clientHashes: make(map[string]int, len(c.ClientKeys)),
		imports:      make(map[string]int, len(c.ImportKeys)),
		sources:      make(map[string]accountSource, len(c.Accounts)),
	}
	for i, a := range c.Accounts {
		x.accounts[a.ID] = i
		if _, ok := x.groups[a.Group]; !ok {
			x.groups[a.Group] = i
		}
		x.byGroup[a.Group] = append(x.byGroup[a.Group], i)
		base := c.RuntimeBase(a)
		x.sources[a.ID] = accountSource{a.Provider, a.RuntimeKey, a.ProxyURL, base, HashKey(a.Provider + "\x00" + a.RuntimeKey + "\x00" + a.ProxyURL + "\x00" + base)}
	}
	for i, k := range c.ClientKeys {
		x.clients[k.ID] = i
		x.clientHashes[k.KeyHash] = i
	}
	for i, k := range c.ImportKeys {
		x.imports[k.KeyHash] = i
	}
	c.index = x
}

// GroupAccountIndices returns the indexed c.Accounts positions for group when
// the snapshot's derived index is present and matches c.Accounts. Callers must
// treat the returned slice as read-only and fall back to scanning c.Accounts
// when ok is false (e.g. unpublished or test-mutated Configs).
func (c *Config) GroupAccountIndices(group string) ([]int, bool) {
	if c.index == nil || len(c.Accounts) != c.index.accountCount {
		return nil, false
	}
	return c.index.byGroup[group], true
}

func (c *Config) ClientKey(id string) (ClientKey, bool) {
	if c.index != nil {
		if i, ok := c.index.clients[id]; ok && i < len(c.ClientKeys) && c.ClientKeys[i].ID == id {
			return c.ClientKeys[i], true
		}
	}
	for _, k := range c.ClientKeys {
		if k.ID == id {
			return k, true
		}
	}
	return ClientKey{}, false
}

// NativeBindingSource is the existing non-OpenCode credential/source hash. A
// value from an unpublished/test-mutated config is computed normally, never
// trusted merely because the account ID matched a previously indexed entry.
func (c *Config) NativeBindingSource(a Account) string {
	base := c.RuntimeBase(a)
	if a.Provider == ProviderX50 {
		return HashKey(a.Provider + "\x00" + a.RuntimeKey + "\x00" + a.ControlKey + "\x00" + a.ProxyURL + "\x00" + base)
	}
	if a.Provider == ProviderFactory && a.FactoryRefreshToken != "" {
		// OAuth access tokens rotate; the quota/account source must not, or
		// every refresh would discard its snapshot and bindings. The WorkOS
		// user id is the stable identity.
		stable := a.UserID
		if stable == "" {
			stable = a.Email
		}
		if stable == "" {
			stable = a.FactoryRefreshToken
		}
		return HashKey(a.Provider + "\x00oauth\x00" + stable + "\x00" + a.ProxyURL + "\x00" + base)
	}
	if c.index != nil {
		if v, ok := c.index.sources[a.ID]; ok && v.provider == a.Provider && v.key == a.RuntimeKey && v.proxy == a.ProxyURL && v.base == base {
			return v.hash
		}
	}
	return HashKey(a.Provider + "\x00" + a.RuntimeKey + "\x00" + a.ProxyURL + "\x00" + base)
}
