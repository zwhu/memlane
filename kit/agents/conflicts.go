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

type conflictScanner struct {
	ConflictReport
	policy        ConflictPolicy
	classifyHooks bool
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
	if value == false {
		return true
	}
	obj, ok := value.(map[string]any)
	if !ok {
		return false
	}
	if obj["enabled"] == false || obj["disabled"] == true {
		return true
	}
	_, enabled := obj["enabled"].(bool)
	return !enabled && fromMap && surface == "plugin" && filepath.Ext(configPath) == ".toml" &&
		(hostKind == HostCodex || hostKind == HostTraeX)
}

func (r *conflictScanner) configured(path, surface, name string) ConflictFinding {
	return ConflictFinding{HostKind: r.HostKind, Surface: surface, EntryName: name, ConfigPath: path, Detail: "configured " + surface}
}

func (r *conflictScanner) addConfigured(path, surface, name string, fromMap bool, value any) {
	r.add(r.configured(path, surface, name), fromMap, false, value)
}

func (r *conflictScanner) add(f ConflictFinding, fromMap, entryDisabled bool, value any) {
	encoded, err := json.Marshal(value)
	candidate := f.EntryName
	if err == nil {
		candidate += "\n" + string(encoded)
	}
	switch {
	case matchesMarkers(candidate, r.policy.ManagedMarkers):
		r.addManaged(f)
	case !entryDisabled && (f.directoryEntry || !isDisabledEntry(f.HostKind, f.ConfigPath, f.Surface, fromMap, value)) &&
		r.findingMatchesConflict(f.Surface, value, candidate):
		r.addConflict(f)
	default:
		r.UnrelatedCount++
	}
}

func (r *conflictScanner) findingMatchesConflict(surface string, value any, candidate string) bool {
	if surface == "hook" {
		if command, ok := configuredHookCommand(value); ok {
			return commandMatchesConflictKeywords(command, r.policy)
		}
	}
	return matchesMarkers(candidate, r.policy.ConflictKeywords)
}

func configuredHookCommand(value any) (string, bool) {
	if command, ok := value.(string); ok {
		return command, true
	}
	entry := object(value)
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

func (r *conflictScanner) scanEntries(path, surface string, value any) {
	switch entries := value.(type) {
	case map[string]any:
		for _, name := range sortedKeys(entries) {
			r.addConfigured(path, surface, name, true, entries[name])
		}
	case []any:
		for i, entry := range entries {
			r.addConfigured(path, surface, arrayEntryName(i, entry), false, entry)
		}
	case []map[string]any:
		for i, entry := range entries {
			r.addConfigured(path, surface, arrayEntryName(i, entry), false, entry)
		}
	}
}

func (r *conflictScanner) scanConfig(path string) error {
	doc, err := readConfig(path, configLimit, configParser(path, ParseJSONC))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	r.scanSurfaces(path, doc, true)
	if r.HostKind == HostAntigravity && filepath.Base(path) == "config.json" {
		for name, val := range object(doc["plugins"]) {
			if isDisabledEntry(r.HostKind, path, "plugin", true, val) {
				if r.disabledPlugins == nil {
					r.disabledPlugins = make(map[string]bool)
				}
				r.disabledPlugins[name] = true
			}
		}
	}
	if filepath.Base(path) == "hooks.json" {
		if doc["hooks"] == nil {
			r.scanHooks(path, true, doc)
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
				r.scanHooks(path, true, extra)
			}
		}
	}
	profiles := object(doc["profiles"])
	for _, name := range sortedKeys(profiles) {
		r.scanSurfaces(path, object(profiles[name]), r.classifyHooks)
	}
	return nil
}

func (r *conflictScanner) scanSurfaces(path string, doc map[string]any, scanHooks bool) {
	for _, key := range sortedKeys(doc) {
		if key == "hooks" && scanHooks {
			r.scanHooks(path, false, doc[key])
		} else if surface := surfaceNames[key]; surface != "" {
			r.scanEntries(path, surface, doc[key])
		}
	}
}

func isNamedHookSpec(v map[string]any) bool {
	for k, child := range v {
		if _, ok := child.([]any); ok && k != "enabled" && k != "disabled" {
			return true
		}
	}
	return false
}

func usesMemlaneHookMarkers(markers []string) bool {
	for _, marker := range markers {
		marker = strings.ToLower(marker)
		switch marker {
		case "memlane", "memlane-hook", "memlane hook", "managed-marketplaces/trae_ide-":
			return true
		}
		if slices.Contains(legacyHookNames, marker) {
			return true
		}
	}
	return false
}

func (r *conflictScanner) scanHooks(path string, root bool, value any) {
	if !r.classifyHooks {
		r.scanMarkerHooks(path, root, value)
		return
	}
	ctx := HookCommandContext{HostKind: r.HostKind, BinaryPath: r.policy.HookBinaryPath}
	groups, ok := value.(map[string]any)
	if !ok {
		r.scanHookRows(path, value, ctx, false, nil)
		return
	}
	disabled := isDisabledEntry(r.HostKind, path, "hook", true, groups)
	r.scanHookEvents(path, groups, ctx, disabled, nil)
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
		isManagedName := matchesMarkers(name, r.policy.ManagedMarkers)
		conflictName := !isManagedName && matchesMarkers(name, r.policy.ConflictKeywords)
		var activeUnrelated []ConflictFinding
		var collect *[]ConflictFinding
		if conflictName {
			collect = &activeUnrelated
		}
		r.scanHookEvents(path, spec, ctx, groupDisabled, collect)
		finding := r.configured(path, "hook", name)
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

func (r *conflictScanner) addManaged(f ConflictFinding) {
	f.Tier, f.Action = TierManagedLegacy, ActionMigrate
	r.ManagedLegacy = append(r.ManagedLegacy, f)
}

func (r *conflictScanner) addConflict(f ConflictFinding) {
	f.Tier, f.Action, f.Blocked = TierThirdPartyConflict, ActionBlock, true
	r.ThirdPartyConflicts = append(r.ThirdPartyConflicts, f)
	r.Blocked = true
}

func (r *conflictScanner) scanHookEvents(path string, groups map[string]any, ctx HookCommandContext, disabled bool, activeUnrelated *[]ConflictFinding) {
	for _, event := range sortedKeys(groups) {
		if _, ok := groups[event].([]any); !ok || strings.TrimSpace(event) == "" || surfaceNames[event] != "" {
			continue
		}
		ctx.Event = event
		r.scanHookRows(path, groups[event], ctx, disabled, activeUnrelated)
	}
}

func (r *conflictScanner) scanHookRows(path string, value any, ctx HookCommandContext, disabled bool, activeUnrelated *[]ConflictFinding) {
	rows, _ := value.([]any)
	visitHookRows(rows, func(i int, row any, children []any, nested bool) {
		rowDisabled := disabled || isDisabledEntry(r.HostKind, path, "hook", false, row)
		if nested {
			r.scanHookRows(path, children, ctx, rowDisabled, activeUnrelated)
			return
		}
		f := r.configured(path, "hook", arrayEntryName(i, row))
		command, _ := configuredHookCommand(row)
		obj := object(row)
		switch {
		case ClassifyHookEntry(obj, ctx) != HookCommandOther:
			r.addManaged(f)
		case !rowDisabled && commandMatchesConflictKeywords(command, r.policy):
			r.addConflict(f)
		default:
			r.UnrelatedCount++
			if !rowDisabled && activeUnrelated != nil {
				*activeUnrelated = append(*activeUnrelated, f)
			}
		}
	})
}

func (r *conflictScanner) scanMarkerHooks(path string, root bool, value any) {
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
				if spec, ok := entry.(map[string]any); ok && root && isNamedHookSpec(spec) && !matchesMarkers(name, r.policy.ManagedMarkers) {
					if isDisabledEntry(r.HostKind, path, "hook", true, spec) {
						r.UnrelatedCount++
						continue
					}
					if !matchesMarkers(name, r.policy.ConflictKeywords) {
						r.scanMarkerHooks(path, false, spec)
						continue
					}
				}
				r.addConfigured(path, "hook", name, true, entry)
				continue
			}
			visitHookRows(rows, func(i int, row any, children []any, nested bool) {
				if nested && !isDisabledEntry(r.HostKind, path, "hook", false, row) {
					r.scanEntries(path, "hook", children)
				} else {
					r.addConfigured(path, "hook", arrayEntryName(i, row), false, row)
				}
			})
		}
		return
	}
	r.scanEntries(path, "hook", value)
}

func ScanHostConflicts(host DetectedHost, policy ConflictPolicy) (ConflictReport, error) {
	scanner := conflictScanner{
		ConflictReport: ConflictReport{HostKind: host.Kind},
		policy:         policy, classifyHooks: policy.HookBinaryPath != "" || usesMemlaneHookMarkers(policy.ManagedMarkers),
	}
	def := hostDefinitions[host.Kind]
	if def == nil {
		return scanner.ConflictReport, errors.New("unknown host kind")
	}
	var paths []string
	if host.ProfileDir != "" {
		for _, name := range strings.Fields(def.conflictFiles) {
			paths = append(paths, filepath.Join(host.ProfileDir, name))
		}
		hooks, state := def.hookTrustPaths(host.ProfileDir)
		paths = append(paths, hooks...)
		paths = append(paths, state...)
	}
	if host.Kind == HostCodex {
		for _, dir := range policy.WorkspaceDirs {
			paths = append(paths, filepath.Join(dir, def.ProfileRelativePath, def.model.config))
		}
	}
	slices.Sort(paths)
	for _, path := range slices.Compact(paths) {
		if err := scanner.scanConfig(path); err != nil {
			return scanner.ConflictReport, fmt.Errorf("scan %s: %w", path, err)
		}
	}
	if host.ProfileDir == "" {
		return scanner.ConflictReport, nil
	}
	for _, dir := range strings.Fields(def.conflictDirs) {
		if err := scanner.scanDirectory(filepath.Join(host.ProfileDir, dir), surfaceNames[filepath.Base(dir)]); err != nil {
			return scanner.ConflictReport, err
		}
	}
	return scanner.ConflictReport, nil
}

func (r *conflictScanner) scanDirectory(path, surface string) error {
	dir, _, err := openParent(filepath.Join(path, "entry"), false)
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
				ConfigPath: filepath.Join(path, entry.Name()), Detail: "installed " + surface, directoryEntry: true}, false, disabled, nil)
		}
	}
	return nil
}
