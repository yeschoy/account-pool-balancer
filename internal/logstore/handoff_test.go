package logstore

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestConcurrentBlueGreenStoresDoNotCollideSegments(t *testing.T) {
	dir := t.TempDir()
	lim := func() Limits {
		return Limits{
			RetentionDays: 7,
			MaxRecords:    map[string]int{"requests": 1000, "errors": 1000, "details": 100, "tokenharbor": 100},
			MaxTotalBytes: 64 << 20,
		}
	}

	blue, err := Open(dir, lim)
	if err != nil {
		t.Fatalf("open blue: %v", err)
	}
	waitReady(t, blue)

	now := time.Now().UTC()
	for i := 0; i < 10; i++ {
		blue.Append("requests", now, map[string]any{
			"ts":        now.Format(time.RFC3339Nano),
			"requestId": fmt.Sprintf("blue-pre-%d", i),
			"provider":  "mistral",
		})
	}
	// Let blue open and flush its segment before green starts.
	time.Sleep(150 * time.Millisecond)
	blue.SetHandoff(true)

	green, err := Open(dir, lim)
	if err != nil {
		t.Fatalf("open green: %v", err)
	}
	waitReady(t, green)

	// Both write concurrently while blue drains and green handles new traffic.
	for i := 0; i < 25; i++ {
		blue.Append("requests", now, map[string]any{
			"ts":        now.Format(time.RFC3339Nano),
			"requestId": fmt.Sprintf("blue-drain-%d", i),
			"provider":  "mistral",
		})
		green.Append("requests", now, map[string]any{
			"ts":        now.Format(time.RFC3339Nano),
			"requestId": fmt.Sprintf("green-live-%d", i),
			"provider":  "mistral",
		})
	}

	blue.Close()
	green.Close()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	var segCount int
	seenSegIdx := map[int64]bool{}
	for _, e := range entries {
		if filepath.Ext(e.Name()) != ".jsonl" {
			continue
		}
		segCount++
		idx := segmentIndex(e.Name())
		if idx <= 0 {
			t.Fatalf("invalid segment index for %s", e.Name())
		}
		if seenSegIdx[idx] {
			t.Fatalf("duplicate segment index %d across blue/green files", idx)
		}
		seenSegIdx[idx] = true
	}
	if segCount < 2 {
		t.Fatalf("expected >= 2 distinct segments for blue & green, got %d", segCount)
	}

	// Verify a fresh store recovers every single record cleanly with zero corrupt lines.
	verify, err := Open(dir, lim)
	if err != nil {
		t.Fatalf("open verify: %v", err)
	}
	defer verify.Close()
	waitReady(t, verify)

	page, err := verify.Query("requests", map[string]string{"provider": "mistral"}, time.Time{}, time.Time{}, 200, 0)
	if err != nil {
		t.Fatalf("query verify: %v", err)
	}
	gotIDs := map[string]bool{}
	for _, raw := range page.Items {
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("corrupt JSONL record recovered: %v (%s)", err, string(raw))
		}
		if id, ok := m["requestId"].(string); ok {
			gotIDs[id] = true
		}
	}
	if len(gotIDs) != 60 {
		t.Fatalf("expected all 60 records (10 blue-pre + 25 blue-drain + 25 green-live), got %d", len(gotIDs))
	}
}

func waitReady(t *testing.T, s *Store) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if s.Ready() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("logstore did not become ready")
}
