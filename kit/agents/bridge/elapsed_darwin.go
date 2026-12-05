//go:build darwin

package bridge

import (
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

var elapsedClock struct {
	sync.Mutex
	baseline        unix.Timespec
	baselineElapsed time.Duration
	initialized     bool
	last            time.Duration
	sampledAt       time.Time
}

func elapsedNow() time.Duration {
	elapsedClock.Lock()
	defer elapsedClock.Unlock()
	now := time.Now()
	var ts unix.Timespec
	if unix.ClockGettime(unix.CLOCK_MONOTONIC_RAW, &ts) == nil {
		if !elapsedClock.initialized {
			// Anchor the raw clock to any elapsed time already observed in fallback.
			elapsedClock.baseline = ts
			elapsedClock.baselineElapsed = elapsedClock.last
			elapsedClock.initialized = true
		}
		delta := elapsedClock.baselineElapsed + time.Duration(ts.Sec-elapsedClock.baseline.Sec)*time.Second + time.Duration(ts.Nsec-elapsedClock.baseline.Nsec)
		elapsedClock.last = max(elapsedClock.last, delta)
	} else if !elapsedClock.sampledAt.IsZero() {
		elapsedClock.last += now.Sub(elapsedClock.sampledAt)
	}
	elapsedClock.sampledAt = now
	return elapsedClock.last
}
