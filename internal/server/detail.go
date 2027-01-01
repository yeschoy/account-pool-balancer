package server

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"account-pool-balancer/internal/config"
)

// protocolOf names the inbound API protocol by request path.
func protocolOf(path string) string {
	switch {
	case strings.HasPrefix(path, "/v1beta/") || strings.HasPrefix(path, "/v1/models/"):
		return "gemini-generate"
	case strings.HasPrefix(path, "/v1/messages"):
		return "anthropic-messages"
	case strings.HasPrefix(path, "/v1/responses"):
		return "openai-responses"
	case strings.HasPrefix(path, "/v1/chat/completions"):
		return "openai-chat"
	case strings.HasPrefix(path, "/v1/completions"):
		return "openai-completions"
	case strings.HasPrefix(path, "/v1/embeddings"):
		return "openai-embeddings"
	}
	return "openai"
}

// detailLog is one request's wire-level record (logs.detail). Credentials
// are masked; bodies are cut to logs.detailBodyKB.
type detailLog struct {
	TS                    time.Time           `json:"ts"`
	RequestID             string              `json:"requestId"`
	Protocol              string              `json:"protocol"`
	Method                string              `json:"method"`
	Path                  string              `json:"path"`
	Model                 string              `json:"model"`
	ClientKeyID           string              `json:"clientKeyId,omitempty"`
	ClientKeyName         string              `json:"clientKeyName,omitempty"`
	Provider              string              `json:"provider,omitempty"`
	AccountID             string              `json:"accountId,omitempty"`
	Status                int                 `json:"status"`
	Result                string              `json:"result,omitempty"`
	AttemptIndex          int                 `json:"attemptIndex"`
	Context               string              `json:"context,omitempty"`
	Terminal              string              `json:"terminal,omitempty"`
	WireVersion           int                 `json:"wireVersion,omitempty"`
	UpstreamAttempts      []upstreamWireLog   `json:"upstreamAttempts,omitempty"`
	RequestHeaders        map[string][]string `json:"requestHeaders"`
	RequestBody           string              `json:"requestBody"`
	RequestBodyBytes      int                 `json:"requestBodyBytes"`
	RequestBodyTruncated  bool                `json:"requestBodyTruncated"`
	ResponseHeaders       map[string][]string `json:"responseHeaders"`
	ResponseBody          string              `json:"responseBody"`
	ResponseBodyBytes     int                 `json:"responseBodyBytes"`
	ResponseBodyTruncated bool                `json:"responseBodyTruncated"`
}

func httpStatusString(code int) string {
	switch code {
	case 0:
		return "0"
	case 200:
		return "200"
	case 201:
		return "201"
	case 204:
		return "204"
	case 400:
		return "400"
	case 401:
		return "401"
	case 403:
		return "403"
	case 404:
		return "404"
	case 408:
		return "408"
	case 422:
		return "422"
	case 429:
		return "429"
	case 499:
		return "499"
	case 500:
		return "500"
	case 502:
		return "502"
	case 503:
		return "503"
	case 504:
		return "504"
	default:
		return strconv.Itoa(code)
	}
}

func smallIntString(n int) string {
	switch n {
	case 0:
		return "0"
	case 1:
		return "1"
	case 2:
		return "2"
	case 3:
		return "3"
	case 4:
		return "4"
	case 5:
		return "5"
	default:
		return strconv.Itoa(n)
	}
}

func (d *detailLog) LogKeys() map[string]string {
	return map[string]string{"attemptIndex": smallIntString(d.AttemptIndex), "requestId": d.RequestID, "accountId": d.AccountID, "clientKeyId": d.ClientKeyID, "provider": d.Provider, "status": httpStatusString(d.Status),
		"model": d.Model, "protocol": d.Protocol}
}

var secretHeaders = map[string]bool{"authorization": true, "x-api-key": true, "api-key": true, "x-goog-api-key": true,
	"cookie": true, "set-cookie": true, "proxy-authorization": true}

func isSecretHeaderLower(lower string) bool {
	return secretHeaders[lower] || lower == "token" || strings.Contains(lower, "authorization") || strings.Contains(lower, "api-key") || strings.Contains(lower, "api_key") || strings.Contains(lower, "apikey") || strings.Contains(lower, "access-token") || strings.Contains(lower, "access_token") || strings.HasSuffix(lower, "-token") || strings.Contains(lower, "password") || strings.Contains(lower, "secret")
}

func isSecretHeader(name string) bool {
	return isSecretHeaderLower(strings.ToLower(name))
}

type headerMaskMode uint8

const (
	headerMaskDefault headerMaskMode = iota
	headerMaskGo
	headerMaskTH
)

func isTHPrivateHeaderLower(lower string) bool {
	if isGoPrivateHeaderLower(lower) || lower == "x-client-request-id" || lower == "x-cache-key" || lower == "x-affinity" {
		return true
	}
	for _, x := range sessionHeaders {
		if strings.EqualFold(lower, x.name) {
			return true
		}
	}
	return false
}

func maskHeadersFor(cfg *config.Config, h http.Header, mode headerMaskMode, extraSessionHeaders []string) map[string][]string {
	out := make(map[string][]string, len(h))
	for k, vs := range h {
		lower := strings.ToLower(k)
		private := false
		switch mode {
		case headerMaskGo:
			private = isGoPrivateHeaderLower(lower)
		case headerMaskTH:
			private = isTHPrivateHeaderLower(lower)
		}
		if !private && len(extraSessionHeaders) > 0 {
			for _, name := range extraSessionHeaders {
				if strings.EqualFold(k, name) {
					private = true
					break
				}
			}
		}
		if private {
			out[k] = []string{"[REDACTED]"}
			continue
		}
		secret := isSecretHeaderLower(lower)
		cp := make([]string, len(vs))
		for i, v := range vs {
			if secret {
				cp[i] = "[REDACTED]"
			} else {
				cp[i] = redactSecrets(cfg, v)
			}
		}
		out[k] = cp
	}
	return out
}

func maskHeaders(cfg *config.Config, h http.Header) map[string][]string {
	return maskHeadersFor(cfg, h, headerMaskDefault, nil)
}

// clipMiddle keeps the first and last max/2 bytes of b: a long chat's end
// (the latest turn and the answer) matters as much as its start.
func clipMiddle(b []byte, max int) ([]byte, bool) {
	if len(b) <= max {
		return b, false
	}
	h := max / 2
	out := append([]byte(nil), b[:h]...)
	out = append(out, fmt.Sprintf("\n…[省略 %d 字节]…\n", len(b)-2*h)...)
	return append(out, b[len(b)-h:]...), true
}

func maskBody(cfg *config.Config, b []byte, max int) (string, bool) {
	b, cut := clipMiddle(b, max)
	return redactSecrets(cfg, strings.ToValidUTF8(string(b), "\uFFFD")), cut
}

// nativeDetailBodyLimit keeps the completion and failed-attempt capture paths
// on the same provider-specific cap. Deploy has its own fixed budget so a
// legacy shared 64KiB setting cannot silently defeat its opt-in diagnostics.
func nativeDetailBodyLimit(cfg *config.Config, provider string) int {
	if provider == config.ProviderDeploy {
		return 5 << 20
	}
	return min(cfg.Logs.DetailBodyKB, 64) << 10
}

// captureWriter keeps the status and the first and last max/2 bytes of what goes to the client.
// tail is a circular ring buffer of capacity max/2 so streaming SSE writes stay O(len(b))
// instead of memmoving max/2 bytes per chunk.
type captureWriter struct {
	http.ResponseWriter
	max      int
	status   int
	head     []byte
	tail     []byte
	tailPos  int
	tailFull bool
	n        int
}

func (c *captureWriter) WriteHeader(code int) {
	if c.status == 0 {
		c.status = code
	}
	c.ResponseWriter.WriteHeader(code)
}

func (c *captureWriter) Write(b []byte) (int, error) {
	if c.status == 0 {
		c.status = http.StatusOK
	}
	h := c.max / 2
	rest := b
	if room := h - len(c.head); room > 0 {
		k := min(room, len(rest))
		c.head, rest = append(c.head, rest[:k]...), rest[k:]
	}
	if len(rest) > 0 && h > 0 {
		if len(rest) >= h {
			if cap(c.tail) < h || cap(c.tail) > h*2 {
				c.tail = make([]byte, h)
			} else {
				c.tail = c.tail[:h]
			}
			copy(c.tail, rest[len(rest)-h:])
			c.tailPos = 0
			c.tailFull = true
		} else if !c.tailFull && len(c.tail)+len(rest) <= h {
			c.tail = append(c.tail, rest...)
			c.tailPos = len(c.tail)
			if c.tailPos == h {
				c.tailPos = 0
				c.tailFull = true
			}
		} else {
			if len(c.tail) < h {
				ring := make([]byte, h)
				n0 := copy(ring, c.tail)
				c.tail = ring
				c.tailPos = n0
			}
			first := copy(c.tail[c.tailPos:], rest)
			if first < len(rest) {
				rem := copy(c.tail[0:], rest[first:])
				c.tailPos = rem
			} else {
				c.tailPos = (c.tailPos + first) % h
			}
			c.tailFull = true
		}
	}
	n, err := c.ResponseWriter.Write(b)
	c.n += n
	return n, err
}

// body is what was captured, with the omitted middle marked.
func (c *captureWriter) body() ([]byte, bool) {
	h := c.max / 2
	tailLen := len(c.tail)
	if tailLen > h {
		tailLen = h
	}
	appendTail := func(dst []byte) []byte {
		if tailLen == 0 {
			return dst
		}
		if !c.tailFull {
			return append(dst, c.tail[:tailLen]...)
		}
		// c.tail is full of length h with oldest byte at c.tailPos.
		pos := c.tailPos % len(c.tail)
		dst = append(dst, c.tail[pos:]...)
		return append(dst, c.tail[:pos]...)
	}
	if len(c.head)+tailLen >= c.n {
		out := make([]byte, 0, len(c.head)+tailLen)
		out = append(out, c.head...)
		return appendTail(out), false
	}
	marker := fmt.Sprintf("\n…[省略 %d 字节]…\n", c.n-len(c.head)-tailLen)
	out := make([]byte, 0, len(c.head)+len(marker)+tailLen)
	out = append(out, c.head...)
	out = append(out, marker...)
	return appendTail(out), true
}

// Unwrap lets http.NewResponseController reach the real writer to flush.
func (c *captureWriter) Unwrap() http.ResponseWriter { return c.ResponseWriter }
