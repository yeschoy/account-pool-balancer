package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"account-pool-balancer/internal/mistralsignupstore"
)

type mistralRegEnv struct {
	t      *testing.T
	s      *Server
	h      http.Handler
	cookie *http.Cookie
	csrf   string
}

func newMistralRegEnv(t *testing.T) *mistralRegEnv {
	t.Helper()
	s, err := New(t.TempDir(), Options{AdminPassword: "test-admin-password"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.logs.Close() })
	w := httptest.NewRecorder()
	sess := s.admin.create(w, httptest.NewRequest(http.MethodPost, "/api/login", nil))
	return &mistralRegEnv{t: t, s: s, h: s.Handler(), cookie: w.Result().Cookies()[0], csrf: sess.csrf}
}

func (e *mistralRegEnv) do(method, path string, body any) *httptest.ResponseRecorder {
	e.t.Helper()
	var raw []byte
	if body != nil {
		var err error
		raw, err = json.Marshal(body)
		if err != nil {
			e.t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(e.cookie)
	req.Header.Set("X-CSRF-Token", e.csrf)
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, req)
	return w
}

type mistralCandidateList struct {
	Candidates []mistralsignupstore.Candidate `json:"candidates"`
	Active     []string                       `json:"active"`
}

func mistralCandidates(t *testing.T, e *mistralRegEnv) mistralCandidateList {
	t.Helper()
	w := e.do(http.MethodGet, "/api/mistral/candidates", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("list = %d %s", w.Code, w.Body)
	}
	var out mistralCandidateList
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestMistralQueuedCandidateIsStartableAndCancellable: a freshly added
// candidate is only "queued" in the store; nothing runs it until an operator
// starts it, so the list must not report it as active. Once started and
// waiting behind the serial gate it is active, and cancelling it must leave
// it cancelled rather than stuck in "queued".
func TestMistralQueuedCandidateIsStartableAndCancellable(t *testing.T) {
	e := newMistralRegEnv(t)
	w := e.do(http.MethodPost, "/api/mistral/candidates/bulk", map[string]any{
		"accounts": "a1@icloud.com----https://icloud.mida.vip/messages/a1%40icloud.com?token=t1",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("bulk = %d %s", w.Code, w.Body)
	}
	list := mistralCandidates(t, e)
	if len(list.Candidates) != 1 || list.Candidates[0].Status != mistralsignupstore.Queued {
		t.Fatalf("candidates = %+v", list.Candidates)
	}
	if list.Active == nil || len(list.Active) != 0 {
		t.Fatalf("an unstarted candidate must not be active: %+v", list.Active)
	}
	id := list.Candidates[0].ID

	m, err := e.s.mistralMgr()
	if err != nil {
		t.Fatal(err)
	}
	m.seq <- struct{}{} // another registration holds the serial gate
	defer func() { <-m.seq }()

	if w := e.do(http.MethodPost, "/api/mistral/candidates/"+id+"/register", map[string]any{}); w.Code != http.StatusAccepted {
		t.Fatalf("register = %d %s", w.Code, w.Body)
	}
	if got := mistralCandidates(t, e); !slices.Contains(got.Active, id) || got.Candidates[0].Status != mistralsignupstore.Queued {
		t.Fatalf("waiting candidate = %+v active=%v", got.Candidates, got.Active)
	}
	if w := e.do(http.MethodPost, "/api/mistral/candidates/"+id+"/cancel", map[string]any{}); w.Code != http.StatusOK {
		t.Fatalf("cancel = %d %s", w.Code, w.Body)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		got := mistralCandidates(t, e)
		if len(got.Active) == 0 && got.Candidates[0].Status == mistralsignupstore.Cancelled {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after cancel = %+v active=%v", got.Candidates, got.Active)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
