package bridge

import (
	"container/list"
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
)

var disabledFeatures = []string{
	"shell_tool", "unified_exec", "apps", "plugins", "hooks", "memories", "multi_agent", "multi_agent_v2",
	"browser_use", "browser_use_external", "computer_use", "image_generation", "skill_search",
	"skill_mcp_dependency_install", "workspace_dependencies", "code_mode_host", "view_image", "remote_plugin",
}

var traeExecDisabledFeatures = []string{"code_mode", "code_mode_only", "model_fallback_scheduler", "step_model_switching"}

type featureKey struct {
	executable, kind string
	dev, ino         uint64
	size, modified   int64
}
type featureEntry struct {
	key                               featureKey
	supported, excluded               map[string]bool
	traeExecChecked, traeExecIsolated bool
}

var featureCache = struct {
	sync.Mutex
	order   list.List
	entries map[featureKey]*list.Element
	probes  map[featureKey]chan struct{}
}{entries: map[featureKey]*list.Element{}, probes: map[featureKey]chan struct{}{}}

func featureIdentity(opts ExecOptions) (featureKey, error) {
	info, err := os.Stat(opts.Executable)
	if err != nil {
		return featureKey{}, err
	}
	stat := info.Sys().(*syscall.Stat_t)
	return featureKey{opts.Executable, opts.BridgeKind, uint64(stat.Dev), uint64(stat.Ino), info.Size(), info.ModTime().UnixNano()}, nil
}

func cacheFeatureEntry(entry *featureEntry) {
	if elem := featureCache.entries[entry.key]; elem != nil {
		featureCache.order.Remove(elem)
	}
	featureCache.entries[entry.key] = featureCache.order.PushFront(entry)
	if featureCache.order.Len() > 64 {
		oldest := featureCache.order.Back()
		delete(featureCache.entries, oldest.Value.(*featureEntry).key)
		featureCache.order.Remove(oldest)
	}
}

func discoverFeatures(ctx context.Context, opts ExecOptions, clock *ActivityClock) (featureKey, map[string]bool, error) {
	key, err := featureIdentity(opts)
	if err != nil {
		return key, nil, fault("codex_process_unavailable", 503)
	}
	supported, err := getFeatures(ctx, opts, key, clock)
	return key, supported, err
}

func getFeatures(ctx context.Context, opts ExecOptions, key featureKey, clock *ActivityClock) (map[string]bool, error) {
	for {
		if err := preflightFailure(ctx, clock, "codex"); err != nil {
			return nil, err
		}
		featureCache.Lock()
		if elem := featureCache.entries[key]; elem != nil {
			featureCache.order.MoveToFront(elem)
			supported := elem.Value.(*featureEntry).supported
			featureCache.Unlock()
			return supported, nil
		}
		if done := featureCache.probes[key]; done != nil {
			featureCache.Unlock()
			if err := waitForDone(ctx, clock.probeClock(), done); err != nil {
				return nil, preflightFailure(ctx, clock, "codex")
			}
			continue
		}
		done := make(chan struct{})
		featureCache.probes[key] = done
		featureCache.Unlock()
		supported, err := probeFeatures(ctx, opts, clock)
		featureCache.Lock()
		if err == nil && ctx.Err() == nil {
			cacheFeatureEntry(&featureEntry{key: key, supported: supported, excluded: map[string]bool{}})
		}
		delete(featureCache.probes, key)
		close(done)
		featureCache.Unlock()
		return supported, err
	}
}

func selectedFeatures(key featureKey, supported, excluded map[string]bool) []string {
	featureCache.Lock()
	defer featureCache.Unlock()
	if elem := featureCache.entries[key]; elem != nil {
		for name := range elem.Value.(*featureEntry).excluded {
			excluded[name] = true
		}
	}
	var selected []string
	for _, name := range disabledFeatures {
		if excluded[name] {
			continue
		}
		if supported != nil && supported[name] || supported == nil && (key.kind != "traex" || name != "view_image" && name != "remote_plugin") {
			selected = append(selected, name)
		}
	}
	return selected
}

func excludeFeature(key featureKey, name string) {
	featureCache.Lock()
	defer featureCache.Unlock()
	if elem := featureCache.entries[key]; elem != nil {
		elem.Value.(*featureEntry).excluded[name] = true
	}
}

var featureName = regexp.MustCompile(`^[a-z0-9_]+$`)

func probeFeatures(ctx context.Context, opts ExecOptions, clock *ActivityClock) (supported map[string]bool, err error) {
	defer func() {
		preserveProbeBudget(ctx, clock, &err)
		if err != nil {
			supported = nil
		}
	}()
	w, e := featureProbeDriver.workspace(opts)
	if e != nil {
		return nil, e
	}
	defer w.close(&err)
	if opts.BridgeKind == "traex" {
		if e := os.Mkdir(filepath.Join(w.private, "cli"), 0o700); e != nil {
			return nil, fault("codex_process_unavailable", 503)
		}
	}
	result := map[string]bool{}
	failed := w.probe(ctx, opts, clock, []string{"features", "list"}, 16<<10, 256<<10, func(line string, _ int) bool {
		fields := strings.Fields(line)
		if len(fields) >= 3 && featureName.MatchString(fields[0]) &&
			!strings.EqualFold(strings.Join(fields[1:len(fields)-1], " "), "removed") {
			if last := fields[len(fields)-1]; last == "true" || last == "false" {
				result[fields[0]] = true
			}
		}
		return true
	}, &err)
	if failed || len(result) == 0 {
		return nil, err
	}
	return result, nil
}

var unknownFeaturePatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\bunknown (?:configuration )?field\s*[:=]?\s*['"\x60]features\.([a-z0-9_]+)['"\x60]`),
	regexp.MustCompile(`(?i)\b(?:unknown|invalid) feature\s*[:=]?\s*['"\x60]?(?:features\.)?([a-z0-9_]+)(?:[^a-z0-9_-]|$)`),
	regexp.MustCompile(`(?i)\bunknown (?:configuration )?field\s*[:=]?\s*['"\x60]([a-z0-9_]+)['"\x60]`),
}

func unknownStartupFeature(stderr []byte, candidates []string) string {
	for _, line := range strings.Split(string(stderr), "\n") {
		lower := strings.ToLower(line)
		for i, pattern := range unknownFeaturePatterns {
			if i == 2 && !strings.Contains(lower, "features") && !strings.Contains(lower, "config.toml") && !strings.Contains(lower, "traecli.toml") {
				continue
			}
			for _, match := range pattern.FindAllStringSubmatch(line, -1) {
				for _, candidate := range candidates {
					if strings.EqualFold(candidate, match[1]) {
						return candidate
					}
				}
			}
		}
	}
	return ""
}
