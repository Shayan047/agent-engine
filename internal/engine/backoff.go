package engine

import (
	"math/rand/v2"
	"time"
)

// maxBackoff caps the wait: a run that has failed 20 times is still tried
// about every 5 minutes, not once a week.
const maxBackoff = 5 * time.Minute

// backoff is how long a failed run waits before its next attempt.
//
// Backoff: start at base and double for every failed attempt (1s, 2s, 4s…, at
// most maxBackoff), so a broken service gets a few calls a minute, not 1,000
// a second.
//
// Jitter: half of that wait is fixed, the other half random. Runs that failed
// at the same moment (Stripe went down) then don't all retry at the same
// moment, which would hit the service with one big spike as it comes back.
//
// Random is fine here: this runs in the worker, not in agent code, so replay
// never sees it.
func backoff(base time.Duration, attempt int) time.Duration {
	d := base
	for i := 1; i < attempt && d < maxBackoff; i++ { // a loop, so attempt 100 can't overflow
		d *= 2
	}
	d = min(d, maxBackoff)
	half := d / 2
	return half + rand.N(d-half+1) // somewhere in [d/2, d]
}
