//go:build !darwin

package bridge

import "time"

var elapsedOrigin = time.Now()

func sampleClock() clockSample {
	now := max(time.Duration(0), time.Since(elapsedOrigin))
	return clockSample{monotonic: now, uptime: now}
}

func elapsedNow() time.Duration { return sampleClock().monotonic }
