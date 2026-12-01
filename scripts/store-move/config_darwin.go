package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

type configEdit struct {
	path   string
	info   fs.FileInfo
	before []byte
	after  []byte
}

func prepareConfig(path, from, to string) (configEdit, error) {
	edit := configEdit{path: path}
	if stat, err := private(path, false); err != nil {
		return edit, err
	} else if stat.Nlink != 1 {
		return edit, fmt.Errorf("configuration has other hard links: %s", path)
	}
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return edit, err
	}
	defer file.Close()
	edit.info, err = file.Stat()
	if err != nil {
		return edit, err
	}
	edit.before, err = io.ReadAll(file)
	if err != nil {
		return edit, err
	}
	edit.after, err = rewriteConfig(edit.before, filepath.Dir(path), from, to)
	if err != nil {
		return edit, fmt.Errorf("configuration %s: %w", path, err)
	}
	return edit, nil
}

// Keep extension values and numbers intact. Official source and archive
// references and paths embedded in separate files stay valid via the old alias.
func rewriteConfig(data []byte, configDir, from, to string) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return nil, errors.New("invalid runtime JSON")
	}
	if raw, exist := fields["first_install"]; exist && !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, errors.New("this tool moves external runtime configurations only; a first_install configuration must keep its original store binding")
	}
	var root, store string
	if raw, ok := fields["official_data"]; ok {
		if err := json.Unmarshal(raw, &root); err != nil || (root != "" && root != from && root != to) {
			return nil, errors.New("official_data names an unexpected store")
		}
	}
	if raw, ok := fields["store_root"]; ok {
		if err := json.Unmarshal(raw, &store); err != nil {
			return nil, errors.New("invalid store_root")
		}
	}
	if root == "" && store == "" {
		return nil, errors.New("runtime configuration requires official_data or store_root")
	}
	changed := rebaseFields(fields, from, to, "official_data", "token_file", "generation_file",
		"service_environment_file", "graph_assets", "client_state_file")
	if store != "" {
		store = localRuntimePath(configDir, store)
		if root == "" {
			if store != from && store != to {
				return nil, errors.New("store_root names an unexpected store")
			}
		} else if store != root {
			rootInfo, rootErr := os.Stat(root)
			storeInfo, storeErr := os.Stat(store)
			if rootErr != nil || storeErr != nil || !os.SameFile(rootInfo, storeInfo) {
				return nil, errors.New("store_root and official_data refer to different stores")
			}
		}
		if rawPath, _ := json.Marshal(to); !bytes.Equal(rawPath, fields["store_root"]) {
			fields["store_root"] = rawPath
			changed = true
		}
	}
	if raw, ok := fields["embedding"]; ok {
		var embedding map[string]json.RawMessage
		if json.Unmarshal(raw, &embedding) == nil && embedding != nil &&
			rebaseRuntimeFields(embedding, configDir, from, to, "api_key_file") {
			fields["embedding"], _ = json.Marshal(embedding)
			changed = true
		}
	}
	if rebaseRuntimeFields(fields, configDir, from, to, "management_token_file", "engine_token_file", "engine_config",
		"engine_work_dir", "completion_token_file", "internal_token_file", "python") {
		changed = true
	}
	agentKeysChanged, err := rebaseTokenFiles(fields, "agent_key_files", configDir, from, to)
	if err != nil {
		return nil, err
	}
	changed = changed || agentKeysChanged
	if control, ok := fields["project_control"]; ok {
		var project map[string]json.RawMessage
		if err := json.Unmarshal(control, &project); err != nil {
			return nil, errors.New("invalid project_control object")
		}
		projectChanged := rebaseFields(project, from, to, "registry_file", "plugin_dir")
		if rebaseRuntimeFields(project, configDir, from, to, "management_token_file") {
			projectChanged = true
		}
		tokensChanged, err := rebaseTokenFiles(project, "agent_control_token_files", configDir, from, to)
		if err != nil {
			return nil, err
		}
		if projectChanged || tokensChanged {
			fields["project_control"], _ = json.Marshal(project)
			changed = true
		}
	}
	if !changed {
		return data, nil
	}
	result, err := json.MarshalIndent(fields, "", "  ")
	return append(result, '\n'), err
}

func rebaseFields(fields map[string]json.RawMessage, from, to string, keys ...string) bool {
	return rebaseRuntimeFields(fields, "", from, to, keys...)
}

func localRuntimePath(configDir, path string) string {
	if configDir != "" && path != "" && !filepath.IsAbs(path) {
		return filepath.Join(configDir, path)
	}
	return path
}

func rebaseRuntimeFields(fields map[string]json.RawMessage, configDir, from, to string, keys ...string) bool {
	changed := false
	for _, key := range keys {
		var path string
		if json.Unmarshal(fields[key], &path) != nil {
			continue
		}
		path = localRuntimePath(configDir, path)
		if inside(from, path) {
			fields[key], _ = json.Marshal(to + path[len(from):])
			changed = true
		}
	}
	return changed
}

func rebaseTokenFiles(fields map[string]json.RawMessage, field, configDir, from, to string) (bool, error) {
	raw, ok := fields[field]
	if !ok {
		return false, nil
	}
	var tokens map[string]json.RawMessage
	if err := json.Unmarshal(raw, &tokens); err != nil {
		return false, fmt.Errorf("invalid %s object", field)
	}
	keys := make([]string, 0, len(tokens))
	for key := range tokens {
		keys = append(keys, key)
	}
	if !rebaseRuntimeFields(tokens, configDir, from, to, keys...) {
		return false, nil
	}
	fields[field], _ = json.Marshal(tokens)
	return true, nil
}

func (edit configEdit) apply() error {
	if bytes.Equal(edit.before, edit.after) {
		return nil
	}
	dir := filepath.Dir(edit.path)
	work, err := os.MkdirTemp(dir, ".runtime-store-move-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	staged := filepath.Join(work, "runtime.json")
	if err := unix.Clonefile(edit.path, staged, 0); err != nil {
		return err
	}
	if err := os.WriteFile(staged, edit.after, edit.info.Mode().Perm()); err != nil {
		return err
	}
	if err := syncFile(staged); err != nil {
		return err
	}
	now, err := os.Lstat(edit.path)
	if err != nil {
		return err
	}
	if !os.SameFile(edit.info, now) {
		return fmt.Errorf("runtime configuration was replaced: %s", edit.path)
	}
	data, err := os.ReadFile(edit.path)
	if err != nil {
		return err
	}
	if !bytes.Equal(edit.before, data) {
		return fmt.Errorf("runtime configuration changed during migration: %s", edit.path)
	}
	if err := os.Rename(staged, edit.path); err != nil {
		return err
	}
	return syncDir(dir)
}
