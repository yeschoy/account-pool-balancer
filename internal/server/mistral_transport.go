package server

import (
	"net/http"
	"strconv"
	"strings"

	"account-pool-balancer/internal/config"
)

const (
	mistralTransportPrefix    = "\x00mistral:"
	mistralVIPTransportPrefix = "\x00mistral-vip:"
)

func mistralTransportPrefixFor(provider string) string {
	if provider == config.ProviderMistralVIP {
		return mistralVIPTransportPrefix
	}
	return mistralTransportPrefix
}

func mistralRouting(c *config.Config) config.Routing {
	if c.Mistral.Routing != nil {
		return *c.Mistral.Routing
	}
	return c.Routing
}
func (s *Server) mistralHTTPClient(cfg *config.Config, proxy string) *http.Client {
	return s.mistralHTTPClientFor(cfg, config.ProviderMistral, proxy)
}
func (s *Server) mistralHTTPClientFor(cfg *config.Config, provider, proxy string) *http.Client {
	r := mistralRouting(cfg)
	key := mistralTransportPrefixFor(provider) + strconv.Itoa(r.DirectMaxConns) + ":" + strconv.Itoa(r.ProxyMaxConns) + ":" + proxy
	return &http.Client{Transport: s.transportFor(proxy, r, key)}
}
func (s *Server) pruneMistralTransports(old, next *config.Config) {
	a, b := mistralRouting(old), mistralRouting(next)
	va, vb := mistralRouting(old.ForProvider(config.ProviderMistralVIP)), mistralRouting(next.ForProvider(config.ProviderMistralVIP))
	mistralChanged := a.DirectMaxConns != b.DirectMaxConns || a.ProxyMaxConns != b.ProxyMaxConns
	vipChanged := va.DirectMaxConns != vb.DirectMaxConns || va.ProxyMaxConns != vb.ProxyMaxConns
	if !mistralChanged && !vipChanged {
		return
	}
	s.tmu.Lock()
	defer s.tmu.Unlock()
	s.transports.Range(func(key, value any) bool {
		k := key.(string)
		if (mistralChanged && strings.HasPrefix(k, mistralTransportPrefix)) || (vipChanged && strings.HasPrefix(k, mistralVIPTransportPrefix)) {
			value.(*http.Transport).CloseIdleConnections()
			s.transports.Delete(key)
		}
		return true
	})
}
