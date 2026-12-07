package hooks

import (
	"encoding/json"
	"errors"
	"fmt"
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

func (e hookEdit) grouped(doc object, remove bool) error {
	if e.host == HostTraeIDE && !remove {
		if version, ok := doc["version"]; !ok {
			doc["version"] = float64(1)
		} else if version != float64(1) && version != json.Number("1") {
			return errors.New("unsupported Trae IDE hooks version")
		}
	}
	groups, err := configGroup(doc, "hooks", !remove)
	if err != nil {
		return err
	}
	var installEvents []string
	if !remove {
		installEvents = hostSpecs[e.host].events
	}
	_, err = e.events(groups, installEvents)
	return err
}

func (e hookEdit) antigravity(doc object, remove bool) error {
	group, err := configGroup(doc, "memlane", !remove)
	if err != nil || group == nil {
		return err
	}
	var installEvents []string
	if !remove {
		installEvents = hostSpecs[e.host].events
	}
	changed, err := e.events(group, installEvents)
	if changed && len(group) == 0 {
		delete(doc, "memlane")
	}
	return err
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
