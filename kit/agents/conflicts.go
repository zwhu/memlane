package agents

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

type ConflictTier int

const (
	TierManagedLegacy ConflictTier = iota + 1
	TierThirdPartyConflict
	TierUnrelated
)

type ConflictAction string

const (
	ActionMigrate ConflictAction = "migrate"
	ActionBlock   ConflictAction = "block"
	ActionIgnore  ConflictAction = "ignore"
)

type ConflictPolicy struct {
	ManagedMarkers, ConflictKeywords []string
	HookBinaryPath                   string
	WorkspaceDirs                    []string
}
type ConflictFinding struct {
	Tier                                             ConflictTier
	Action                                           ConflictAction
	HostKind, Surface, EntryName, ConfigPath, Detail string
	Blocked                                          bool
	directoryEntry                                   bool
}
type ConflictReport struct {
	HostKind                           string
	Blocked                            bool
	ManagedLegacy, ThirdPartyConflicts []ConflictFinding
	UnrelatedCount                     int
	disabledPlugins                    map[string]bool
}

type conflictSurfaces struct {
	configs string
	dirs    string
}

// Directory names are also surface names after dropping any parent and plural suffix.
var hostConflictSurfaces = map[string]conflictSurfaces{
	HostCodex:       {"config.toml hooks.json", "plugins"},
	HostTraeX:       {"traecli.toml cli/traecli.toml hooks.json cli/hooks.json mcp_config.json cli/mcp_config.json", "plugins cli/plugins extensions"},
	HostTraeIDE:     {"settings.json mcp.json mcp_config.json hooks.json User/settings.json User/mcp.json", "extensions plugins"},
	HostAntigravity: {"config.json hooks.json mcp_config.json settings.json", "plugins extensions"},
	HostPi:          {"settings.json hooks.json mcp.json", "extensions packages"},
	HostOpenCode:    {"opencode.json opencode.jsonc", "plugin plugins"},
	HostClaudeCode:  {"settings.json settings.local.json .mcp.json mcp.json hooks.json plugins/installed_plugins.json", "plugins"},
	HostCursor:      {"settings.json mcp.json mcp_config.json hooks.json", "extensions plugins"},
}

var surfaceNames = map[string]string{
	"plugins": "plugin", "plugin": "plugin", "enabledPlugins": "plugin",
	"hooks": "hook", "mcp_servers": "mcp_server", "mcpServers": "mcp_server", "mcp": "mcp_server",
	"extensions": "extension", "packages": "package",
}

func matchesMarkers(value string, markers []string) bool {
	value = strings.ToLower(value)
	for _, marker := range markers {
		if marker != "" && strings.Contains(value, strings.ToLower(marker)) {
			return true
		}
	}
	return false
}

func isDisabledEntry(hostKind, configPath, surface string, fromMap bool, value any) bool {
	if enabled, ok := value.(bool); ok && !enabled {
		return true
	}
	obj, ok := value.(map[string]any)
	if !ok {
		return false
	}
	enabled, hasEnabled := obj["enabled"].(bool)
	if hasEnabled && !enabled {
		return true
	}
	if disabled, ok := obj["disabled"].(bool); ok && disabled {
		return true
	}
	if (hostKind == HostCodex || hostKind == HostTraeX) && filepath.Ext(configPath) == ".toml" && surface == "plugin" && fromMap {
		return !hasEnabled
	}
	return false
}

func (r *ConflictReport) addConfigured(path, surface, name string, fromMap bool, value any, policy ConflictPolicy) {
	r.add(ConflictFinding{HostKind: r.HostKind, Surface: surface, EntryName: name, ConfigPath: path,
		Detail: "configured " + surface}, fromMap, false, value, policy)
}

func (r *ConflictReport) add(f ConflictFinding, fromMap, entryDisabled bool, value any, policy ConflictPolicy) {
	encoded, err := json.Marshal(value)
	candidate := f.EntryName
	if err == nil {
		candidate += "\n" + string(encoded)
	}
	switch {
	case matchesMarkers(candidate, policy.ManagedMarkers):
		r.addManaged(f)
	case !entryDisabled && (f.directoryEntry || !isDisabledEntry(f.HostKind, f.ConfigPath, f.Surface, fromMap, value)) &&
		findingMatchesConflict(f.Surface, value, candidate, policy):
		r.addConflict(f)
	default:
		r.UnrelatedCount++
	}
}

func findingMatchesConflict(surface string, value any, candidate string, policy ConflictPolicy) bool {
	if surface == "hook" {
		if command, ok := configuredHookCommand(value); ok {
			return commandMatchesConflictKeywords(command, policy)
		}
	}
	return matchesMarkers(candidate, policy.ConflictKeywords)
}

func configuredHookCommand(value any) (string, bool) {
	if command, ok := value.(string); ok {
		return command, true
	}
	entry, _ := value.(map[string]any)
	command, ok := entry["command"].(string)
	return command, ok
}

func arrayEntryName(index int, value any) string {
	if s, ok := value.(string); ok && s != "" {
		return s
	}
	if object, ok := value.(map[string]any); ok {
		for _, key := range []string{"name", "id", "path", "source", "command"} {
			if s, ok := object[key].(string); ok && s != "" {
				return s
			}
		}
	}
	return strconv.Itoa(index)
}

func (r *ConflictReport) scanEntries(path, surface string, value any, policy ConflictPolicy) {
	add := func(name string, fromMap bool, entry any) {
		r.addConfigured(path, surface, name, fromMap, entry, policy)
	}
	switch entries := value.(type) {
	case map[string]any:
		for _, name := range sortedKeys(entries) {
			add(name, true, entries[name])
		}
	case []any:
		for i, entry := range entries {
			add(arrayEntryName(i, entry), false, entry)
		}
	case []map[string]any:
		for i, entry := range entries {
			add(arrayEntryName(i, entry), false, entry)
		}
	}
}

func (r *ConflictReport) scanConfig(path string, policy ConflictPolicy) error {
	parse := ParseJSONC
	if filepath.Ext(path) == ".toml" {
		parse = ParseTOML
	}
	doc, err := readConfig(path, configLimit, parse)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	r.scanSurfaces(path, doc, true, policy)
	if r.HostKind == HostAntigravity && filepath.Base(path) == "config.json" {
		if plugins, ok := doc["plugins"].(map[string]any); ok {
			for name, val := range plugins {
				if isDisabledEntry(r.HostKind, path, "plugin", true, val) {
					if r.disabledPlugins == nil {
						r.disabledPlugins = map[string]bool{}
					}
					r.disabledPlugins[name] = true
				}
			}
		}
	}
	if filepath.Base(path) == "hooks.json" {
		if doc["hooks"] == nil {
			r.scanHooks(path, true, doc, policy)
		} else if r.HostKind == HostAntigravity {
			extra := map[string]any{}
			for key, val := range doc {
				if surfaceNames[key] != "" {
					continue
				}
				switch spec := val.(type) {
				case map[string]any:
					if isNamedHookSpec(spec) {
						extra[key] = spec
					}
				case []any:
					extra[key] = spec
				}
			}
			if len(extra) > 0 {
				r.scanHooks(path, true, extra, policy)
			}
		}
	}
	if profiles, ok := doc["profiles"].(map[string]any); ok {
		for _, name := range sortedKeys(profiles) {
			profile, _ := profiles[name].(map[string]any)
			r.scanSurfaces(path, profile, usesMemlaneHookMarkers(policy.ManagedMarkers) || policy.HookBinaryPath != "", policy)
		}
	}
	return nil
}

func (r *ConflictReport) scanSurfaces(path string, doc map[string]any, scanHooks bool, policy ConflictPolicy) {
	for _, key := range sortedKeys(doc) {
		if key == "hooks" && scanHooks {
			r.scanHooks(path, false, doc[key], policy)
		} else if surface := surfaceNames[key]; surface != "" {
			r.scanEntries(path, surface, doc[key], policy)
		}
	}
}

func isNamedHookSpec(v map[string]any) bool {
	for k, child := range v {
		if k == "enabled" || k == "disabled" {
			continue
		}
		if _, ok := child.([]any); ok {
			return true
		}
	}
	return false
}

func usesMemlaneHookMarkers(markers []string) bool {
	for _, marker := range markers {
		switch strings.ToLower(marker) {
		case "memlane", "memlane-hook", "memlane hook", "managed-marketplaces/trae_ide-":
			return true
		}
		if slices.Contains(legacyHookNames, strings.ToLower(marker)) {
			return true
		}
	}
	return false
}

func (r *ConflictReport) scanHooks(path string, root bool, value any, policy ConflictPolicy) {
	if !usesMemlaneHookMarkers(policy.ManagedMarkers) && policy.HookBinaryPath == "" {
		r.scanMarkerHooks(path, root, value, policy)
		return
	}
	ctx := HookCommandContext{HostKind: r.HostKind, BinaryPath: policy.HookBinaryPath}
	groups, ok := value.(map[string]any)
	if !ok {
		r.scanHookRows(path, value, ctx, false, policy, nil)
		return
	}
	disabled := isDisabledEntry(r.HostKind, path, "hook", true, groups)
	r.scanHookEvents(path, groups, ctx, disabled, policy, nil)
	if r.HostKind != HostAntigravity || !root {
		return
	}
	for _, name := range sortedKeys(groups) {
		spec, ok := groups[name].(map[string]any)
		if surfaceNames[name] != "" || !ok || !isNamedHookSpec(spec) {
			continue
		}
		ctx.GroupName = name
		groupDisabled := disabled || isDisabledEntry(r.HostKind, path, "hook", true, spec)
		managed, conflicts, unrelated := len(r.ManagedLegacy), len(r.ThirdPartyConflicts), r.UnrelatedCount
		isManagedName := matchesMarkers(name, policy.ManagedMarkers)
		conflictName := !isManagedName && matchesMarkers(name, policy.ConflictKeywords)
		var activeUnrelated []ConflictFinding
		var collect *[]ConflictFinding
		if conflictName {
			collect = &activeUnrelated
		}
		r.scanHookEvents(path, spec, ctx, groupDisabled, policy, collect)
		finding := ConflictFinding{HostKind: r.HostKind, Surface: "hook", EntryName: name,
			ConfigPath: path, Detail: "configured hook"}
		switch {
		case isManagedName && len(r.ThirdPartyConflicts) == conflicts && len(r.ManagedLegacy) > managed && r.UnrelatedCount == unrelated:
			r.ManagedLegacy = r.ManagedLegacy[:managed]
			r.addManaged(finding)
		case len(activeUnrelated) == 0:
			continue
		case len(r.ManagedLegacy) == managed && len(r.ThirdPartyConflicts) == conflicts:
			// Some named integrations use otherwise generic script paths.
			r.UnrelatedCount = unrelated
			r.addConflict(finding)
		default:
			// Keep the group and attribute its active third-party handlers individually.
			r.UnrelatedCount -= len(activeUnrelated)
			for _, child := range activeUnrelated {
				r.addConflict(child)
			}
		}
	}
}

func (r *ConflictReport) addManaged(f ConflictFinding) {
	f.Tier, f.Action = TierManagedLegacy, ActionMigrate
	r.ManagedLegacy = append(r.ManagedLegacy, f)
}

func (r *ConflictReport) addConflict(f ConflictFinding) {
	f.Tier, f.Action, f.Blocked = TierThirdPartyConflict, ActionBlock, true
	r.ThirdPartyConflicts = append(r.ThirdPartyConflicts, f)
	r.Blocked = true
}

func (r *ConflictReport) scanHookEvents(path string, groups map[string]any, ctx HookCommandContext, disabled bool, policy ConflictPolicy, activeUnrelated *[]ConflictFinding) {
	for _, event := range sortedKeys(groups) {
		if _, ok := groups[event].([]any); !ok || strings.TrimSpace(event) == "" || surfaceNames[event] != "" {
			continue
		}
		ctx.Event = event
		r.scanHookRows(path, groups[event], ctx, disabled, policy, activeUnrelated)
	}
}

func (r *ConflictReport) scanHookRows(path string, value any, ctx HookCommandContext, disabled bool, policy ConflictPolicy, activeUnrelated *[]ConflictFinding) {
	rows, _ := value.([]any)
	visitHookRows(rows, func(i int, row any, children []any, nested bool) {
		rowDisabled := disabled || isDisabledEntry(r.HostKind, path, "hook", false, row)
		if nested {
			r.scanHookRows(path, children, ctx, rowDisabled, policy, activeUnrelated)
			return
		}
		f := ConflictFinding{HostKind: r.HostKind, Surface: "hook", EntryName: arrayEntryName(i, row),
			ConfigPath: path, Detail: "configured hook"}
		command, _ := configuredHookCommand(row)
		obj, _ := row.(map[string]any)
		switch {
		case ClassifyHookEntry(obj, ctx) != HookCommandOther:
			r.addManaged(f)
		case !rowDisabled && commandMatchesConflictKeywords(command, policy):
			r.addConflict(f)
		default:
			r.UnrelatedCount++
			if !rowDisabled && activeUnrelated != nil {
				*activeUnrelated = append(*activeUnrelated, f)
			}
		}
	})
}

func (r *ConflictReport) scanMarkerHooks(path string, root bool, value any, policy ConflictPolicy) {
	if groups, ok := value.(map[string]any); ok {
		for _, name := range sortedKeys(groups) {
			if !root && (name == "enabled" || name == "disabled") {
				if _, isBool := groups[name].(bool); isBool {
					continue
				}
			}
			rows, ok := groups[name].([]any)
			if !ok {
				entry := groups[name]
				if spec, ok := entry.(map[string]any); ok && root && isNamedHookSpec(spec) && !matchesMarkers(name, policy.ManagedMarkers) {
					if isDisabledEntry(r.HostKind, path, "hook", true, spec) {
						r.UnrelatedCount++
						continue
					}
					if !matchesMarkers(name, policy.ConflictKeywords) {
						r.scanMarkerHooks(path, false, spec, policy)
						continue
					}
				}
				r.addConfigured(path, "hook", name, true, entry, policy)
				continue
			}
			visitHookRows(rows, func(i int, row any, children []any, nested bool) {
				if nested && !isDisabledEntry(r.HostKind, path, "hook", false, row) {
					r.scanEntries(path, "hook", children, policy)
				} else {
					r.addConfigured(path, "hook", arrayEntryName(i, row), false, row, policy)
				}
			})
		}
		return
	}
	r.scanEntries(path, "hook", value, policy)
}

func ScanHostConflicts(host DetectedHost, policy ConflictPolicy) (ConflictReport, error) {
	report := ConflictReport{HostKind: host.Kind}
	surfaces, known := hostConflictSurfaces[host.Kind]
	if !known {
		return report, errors.New("unknown host kind")
	}
	var paths []string
	if host.ProfileDir != "" {
		for _, name := range strings.Fields(surfaces.configs) {
			paths = append(paths, filepath.Join(host.ProfileDir, name))
		}
	}
	if host.Kind == HostCodex {
		for _, dir := range policy.WorkspaceDirs {
			paths = append(paths, filepath.Join(dir, ".codex", "config.toml"))
		}
	}
	slices.Sort(paths)
	for _, path := range slices.Compact(paths) {
		if err := report.scanConfig(path, policy); err != nil {
			return report, fmt.Errorf("scan %s: %w", path, err)
		}
	}
	if host.ProfileDir == "" {
		return report, nil
	}
	for _, dir := range strings.Fields(surfaces.dirs) {
		if err := report.scanDirectory(filepath.Join(host.ProfileDir, dir), surfaceNames[filepath.Base(dir)], policy); err != nil {
			return report, err
		}
	}
	return report, nil
}

func (r *ConflictReport) scanDirectory(path, surface string, policy ConflictPolicy) error {
	dir, _, err := openParent(filepath.Join(path, "entry"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer dir.Close()
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return err
	}
	slices.SortFunc(entries, func(a, b os.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	for _, entry := range entries {
		if entry.IsDir() || entry.Type().IsRegular() || entry.Type()&os.ModeSymlink != 0 {
			var stat unix.Stat_t
			if err := unix.Fstatat(int(dir.Fd()), entry.Name(), &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
				return err
			}
			disabled := r.HostKind == HostAntigravity && surface == "plugin" && r.disabledPlugins[entry.Name()]
			r.add(ConflictFinding{HostKind: r.HostKind, Surface: surface, EntryName: entry.Name(),
				ConfigPath: filepath.Join(path, entry.Name()), Detail: "installed " + surface, directoryEntry: true}, false, disabled, nil, policy)
		}
	}
	return nil
}
