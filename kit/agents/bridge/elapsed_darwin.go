//go:build darwin

package bridge

import (
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

var elapsedClock struct {
	sync.Mutex
	monoBase     unix.Timespec
	monoAnchor   time.Duration
	monoInit     bool
	lastMono     time.Duration
	uptimeBase   unix.Timespec
	uptimeAnchor time.Duration
	uptimeInit   bool
	lastUptime   time.Duration
	sampledAt    time.Time
}

func timespecDelta(ts, base unix.Timespec) time.Duration {
	return time.Duration(ts.Sec-base.Sec)*time.Second + time.Duration(ts.Nsec-base.Nsec)
}

func sampleClock() clockSample {
	elapsedClock.Lock()
	defer elapsedClock.Unlock()
	now := time.Now()
	prevMono := elapsedClock.lastMono
	var monoTS, uptimeTS unix.Timespec
	monoOK := unix.ClockGettime(unix.CLOCK_MONOTONIC_RAW, &monoTS) == nil
	uptimeOK := unix.ClockGettime(unix.CLOCK_UPTIME_RAW, &uptimeTS) == nil
	if monoOK {
		if !elapsedClock.monoInit {
			// Anchor the raw clock to any elapsed time already observed in fallback.
			elapsedClock.monoBase = monoTS
			elapsedClock.monoAnchor = elapsedClock.lastMono
			elapsedClock.monoInit = true
		}
		delta := elapsedClock.monoAnchor + timespecDelta(monoTS, elapsedClock.monoBase)
		elapsedClock.lastMono = max(elapsedClock.lastMono, delta)
	} else if !elapsedClock.sampledAt.IsZero() {
		if step := now.Sub(elapsedClock.sampledAt); step > 0 {
			elapsedClock.lastMono += step
		}
	}
	if uptimeOK {
		if !elapsedClock.uptimeInit {
			elapsedClock.uptimeBase = uptimeTS
			elapsedClock.uptimeAnchor = elapsedClock.lastUptime
			elapsedClock.uptimeInit = true
		}
		delta := elapsedClock.uptimeAnchor + timespecDelta(uptimeTS, elapsedClock.uptimeBase)
		elapsedClock.lastUptime = max(elapsedClock.lastUptime, delta)
	} else {
		// Fall back without synthesizing a sleep gap when uptime clock is unavailable.
		elapsedClock.lastUptime += elapsedClock.lastMono - prevMono
	}
	elapsedClock.sampledAt = now
	return clockSample{monotonic: elapsedClock.lastMono, uptime: elapsedClock.lastUptime}
}

func elapsedNow() time.Duration { return sampleClock().monotonic }
