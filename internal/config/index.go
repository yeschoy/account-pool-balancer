package config

import "sync"

type mistralSourceKey struct {
	accountID   string
	clientKeyID string
	keyHash     string
	group       string
}

// Derived indexes belong to an immutable published snapshot. They are neither
// serialized nor shared with Clone's mutable update copy. Provider views share
// them because their account/credential slices and upstream sources are equal.
type configIndex struct {
	accountCount    int
	accounts        map[string]int
	groups          map[string]int
	byGroup         map[string][]int
	clients         map[string]int
	clientHashes    map[string]int
	imports         map[string]int
	sources         map[string]accountSource
	openCodeSources map[string]openCodeSource
	mistralSources  sync.Map // mistralSourceKey -> string
}

type accountSource struct {
	provider, key, proxy, base, hash string
}

type openCodeSource struct {
	provider, key, proxy, base, egressIP, egressURL string
	chat, responses, messages, generate             string
	capabilitiesURL, zenDocsURL, goDocsURL          string
	hash                                            string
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
		if IsOpenCode(a.Provider) {
			if x.openCodeSources == nil {
				x.openCodeSources = map[string]openCodeSource{}
			}
			x.openCodeSources[a.ID] = computeOpenCodeSource(c, a)
		}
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

// MistralBindingSource returns the cached session binding source hash for a
// Mistral-family account and downstream client key, avoiding repeated SHA-256
// computation under Pool.mu on every sticky hit.
func (c *Config) MistralBindingSource(a Account, clientKeyID string) string {
	if !IsMistralFamily(a.Provider) || !a.Enabled || c.GroupPool(a.Group) != a.Provider {
		return ""
	}
	sticky := c.Routing.Sticky
	if r := c.MistralFor(a.Provider).Routing; r != nil {
		sticky = r.Sticky
	} else if a.Provider == ProviderMistralVIP {
		sticky = true // the VIP pool's unsaved routing is sticky
	}
	if !sticky {
		return ""
	}
	key, ok := c.ClientKey(clientKeyID)
	if !ok || !key.Enabled || key.Group != a.Group {
		return ""
	}
	native := c.NativeBindingSource(a)
	if c.index != nil {
		if v, ok := c.index.sources[a.ID]; ok && v.provider == a.Provider && v.key == a.RuntimeKey && v.proxy == a.ProxyURL && v.base == c.RuntimeBase(a) {
			ck := mistralSourceKey{accountID: a.ID, clientKeyID: key.ID, keyHash: key.KeyHash, group: a.Group}
			if cached, ok := c.index.mistralSources.Load(ck); ok {
				return cached.(string)
			}
			h := HashKey("mistral-session-v1\x00" + native + "\x00" + a.Group + "\x00" + key.ID + "\x00" + key.KeyHash)
			c.index.mistralSources.Store(ck, h)
			return h
		}
	}
	return HashKey("mistral-session-v1\x00" + native + "\x00" + a.Group + "\x00" + key.ID + "\x00" + key.KeyHash)
}

func computeOpenCodeSource(c *Config, a Account) openCodeSource {
	bases := c.OpenCode.ProtocolBases(a.Provider)
	v := openCodeSource{
		provider:        a.Provider,
		key:             a.RuntimeKey,
		proxy:           a.ProxyURL,
		base:            c.RuntimeBase(a),
		egressIP:        a.EgressIP,
		egressURL:       c.OpenCode.GoEgressCheckURL,
		chat:            bases["chat"],
		responses:       bases["responses"],
		messages:        bases["messages"],
		generate:        bases["generate"],
		capabilitiesURL: c.OpenCode.CapabilitiesURL,
		zenDocsURL:      c.OpenCode.ZenDocsURL,
		goDocsURL:       c.OpenCode.GoDocsURL,
	}
	extra := ""
	if v.provider == ProviderOpenCodeGo && v.egressIP != "" {
		extra = "\x00" + v.egressIP + "\x00" + v.egressURL
	}
	if v.generate != "" {
		extra += "\x00gen=" + v.generate
	}
	v.hash = HashKey(extra + v.chat + "\x00" + v.responses + "\x00" + v.messages + "\x00" + v.provider + "\x00" + v.key + "\x00" + v.proxy + "\x00" + v.base + "\x00" + v.capabilitiesURL + "\x00" + v.zenDocsURL + "\x00" + v.goDocsURL)
	return v
}

// OpenCodeSource is the credential/endpoint/capability source hash for an
// OpenCode account. Unpublished or test-mutated configs recompute the hash
// instead of trusting a stale index entry.
func (c *Config) OpenCodeSource(a Account) string {
	if c.index != nil {
		if v, ok := c.index.openCodeSources[a.ID]; ok {
			var chat, responses, messages, generate string
			if bases := c.OpenCode.ProtocolBases(a.Provider); len(bases) > 0 {
				chat, responses, messages, generate = bases["chat"], bases["responses"], bases["messages"], bases["generate"]
			}
			if v.provider == a.Provider && v.key == a.RuntimeKey && v.proxy == a.ProxyURL &&
				v.base == c.RuntimeBase(a) && v.egressIP == a.EgressIP && v.egressURL == c.OpenCode.GoEgressCheckURL &&
				v.chat == chat && v.responses == responses && v.messages == messages && v.generate == generate &&
				v.capabilitiesURL == c.OpenCode.CapabilitiesURL && v.zenDocsURL == c.OpenCode.ZenDocsURL && v.goDocsURL == c.OpenCode.GoDocsURL {
				return v.hash
			}
		}
	}
	return computeOpenCodeSource(c, a).hash
}
