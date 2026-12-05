package hooks

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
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
	host     string
	opts     InstallOptions
	retained func(event string)
}

var (
	hookEvents        = []string{SessionStart, UserPromptSubmit, PreInvocation, PostToolUse, PostToolUseFailure, Stop, PreCompact, SessionEnd}
	groupedEvents     = []string{SessionStart, UserPromptSubmit, PostToolUse, PostToolUseFailure, Stop, PreCompact, SessionEnd}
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
		if _, ok := doc["hooks"]; !ok {
			groups := object{}
			for _, event := range hookEvents {
				if rows, ok := doc[event].([]any); ok {
					groups[event] = rows
					delete(doc, event)
				}
			}
			doc["hooks"] = groups
		}
	}
	groups := doc
	if _, nested := doc["hooks"]; nested || len(doc) == 0 && !remove {
		var err error
		groups, err = configGroup(doc, "hooks", !remove)
		if err != nil {
			return err
		}
	}
	installEvents := groupedEvents
	if e.host == HostTraeIDE {
		installEvents = ideEvents
	}
	if remove {
		installEvents = nil
	}
	_, err := e.events(groups, "", installEvents)
	return err
}

func (e hookEdit) antigravity(doc object, remove bool) error {
	if wrapper, ok := doc["hooks"].(object); ok {
		changed, err := e.events(wrapper, "", nil)
		if err != nil {
			return err
		}
		if changed && len(wrapper) == 0 {
			delete(doc, "hooks")
		}
	}

	// Older configs put event arrays alongside the named groups.
	flat := object{}
	for _, event := range hookEvents {
		if rows, ok := doc[event].([]any); ok {
			flat[event] = rows
		}
	}
	if _, err := e.events(flat, "", nil); err != nil {
		return err
	}
	for _, event := range hookEvents {
		if _, ok := doc[event].([]any); ok {
			delete(doc, event)
		}
	}
	maps.Copy(doc, flat)

	for _, name := range slices.Sorted(maps.Keys(doc)) {
		group, ok := doc[name].(object)
		if name == "hooks" || !ok {
			continue
		}
		var events []string
		if name == "memlane" && !remove {
			events = antigravityEvents
		}
		changed, err := e.events(group, name, events)
		if err != nil {
			return err
		}
		if changed && len(group) == 0 {
			delete(doc, name)
		}
	}
	if remove {
		return nil
	}
	if existing, exists := doc["memlane"]; exists {
		if _, ok := existing.(object); !ok {
			return errors.New("hook named memlane already exists")
		}
		return nil
	}
	doc["memlane"] = object{}
	_, err := e.events(doc["memlane"].(object), "memlane", antigravityEvents)
	return err
}

// events edits individual commands, retaining the order and attributes of each
// surviving row. Installation replaces the first matching command in place.
func (e hookEdit) events(groups object, name string, installEvents []string) (bool, error) {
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
		removeCommand := func(item any) bool {
			row, _ := item.(object)
			if !e.managed(row, event, name) {
				if e.suspect(row) {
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

var hookStatusMessages = map[string]string{
	SessionStart:       "Memlane · 会话恢复",
	UserPromptSubmit:   "Memlane · 记忆召回",
	PostToolUse:        "Memlane · 记录工具调用",
	PostToolUseFailure: "Memlane · 记录工具失败",
	Stop:               "Memlane · 保存本轮对话",
	PreCompact:         "Memlane · 压缩前锚定记忆",
	SessionEnd:         "Memlane · 会话结束整理",
}

func (e hookEdit) command(event string) object {
	command := shellWord(e.opts.BinaryPath) + " hook " + e.host + " " + event
	if profileArg := nonDefaultProfileArg(e.host, e.opts.ProfileDir, e.opts.HomeDir); profileArg != "" {
		command += " --profile " + shellWord(profileArg)
	}
	row := object{"type": "command", "command": command}
	if e.host == HostCodex || e.host == HostTraeX {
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

var legacyIDEScript = regexp.MustCompile(`/managed-marketplaces/trae_ide-[a-f0-9]{24}/[a-f0-9]{20}/plugins/cognee/scripts/trae_ide_hook\.py$`)
var pythonExecutable = regexp.MustCompile(`^python(?:3(?:\.[0-9]+)?)?$`)

func (e hookEdit) managed(row object, event, name string) bool {
	ctx := agents.HookCommandContext{
		HostKind: e.host, Event: event, GroupName: name, BinaryPath: e.opts.BinaryPath,
	}
	if agents.ClassifyHookEntry(row, ctx) != agents.HookCommandOther {
		return true
	}
	policy := e.opts.ConflictPolicy
	if policy == nil || policy.HookBinaryPath == "" || policy.HookBinaryPath == ctx.BinaryPath {
		return false
	}
	ctx.BinaryPath = policy.HookBinaryPath
	return agents.ClassifyHookEntry(row, ctx) != agents.HookCommandOther
}

func (e hookEdit) suspect(row object) bool {
	if row["_memlane_managed"] == marker {
		return true
	}
	tokens := shellTokens(stringField(row, "command"))
	if len(tokens) == 0 {
		return false
	}
	program := tokens[0].text
	name := filepath.Base(program)
	if strings.EqualFold(name, "memlane") {
		return len(tokens) > 1 && tokens[1].text == "hook"
	}
	if strings.EqualFold(name, "memlane-hook") {
		return true
	}
	if pythonExecutable.MatchString(name) && len(tokens) > 1 {
		script := tokens[1].text
		if script == "-B" && len(tokens) > 2 {
			script = tokens[2].text
		}
		if legacyIDEScript.MatchString(script) {
			return true
		}
	}
	return slices.ContainsFunc(legacyNames, func(name string) bool { return strings.Contains(program, "/"+name+"/") })
}
