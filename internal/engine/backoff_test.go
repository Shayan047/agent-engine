package engine

import (
	"testing"
	"time"
)

// The wait doubles per failed attempt, stops growing at maxBackoff, and is
// always somewhere between half of that and all of it.
func TestBackoffDoublesAndCaps(t *testing.T) {
	base := time.Second
	for attempt := 1; attempt <= 12; attempt++ {
		full := min(base<<(attempt-1), maxBackoff) // 1s, 2s, 4s … capped
		for range 100 {
			got := backoff(base, attempt)
			if got < full/2 || got > full {
				t.Fatalf("attempt %d: waited %s, want between %s and %s", attempt, got, full/2, full)
			}
		}
		t.Logf("attempt %2d: wait between %s and %s", attempt, full/2, full)
	}
}

// 1,000 runs fail at the same moment (Stripe went down). With jitter their
// retries are spread out instead of all landing in the same instant.
func TestBackoffJitterSpreadsRetries(t *testing.T) {
	seen := map[time.Duration]bool{}
	lo, hi := time.Hour, time.Duration(0)
	for range 1000 {
		w := backoff(time.Second, 3) // all on attempt 3: base 4s
		seen[w] = true
		lo, hi = min(lo, w), max(hi, w)
	}
	t.Logf("1000 runs on attempt 3: %d different waits, from %s to %s",
		len(seen), lo.Round(time.Millisecond), hi.Round(time.Millisecond))
	if len(seen) < 900 || hi-lo < time.Second {
		t.Fatalf("retries not spread: %d different waits, %s to %s", len(seen), lo, hi)
	}
}
