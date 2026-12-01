package bootstrap

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

type EnvironmentOptions struct {
	Root string
	// Deprecated: ignored by Go-native runtime; retained temporarily for Slice B3 frontend migration.
	Python string
	// Deprecated: ignored by Go-native runtime; retained temporarily for Slice B3 frontend migration.
	UV string
	// Deprecated: ignored by Go-native runtime; retained temporarily for Slice B3 frontend migration.
	Source string
	// Deprecated: ignored by Go-native runtime; retained temporarily for Slice B3 frontend migration.
	Archive string
	// Deprecated: ignored by Go-native runtime; retained temporarily for Slice B3 frontend migration.
	ModelCache string
	// Deprecated: ignored by Go-native runtime; retained temporarily for Slice B3 frontend migration.
	Plugin         string
	ProtectedStore string

	SelectedAgents []string
}

type environment struct {
	Options          EnvironmentOptions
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
			if runtime.GOOS == "darwin" {
				a, b = strings.ToLower(a), strings.ToLower(b)
			}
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
