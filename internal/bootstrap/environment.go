package bootstrap

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

type EnvironmentOptions struct {
	Root           string
	Python         string
	UV             string
	Source         string
	Archive        string
	ModelCache     string
	Plugin         string
	ProtectedStore string

	SelectedAgents []string
}

type environment struct {
	Options          EnvironmentOptions
	source           SourceSpec
	model            ModelSpec
	plan             Plan
	prospectiveStore string
}

func (e *environment) Installer() Installer {
	return Installer{Root: filepath.Join(e.Options.Root, "installation")}
}

func validateComponentLocation(options EnvironmentOptions) error {
	if options.ProtectedStore != "" {
		root, err := prospectivePath(options.Root)
		if err != nil {
			return err
		}
		store, err := prospectivePath(options.ProtectedStore)
		if err != nil {
			return err
		}
		within := func(a, b string) bool {
			rel, err := filepath.Rel(a, b)
			return err == nil && (rel == "." || rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
		}
		if within(root, store) || within(store, root) {
			return errors.New("组件目录必须与现有日常库分开，保留原目录不变")
		}
	}
	return nil
}

func prospectivePath(p string) (string, error) {
	p, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	tail := []string{}
	for {
		resolved, err := filepath.EvalSymlinks(p)
		if err == nil {
			for n := len(tail) - 1; n >= 0; n-- {
				resolved = filepath.Join(resolved, tail[n])
			}
			return resolved, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(p)
		if parent == p {
			return "", err
		}
		tail = append(tail, filepath.Base(p))
		p = parent
	}
}

func discoverUV() string {
	home, _ := os.UserHomeDir()
	return discoverUVWith(exec.LookPath, home)
}

func discoverUVWith(lookPath func(string) (string, error), home string) string {
	if p, err := lookPath("uv"); err == nil && p != "" {
		return p
	}
	var candidates []string
	if home != "" {
		candidates = append(candidates,
			filepath.Join(home, ".local/bin/uv"),
			filepath.Join(home, ".cargo/bin/uv"),
		)
	}
	candidates = append(candidates, "/opt/homebrew/bin/uv", "/usr/local/bin/uv")
	for _, p := range candidates {
		if info, err := os.Stat(p); err == nil && !info.IsDir() && info.Mode().Perm()&0111 != 0 {
			return p
		}
	}
	return ""
}
