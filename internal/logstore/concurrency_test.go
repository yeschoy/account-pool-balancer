package logstore

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestExtractTSFastAndFallback(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Millisecond)
	line1 := fmt.Sprintf(`{"ts":"%s","requestId":"r1"}`, now.Format(time.RFC3339Nano))
	got, ok := extractTS([]byte(line1))
	if !ok || !got.Equal(now) {
		t.Fatalf("fast extractTS = %v %v, want %v", got, ok, now)
	}
	// Whitespace after colon triggers JSON struct fallback.
	line2 := fmt.Sprintf(`{"requestId":"r2", "ts": "%s"}`, now.Format(time.RFC3339Nano))
	got2, ok2 := extractTS([]byte(line2))
	if !ok2 || !got2.Equal(now) {
		t.Fatalf("fallback extractTS = %v %v, want %v", got2, ok2, now)
	}
	if _, ok := extractTS([]byte(`not json`)); ok {
		t.Fatal("invalid JSON reported ok")
	}
}

func TestRingBytesTracksOverwritesAndTrims(t *testing.T) {
	k := &kind{name: "details"}
	for i := 0; i < 20; i++ {
		k.push(record{data: make([]byte, 1024)}, 5)
	}
	if k.ringBytes != 5*1024 {
		t.Fatalf("ringBytes = %d, want %d", k.ringBytes, 5*1024)
	}
	k.push(record{data: make([]byte, 200<<20)}, 5)
	k.push(record{data: make([]byte, 200<<20)}, 5)
	if len(k.ring) != 1 || k.ringBytes != 200<<20 {
		t.Fatalf("expected trim to newest 200 MiB record, got len=%d bytes=%d", len(k.ring), k.ringBytes)
	}
}

func TestHighConcurrencyAppendsAcrossSegmentRotations(t *testing.T) {
	dir := t.TempDir()
	lim := Limits{
		RetentionDays:  7,
		MaxTotalBytes:  32 << 20,
		MaxQueuedBytes: 64 << 20,
		MaxRecords:     map[string]int{"requests": 5000, "details": 500},
	}
	s, err := Open(dir, func() Limits { return lim })
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, s.Ready)

	// Write > 11 MiB concurrently across 16 goroutines so multiple 5 MiB segment
	// rotations occur under load without stalling or dropping records.
	payload := strings.Repeat("a", 2048)
	now := time.Now().UTC()
	const workers = 16
	const perWorker = 400
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := range workers {
		go func(w int) {
			defer wg.Done()
			for i := range perWorker {
				s.Append("requests", now, map[string]any{
					"ts":        now,
					"provider":  "opencode-go",
					"requestId": fmt.Sprintf("req_%d_%d", w, i),
					"status":    200,
					"body":      payload,
				})
			}
		}(w)
	}
	wg.Wait()
	s.Close()

	if dropped := s.Dropped(); dropped != 0 {
		t.Fatalf("concurrent rotation dropped %d records", dropped)
	}
	if q := s.QueuedBytes(); q != 0 {
		t.Fatalf("queued bytes leaked after close: %d", q)
	}
}
