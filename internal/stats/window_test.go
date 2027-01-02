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

func TestSummaryWindowsAndPeaks(t *testing.T) {
	s := New()
	base := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)

	recordAt := func(offset time.Duration, prov string, count int, prompt, out int64) {
		at := base.Add(offset)
		s.now = func() time.Time { return at }
		for i := 0; i < count; i++ {
			p, o := prompt, out
			s.Record(Sample{
				AccountID: "a1",
				Provider:  prov,
				Model:     "glm-5.3-flash",
				Result:    "success",
				Input:     &p,
				Output:    &o,
				Prompt:    p,
				Currency:  "USD",
				Cost:      0.5,
			})
		}
	}

	// -10m (in 3h/5h/10h/24h): 4 reqs, 4*(1000+200)=4800 TPM
	recordAt(-10*time.Minute, "opencode-go", 4, 1000, 200)
	// -100m (in 3h/5h/10h/24h): 2 reqs, 2*(5000+1000)=12000 TPM (peak TPM inside 3h)
	recordAt(-100*time.Minute, "opencode-go", 2, 5000, 1000)
	// -240m (in 5h/10h/24h, outside 3h): 7 reqs, 7*(300+100)=2800 TPM (peak RPM in 5h)
	recordAt(-240*time.Minute, "opencode-go", 7, 300, 100)
	// -480m (in 10h/24h, outside 5h): 3 reqs, 3*(10000+2000)=36000 TPM (peak TPM in 10h)
	recordAt(-480*time.Minute, "opencode-go", 3, 10000, 2000)
	// -900m (in 24h, outside 10h): 10 reqs, 10*(4000+1000)=50000 TPM (peak RPM & TPM in 24h)
	recordAt(-900*time.Minute, "opencode-go", 10, 4000, 1000)
	// Other provider must stay isolated
	recordAt(-5*time.Minute, "mistral", 50, 99999, 9999)

	s.now = func() time.Time { return base }
	sum := s.SummaryFor("opencode-go")
	if len(sum.Windows) != 4 {
		t.Fatalf("expected 4 windows, got %d", len(sum.Windows))
	}

	mOf := func(offset time.Duration) int64 { return base.Add(offset).Unix() / 60 }

	w3 := sum.Windows["3h"]
	if w3.Bucket.Requests != 6 || w3.PeakRPM != 4 || w3.PeakRPMMinute != mOf(-10*time.Minute) || w3.PeakTPM != 12000 || w3.PeakTPMMinute != mOf(-100*time.Minute) {
		t.Fatalf("3h mismatch: %+v", w3)
	}
	w5 := sum.Windows["5h"]
	if w5.Bucket.Requests != 13 || w5.PeakRPM != 7 || w5.PeakRPMMinute != mOf(-240*time.Minute) || w5.PeakTPM != 12000 || w5.PeakTPMMinute != mOf(-100*time.Minute) {
		t.Fatalf("5h mismatch: %+v", w5)
	}
	w10 := sum.Windows["10h"]
	if w10.Bucket.Requests != 16 || w10.PeakRPM != 7 || w10.PeakTPM != 36000 || w10.PeakTPMMinute != mOf(-480*time.Minute) {
		t.Fatalf("10h mismatch: %+v", w10)
	}
	w24 := sum.Windows["24h"]
	if w24.Bucket.Requests != 26 || w24.PeakRPM != 10 || w24.PeakRPMMinute != mOf(-900*time.Minute) || w24.PeakTPM != 50000 || w24.PeakTPMMinute != mOf(-900*time.Minute) {
		t.Fatalf("24h mismatch: %+v", w24)
	}

	// Single-pass WindowsForAt must agree identically with SummaryFor.Windows
	batch := s.WindowsForAt("opencode-go", []int{180, 300, 600, 1440}, base)
	if batch[0] != w3 || batch[1] != w5 || batch[2] != w10 || batch[3] != w24 {
		t.Fatalf("WindowsForAt mismatch:\nbatch=%+v\nsum=%+v", batch, sum.Windows)
	}
}

func BenchmarkSummaryForWindows(b *testing.B) {
	s := New()
	base := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 1440; i++ {
		at := base.Add(-time.Duration(i) * time.Minute)
		s.now = func() time.Time { return at }
		in, out := int64(50000+i*10), int64(2000+i)
		s.Record(Sample{
			AccountID: "a1",
			Provider:  "opencode-go",
			Model:     "glm-5.3-flash",
			Result:    "success",
			Input:     &in,
			Output:    &out,
			Prompt:    in,
			Currency:  "USD",
			Cost:      0.1,
		})
	}
	s.now = func() time.Time { return base }
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = s.SummaryFor("opencode-go")
	}
}

func BenchmarkWindowsForAt(b *testing.B) {
	s := New()
	base := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 1440; i++ {
		at := base.Add(-time.Duration(i) * time.Minute)
		s.now = func() time.Time { return at }
		in, out := int64(50000+i*10), int64(2000+i)
		s.Record(Sample{
			AccountID: "a1",
			Provider:  "opencode-go",
			Model:     "glm-5.3-flash",
			Result:    "success",
			Input:     &in,
			Output:    &out,
			Prompt:    in,
			Currency:  "USD",
			Cost:      0.1,
		})
	}
	wins := []int{60, 180, 300, 600, 1440}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = s.WindowsForAt("opencode-go", wins, base)
	}
}
