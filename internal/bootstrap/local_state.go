package bootstrap

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/zwhu/memlane/kit/agents"
)

func ComponentRoot(root string) (string, error) {
	if root != "" {
		if !filepath.IsAbs(root) {
			return "", errors.New("组件位置必须为绝对路径")
		}
		return filepath.Clean(root), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "Library/Application Support/Memlane/components"), nil
}

func readJSON[T any](path string) (T, error) {
	var value T
	raw, err := privateRead(path)
	if err == nil {
		err = json.Unmarshal(raw, &value)
	}
	return value, err
}

func readOptionalJSON[T any](path string) (value T, found bool, err error) {
	value, err = readJSON[T](path)
	if errors.Is(err, os.ErrNotExist) {
		return value, false, nil
	}
	return value, err == nil, err
}

func writeFirstRuntimeJSON(path string, doc any) error {
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	return atomicPrivateFile(path, raw)
}

func jsonString(raw json.RawMessage) (string, bool) {
	var value string
	ok := len(raw) > 0 && raw[0] == '"' && json.Unmarshal(raw, &value) == nil
	return value, ok
}

func updateRuntimeJSON(path string, fields map[string]any) error {
	doc, err := readJSON[map[string]json.RawMessage](path)
	if err != nil {
		return err
	}
	return writeJSONObject(path, doc, fields)
}

func writeJSONObject(path string, doc map[string]json.RawMessage, fields map[string]any) error {
	if doc == nil {
		return errors.New("状态文件必须为 JSON 对象")
	}
	for key, value := range fields {
		raw, err := json.Marshal(value)
		if err != nil {
			return err
		}
		doc[key] = raw
	}
	return writeFirstRuntimeJSON(path, doc)
}

// Selections contains user-selected host agent choices and configuration binding
// metadata, never environment variables, account credentials, memory data, or
// installation permission.
type Selections struct {
	SelectedAgentsConfigured bool     `json:"selected_agents_configured,omitempty"`
	SelectedAgents           []string `json:"selected_agents,omitempty"`
	Schema                   int      `json:"schema"`
	Binding                  string   `json:"binding"`
}

func selectionBinding(configPath string) string {
	h := sha256.Sum256([]byte(configPath))
	return hex.EncodeToString(h[:])
}
func selectionPath(root, configPath string) string {
	return filepath.Join(root, "installation", "selection-"+selectionBinding(configPath)[:16]+".json")
}
func LoadSelections(root, configPath string) (Selections, error) {
	root, err := ComponentRoot(root)
	if err != nil {
		return Selections{}, err
	}
	s, err := readJSON[Selections](selectionPath(root, configPath))
	if err == nil {
		err = s.validate(configPath)
	}
	return s, err
}

func (s *Selections) validate(configPath string) error {
	if s.Schema != 1 || s.Binding != selectionBinding(configPath) {
		return errors.New("dependency selection binding differs; original file retained")
	}
	s.SelectedAgents = agents.NormalizeKinds(s.SelectedAgents)
	return nil
}

func SaveSelections(options EnvironmentOptions, configPath string) error {
	root, err := ComponentRoot(options.Root)
	if err != nil {
		return err
	}
	if err := validateComponentLocation(root, options.ProtectedStore); err != nil {
		return err
	}
	return saveSelections(root, configPath, options.SelectedAgents, false)
}

// SaveSelectedAgents updates only the host selections for this configuration.
func SaveSelectedAgents(root, configPath string, agents []string) error {
	root, err := ComponentRoot(root)
	if err != nil {
		return err
	}
	return saveSelections(root, configPath, agents, true)
}

func saveSelections(root, configPath string, selected []string, preserveFields bool) error {
	return componentInstaller(root).WithLock(func() error {
		path := selectionPath(root, configPath)
		selection, found, err := readOptionalJSON[Selections](path)
		if err != nil {
			return err
		}
		if found {
			if err := selection.validate(configPath); err != nil {
				return err
			}
		} else {
			selection.Schema, selection.Binding = 1, selectionBinding(configPath)
		}
		if preserveFields || selected != nil {
			selection.SelectedAgents = agents.NormalizeKinds(selected)
			selection.SelectedAgentsConfigured = true
		}
		if !preserveFields || !found {
			return writeFirstRuntimeJSON(path, selection)
		}
		doc, err := readJSON[map[string]json.RawMessage](path)
		if err != nil {
			return err
		}
		fields := map[string]any{"selected_agents_configured": true}
		delete(doc, "selected_agents")
		if len(selection.SelectedAgents) > 0 {
			fields["selected_agents"] = selection.SelectedAgents
		}
		return writeJSONObject(path, doc, fields)
	})
}
