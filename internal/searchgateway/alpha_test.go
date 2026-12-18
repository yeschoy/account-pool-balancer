package searchgateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"account-pool-balancer/internal/websearch"
)

func alphaGateway(t *testing.T, optIn bool, search websearch.Backend, modes ...string) *Gateway {
	t.Helper()
	c := configFor(t, "http://127.0.0.1:1", modes...)
	for i := range c.Routes {
		c.Routes[i].AlphaSearch = optIn
	}
	return startGateway(t, c, search)
}

func alphaDo(g http.Handler, route, body, auth string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "/r/"+route+"/v1/alpha/search", strings.NewReader(body))
	if auth == "" {
		auth = "Bearer " + fakeToken
	}
	r.Header.Set("Authorization", auth)
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	return w
}

func errCode(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var e struct {
		Error struct{ Code string } `json:"error"`
	}
	if json.Unmarshal(w.Body.Bytes(), &e) != nil {
		t.Fatalf("not an error body: %s", w.Body.String())
	}
	return e.Error.Code
}

func TestAlphaSearchReturnsCodexShape(t *testing.T) {
	var got []websearch.Request
	credits := 1.0
	g := alphaGateway(t, true, searchFunc(func(_ context.Context, q websearch.Request) (websearch.Result, error) {
		got = append(got, q)
		return websearch.Result{Sources: []websearch.Source{{Title: "Docs", URL: "https://docs.example.com/a", Content: "Public documentation."}}, Credits: &credits}, nil
	}), "compat")
	w := alphaDo(g, "route0", `{"id":"s1","model":"codex-model","prompt_cache_key":"ignored","commands":{"search_query":[{"q":"go channels","recency":7,"domains":["docs.example.com"]}],"response_length":"short"},"settings":{"external_web_access":true,"search_context_size":"low","allowed_callers":["direct"],"filters":{"allowed_domains":["example.com"],"blocked_domains":["bad.example.com"]}},"max_output_tokens":2000}`, "")
	if w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	var resp struct {
		Output string           `json:"output"`
		Enc    *string          `json:"encrypted_output"`
		Items  []map[string]any `json:"results"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Enc != nil || !strings.Contains(resp.Output, "[turn0search0] Docs") || !strings.Contains(resp.Output, "https://docs.example.com/a") || !strings.Contains(resp.Output, "untrusted") {
		t.Fatalf("output=%q enc=%v", resp.Output, resp.Enc)
	}
	if len(resp.Items) != 1 || resp.Items[0]["ref_id"] != "turn0search0" || resp.Items[0]["url"] != "https://docs.example.com/a" || resp.Items[0]["domain"] != "docs.example.com" || resp.Items[0]["type"] != "text_result" {
		t.Fatalf("results=%v", resp.Items)
	}
	if len(got) != 1 || got[0].Query != "go channels" || got[0].RecencyDays != 7 || got[0].ContextSize != "low" ||
		strings.Join(got[0].AllowedDomains, ",") != "docs.example.com" || strings.Join(got[0].ExcludedDomains, ",") != "bad.example.com" {
		t.Fatalf("backend request=%+v", got)
	}
}

func TestAlphaSearchRequiresOptInCompatAndAuth(t *testing.T) {
	var calls atomic.Int32
	backend := searchFunc(func(c context.Context, q websearch.Request) (websearch.Result, error) {
		calls.Add(1)
		return searchOK(c, q)
	})
	body := `{"model":"m","commands":{"search_query":[{"q":"x"}]}}`
	if w := alphaDo(alphaGateway(t, false, backend, "compat"), "route0", body, ""); w.Code != 404 || errCode(t, w) != "unsupported_endpoint" {
		t.Fatalf("not opted in: %d %s", w.Code, w.Body.String())
	}
	if w := alphaDo(alphaGateway(t, false, backend, "native"), "route0", body, ""); w.Code != 404 {
		t.Fatalf("native: %d", w.Code)
	}
	g := alphaGateway(t, true, backend, "compat")
	if w := alphaDo(g, "route0", body, "Bearer wrong-credential-value"); w.Code != 401 {
		t.Fatalf("auth: %d", w.Code)
	}
	if calls.Load() != 0 {
		t.Fatal("search ran without authorization")
	}
	if _, err := ReadConfig(strings.NewReader(`{"search":{"endpoint":"https://s.example/x","apiKeyEnv":"K"},"routes":[{"id":"n","tokenEnv":"T","upstreamBaseUrl":"http://u/v1","upstreamKeyEnv":"U","mode":"native","alphaSearch":true}]}`), func(string) string { return strings.Repeat("k", 20) }); err == nil {
		t.Fatal("alphaSearch accepted on a native route")
	}
}

func TestAlphaSearchRejectsUnrepresentableOptions(t *testing.T) {
	var calls atomic.Int32
	g := alphaGateway(t, true, searchFunc(func(c context.Context, q websearch.Request) (websearch.Result, error) {
		calls.Add(1)
		return searchOK(c, q)
	}), "compat")
	cmd := `"commands":{"search_query":[{"q":"x"}]}`
	for name, tc := range map[string]struct{ body, code string }{
		"cached bool":    {`{"model":"m",` + cmd + `,"settings":{"external_web_access":false}}`, "unsupported_cached_search"},
		"cached mode":    {`{"model":"m",` + cmd + `,"settings":{"external_web_access":"cached"}}`, "unsupported_cached_search"},
		"indexed mode":   {`{"model":"m",` + cmd + `,"settings":{"external_web_access":"indexed"}}`, "unsupported_indexed_search"},
		"location":       {`{"model":"m",` + cmd + `,"settings":{"user_location":{"type":"approximate","country":"US"}}}`, "unsupported_search_location"},
		"unknown option": {`{"model":"m",` + cmd + `,"settings":{"future":1}}`, "unsupported_search_options"},
		"bad domain":     {`{"model":"m",` + cmd + `,"settings":{"filters":{"allowed_domains":["https://a.com/x"]}}}`, "invalid_search_filters"},
		"missing model":  {`{` + cmd + `}`, "invalid_request"},
		"no commands":    {`{"model":"m","commands":{}}`, "invalid_request"},
		"empty query":    {`{"model":"m","commands":{"search_query":[{"q":" "}]}}`, "invalid_search_query"},
		"unknown field":  {`{"model":"m","commands":{"search_query":[{"q":"x","future":1}]}}`, "invalid_search_query"},
		"bad recency":    {`{"model":"m","commands":{"search_query":[{"q":"x","recency":0}]}}`, "invalid_search_query"},
		"outside filter": {`{"model":"m","commands":{"search_query":[{"q":"x","domains":["other.org"]}]},"settings":{"filters":{"allowed_domains":["example.com"]}}}`, "invalid_search_filters"},
		"secret query":   {`{"model":"m","commands":{"search_query":[{"q":"leak ` + fakeUpstream + `"}]}}`, "sensitive_search_query"},
		"duplicate key":  {`{"model":"m","model":"n",` + cmd + `}`, "invalid_request"},
		"bad budget":     {`{"model":"m",` + cmd + `,"max_output_tokens":0}`, "invalid_output_budget"},
	} {
		w := alphaDo(g, "route0", tc.body, "")
		if w.Code != 400 || errCode(t, w) != tc.code {
			t.Errorf("%s: %d %s (want %s)", name, w.Code, w.Body.String(), tc.code)
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("backend called %d times for rejected requests", calls.Load())
	}
}

func TestAlphaSearchReportsUnsupportedCommandsAndQueryLimit(t *testing.T) {
	var calls atomic.Int32
	g := alphaGateway(t, true, searchFunc(func(c context.Context, q websearch.Request) (websearch.Result, error) {
		calls.Add(1)
		return searchOK(c, q)
	}), "compat")
	// MaxSearches defaults to 3: four queries run three and report the fourth.
	w := alphaDo(g, "route0", `{"model":"m","commands":{"search_query":[{"q":"a"},{"q":"b"},{"q":"c"},{"q":"d"}],"open":[{"ref_id":"turn0search0"}],"weather":[{"location":"x"}]}}`, "")
	if w.Code != 200 || calls.Load() != 3 {
		t.Fatalf("%d calls=%d %s", w.Code, calls.Load(), w.Body.String())
	}
	var resp struct{ Output string }
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	for _, want := range []string{"Not executed: `open`", "Not executed: `weather`", "1 of 4 search queries", "[turn0search2]"} {
		if !strings.Contains(resp.Output, want) {
			t.Errorf("missing %q in %q", want, resp.Output)
		}
	}
	// Only an unsupported command: no backend call, explicit notice, never invented results.
	calls.Store(0)
	w = alphaDo(g, "route0", `{"model":"m","commands":{"open":[{"ref_id":"https://example.com"}]}}`, "")
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if w.Code != 200 || calls.Load() != 0 || !strings.Contains(resp.Output, "Not executed: `open`") || strings.Contains(resp.Output, "turn0search") {
		t.Fatalf("%d calls=%d %s", w.Code, calls.Load(), w.Body.String())
	}
}

func TestAlphaSearchBackendFailureIsNotFabricated(t *testing.T) {
	g := alphaGateway(t, true, searchFunc(func(c context.Context, q websearch.Request) (websearch.Result, error) {
		if q.Query == "bad" {
			return websearch.Result{}, &websearch.Error{Code: "search_upstream_error", Status: 429}
		}
		return searchOK(c, q)
	}), "compat")
	w := alphaDo(g, "route0", `{"model":"m","commands":{"search_query":[{"q":"good"},{"q":"bad"}]}}`, "")
	if w.Code != 502 || errCode(t, w) != "search_upstream_error" || strings.Contains(w.Body.String(), "example.com") {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
}

func TestAlphaSearchOutputBudget(t *testing.T) {
	g := alphaGateway(t, true, searchFunc(func(_ context.Context, q websearch.Request) (websearch.Result, error) {
		return websearch.Result{Sources: []websearch.Source{{Title: "Big", URL: "https://example.com/b", Content: strings.Repeat("中", 4000)}}}, nil
	}), "compat")
	w := alphaDo(g, "route0", `{"model":"m","commands":{"search_query":[{"q":"x"}]},"max_output_tokens":100}`, "")
	var resp struct{ Output string }
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || w.Code != 200 {
		t.Fatalf("%d %v", w.Code, err)
	}
	if len(resp.Output) > alphaOutputFloor+64 || !strings.Contains(resp.Output, "output truncated") {
		t.Fatalf("len=%d", len(resp.Output))
	}
}
