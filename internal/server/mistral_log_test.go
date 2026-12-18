package server

import (
	"strings"
	"testing"
)

func TestMistralLogWriterCollectsLines(t *testing.T) {
	var got string
	w := &mistralLogWriter{onFlush: func(s string) { got = s }}
	if _, err := w.Write([]byte("[proxy] ok\n[register] signup\n")); err != nil {
		t.Fatal(err)
	}
	w.Flush()
	if !strings.Contains(got, "[proxy] ok") || !strings.Contains(got, "[register] signup") {
		t.Fatalf("missing lines: %q", got)
	}
	if !strings.Contains(got, " ") {
		t.Fatalf("missing timestamp: %q", got)
	}
}

func TestMistralLogWriterCapsLines(t *testing.T) {
	var got string
	w := &mistralLogWriter{onFlush: func(s string) { got = s }}
	for i := 0; i < 150; i++ {
		_, _ = w.Write([]byte("line\n"))
	}
	w.Flush()
	if n := len(strings.Split(got, "\n")); n != 120 {
		t.Fatalf("want 120 lines, got %d", n)
	}
}
