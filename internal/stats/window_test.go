package stats

import (
	"testing"
	"time"
)

func TestWindowForAtAggregatesExactRollingWindow(t *testing.T) {
	s := New()
	base := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)

	recordAt := func(offset time.Duration, prov string, cost float64, in, out, cached int64, result string) {
		at := base.Add(offset)
		s.now = func() time.Time { return at }
		s.Record(Sample{
			AccountID: "a1",
			Provider:  prov,
			Model:     "kimi-k2.5",
			Result:    result,
			Input:     &in,
			Output:    &out,
			Cached:    &cached,
			Prompt:    in,
			Currency:  "USD",
			Cost:      cost,
		})
	}

	// Inside 1h and 5h window (-10m, -59m)
	recordAt(-10*time.Minute, "opencode-go", 4.5, 1000, 200, 500, "success")
	recordAt(-59*time.Minute, "opencode-go", 1.5, 500, 100, 250, "failed")
	// Inside 5h but outside 1h (-60m, -299m)
	recordAt(-60*time.Minute, "opencode-go", 3.0, 2000, 300, 1000, "success")
	recordAt(-299*time.Minute, "opencode-go", 2.0, 1000, 150, 0, "client_cancelled")
	// Outside 5h but inside 24h (-300m, -600m)
	recordAt(-300*time.Minute, "opencode-go", 9.0, 5000, 500, 0, "success")
	recordAt(-600*time.Minute, "opencode-go", 8.0, 4000, 400, 0, "success")
	// Different provider inside 5h must stay isolated
	recordAt(-5*time.Minute, "factory", 99.0, 99999, 9999, 0, "success")

	w1 := s.WindowForAt("opencode-go", 60, base)
	if w1.WindowMinutes != 60 || w1.ActiveMinutes != 2 || w1.Bucket.Requests != 2 || w1.Bucket.CostUSD != 6.0 {
		t.Fatalf("1h window mismatch: %+v", w1)
	}

	w5 := s.WindowForAt("opencode-go", 300, base)
	if w5.WindowMinutes != 300 || w5.ActiveMinutes != 4 || w5.Bucket.Requests != 4 ||
		w5.Bucket.Success != 2 || w5.Bucket.Failed != 1 || w5.Bucket.Cancelled != 1 ||
		w5.Bucket.Prompt != 4500 || w5.Bucket.Output != 750 || w5.Bucket.Cached != 1750 ||
		w5.Bucket.CostUSD != 11.0 {
		t.Fatalf("5h window mismatch: %+v", w5)
	}

	w24 := s.WindowForAt("opencode-go", 1440, base)
	if w24.ActiveMinutes != 6 || w24.Bucket.Requests != 6 || w24.Bucket.CostUSD != 28.0 {
		t.Fatalf("24h window mismatch: %+v", w24)
	}

	if w0 := s.WindowForAt("opencode-go", 0, base); w0.WindowMinutes != 0 || w0.Bucket.Requests != 0 {
		t.Fatalf("zero window should return empty summary: %+v", w0)
	}
	if wUnknown := s.WindowForAt("nonexistent", 300, base); wUnknown.WindowMinutes != 300 || wUnknown.Bucket.Requests != 0 {
		t.Fatalf("unknown provider should return empty summary: %+v", wUnknown)
	}
}
