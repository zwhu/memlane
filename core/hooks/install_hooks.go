package hooks

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/zwhu/memlane/kit/agents"
)

// RetainedHook locates a Hook that resembles a Memlane command but could not be matched.
type RetainedHook struct {
	Path  string `json:"path"`
	Event string `json:"event"`
}

type hookEdit struct {
	host        string
	opts        InstallOptions
	boundBinary string
	retained    func(event string)
}

var (
	hookEvents        = []string{SessionStart, UserPromptSubmit, PreInvocation, PostToolUse, PostToolUseFailure, Stop, SubagentStop, PreCompact, SessionEnd}
	groupedEvents     = []string{SessionStart, UserPromptSubmit, PostToolUse, PostToolUseFailure, Stop, PreCompact, SessionEnd}
	codexEvents       = []string{SessionStart, UserPromptSubmit, PostToolUse, PostToolUseFailure, Stop, SubagentStop, PreCompact, SessionEnd}
	ideEvents         = []string{SessionStart, UserPromptSubmit, PostToolUse, Stop}
	antigravityEvents = []string{SessionStart, PreInvocation, PostToolUse, Stop}
)

func (e hookEdit) editDoc(doc object, remove bool) error {
	spec := hostSpecs[e.host]
	if spec.versioned && !remove {
		if version, ok := doc["version"]; !ok {
			doc["version"] = float64(1)
		} else if version != float64(1) && version != json.Number("1") {
			return errors.New("unsupported Trae IDE hooks version")
		}
	}
	groupKey := "hooks"
	if spec.groupedHooks {
		groupKey = "memlane"
	}
	groups, err := configGroup(doc, groupKey, !remove)
	if err != nil || groups == nil {
		return err
	}
	var installEvents []string
	if !remove {
		installEvents = spec.events
	}
	changed, err := e.events(groups, installEvents)
	if spec.groupedHooks && changed && len(groups) == 0 {
		delete(doc, groupKey)
	}
	return err
}

type ManagedHookStatus struct {
	Installed       bool
	NeedsRepair     bool
	BindingMismatch bool
	PluginVersion   string
	ConfigPath      string
	ConfigModAt     float64
}

type hookBindingExpectation struct {
	expectedGatewayURL string
	expectedKeyFile    string
	bindingPath        string
	profileDir         string
}

func (exp hookBindingExpectation) matches(gatewayURL, keyFile string) bool {
	return (exp.expectedGatewayURL == "" || agents.SameLoopbackGatewayURL(gatewayURL, exp.expectedGatewayURL)) &&
		(exp.expectedKeyFile == "" || agents.SameHookKeyFile(keyFile, exp.expectedKeyFile))
}

func executableHookBinary(path string) bool {
	path = strings.TrimSpace(path)
	if !filepath.IsAbs(path) {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && !info.IsDir() && info.Mode()&0o111 != 0
}

func dynamicHookBindingMatches(hostKind string, diag agents.HookBindingInspection, exp hookBindingExpectation) bool {
	if strings.TrimSpace(exp.bindingPath) == "" {
		return false
	}
	lookupProfile := cmp.Or(strings.TrimSpace(diag.ProfileDir), strings.TrimSpace(exp.profileDir))
	if lookupProfile == "" {
		return false
	}
	file, entry, found, err := ReadHookBinding(exp.bindingPath, hostKind, lookupProfile)
	if err != nil || !found {
		return false
	}
	return exp.matches(cmp.Or(strings.TrimSpace(entry.GatewayURL), strings.TrimSpace(file.GatewayURL)), strings.TrimSpace(entry.KeyFile))
}

func fileModUnix(path string) float64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return float64(info.ModTime().UnixNano()) / 1e9
}

func scanManagedHooksFile(path, kind, binaryPath string, exp hookBindingExpectation) (status ManagedHookStatus) {
	raw, err := agents.SafeReadFile(path, 1<<20)
	if err != nil {
		return status
	}
	doc, err := agents.ParseJSONC(raw)
	if err != nil {
		return status
	}
	spec := hostSpecs[CanonicalHost(kind)]
	groupKey := "hooks"
	if spec.groupedHooks {
		groupKey = "memlane"
	}
	if spec.versioned && doc["version"] != float64(1) && doc["version"] != json.Number("1") {
		return status
	}
	groups, _ := doc[groupKey].(map[string]any)
	checkBinding := exp.expectedGatewayURL != "" || exp.expectedKeyFile != ""
	enforceEvents := spec.versioned || spec.groupedHooks
	agents.WalkHookCommandEntries(groups, func(event string, _, _ int, row map[string]any) {
		ctx := agents.HookCommandContext{HostKind: kind, Event: event, BinaryPath: binaryPath}
		diag := agents.InspectManagedHookBinding(row, ctx)
		if !diag.Managed {
			return
		}
		status.Installed = true
		mismatch := false
		if checkBinding {
			switch {
			case diag.Dynamic:
				mismatch = !executableHookBinary(diag.BinaryPath) || !dynamicHookBindingMatches(kind, diag, exp)
			case diag.Static:
				mismatch = !exp.matches(diag.GatewayURL, diag.KeyFile)
			default:
				mismatch = true
			}
		}
		status.BindingMismatch = status.BindingMismatch || mismatch
		status.NeedsRepair = status.NeedsRepair || mismatch || (!diag.Dynamic && !diag.Static) ||
			(enforceEvents && !slices.Contains(spec.events, event))
	})
	return status
}

func InspectManagedHooks(kind, profileDir, binaryPath, expectedGatewayURL, expectedKeyFile, bindingPath string) ManagedHookStatus {
	if strings.TrimSpace(profileDir) == "" {
		return ManagedHookStatus{}
	}
	canonical := CanonicalHost(kind)
	if canonical == HostPi {
		path, installed, repair, mismatch := InspectPiExtensionWithExpected(profileDir, expectedGatewayURL, expectedKeyFile)
		status := ManagedHookStatus{Installed: installed, NeedsRepair: repair, BindingMismatch: mismatch, ConfigPath: path}
		if installed || mismatch {
			status.PluginVersion, status.ConfigModAt = "memlane-pi", fileModUnix(path)
		}
		return status
	}
	path := ManagedHooksPath(canonical, profileDir)
	if path == "" {
		return ManagedHookStatus{}
	}
	exp := hookBindingExpectation{
		expectedGatewayURL: expectedGatewayURL, expectedKeyFile: expectedKeyFile,
		bindingPath: bindingPath, profileDir: profileDir,
	}
	status := scanManagedHooksFile(path, kind, binaryPath, exp)
	if canonical == HostTraeX {
		rootHooks := scanManagedHooksFile(filepath.Join(profileDir, "hooks.json"), kind, binaryPath, exp)
		status.NeedsRepair = status.NeedsRepair || rootHooks.Installed || rootHooks.NeedsRepair || rootHooks.BindingMismatch
	}
	if status.Installed {
		status.ConfigPath, status.PluginVersion, status.ConfigModAt = path, "memlane-hook", fileModUnix(path)
	}
	return status
}

// events edits individual commands, retaining the order and attributes of each
// surviving row. Installation replaces the first matching command in place.
func (e hookEdit) events(groups object, installEvents []string) (bool, error) {
	changed := false
	for _, event := range hookEvents {
		raw, exists := groups[event]
		rows, ok := raw.([]any)
		if exists && !ok {
			return false, fmt.Errorf("invalid %s hook list", event)
		}
		var command object
		if slices.Contains(installEvents, event) {
			command = e.command(event)
		}
		ctx := agents.HookCommandContext{HostKind: e.host, Event: event, BinaryPath: e.opts.BinaryPath}
		removeCommand := func(item any) bool {
			row, _ := item.(object)
			if !e.ownsCommand(row, ctx) {
				if row["_memlane_managed"] == marker || agents.InspectManagedHookBinding(row, ctx).Managed {
					e.retained(event)
				}
				return false
			}
			if command == nil {
				return true
			}
			for key, value := range command {
				if key != "type" && row[key] != value {
					row[key] = value
					changed = true
				}
			}
			command = nil
			return false
		}
		kept := slices.DeleteFunc(slices.Clone(rows), func(row any) bool {
			group, _ := row.(object)
			children, nested := group["hooks"].([]any)
			if !nested {
				return removeCommand(row)
			}
			remaining := slices.DeleteFunc(slices.Clone(children), removeCommand)
			if len(remaining) == len(children) {
				return false
			}
			changed = true
			group["hooks"] = remaining
			if len(installEvents) == 0 && group["_memlane_managed"] == marker {
				delete(group, "_memlane_managed")
			}
			return len(remaining) == 0
		})
		if command != nil {
			groups[event] = append(kept, e.newRow(event, command))
			changed = true
		} else if len(kept) != len(rows) {
			changed = true
			if len(kept) == 0 {
				delete(groups, event)
			} else {
				groups[event] = kept
			}
		}
	}
	return changed, nil
}

func (e hookEdit) ownsCommand(row object, ctx agents.HookCommandContext) bool {
	if agents.IsCurrentHookEntry(row, ctx) {
		return true
	}
	if e.boundBinary == "" || e.boundBinary == ctx.BinaryPath {
		return false
	}
	ctx.BinaryPath = e.boundBinary
	return agents.IsCurrentHookEntry(row, ctx)
}

var hookStatusMessages = map[string]string{
	SessionStart:       "Memlane · 会话恢复",
	UserPromptSubmit:   "Memlane · 记忆召回",
	PostToolUse:        "Memlane · 记录工具调用",
	PostToolUseFailure: "Memlane · 记录工具失败",
	Stop:               "Memlane · 保存本轮对话",
	SubagentStop:       "Memlane · 保存子代理汇报",
	PreCompact:         "Memlane · 压缩前锚定记忆",
	SessionEnd:         "Memlane · 会话结束整理",
}

func (e hookEdit) command(event string) object {
	command := shellWord(e.opts.BinaryPath) + " hook " + e.host + " " + event
	if profileArg := nonDefaultProfileArg(e.host, e.opts.ProfileDir, e.opts.HomeDir); profileArg != "" {
		command += " --profile " + shellWord(profileArg)
	}
	row := object{"type": "command", "command": command}
	if hostSpecs[e.host].statusMessages {
		putString(row, "statusMessage", hookStatusMessages[event])
	}
	if e.host != HostAntigravity {
		row["_memlane_managed"] = marker
	}
	return row
}

func (e hookEdit) newRow(event string, command object) object {
	if e.host == HostAntigravity {
		if event != PostToolUse {
			return command
		}
		return object{"matcher": "*", "hooks": []any{command}}
	}
	return object{"hooks": []any{command}, "_memlane_managed": marker}
}

func shellWord(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'" }
