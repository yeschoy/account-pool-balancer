package server

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"account-pool-balancer/internal/factory"
)

// factoryBetaMemory holds the Anthropic-Beta flags Factory recently refused
// with "Unexpected value(s)". A refusal is learned per gateway, not per
// account: it comes from Factory's Anthropic workspace, which every account
// shares. Flags expire so one Factory later accepts is forwarded again.
type factoryBetaMemory struct {
	mu    sync.Mutex
	until map[string]time.Time
}

const (
	factoryBetaMemoryTTL = 6 * time.Hour
	factoryBetaMemoryMax = 256
)

func (m *factoryBetaMemory) rejected(flag string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	until, ok := m.until[flag]
	if ok && time.Now().After(until) {
		delete(m.until, flag)
		return false
	}
	return ok
}

func (m *factoryBetaMemory) learn(flags []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.until == nil {
		m.until = map[string]time.Time{}
	}
	now := time.Now()
	for flag, until := range m.until {
		if now.After(until) {
			delete(m.until, flag)
		}
	}
	for _, flag := range flags {
		if _, known := m.until[flag]; !known && len(m.until) >= factoryBetaMemoryMax {
			continue
		}
		m.until[flag] = now.Add(factoryBetaMemoryTTL)
	}
}

// factoryRequiredBetas are the flags the gateway itself put on the request
// for a body field it sends; dropping one would only trade this 400 for
// another, so a refusal naming one is relayed instead of retried.
func factoryRequiredBetas(plan *factoryRequestPlan) map[string]bool {
	out := map[string]bool{}
	if plan != nil && plan.beta {
		out[factoryFastBeta] = true
	}
	if plan != nil && plan.contextManagement {
		out[factory.ContextManagementBeta] = true
	}
	return out
}

type factoryReplayBody struct {
	io.Reader
	io.Closer
}

// factoryRetryRejectedBetas resends a Messages request once, on the same
// account, without the Anthropic-Beta flags Factory just refused. The refusal
// is a 400 before any inference, so the account is not charged and the
// request is the same one minus a feature flag Factory does not offer. It
// returns nil, with resp left readable from the start, when the 400 is
// anything else or the resend could not be made.
func (s *Server) factoryRetryRejectedBetas(client *http.Client, req *http.Request, body []byte, resp *http.Response, rec *requestLog) *http.Response {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	resp.Body = factoryReplayBody{Reader: io.MultiReader(bytes.NewReader(raw), resp.Body), Closer: resp.Body}
	rejected := factory.RejectedAnthropicBetas(resp.StatusCode, raw)
	if len(rejected) == 0 {
		return nil
	}
	sent := req.Header.Get("Anthropic-Beta")
	required := factoryRequiredBetas(rec.factoryPlan)
	drop := map[string]bool{}
	for _, flag := range rejected {
		if !factory.AnthropicBetaHas(sent, flag) || required[flag] {
			return nil
		}
		drop[flag] = true
	}
	s.factoryBetas.learn(rejected)
	retry := req.Clone(req.Context())
	retry.Body = io.NopCloser(bytes.NewReader(body))
	retry.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
	retry.ContentLength = int64(len(body))
	if kept := factory.AnthropicBetaWithout(sent, drop); kept != "" {
		retry.Header.Set("Anthropic-Beta", kept)
	} else {
		retry.Header.Del("Anthropic-Beta")
	}
	next, err := client.Do(retry)
	if err != nil {
		return nil
	}
	resp.Body.Close()
	for _, flag := range rejected {
		rec.FactoryBetaDropped = append(rec.FactoryBetaDropped, flag)
	}
	return next
}

// decodeFactoryResponse decodes the body by its Content-Encoding in place:
// the transport sends droid's Accept-Encoding and Go does not decode it.
func decodeFactoryResponse(resp *http.Response) error {
	enc := strings.TrimSpace(resp.Header.Get("Content-Encoding"))
	if enc == "" {
		return nil
	}
	decoded, err := decodeFactoryBody(resp.Body, enc)
	if err != nil {
		return err
	}
	resp.Body = decoded
	resp.Header.Del("Content-Encoding")
	resp.Header.Del("Content-Length")
	resp.ContentLength = -1
	return nil
}
