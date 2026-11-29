package app

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/egoist/mygo/ui"
)

type projectVisibilityState struct {
	Version int             `json:"version"`
	Hidden  map[string]bool `json:"hidden_projects"`
	path    string
	loaded  bool
}

// Project/dataset identities survive credential refreshes. This is a local
// navigation preference; it does not alter the directory, permissions or data.
func (a *App) projectVisibilityPath() (string, error) {
	base := a.Config.ClientStateFile
	if base == "" {
		base = a.Config.ConfigFile
	}
	if base == "" {
		return "", fmt.Errorf("项目隐藏设置存储位置不可用")
	}
	return filepath.Join(filepath.Dir(base), "project-visibility.json"), nil
}

func readProjectVisibility(path string) (projectVisibilityState, error) {
	s := projectVisibilityState{Version: 1, Hidden: map[string]bool{}, path: path, loaded: true}
	if path == "" {
		return s, nil
	}
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return s, fmt.Errorf("项目隐藏设置无法读取")
	}
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return s, nil
	}
	if err != nil || json.Unmarshal(b, &s) != nil || s.Version != 1 || s.Hidden == nil {
		return projectVisibilityState{path: path, loaded: true}, fmt.Errorf("项目隐藏设置无法读取")
	}
	return s, nil
}

func (a *App) loadProjectVisibility() {
	path, _ := a.projectVisibilityPath()
	if !a.projectVisibility.loaded || a.projectVisibility.path != path {
		a.projectVisibility, _ = readProjectVisibility(path)
	}
}

func (a *App) projectIsHidden(p Project) bool {
	return a.projectVisibility.Hidden[p.ID+"/"+p.Dataset]
}

func (a *App) setProjectHidden(p Project, hidden bool) error {
	path, err := a.projectVisibilityPath()
	if err != nil {
		return err
	}
	// Reread at mutation to preserve decisions saved by another window.
	next, err := readProjectVisibility(path)
	if err != nil {
		return err
	}
	key := p.ID + "/" + p.Dataset
	if hidden {
		next.Hidden[key] = true
	} else {
		delete(next.Hidden, key)
	}
	b, err := json.Marshal(next)
	if err != nil || writePrivateJSONFile(path, b) != nil {
		return fmt.Errorf("项目隐藏设置未保存")
	}
	a.projectVisibility = next
	return nil
}

func writePrivateJSONFile(path string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".private-json-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = f.Chmod(0600); err == nil {
		_, err = f.Write(b)
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err == nil {
		if info, statErr := os.Lstat(path); statErr == nil && info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to replace symbolic link: %s", path)
		} else if statErr != nil && !os.IsNotExist(statErr) {
			return statErr
		}
		err = os.Rename(f.Name(), path)
	}
	return err
}

func (a *App) projectVisibilityMenu(c *ui.Context, item ui.Element, project Project) {
	item.ContextMenu(func(m *ui.Menu) {
		hidden := a.projectIsHidden(project)
		label := "隐藏项目"
		if hidden {
			label = "取消隐藏"
		}
		v4BuildMenu(m, []v4MenuItem{
			{
				Label: label,
				OnSelect: func() {
					if err := a.setProjectHidden(project, !hidden); err != nil {
						c.Toast(err.Error())
					} else if hidden {
						c.Toast("已恢复显示「" + project.Name + "」")
					} else {
						c.Toast("已隐藏「" + project.Name + "」，可从全部项目中恢复")
					}
				},
			},
		})
	})
}
