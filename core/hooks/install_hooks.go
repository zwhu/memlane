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

var hookEvents = []string{SessionStart, UserPromptSubmit, PreInvocation, PostToolUse, PostToolUseFailure, Stop, PreCompact, SessionEnd}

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
	installEvents := []string{SessionStart, UserPromptSubmit, PostToolUse, PostToolUseFailure, Stop, PreCompact, SessionEnd}
	if e.host == HostTraeIDE {
		installEvents = []string{SessionStart, UserPromptSubmit, PostToolUse, Stop}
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
	flatEvents := slices.Collect(maps.Keys(flat))
	if changed, err := e.events(flat, "", nil); err != nil {
		return err
	} else if changed {
		for _, event := range flatEvents {
			if rows, exists := flat[event]; exists {
				doc[event] = rows
			} else {
				delete(doc, event)
			}
		}
	}

	installEvents := []string{SessionStart, PreInvocation, PostToolUse, Stop}
	for _, name := range slices.Sorted(maps.Keys(doc)) {
		group, ok := doc[name].(object)
		if name == "hooks" || !ok {
			continue
		}
		var events []string
		if name == "memlane" && !remove {
			events = installEvents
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
	if group, exists := doc["memlane"]; exists {
		if _, ok := group.(object); !ok {
			return errors.New("hook named memlane already exists")
		}
		return nil
	}
	group := object{}
	doc["memlane"] = group
	_, err := e.events(group, "memlane", installEvents)
	return err
}

// events edits individual commands, retaining the order and attributes of each
// surviving row. Installation replaces the first matching command in place.
func (e hookEdit) events(groups object, name string, installEvents []string) (bool, error) {
	changed := false
	pending := make(map[string]object, len(installEvents))
	for _, event := range installEvents {
		pending[event] = e.command(event)
	}
	for _, event := range hookEvents {
		raw, exists := groups[event]
		if !exists {
			continue
		}
		rows, ok := raw.([]any)
		if !ok {
			return false, fmt.Errorf("invalid %s hook list", event)
		}
		editCommand := func(item any) bool {
			row, _ := item.(object)
			if !e.managed(row, event, name) {
				if e.suspect(row) {
					e.retained(event)
				}
				return true
			}
			replacement := pending[event]
			if replacement == nil {
				changed = true
				return false
			}
			if row["command"] != replacement["command"] {
				row["command"] = replacement["command"]
				changed = true
			}
			if msg, ok := replacement["statusMessage"]; ok && row["statusMessage"] != msg {
				row["statusMessage"] = msg
				changed = true
			}
			if m, ok := replacement["_memlane_managed"]; ok && row["_memlane_managed"] != m {
				row["_memlane_managed"] = m
				changed = true
			}
			delete(pending, event)
			return true
		}
		kept := make([]any, 0, len(rows))
		for _, row := range rows {
			group, _ := row.(object)
			if nested, ok := group["hooks"].([]any); ok {
				children := make([]any, 0, len(nested))
				for _, child := range nested {
					if editCommand(child) {
						children = append(children, child)
					}
				}
				if len(children) < len(nested) {
					if len(children) == 0 {
						continue
					}
					group["hooks"] = children
					if len(installEvents) == 0 && group["_memlane_managed"] == marker {
						delete(group, "_memlane_managed")
					}
				}
			} else if !editCommand(row) {
				continue
			}
			kept = append(kept, row)
		}
		if len(kept) != len(rows) {
			if len(kept) == 0 {
				delete(groups, event)
			} else {
				groups[event] = kept
			}
		}
	}
	for _, event := range installEvents {
		if command := pending[event]; command != nil {
			rows, _ := groups[event].([]any)
			groups[event] = append(rows, e.newRow(event, command))
			changed = true
		}
	}
	return changed, nil
}

func hookStatusMessage(host, event string) string {
	if host != HostCodex && host != HostTraeX {
		return ""
	}
	switch event {
	case SessionStart:
		return "Memlane · 会话恢复"
	case UserPromptSubmit:
		return "Memlane · 记忆召回"
	case PostToolUse:
		return "Memlane · 记录工具调用"
	case PostToolUseFailure:
		return "Memlane · 记录工具失败"
	case Stop:
		return "Memlane · 保存本轮对话"
	case PreCompact:
		return "Memlane · 压缩前锚定记忆"
	case SessionEnd:
		return "Memlane · 会话结束整理"
	default:
		return ""
	}
}

func (e hookEdit) command(event string) object {
	command := shellWord(e.opts.BinaryPath) + " hook " + e.host + " " + event
	if profileArg := nonDefaultProfileArg(e.host, e.opts.ProfileDir, e.opts.HomeDir); profileArg != "" {
		command += " --profile " + shellWord(profileArg)
	}
	row := object{"type": "command", "command": command}
	if msg := hookStatusMessage(e.host, event); msg != "" {
		row["statusMessage"] = msg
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
	if strings.EqualFold(filepath.Base(program), "memlane") {
		return len(tokens) > 1 && tokens[1].text == "hook"
	}
	if strings.EqualFold(filepath.Base(program), "memlane-hook") {
		return true
	}
	if pythonExecutable.MatchString(filepath.Base(program)) && len(tokens) > 1 {
		script := tokens[1].text
		if script == "-B" && len(tokens) > 2 {
			script = tokens[2].text
		}
		if legacyIDEScript.MatchString(script) {
			return true
		}
	}
	for _, name := range legacyNames {
		if strings.Contains(program, "/"+name+"/") {
			return true
		}
	}
	return false
}
