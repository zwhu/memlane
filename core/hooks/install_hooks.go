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
			if len(doc) == 1 {
				doc["hooks"] = object{}
			}
		} else if version != float64(1) && version != json.Number("1") {
			return errors.New("unsupported Trae IDE hooks version")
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

func (e hookEdit) command(event string) object {
	command := shellWord(e.opts.BinaryPath) + " hook " + e.host + " " + event +
		" --gateway-url " + shellWord(e.opts.GatewayURL) + " --key-file " + shellWord(e.opts.KeyFile)
	row := object{"type": "command", "command": command}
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

// Match only literal shell words. This accepts our installer’s quoting and
// simple historical paths without treating shell expansions as arguments.
const hookWord = `(?:[-a-zA-Z0-9_./:@%+=,]+|'[^']*'|"[^"$` + "`" + `\\]*")+`

var literalHookCommand = regexp.MustCompile(`^` + hookWord + `(?:[ \t]+` + hookWord + `)*$`)
var legacyIDEScript = regexp.MustCompile(`/managed-marketplaces/trae_ide-[a-f0-9]{24}/[a-f0-9]{20}/plugins/cognee/scripts/trae_ide_hook\.py$`)
var pythonExecutable = regexp.MustCompile(`^python(?:3(?:\.[0-9]+)?)?$`)

func (e hookEdit) managed(row object, event, name string) bool {
	command := stringField(row, "command")
	if row["type"] != "command" || !literalHookCommand.MatchString(command) {
		return false
	}
	args := shellTokens(command)
	program := args[0].text
	memlane := filepath.IsAbs(program) &&
		(strings.EqualFold(filepath.Base(program), "memlane") || program == e.opts.BinaryPath)
	if len(args) >= 4 && args[1].text == "hook" && args[2].text == e.host && args[3].text == event {
		if len(args) == 4 {
			return memlane && row["_memlane_managed"] == marker
		}
		return memlane &&
			len(args) == 8 && args[4].text == "--gateway-url" && ValidateGatewayURL(args[5].text) == nil &&
			args[6].text == "--key-file" && filepath.IsAbs(args[7].text)
	}
	if e.host == HostAntigravity && slices.Contains(legacyNames, name) {
		return len(args) == 1 && program == "./scripts/run-agy-hook"
	}
	if e.host == HostTraeIDE && pythonExecutable.MatchString(filepath.Base(program)) {
		if len(args) == 4 && args[1].text == "-B" {
			args = args[1:]
		}
		return len(args) == 3 && args[2].text == event && filepath.IsAbs(args[1].text) &&
			legacyIDEScript.MatchString(args[1].text)
	}
	if len(args) != 2 || args[1].text != event || !filepath.IsAbs(program) {
		return false
	}
	dir := filepath.Dir(program)
	if filepath.Base(dir) == "scripts" {
		dir = filepath.Dir(dir)
	}
	if !slices.Contains(legacyNames, filepath.Base(dir)) {
		return false
	}
	switch e.host {
	case HostCodex:
		return filepath.Base(program) == "hook.py" || filepath.Base(program) == "legacy-hook"
	case HostTraeX:
		return filepath.Base(program) == "traex_hook.py"
	default:
		return false
	}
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
