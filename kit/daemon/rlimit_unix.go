//go:build unix

package daemon

import (
	"cmp"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

const DefaultTargetNoFileLimit uint64 = 65536

type rlimitPair = syscall.Rlimit

var nofileLimit struct {
	sync.Mutex
	committed bool
}

var maxFilesPerProc = sync.OnceValue(func() uint64 {
	if runtime.GOOS != "darwin" {
		return 0
	}
	raw, err := exec.Command("/usr/sbin/sysctl", "-n", "kern.maxfilesperproc").Output()
	if err != nil {
		return 0
	}
	limit, _ := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
	return limit
})

func isRLimInfinity(v uint64) bool {
	return v == uint64(syscall.RLIM_INFINITY) || v == ^uint64(0)
}

func EnsureFileDescriptorLimit(target uint64) (uint64, error) {
	nofileLimit.Lock()
	defer nofileLimit.Unlock()
	cur, err := raiseNoFileLimitWith(target, maxFilesPerProc(), isRLimInfinity,
		func() (rlimitPair, error) {
			var lim syscall.Rlimit
			err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &lim)
			return lim, err
		},
		func(lim rlimitPair) error { return syscall.Setrlimit(syscall.RLIMIT_NOFILE, &lim) },
		!nofileLimit.committed)
	if err == nil {
		nofileLimit.committed = true
	}
	return cur, err
}

func planNoFileTargets(cur, hard, target, maxPerProc uint64, isInf func(uint64) bool) []uint64 {
	if isInf != nil && isInf(cur) {
		return nil
	}
	const unlimited = ^uint64(0)
	if isInf != nil && isInf(hard) {
		hard = unlimited
	}
	ceiling := min(cmp.Or(hard, unlimited), cmp.Or(maxPerProc, unlimited))
	out := make([]uint64, 0, 4)
	for _, candidate := range []uint64{cmp.Or(target, DefaultTargetNoFileLimit), 16384, 10240, 4096} {
		candidate = min(candidate, ceiling)
		if candidate > cur && !slices.Contains(out, candidate) {
			out = append(out, candidate)
		}
	}
	slices.SortFunc(out, func(a, b uint64) int { return cmp.Compare(b, a) })
	return out
}

func raiseNoFileLimitWith(target, maxPerProc uint64, isInf func(uint64) bool,
	getFn func() (rlimitPair, error), setFn func(rlimitPair) error, forceCommit bool,
) (uint64, error) {
	current, err := getFn()
	if err != nil {
		return 0, err
	}
	candidates := planNoFileTargets(current.Cur, current.Max, target, maxPerProc, isInf)
	if len(candidates) == 0 && forceCommit {
		// An explicit Setrlimit clears Go's saved origRlimitNofile so forkExec
		// does not reset the child's soft limit back to the launch-time value.
		return current.Cur, setFn(current)
	}

	var lastErr error
	for _, candidate := range candidates {
		lastErr = setFn(rlimitPair{Cur: candidate, Max: current.Max})
		if lastErr != nil {
			continue
		}
		if after, err := getFn(); err == nil {
			return after.Cur, nil
		}
		return candidate, nil
	}
	return current.Cur, lastErr
}
