package bridge

import (
	"errors"
	"sync"
	"testing"
	"time"
)

type fakeClockSampler struct {
	mu        sync.Mutex
	monotonic time.Duration
	uptime    time.Duration
}

func (f *fakeClockSampler) sample() clockSample {
	f.mu.Lock()
	defer f.mu.Unlock()
	return clockSample{monotonic: f.monotonic, uptime: f.uptime}
}

func (f *fakeClockSampler) advanceAwake(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.monotonic += d
	f.uptime += d
}

func (f *fakeClockSampler) advanceSleep(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.monotonic += d
}

func TestActivityClockDetects1044IncidentSleepTimeline(t *testing.T) {
	var sampler fakeClockSampler
	clock := newActivityClockWithSampler(DefaultIdleTimeout, DefaultTurnTimeout, sampler.sample, time.Millisecond, 0)

	// Reproduce 10:44 timeline: 0s -> +5s awake -> +218s sleep -> +5s awake.
	sampler.advanceAwake(5 * time.Second)
	if err := clock.Err(); err != nil {
		t.Fatalf("unexpected error before sleep: %v", err)
	}
	sampler.advanceSleep(218 * time.Second)
	sampler.advanceAwake(5 * time.Second)

	err := clock.Err()
	if !errors.Is(err, ErrSystemSleep) {
		t.Fatalf("clock.Err() = %v, want ErrSystemSleep", err)
	}
	if errors.Is(err, ErrIdleTimeout) || errors.Is(err, ErrTurnTimeout) {
		t.Fatalf("sleep error masqueraded as watchdog timeout: %v", err)
	}
	if !clock.Expired() || clock.Remaining() != 0 || clock.TryTouch() {
		t.Fatalf("expired sleep clock state invalid: expired=%t remaining=%v", clock.Expired(), clock.Remaining())
	}

	for _, tc := range []struct {
		kind     string
		wantCode string
	}{
		{"pi", "pi_sleep_interrupted"},
		{"codex", "codex_sleep_interrupted"},
		{"traex", "codex_sleep_interrupted"},
		{"antigravity", "antigravity_sleep_interrupted"},
	} {
		be := executionFailure(tc.kind, DispatchPhaseIssued, err)
		requireBridgeContract(t, be, tc.wantCode, 503, DispatchPhaseIssued, ErrSystemSleep)
		if be.FaultClass() != FaultUnavailable {
			t.Fatalf("%s FaultClass = %q, want %q", tc.wantCode, be.FaultClass(), FaultUnavailable)
		}
		if ClassifyFault(tc.wantCode, 503, nil) != FaultUnavailable {
			t.Fatalf("ClassifyFault(%s) != FaultUnavailable", tc.wantCode)
		}
		if !IsTransientUnavailable(tc.wantCode) {
			t.Fatalf("IsTransientUnavailable(%s) = false, want true", tc.wantCode)
		}
		if !IsHTTPDiagnosticCode(tc.wantCode) {
			t.Fatalf("IsHTTPDiagnosticCode(%s) = false, want true", tc.wantCode)
		}
		if IsWatchdogTimeout(tc.wantCode, be) || IsWatchdogTimeout(tc.wantCode, nil) || IsWatchdogTimeout("", ErrSystemSleep) {
			t.Fatalf("IsWatchdogTimeout(%s) = true, want false", tc.wantCode)
		}
		if !interrupted(be) {
			t.Fatalf("interrupted(%s) = false, want true", tc.wantCode)
		}
		if !IsRecognizedCause(be) {
			t.Fatalf("IsRecognizedCause(%s) = false, want true", tc.wantCode)
		}
	}
}

func TestActivityClockSubIdleSleepAndTouchDetection(t *testing.T) {
	t.Run("sub_90s_sleep_triggers_err_system_sleep", func(t *testing.T) {
		var sampler fakeClockSampler
		clock := newActivityClockWithSampler(DefaultIdleTimeout, DefaultTurnTimeout, sampler.sample, time.Millisecond, 0)
		sampler.advanceAwake(5 * time.Second)
		sampler.advanceSleep(25 * time.Second)
		if err := clock.Err(); !errors.Is(err, ErrSystemSleep) {
			t.Fatalf("clock.Err() = %v, want ErrSystemSleep", err)
		}
	})

	t.Run("touch_immediately_after_sleep_latches_sleep", func(t *testing.T) {
		var sampler fakeClockSampler
		clock := newActivityClockWithSampler(DefaultIdleTimeout, DefaultTurnTimeout, sampler.sample, time.Millisecond, 0)
		sampler.advanceAwake(2 * time.Second)
		sampler.advanceSleep(20 * time.Second)
		if clock.TryTouch() {
			t.Fatal("TryTouch succeeded after system sleep")
		}
		if err := clock.Err(); !errors.Is(err, ErrSystemSleep) {
			t.Fatalf("clock.Err() = %v, want ErrSystemSleep", err)
		}
	})

	t.Run("below_threshold_gap_does_not_false_positive", func(t *testing.T) {
		var sampler fakeClockSampler
		clock := newActivityClockWithSampler(DefaultIdleTimeout, DefaultTurnTimeout, sampler.sample, time.Millisecond, 0)
		sampler.advanceAwake(5 * time.Second)
		sampler.advanceSleep(10 * time.Second)
		if err := clock.Err(); err != nil {
			t.Fatalf("unexpected error for sub-threshold gap: %v", err)
		}
		if !clock.TryTouch() {
			t.Fatal("TryTouch failed for sub-threshold gap")
		}
	})
}

func TestActivityClockControlContrastGenuineTimeoutsWithoutSleep(t *testing.T) {
	t.Run("genuine_90s_idle_without_sleep", func(t *testing.T) {
		var sampler fakeClockSampler
		clock := newActivityClockWithSampler(DefaultIdleTimeout, DefaultTurnTimeout, sampler.sample, time.Millisecond, 0)
		sampler.advanceAwake(90 * time.Second)

		err := clock.Err()
		if !errors.Is(err, ErrIdleTimeout) {
			t.Fatalf("clock.Err() = %v, want ErrIdleTimeout", err)
		}
		be := executionFailure("pi", DispatchPhaseIssued, err)
		requireBridgeContract(t, be, "pi_timeout", 504, DispatchPhaseIssued, ErrIdleTimeout)
		if be.FaultClass() != FaultTimeout || !IsWatchdogTimeout(be.Code, be) || IsTransientUnavailable(be.Code) {
			t.Fatalf("unexpected genuine idle timeout classification: %+v", be)
		}
	})

	t.Run("genuine_5m_turn_without_sleep", func(t *testing.T) {
		var sampler fakeClockSampler
		clock := newActivityClockWithSampler(DefaultIdleTimeout, DefaultTurnTimeout, sampler.sample, time.Millisecond, 0)
		for range 4 {
			sampler.advanceAwake(60 * time.Second)
			if !clock.TryTouch() {
				t.Fatalf("TryTouch failed before hard turn deadline: %v", clock.Err())
			}
		}
		sampler.advanceAwake(60 * time.Second)

		err := clock.Err()
		if !errors.Is(err, ErrTurnTimeout) {
			t.Fatalf("clock.Err() = %v, want ErrTurnTimeout", err)
		}
		be := executionFailure("pi", DispatchPhaseIssued, err)
		requireBridgeContract(t, be, "pi_timeout", 504, DispatchPhaseIssued, ErrTurnTimeout)
		if be.FaultClass() != FaultTimeout || !IsWatchdogTimeout(be.Code, be) || IsTransientUnavailable(be.Code) {
			t.Fatalf("unexpected genuine turn timeout classification: %+v", be)
		}
	})
}

func TestWithIdleReturnsErrSystemSleepDuringWait(t *testing.T) {
	var sampler fakeClockSampler
	clock := newActivityClockWithSampler(DefaultIdleTimeout, DefaultTurnTimeout, sampler.sample, time.Millisecond, 0)
	started := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	done := make(chan error, 1)
	go func() {
		_, err := withIdle(t.Context(), clock, func() (struct{}, error) {
			close(started)
			<-release
			return struct{}{}, nil
		})
		done <- err
	}()
	<-started
	sampler.advanceAwake(2 * time.Second)
	sampler.advanceSleep(20 * time.Second)

	select {
	case err := <-done:
		if !errors.Is(err, ErrSystemSleep) {
			t.Fatalf("withIdle returned %v, want ErrSystemSleep", err)
		}
	case <-time.After(time.Second):
		t.Fatal("withIdle did not wake on system sleep")
	}
}

func TestSampleClockMonotonicAndNoFalsePositiveDuringNormalSleep(t *testing.T) {
	s0 := sampleClock()
	if s0.monotonic < 0 || s0.uptime < 0 {
		t.Fatalf("negative initial clock sample: %+v", s0)
	}
	clock := NewExecutionClock(DefaultIdleTimeout, DefaultTurnTimeout)
	time.Sleep(20 * time.Millisecond)
	s1 := sampleClock()
	if s1.monotonic < s0.monotonic || s1.uptime < s0.uptime {
		t.Fatalf("clock sample regressed: %+v -> %+v", s0, s1)
	}
	if s1.monotonic-s0.monotonic < 15*time.Millisecond {
		t.Fatalf("monotonic elapsed too small: %v", s1.monotonic-s0.monotonic)
	}
	if err := clock.Err(); err != nil {
		t.Fatalf("false positive during normal awake sleep: %v", err)
	}
}
