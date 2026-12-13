package main

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/hooks"
	"github.com/zwhu/memlane/kit/daemon"
)

const (
	envMemlaneDev       = "MEMLANE_DEV"
	envMemlaneSQLLog    = "MEMLANE_SQL_LOG"
	envMemlaneSQLSlowMS = "MEMLANE_SQL_SLOW_MS"
	sqlLogFilename      = "sql.log"
)

func withDevMarkerEnv(environ []string) []string {
	out := make([]string, 0, len(environ)+1)
	foundNonEmpty := false
	for _, entry := range environ {
		if key, val, ok := strings.Cut(entry, "="); ok && key == envMemlaneDev {
			if strings.TrimSpace(val) == "" {
				continue
			}
			foundNonEmpty = true
		}
		out = append(out, entry)
	}
	if !foundNonEmpty {
		out = append(out, envMemlaneDev+"=1")
	}
	return out
}

func resolveDaemonSQLLogMode(cfg runtimeConfig, getenv func(string) string, executable string) (domain.SQLLogMode, time.Duration) {
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	slow := parseSQLSlowThreshold(getenv(envMemlaneSQLSlowMS))
	switch strings.ToLower(strings.TrimSpace(getenv(envMemlaneSQLLog))) {
	case "0", "false", "off", "none", "disable", "disabled":
		return domain.SQLLogOff, slow
	case "all", "raw", "trace", "full":
		return domain.SQLLogRaw, slow
	case "1", "true", "on", "dev", "folded", "yes":
		return domain.SQLLogFolded, slow
	}
	if isDevDaemonRuntime(cfg, getenv, executable) {
		return domain.SQLLogFolded, slow
	}
	return domain.SQLLogOff, slow
}

func parseSQLSlowThreshold(raw string) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return domain.DefaultSQLSlowThreshold
	}
	if d, err := time.ParseDuration(raw); err == nil && d > 0 {
		return d
	}
	if ms, err := strconv.ParseFloat(raw, 64); err == nil && ms > 0 {
		return time.Duration(ms * float64(time.Millisecond))
	}
	return domain.DefaultSQLSlowThreshold
}

func isDevDaemonRuntime(cfg runtimeConfig, getenv func(string) string, executable string) bool {
	switch strings.ToLower(strings.TrimSpace(getenv(envMemlaneDev))) {
	case "1", "true", "on", "yes":
		return true
	}
	if strings.TrimSpace(getenv("MEMLANE_DEV_RUNTIME_CONFIG")) != "" {
		return true
	}
	if cfgPath := filepath.ToSlash(filepath.Clean(strings.TrimSpace(cfg.Path))); strings.Contains(cfgPath, "/.local/daily/") {
		return true
	}
	return isDevDaemonExecutable(executable, getenv)
}

func isDevDaemonExecutable(executable string, getenv func(string) string) bool {
	executable = strings.TrimSpace(executable)
	if executable == "" {
		return false
	}
	clean := filepath.Clean(executable)
	base := filepath.Base(clean)
	if strings.HasSuffix(base, ".test") || strings.HasSuffix(base, ".test.exe") {
		return false
	}
	for part := range strings.SplitSeq(clean, string(filepath.Separator)) {
		if strings.HasPrefix(part, "go-build") {
			return true
		}
	}
	slashed := filepath.ToSlash(clean)
	if strings.HasSuffix(slashed, "/dev/Memlane.app/Contents/MacOS/Memlane") || strings.HasSuffix(slashed, "/dev/memlane") {
		return true
	}
	if stateDir, err := hooks.UserStateDir("", getenv); err == nil && stateDir != "" {
		staged := hooks.DevStagedExecutablePath(stateDir)
		if sameCleanOrResolvedPath(clean, staged) {
			return true
		}
	}
	return false
}

func sameCleanOrResolvedPath(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	ra, errA := filepath.EvalSymlinks(a)
	rb, errB := filepath.EvalSymlinks(b)
	return errA == nil && errB == nil && filepath.Clean(ra) == filepath.Clean(rb)
}

func startDaemonSQLLogger(storeRoot string, mode domain.SQLLogMode, slowThreshold time.Duration) (func() error, error) {
	if mode == domain.SQLLogOff {
		return func() error { return nil }, nil
	}
	logPath := filepath.Join(storeRoot, "logs", sqlLogFilename)
	file, err := daemon.OpenPrivateLog(logPath)
	if err != nil {
		return nil, fmt.Errorf("open private SQL log: %w", err)
	}
	logger := domain.NewSQLLogger(domain.SQLLogConfig{
		Writer:        file,
		Mode:          mode,
		SlowThreshold: slowThreshold,
		OnError: func(summary string) {
			log.Printf("%s", summary)
		},
	})
	prev := domain.SetSQLLogger(logger)
	logger.WriteBanner(fmt.Sprintf("status=started pid=%d mode=%s slow_threshold_ms=%.3f db=memlane.sqlite3",
		os.Getpid(), mode.String(), float64(slowThreshold.Nanoseconds())/1e6))
	return func() error {
		domain.SetSQLLogger(prev)
		logger.Flush()
		logger.WriteBanner(fmt.Sprintf("status=stopped pid=%d", os.Getpid()))
		return errors.Join(logger.Close(), file.Close())
	}, nil
}
