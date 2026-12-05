package bootstrap

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/zwhu/memlane/kit/aiinstaller"
)

type EnvironmentOptions struct {
	Root           string
	ProtectedStore string

	SelectedAgents []string
}

type environment struct {
	Options          EnvironmentOptions
	plan             Plan
	prospectiveStore string
}

func (e *environment) installer() aiinstaller.Installer {
	return aiinstaller.Installer{Root: filepath.Join(e.Options.Root, "installation")}
}

func validateComponentLocation(options EnvironmentOptions) error {
	if options.ProtectedStore == "" {
		return nil
	}
	root, err := prospectivePath(options.Root)
	if err != nil {
		return err
	}
	store, err := prospectivePath(options.ProtectedStore)
	if err != nil {
		return err
	}
	if nativePathsOverlap(root, store) {
		return errors.New("组件目录必须与现有日常库分开，保留原目录不变")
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
		if _, statErr := os.Lstat(p); !errors.Is(statErr, os.ErrNotExist) {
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
