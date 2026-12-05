package daemon

import (
	"cmp"
	"math"
	"slices"
)

// DefaultTargetNoFileLimit is the preferred soft RLIMIT_NOFILE target for the
// daemon and its managed child processes (such as the Cognee/LanceDB runner).
const DefaultTargetNoFileLimit uint64 = 65536

type rlimitPair struct {
	Cur uint64
	Max uint64
}

// planNoFileTargets returns descending candidate soft limits strictly greater
// than cur, bounded by hard (when finite) and maxPerProc (when > 0).
// It never proposes a value lower than cur.
func planNoFileTargets(cur, hard, target, maxPerProc uint64, isInf func(uint64) bool) []uint64 {
	if isInf != nil && isInf(cur) {
		return nil
	}
	ceiling := uint64(math.MaxUint64)
	if hard > 0 && (isInf == nil || !isInf(hard)) {
		ceiling = hard
	}
	if maxPerProc > 0 {
		ceiling = min(ceiling, maxPerProc)
	}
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

func raiseNoFileLimitWith(
	target uint64,
	maxPerProc uint64,
	isInf func(uint64) bool,
	getFn func() (rlimitPair, error),
	setFn func(rlimitPair) error,
	forceCommit bool,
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
