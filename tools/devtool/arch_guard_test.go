package main

import (
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

const architectureModule = "github.com/zwhu/memlane"

func checkGoFileArchitecture(relPath string, src []byte) []string {
	files := token.NewFileSet()
	file, err := parser.ParseFile(files, relPath, src, parser.ImportsOnly)
	if err != nil {
		return []string{err.Error()}
	}

	var violations []string
	for _, spec := range file.Imports {
		importPath, err := strconv.Unquote(spec.Path.Value)
		position := files.PositionFor(spec.Path.Pos(), false)
		if err != nil {
			violations = append(violations, fmt.Sprintf("%s: invalid import: %v", position, err))
			continue
		}
		inPackage := func(pkg string) bool {
			prefix := architectureModule + "/" + pkg
			return importPath == prefix || strings.HasPrefix(importPath, prefix+"/")
		}
		var reason string
		switch {
		case strings.HasPrefix(relPath, "tools/devtool/") && !devtoolImportAllowed(importPath):
			reason = "tools/devtool may only import Go stdlib or tools/devtool packages"
		case inPackage("tools/devtool") && !strings.HasPrefix(relPath, "tools/devtool/"):
			reason = "product packages cannot depend on tools/devtool"
		case inPackage("core/engine/cognee"):
			reason = "Cognee engine has been retired; use core/engine/native"
		case path.Dir(relPath) == "app/api" && (inPackage("core") || inPackage("kit/ui") || inPackage("app")):
			reason = "app/api transport client cannot depend on core business packages or UI packages"
		case path.Dir(relPath) == "app/settings" && !settingsImportAllowed(importPath):
			reason = "settings dependencies must stay inside its host and transport boundaries"
		case path.Dir(relPath) == "app/shell" && inPackage("app"):
			reason = "shell cannot depend on application controllers"
		case crossesAppFeatureBoundary(relPath, importPath):
			reason = "application features cannot depend on sibling features or the composition root"
		case strings.HasPrefix(relPath, "core/engine/native/") &&
			(importPath == architectureModule || strings.HasPrefix(importPath, architectureModule+"/")) &&
			importPath != architectureModule+"/core/engine" && !inPackage("core/engine/native"):
			reason = "native engine dependencies must stay inside its engine boundary"
		case inPackage("core/engine/native") &&
			!strings.HasPrefix(relPath, "core/engine/native/") &&
			path.Dir(relPath) != "core/engine" && !strings.HasPrefix(relPath, "cmd/"):
			reason = "Native engine imports are restricted to the native engine, engine factory, and cmd"
		case strings.HasPrefix(relPath, "kit/") &&
			(importPath == architectureModule || inPackage("core") || inPackage("app") || inPackage("internal")):
			reason = "kit cannot depend on Memlane business packages"
		case strings.HasPrefix(relPath, "core/") && (inPackage("app") || inPackage("kit/ui")):
			reason = "core cannot depend on UI packages"
		case strings.HasPrefix(relPath, "core/engine/") && inPackage("core/domain"):
			reason = "engine cannot depend on domain"
		}
		if reason != "" {
			violations = append(violations, fmt.Sprintf("%s: %s: %q", position, reason, importPath))
		}
	}
	return violations
}

func appFeature(name string) string {
	rest, ok := strings.CutPrefix(name, "app/")
	if !ok {
		return ""
	}
	feature, _, _ := strings.Cut(rest, "/")
	switch feature {
	case "overview", "reading", "search", "graph", "settings":
		return feature
	default:
		return ""
	}
}

func crossesAppFeatureBoundary(relPath, importPath string) bool {
	source := appFeature(path.Dir(relPath))
	if source == "" {
		return false
	}
	localPath, ok := strings.CutPrefix(importPath, architectureModule+"/")
	if !ok {
		return false
	}
	target := appFeature(localPath)
	return localPath == "app" || (target != "" && source != target)
}

func settingsImportAllowed(importPath string) bool {
	switch importPath {
	case architectureModule + "/app/api",
		architectureModule + "/app/shell",
		architectureModule + "/kit/ui",
		architectureModule + "/kit/agents",
		architectureModule + "/internal/bootstrap",
		architectureModule + "/internal/controlplane",
		"github.com/egoist/mygo",
		"github.com/egoist/mygo/ui",
		"github.com/egoist/mygo/ui/markdown":
		return true
	}
	if strings.Contains(strings.SplitN(importPath, "/", 2)[0], ".") {
		return false
	}
	pkg, err := build.Default.Import(importPath, "", build.FindOnly)
	return err == nil && pkg.Goroot
}

var (
	sqliteWAL          = regexp.MustCompile(`(?i)journal_mode\s*=\s*['"]?wal['"]?\b|journal_mode\s*\(\s*['"]?wal['"]?\s*\)`)
	sqliteWALSizeLimit = regexp.MustCompile(`(?i)journal_size_limit\b`)
)

func isTierAGoDirectory(relPath string) bool {
	dir, _, _ := strings.Cut(relPath, "/")
	switch dir {
	case "kit", "core", "app", "internal", "cmd":
		return true
	default:
		return false
	}
}

func isTierAGoProduction(relPath string) bool {
	return isTierAGoDirectory(relPath) &&
		strings.HasSuffix(relPath, ".go") && !strings.HasSuffix(relPath, "_test.go")
}

func checkGoFileSQLiteWAL(relPath string, src []byte) []string {
	if !isTierAGoProduction(relPath) {
		return nil
	}
	files := token.NewFileSet()
	file, err := parser.ParseFile(files, relPath, src, 0)
	if err != nil {
		return []string{err.Error()}
	}

	var walPos token.Pos
	hasLimit := false
	ast.Inspect(file, func(node ast.Node) bool {
		switch n := node.(type) {
		case *ast.BasicLit:
			if n.Kind == token.STRING {
				value, err := strconv.Unquote(n.Value)
				if err == nil {
					if !walPos.IsValid() && sqliteWAL.MatchString(value) {
						walPos = n.Pos()
					}
					hasLimit = hasLimit || sqliteWALSizeLimit.MatchString(value)
				}
			}
		case *ast.CallExpr:
			var name string
			switch fn := ast.Unparen(n.Fun).(type) {
			case *ast.Ident:
				name = fn.Name
			case *ast.SelectorExpr:
				name = fn.Sel.Name
			}
			hasLimit = hasLimit || name == "OpenPrivateSQLite" || name == "OpenSQLite"
		}
		return !hasLimit
	})
	if walPos.IsValid() && !hasLimit {
		return []string{fmt.Sprintf("%s: SQLite WAL requires journal_size_limit or a shared SQLite opener",
			files.PositionFor(walPos, false))}
	}
	return nil
}

func walkGoGuardFiles(t *testing.T, skipDir, checkFile func(string) bool, check func(string, []byte) []string) {
	t.Helper()
	root, err := repoRoot()
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	err = filepath.WalkDir(root, func(filename string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, relErr := filepath.Rel(root, filename)
		if relErr != nil {
			return relErr
		}
		relPath := filepath.ToSlash(rel)
		if entry.IsDir() {
			if relPath != "." && skipDir(relPath) {
				return filepath.SkipDir
			}
			return nil
		}
		if filepath.Ext(filename) != ".go" || !checkFile(relPath) {
			return nil
		}
		src, err := os.ReadFile(filename)
		if err != nil {
			return err
		}
		for _, violation := range check(relPath, src) {
			t.Error(violation)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk Go files: %v", err)
	}
}

func TestArchitectureImportBoundaries(t *testing.T) {
	walkGoGuardFiles(t, func(dir string) bool {
		switch path.Base(dir) {
		case ".git", ".local", ".cache", "build", "vendor", "node_modules", "docs",
			"testdata", "web", "assets", "scripts", "engines":
			return true
		default:
			return false
		}
	}, func(file string) bool {
		return file != "tools/devtool/arch_guard_test.go"
	}, checkGoFileArchitecture)
}

func TestGoSQLiteWALJournalSizeLimit(t *testing.T) {
	walkGoGuardFiles(t, func(dir string) bool {
		return !isTierAGoDirectory(dir)
	}, isTierAGoProduction, checkGoFileSQLiteWAL)
}

func checkZeroPythonInRepo(root string) []string {
	var violations []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			if path != root {
				switch entry.Name() {
				case ".git", ".local", ".cache", "build", "vendor", "node_modules":
					return filepath.SkipDir
				}
				if path == filepath.Join(root, "docs", "process") {
					return filepath.SkipDir
				}
			}
			return nil
		}
		if strings.EqualFold(filepath.Ext(entry.Name()), ".py") {
			violations = append(violations, fmt.Sprintf("%s: Python file in repository", path))
		}
		return nil
	})
	if err != nil {
		violations = append(violations, fmt.Sprintf("walk %s: %v", root, err))
	}
	return violations
}

func TestZeroPythonInRepo(t *testing.T) {
	root, err := repoRoot()
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	for _, violation := range checkZeroPythonInRepo(root) {
		t.Error(violation)
	}
}

func TestArchitectureGuardSelfTest(t *testing.T) {
	t.Run("zero Python in repository", func(t *testing.T) {
		root := t.TempDir()
		blocked := []string{"app/check.py", "core/check.py", "engines/check.py", "root.py", "scripts/check.py", "upper.PY", "web/check.py"}
		skipped := []string{".git", ".local", ".cache", "build", "vendor", "node_modules", "docs/process"}
		paths := append([]string(nil), blocked...)
		for _, dir := range skipped {
			paths = append(paths, dir+"/check.py")
		}
		for _, rel := range paths {
			file := filepath.Join(root, rel)
			if err := os.MkdirAll(filepath.Dir(file), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, nil, 0644); err != nil {
				t.Fatal(err)
			}
		}
		got := checkZeroPythonInRepo(root)
		if len(got) != len(blocked) {
			t.Fatalf("got %d violations, want %d: %v", len(got), len(blocked), got)
		}
		for i, rel := range blocked {
			if want := filepath.Join(root, rel) + ":"; !strings.HasPrefix(got[i], want) {
				t.Errorf("got %q, want prefix %q", got[i], want)
			}
		}
	})
	const module = architectureModule
	const native = module + "/core/engine/native"
	for _, tc := range []struct {
		file, imported string
		blocked        bool
	}{
		{"tools/devtool/main.go", "fmt", false},
		{"tools/devtool/main.go", module + "/tools/devtool/release", false},
		{"tools/devtool/main.go", module + "/core/domain", true},
		{"tools/devtool/release/build_release.go", module + "/kit/daemon", true},
		{"tools/devtool/main.go", "golang.org/x/sys/unix", true},
		{"cmd/memlane/main.go", module + "/tools/devtool", true},
		{"core/gateway/server.go", module + "/tools/devtool/release", true},
		{"kit/example/file.go", module, true},
		{"kit/example/file.go", module + "/core", true},
		{"kit/example/file.go", module + "/core/domain", true},
		{"kit/example/file.go", module + "/app", true},
		{"kit/example/file.go", module + "/app/shell", true},
		{"kit/example/file.go", module + "/internal", true},
		{"kit/example/file.go", module + "/internal/bootstrap", true},
		{"kit/example/file.go", module + "/kit/ui", false},
		{"kit/example/file.go", module + "/coreutils", false},
		{"kit/example/file.go", module + "-other/core", false},
		{"core/domain/file.go", module + "/app", true},
		{"core/domain/file.go", module + "/app/shell", true},
		{"core/domain/file.go", module + "/kit/ui", true},
		{"core/domain/file.go", module + "/kit/ui/theme", true},
		{"core/domain/file.go", module + "/kit/uikit", false},
		{"core/gateway/file.go", native, true},
		{"core/gateway/file_test.go", native + "/internal/example", true},
		{"core/domain/file.go", native, true},
		{"app/app.go", native, true},
		{"core/engine/other/adapter.go", native, true},
		{"core/engine/native/completer.go", module + "/core/gateway/completion", true},
		{"core/engine/native/store.go", module + "/kit/agents", true},
		{"core/engine/native/store.go", module + "/internal/bootstrap", true},
		{"core/engine/native/store.go", module + "/core/engine/other", true},
		{"core/engine/native/store.go", module, true},
		{"core/engine/native/store.go", module + "/core/domain", true},
		{"core/engine/native/store.go", module + "/core/engine/native/sub", false},
		{"cmd/memlane/daemon.go", module + "/core/engine/native", false},
		{"core/engine/native/store.go", module + "/app/shell", true},
		{"core/engine/native/store.go", module + "/kit/ui", true},
		{"core/engine/native/store.go", module + "/core/engine", false},
		{"cmd/memlane/daemon.go", native, false},
		{"cmd/memlane/daemon.go", module + "/core/engine/cognee", true},
		{"core/engine/factory.go", module + "/core/engine/cognee", true},
		{"core/domain/file.go", module + "/core/engine/cognee", true},
		{"app/shell/contracts.go", module + "/app/settings", true},
		{"app/shell/contracts.go", module + "/app/api", true},
		{"app/shell/contracts.go", module + "/app", true},
		{"app/api/client.go", module + "/core/domain", true},
		{"app/api/client.go", module + "/kit/ui", true},
		{"app/api/client.go", module + "/app/shell", true},
		{"app/api/client.go", module + "/internal/controlplane", false},
		{"app/overview/controller.go", module + "/app/reading", true},
		{"app/reading/common_test.go", module + "/app/search", true},
		{"app/search/controller.go", module + "/app/graph", true},
		{"app/graph/controller.go", module + "/app/settings", true},
		{"app/overview/controller.go", module + "/app", true},
		{"app/settings/controller.go", module + "/app", true},
		{"app/reading/nested/file.go", module + "/app/search/nested", true},
		{"app/graph/controller.go", module + "/app/shell", false},
		{"app/overview/controller.go", module + "/app/api", false},
		{"app/app.go", module + "/app/settings", false},
		{"app/app.go", module + "/app/overview", false},
		{"app/app.go", module + "/app/graph", false},
		{"app/settings/controller.go", module, true},
		{"app/settings/controller.go", module + "/app/overview", true},
		{"app/settings/controller.go", module + "/app/reading", true},
		{"app/settings/controller.go", module + "/app/search", true},
		{"app/settings/controller.go", module + "/app/graph", true},
		{"app/settings/controller.go", module + "/app/shell", false},
		{"app/settings/controller.go", module + "/kit/ui", false},
		{"app/settings/controller_test.go", "net/http/httptest", false},
		{"app/settings/controller.go", "github.com/egoist/mygo/ui/markdown", false},
		{"app/settings/controller.go", "github.com/egoist/mygo/cli", true},
		{"core/engine/capabilities.go", module + "/core/domain", true},
		{"core/engine/other/projector.go", module + "/core/domain", true},
		{"core/engine/native/projector_test.go", module + "/core/domain", true},
	} {
		t.Run(tc.file+"/"+tc.imported, func(t *testing.T) {
			src := fmt.Appendf(nil, "package example\nimport (\n alias %q // trailing comment\n)\n", tc.imported)
			if got := checkGoFileArchitecture(tc.file, src); (len(got) > 0) != tc.blocked {
				t.Errorf("blocked = %t, want %t, violations = %v", len(got) > 0, tc.blocked, got)
			}
		})
	}
	for _, tc := range []struct {
		name, file, body string
		blocked          bool
	}{
		{"assignment", "kit/data/db.go", `var _ = "journal_mode=WAL"`, true},
		{"raw literal", "core/domain/db.go", "var _ = `PRAGMA Journal_Mode = 'WaL';`", true},
		{"parenthesized", "app/db.go", `var _ = "journal_mode( \"WAL\" )"`, true},
		{"escaped literal", "internal/db.go", `var _ = "journal_mode=\x57AL"`, true},
		{"comment limit", "cmd/main.go", "var _ = \"journal_mode=WAL\" // journal_size_limit", true},
		{"size limit prefix", "cmd/main.go", `var _, _ = "journal_mode=WAL", "journal_size_limited"`, true},
		{"reference only", "cmd/main.go", `var _ = "journal_mode=WAL"; var _ = OpenPrivateSQLite`, true},
		{"opener name in string", "cmd/main.go", `var _, _ = "journal_mode=WAL", "OpenSQLite"`, true},
		{"different opener", "cmd/main.go", `func f() { differentOpenSQLite("journal_mode=WAL") }`, true},
		{"size limit", "core/domain/db.go", `var _, _ = "journal_mode=WAL", "PRAGMA JOURNAL_SIZE_LIMIT=4194304"`, false},
		{"direct opener", "core/domain/db.go", `func f() { OpenPrivateSQLite("journal_mode=WAL") }`, false},
		{"selector opener", "core/domain/db.go", `func f() { domain.OpenSQLite("journal_mode(WAL)") }`, false},
		{"other mode", "core/domain/db.go", `var _ = "journal_mode=walrus"`, false},
		{"WAL comment", "core/domain/db.go", `// journal_mode=WAL`, false},
		{"Go test file", "core/domain/db_test.go", `var _ = "journal_mode=WAL"`, false},
		{"outside Tier A", "root.go", `var _ = "journal_mode=WAL"`, false},
	} {
		t.Run("WAL/"+tc.name, func(t *testing.T) {
			src := []byte("package example\n" + tc.body + "\n")
			if got := checkGoFileSQLiteWAL(tc.file, src); (len(got) > 0) != tc.blocked {
				t.Errorf("blocked = %t, want %t, violations = %v", len(got) > 0, tc.blocked, got)
			}
		})
	}
}
