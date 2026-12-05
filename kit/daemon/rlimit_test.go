//go:build unix

package daemon

import (
	"errors"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

func TestPlanNoFileTargets(t *testing.T) {
	const inf = uint64(syscall.RLIM_INFINITY)
	cases := []struct {
		name                  string
		cur, hard, maxPerProc uint64
		want                  []uint64
	}{
		{"infinity", 256, inf, 138240, []uint64{65536, 16384, 10240, 4096}},
		{"kernel cap", 256, inf, 12288, []uint64{12288, 10240, 4096}},
		{"hard cap", 256, 8192, 138240, []uint64{8192, 4096}},
		{"hard cap below fallback", 256, 1024, 138240, []uint64{1024}},
		{"preserve higher soft", 138240, inf, 138240, nil},
		{"already at hard cap", 256, 256, 138240, nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := planNoFileTargets(tc.cur, tc.hard, DefaultTargetNoFileLimit, tc.maxPerProc, isRLimInfinity)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("planNoFileTargets(%d, %d, %d, %d) = %v, want %v",
					tc.cur, tc.hard, DefaultTargetNoFileLimit, tc.maxPerProc, got, tc.want)
			}
		})
	}
}

func TestRaiseNoFileLimitWithStepDownAndNoDowngrade(t *testing.T) {
	const inf = uint64(syscall.RLIM_INFINITY)

	for _, tc := range []struct {
		name                  string
		initial, accept, want uint64
		fail                  error
		wantAttempts          []uint64
		wantErr               error
	}{
		{"step down", 256, 10240, 10240, syscall.EINVAL, []uint64{65536, 16384, 10240}, nil},
		{"preserve and commit", 138240, 138240, 138240, syscall.EINVAL, []uint64{138240}, nil},
		{"all fail", 256, 0, 256, syscall.EPERM, []uint64{65536, 16384, 10240, 4096}, syscall.EPERM},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := rlimitPair{Cur: tc.initial, Max: inf}
			var attempts []uint64
			cur, err := raiseNoFileLimitWith(DefaultTargetNoFileLimit, 138240, isRLimInfinity,
				func() (rlimitPair, error) { return state, nil }, func(next rlimitPair) error {
					attempts = append(attempts, next.Cur)
					if next.Cur > tc.accept {
						return tc.fail
					}
					state = next
					return nil
				}, true)
			if !errors.Is(err, tc.wantErr) || cur != tc.want || state != (rlimitPair{Cur: tc.want, Max: inf}) ||
				!slices.Equal(attempts, tc.wantAttempts) {
				t.Fatalf("cur=%d state=%+v attempts=%v err=%v", cur, state, attempts, err)
			}
		})
	}
}

func TestEnsureFileDescriptorLimitRealOS(t *testing.T) {
	if os.Getenv("MEMLANE_TEST_RLIMIT_HELPER") == "1" {
		verifyInheritedNoFile(t)
		return
	}
	if runtime.GOOS == "darwin" && maxFilesPerProc() < 256 {
		t.Fatal("darwin kern.maxfilesperproc below 256")
	}
	exe, err := os.Executable()
	must(t, err)
	cmd := exec.Command("/bin/sh", "-c", `ulimit -Sn 256; exec "$@"`, "sh", exe, "-test.run=^TestEnsureFileDescriptorLimitRealOS$", "-test.v")
	cmd.Env = append(os.Environ(), "MEMLANE_TEST_RLIMIT_HELPER=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("real OS rlimit helper failed: %v\n%s", err, out)
	}
}

func verifyInheritedNoFile(t *testing.T) {
	t.Helper()
	for _, lower := range []bool{false, true} {
		var lim syscall.Rlimit
		if lower {
			must(t, syscall.Getrlimit(syscall.RLIMIT_NOFILE, &lim))
			lim.Cur = 256
			must(t, syscall.Setrlimit(syscall.RLIMIT_NOFILE, &lim))
		}
		raised, err := EnsureFileDescriptorLimit(DefaultTargetNoFileLimit)
		must(t, err)
		must(t, syscall.Getrlimit(syscall.RLIMIT_NOFILE, &lim))
		out, err := exec.Command("/bin/sh", "-c", "ulimit -Sn").Output()
		must(t, err)
		raw := strings.TrimSpace(string(out))
		child := uint64(syscall.RLIM_INFINITY)
		if raw != "unlimited" {
			child, err = strconv.ParseUint(raw, 10, 64)
			must(t, err)
		}
		if raised < 4096 || raised != lim.Cur || child < 4096 || (lower && child != raised) {
			t.Fatalf("lower=%t raised=%d kernel=%d child=%d", lower, raised, lim.Cur, child)
		}
	}
}
