package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestBeginHandoffFreezesMetadataOverwriteOnShutdown(t *testing.T) {
	dir := t.TempDir()
	s, err := New(dir, Options{})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		s.Run(ctx)
		close(done)
	}()

	// Trigger handoff: flushes once, then freezes metadata/counter writes.
	if err := s.BeginHandoff(); err != nil {
		t.Fatalf("BeginHandoff: %v", err)
	}
	metaPath := filepath.Join(dir, "metadata.json")
	if _, err := os.Stat(metaPath); err != nil {
		t.Fatalf("expected metadata.json to be flushed on BeginHandoff: %v", err)
	}

	// Simulate the incoming Green slot writing newer metadata.json after cutover.
	sentinel := []byte(`{"version":1,"routingSecret":"green-sentinel"}`)
	if err := os.WriteFile(metaPath, sentinel, 0o600); err != nil {
		t.Fatalf("write green sentinel: %v", err)
	}

	// Old slot drains and shuts down; it must NOT clobber Green's metadata.json.
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("server.Run did not exit after cancel")
	}

	got, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatalf("read metadata.json after shutdown: %v", err)
	}
	if string(got) != string(sentinel) {
		t.Fatalf("old slot overwrote Green's metadata.json on shutdown: got %s", string(got))
	}
}

func TestCancelHandoffResumesMetadataWrites(t *testing.T) {
	dir := t.TempDir()
	s, err := New(dir, Options{})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	defer s.logs.Close()

	if err := s.BeginHandoff(); err != nil {
		t.Fatalf("BeginHandoff: %v", err)
	}
	metaPath := filepath.Join(dir, "metadata.json")
	sentinel := []byte(`{"version":1,"routingSecret":"frozen-check"}`)
	if err := os.WriteFile(metaPath, sentinel, 0o600); err != nil {
		t.Fatalf("write sentinel: %v", err)
	}

	// While frozen, saveMetadata(true) must be a no-op.
	if err := s.saveMetadata(true); err != nil {
		t.Fatalf("saveMetadata while frozen: %v", err)
	}
	got, _ := os.ReadFile(metaPath)
	if string(got) != string(sentinel) {
		t.Fatalf("expected metadata.json to remain frozen, got %s", string(got))
	}

	// After CancelHandoff (e.g. standby slot failed startup), persistence resumes.
	s.CancelHandoff()
	if err := s.saveMetadata(true); err != nil {
		t.Fatalf("saveMetadata after CancelHandoff: %v", err)
	}
	got, _ = os.ReadFile(metaPath)
	if string(got) == string(sentinel) {
		t.Fatalf("expected metadata.json to be rewritten after CancelHandoff")
	}
}
