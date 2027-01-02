package server

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"account-pool-balancer/internal/config"
)

func TestMistralEarlyInputReleaseDuringStream(t *testing.T) {
	e := newMistralEnv(t)
	capacityPerformance(t, e, func(p *config.MistralPerformance) {
		p.MaxBufferedMB = 1
		p.DetailSamplePercent = 0
	})
	firstCommitted := make(chan struct{}, 1)
	releaseFirst := make(chan struct{})
	defer func() {
		select {
		case <-releaseFirst:
		default:
			close(releaseFirst)
		}
	}()
	var calls sync.Mutex
	nCalls := 0
	e.setHandler(func(w http.ResponseWriter, r *http.Request) {
		calls.Lock()
		nCalls++
		id := nCalls
		calls.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		if id == 1 {
			firstCommitted <- struct{}{}
			select {
			case <-releaseFirst:
			case <-r.Context().Done():
				return
			}
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	})

	body := `{"model":"m","stream":true,"prompt_cache_key":"fixed","messages":[{"role":"user","content":"` + strings.Repeat("x", 700<<10) + `"}]}`
	req1, _ := http.NewRequest(http.MethodPost, e.front.URL+"/v1/chat/completions", strings.NewReader(body))
	req1.Header.Set("Authorization", "Bearer mistral-client")
	req1.Header.Set("Content-Type", "application/json")
	resp1Ch := make(chan *http.Response, 1)
	err1Ch := make(chan error, 1)
	go func() {
		resp, err := e.front.Client().Do(req1)
		if err != nil {
			err1Ch <- err
			return
		}
		resp1Ch <- resp
	}()
	select {
	case <-firstCommitted:
	case err := <-err1Ch:
		t.Fatalf("req1 failed: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("req1 did not reach upstream")
	}
	var resp1 *http.Response
	select {
	case resp1 = <-resp1Ch:
	case err := <-err1Ch:
		t.Fatalf("req1 do failed: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("req1 headers not committed")
	}
	buf := make([]byte, 64)
	if _, err := resp1.Body.Read(buf); err != nil {
		t.Fatalf("req1 read first event: %v", err)
	}
	status2, body2 := e.post(t, "/v1/chat/completions", body, nil)
	if status2 != 200 {
		t.Fatalf("expected second stream to succeed after first committed, got %d: %s (buffered=%d)", status2, body2, e.s.mistralBuffered.Load())
	}
	close(releaseFirst)
	_, _ = io.Copy(io.Discard, resp1.Body)
	_ = resp1.Body.Close()
	e.s.requests.Wait()
	if got := e.s.mistralBuffered.Load(); got != 0 {
		t.Fatalf("expected mistralBuffered == 0 after streams finished, got %d", got)
	}
}

func TestMistralStreamBudgetZeroLeakUnderConcurrency(t *testing.T) {
	e := newMistralEnv(t)
	if _, err := e.s.cfg.Update(int64(e.s.cfg.Get().Version), func(c *config.Config) error {
		for i := range c.Accounts {
			c.Accounts[i].MaxConc = 32
			c.Accounts[i].MaxRPM = 0
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	e.setHandler(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		for i := 0; i < 40; i++ {
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"chunk-%d\"}}]}\n\n", i)
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	})
	body := `{"model":"m","stream":true,"messages":[{"role":"user","content":"hello"}]}`
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 3; i++ {
				if st, out := e.post(t, "/v1/chat/completions", body, nil); st != 200 {
					t.Errorf("unexpected status %d: %s", st, out)
					return
				}
			}
		}()
	}
	wg.Wait()
	e.s.requests.Wait()
	if got := e.s.mistralBuffered.Load(); got != 0 {
		t.Fatalf("expected mistralBuffered == 0 after concurrent streams, got %d", got)
	}
}
