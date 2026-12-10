package main

import (
	"crypto/sha256"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func devtoolGit(t *testing.T, root string, args ...string) string {
	t.Helper()
	output := result(gitOutput(root, args...)).must(t)
	return output
}

func devtoolRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	putFiles(t, root, files)
	commitFixtures(t, root)
	return root
}

func commitFixtures(t *testing.T, root string) {
	t.Helper()
	devtoolGit(t, root, "init", "-q")
	devtoolGit(t, root, "add", ".")
	devtoolGit(t, root, "-c", "user.name=Devtool Test", "-c", "user.email=devtool@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "commit", "-qm", "baseline", "--allow-empty")
}

func guardForTest(t *testing.T, root string, opts guardOptions) guardReport {
	t.Helper()
	report := result(diffGuard(root, opts)).must(t)
	return report
}

func guardHasBlock(report guardReport, code, rel string, line int) bool {
	return slices.ContainsFunc(report.Blocks, func(b guardBlock) bool { return b.Code == code && b.Path == rel && (line == 0 || b.Line == line) })
}

func guardHasAudit(report guardReport, kind, rel string, line int) bool {
	return slices.ContainsFunc(report.Audits, func(a guardAudit) bool { return a.Kind == kind && a.Path == rel && (line == 0 || a.Line == line) })
}

func allGuardLines(source string) map[int]bool {
	lines := map[int]bool{}
	for i := range strings.Count(source, "\n") + 1 {
		lines[i+1] = true
	}
	return lines
}

func TestDiffGuardTierAClassification(t *testing.T) {
	for _, paths := range []struct {
		want  bool
		items string
	}{
		{true, "kit/ui/a.go app/a.go core/a.go cmd/a.go internal/a.go tools/devtool/a.go tools/devtool/release/a.go"},
		{false, "tools/devtool/a_test.go core/a_test.go docs/a.go scripts/mod.py arch_guard_test.go runtime_assets.go tools/other/a.go"},
	} {
		for _, path := range strings.Fields(paths.items) {
			expect(t, isTierAProduction(path) == paths.want, "%s: Tier A should be %t", path, paths.want)
		}
	}
}

func TestDiffGuardGoErrorsCommentsAndAudits(t *testing.T) {
	const rel = "internal/demo/sample.go"
	source := `package demo
import "time"
func run() error {
    _ = "TODO inside string is ok"
    _ = "memlane:allow-guard(string is not a waiver)"
    // WORKAROUND: quick patch
    if err != nil {}
    if err != nil {
      /* comment-only body */
    }
    if err != nil { return nil }
    for { if err != nil { continue }; if err != nil { break } }
    time.Sleep(time.Second)
    // memlane:allow-guard(documented)
    if err != nil {}
    if err != nil {} // memlane:allow-guard(another reason)
    // memlane:allow-guard()
    return nil
}
`
	var report guardReport
	report.analyzeGo(rel, source, "", allGuardLines(source), false)
	for code, lines := range map[string][]int{"DG003": {6, 17}, "DG002": {7, 8}} {
		for _, line := range lines {
			expect(t, guardHasBlock(report, code, rel, line), "missing %s on %d: %+v", code, line, report.Blocks)
		}
	}
	require(t, len(report.Blocks) == 4, "unexpected blocks %+v", report.Blocks)
	for kind, lines := range map[string][]int{"new_import": {2}, "go_err_swallow_candidate": {11, 12}, "fallback_or_sleep": {13}, "allow_guard": {14, 16}} {
		for _, line := range lines {
			expect(t, guardHasAudit(report, kind, rel, line), "missing %s on %d: %+v", kind, line, report.Audits)
		}
	}
}

func TestDiffGuardGoImportBoundaries(t *testing.T) {
	root := memlaneModule
	cognee := root + "/core/engine/cognee"
	for _, tc := range []struct {
		rel     string
		blocked bool
		imports []string
	}{
		{"tools/devtool/main.go", true, []string{"golang.org/x/sys/unix", "C", root, root + "/core"}},
		{"tools/devtool/release/build_release.go", true, []string{"github.com/pkg/errors", root + "/kit/daemon"}},
		{"tools/devtool/site/prepare_release_site.go", false, []string{"crypto/sha256"}},
		{"kit/sample.go", true, []string{root, root + "/core", root + "/core/domain", root + "/app", root + "/app/shell", root + "/internal", root + "/internal/setup", cognee}},
		{"kit/sample.go", false, []string{root + "/kit/ui", root + "/coreutils", root + "-other/core"}},
		{"core/domain/sample.go", true, []string{root + "/app", root + "/app/shell", root + "/kit/ui", root + "/kit/ui/theme", cognee}},
		{"core/domain/sample.go", false, []string{root + "/kit/uikit", root + "/kit/agents"}},
		{"core/gateway/sample.go", true, []string{cognee + "/client"}},
		{"core/engine/other/sample.go", true, []string{cognee}},
		{"core/engine/cognee_extra/sample.go", true, []string{cognee}},
		{"app/sample.go", true, []string{cognee, root + "/tools/devtool"}},
		{"app/api/client.go", true, []string{root + "/core/domain", root + "/kit/ui", root + "/app/shell"}},
		{"app/api/client.go", false, []string{root + "/internal/controlplane", root + "/core/wire"}},
		{"core/wire/types.go", false, []string{"encoding/json"}},
		{"core/wire/types.go", true, []string{root + "/core/domain", "github.com/egoist/mygo", "C"}},
		{"kit/sample.go", true, []string{root + "/core/wire"}},
		{"core/engine/native/store.go", true, []string{root + "/core/wire"}},
		{"internal/sample.go", true, []string{cognee}},
		{"internal/sample.go", false, []string{cognee + "tools"}},
		{"core/engine/cognee/sample.go", true, []string{cognee + "/client", cognee}},
		{"core/engine/cognee/client/sample.go", true, []string{cognee}},
		{"core/engine/factory.go", true, []string{cognee}},
		{"cmd/memlane/main.go", true, []string{cognee + "/client", cognee}},
		{"cmd/memlane/daemon.go", false, []string{root + "/core/engine/native"}},
		{"core/engine/native/store.go", false, []string{root + "/core/engine", root + "/core/engine/native/sub"}},
		{"core/gateway/files.go", true, []string{root + "/core/engine/native"}},
		{"core/engine/native/completer.go", true, []string{root + "/core/gateway/completion"}},
		{"core/engine/native/store.go", true, []string{root + "/kit/agents", root + "/internal/bootstrap", root + "/core/engine/other", root, root + "/core/domain"}},
		{"app/sample.go", false, []string{root + "/core/domain"}},
		{"kit/sample_test.go", false, []string{root + "/core/domain"}},
		{"tools/devtool/main.go", false, []string{root + "/tools/devtool/release", "os/exec"}},
		{"runtime_assets.go", true, []string{root + "/tools/devtool/release"}},
		{"tools/sample.go", true, []string{cognee}},
		{"core/engine/factory.go", false, []string{root + "/core/engine/native/sub"}},
		{"core/engine/sub/sample.go", true, []string{root + "/core/engine/native/sub"}},
	} {
		for _, imported := range tc.imports {
			t.Run(tc.rel+"/"+imported, func(t *testing.T) {
				for _, syntax := range []struct {
					format string
					line   int
				}{
					{"import %q", 2}, {"import alias %q // trailing comment", 2},
					{"import (\n . %q // trailing comment\n)", 3}, {"import (\n _ /* alias comment */ %q\n)", 3},
				} {
					source := "package sample\n" + fmt.Sprintf(syntax.format, imported) + "\n"
					var report guardReport
					report.analyzeGo(tc.rel, source, "", map[int]bool{syntax.line: true}, false)
					require(t, !(len(report.Blocks) > 1 || guardHasBlock(report, "DG006", tc.rel, syntax.line) != tc.blocked), "%s: blocks %+v, want blocked=%t", source, report.Blocks, tc.blocked)
					require(t, !(len(report.Audits) != 1 || !guardHasAudit(report, "new_import", tc.rel, syntax.line)), "%s: audits %+v", source, report.Audits)
				}
			})
		}
	}
}

func TestDiffGuardImportParsingAndAddedLines(t *testing.T) {
	const rel = "kit/sample.go"
	source := "package sample\n" +
		"// import \"ignored\"\n" +
		"/*\nimport \"ignored\"\n*/\n" +
		"import (alias /* interleaved */ \"fmt\"; _ \"time\")\n" +
		"import `net/http`\n" +
		"import \"github.com/zwhu/memlane/\\x63ore\" // memlane:allow-guard(reviewed)\n" +
		"func run() { _ = `\nimport \"github.com/zwhu/memlane/internal\"\n` }\n"
	var report guardReport
	report.analyzeGo(rel, source, "", allGuardLines(source), false)
	require(t, !(len(report.Blocks) != 1 || !guardHasBlock(report, "DG006", rel, 8)), "blocks %+v", report.Blocks)
	lines := slices.Collect(guardAuditLines(report, "new_import"))
	require(t, slices.Equal(lines, []int{6, 6, 7, 8}) && guardHasAudit(report, "allow_guard", rel, 8), "audits %+v", report.Audits)
	report = guardReport{}
	report.analyzeGo(rel, source, "", map[int]bool{7: true}, false)
	require(t, !(len(report.Blocks) != 0 || len(report.Audits) != 1), "unchanged import affected: %+v", report)
}

func TestDiffGuardPythonFreezeAndScope(t *testing.T) {
	root := devtoolRepo(t, map[string]string{"scripts/mod.py": "pass\n"})
	paths := []string{
		"app/new.py", "cmd/new.py", "core/new.py", "engine/new.py", "engines/new.py",
		"internal/new.py", "kit/new.py", "new.py", "scripts/test_mod.py", "web/new.py", "scripts/diff_guard.py",
		"scripts/hack.PY", "Mixed.Py",
	}
	for _, rel := range paths {
		writeTestFile(t, root, rel, "pass\n")
	}
	for _, opts := range []guardOptions{
		{},
		{AllowNewPy: []string{"*"}},
		{AllowNewPy: []string{"app/", "scripts/*.py", "web/", "cmd/new.py", "core/*"}},
	} {
		report := guardForTest(t, root, opts)
		require(t, len(report.Blocks) == len(paths), "allow-new-py %v: blocks %+v", opts.AllowNewPy, report.Blocks)
		for _, rel := range paths {
			expect(t, guardHasBlock(report, "DG005", rel, 1) || guardHasAudit(report, "approved_new_py", rel, 1), "allow-new-py %v: expected DG005 for %s", opts.AllowNewPy, rel)
		}
	}
	report := guardForTest(t, root, guardOptions{Lock: []string{"scripts/test_mod.py", "web/"}, Allow: []string{"scripts/", "kit/*.py"}})
	for _, rel := range []string{"scripts/test_mod.py", "web/new.py", "new.py"} {
		expect(t, guardHasBlock(report, "DG004", rel, 1), "scope block missing: %s", rel)
	}
	for _, rel := range []string{"kit/new.py", "scripts/diff_guard.py"} {
		expect(t, !guardHasBlock(report, "DG004", rel, 1), "scope rejected: %s", rel)
	}
}

func TestDiffGuardGitWorktreeAndIndex(t *testing.T) {
	const changed = "core/sample space.go"
	const gone = "notes/deleted.md"
	const newFile = "internal/untracked space.go"
	root := devtoolRepo(t, map[string]string{
		changed: "package sample\nfunc f() { if err != nil {} }\n",
		gone:    "Baseline\n",
	})
	writeTestFile(t, root, changed, "package sample\nfunc f() { if err != nil {} }\nfunc g() {}\n")
	devtoolGit(t, root, "add", changed)
	writeTestFile(t, root, changed, "package sample\nfunc f() { if err != nil {} }\nfunc g() { if err != nil {} }\n")
	writeTestFile(t, root, newFile, "package sample\n// FIXME: revise\n")
	must(t, os.Remove(filepath.Join(root, gone)))
	work := guardForTest(t, root, guardOptions{BaseRef: "HEAD"})
	if !slices.Equal(work.ChangedFiles, []string{changed, newFile, gone}) || !guardHasBlock(work, "DG002", changed, 3) ||
		guardHasBlock(work, "DG002", changed, 2) || !guardHasBlock(work, "DG003", newFile, 2) {
		t.Fatalf("worktree %+v", work)
	}
	index := guardForTest(t, root, guardOptions{Staged: true})
	require(t, !(!index.OK || !slices.Equal(index.ChangedFiles, []string{changed}) || !slices.Equal(index.ScannedTierAFiles, []string{changed})), "index %+v", index)
	index = guardForTest(t, root, guardOptions{Staged: true, Lock: []string{changed}})
	require(t, guardHasBlock(index, "DG004", changed, 1), "locked index %+v", index)
}

func TestDiffGuardProtectedPaths(t *testing.T) {
	for _, rel := range []string{"core/hooks/contract_test.go", "core/hooks/antigravity_contract_test.go", "core/engine/cognee/contract_test.go", "core/gateway/contract_regression_test.go", "core/gateway/acl_contract_regression_test.go", "app/gateway_wire_parity_test.go", "core/hooks/testdata/host/config.json"} {
		expect(t, isProtectedContractPath(rel), "unprotected %s", rel)
	}
	for _, rel := range []string{"core/hooks/adapter_test.go", "core/gateway/hooks_inbox_test.go", "app/shell/layout_test.go", "core/hooks/contract.go"} {
		expect(t, !isProtectedContractPath(rel), "protected %s", rel)
	}
}

func TestDiffGuardContractDeletionsAndRename(t *testing.T) {
	const retired = "core/engine/cognee/contract_test.go"
	const contract = "core/hooks/contract_test.go"
	const fixture = "core/hooks/testdata/host/config.json"
	const moved = "core/hooks/ordinary_test.go"
	root := devtoolRepo(t, map[string]string{retired: "package cognee\n", contract: "package hooks\n", fixture: "{}"})
	devtoolGit(t, root, "rm", retired, fixture)
	devtoolGit(t, root, "mv", contract, moved)
	for _, staged := range []bool{false, true} {
		report := guardForTest(t, root, guardOptions{Staged: staged})
		if !guardHasAudit(report, "retired_contract_deleted", retired, 1) || !guardHasBlock(report, "DG007", contract, 1) ||
			!guardHasBlock(report, "DG007", fixture, 1) || len(report.Blocks) != 2 {
			t.Fatalf("staged %t: %+v", staged, report)
		}
		report = guardForTest(t, root, guardOptions{Staged: staged, AllowContract: []string{"*"}})
		require(t, !(!report.OK || !guardHasAudit(report, "approved_contract_change", contract, 1) || !guardHasAudit(report, "approved_contract_change", fixture, 1)), "waived staged %t: %+v", staged, report)
	}
}

func TestDiffGuardContractSkipsTagsAndRemovedTests(t *testing.T) {
	const rel = "core/gateway/acl_contract_regression_test.go"
	baseline := "package gateway\nimport \"testing\"\nfunc TestA(t *testing.T) {}\nfunc TestB(t *testing.T) {}\n"
	root := devtoolRepo(t, map[string]string{rel: baseline})
	clean := baseline + "var sample = `\n//go:build never\n// +build never\nt.SkipNow()\n`\n"
	writeTestFile(t, root, rel, clean)
	requireGuardOK(t, root)
	changed := `//go:build never
// +build never

package gateway
import "testing"
func TestA(t *testing.T) {
 t.Skip("disabled")
 t.Skipf("disabled")
 // memlane:allow-guard(platform constraint)
 t.SkipNow()
}
`
	writeTestFile(t, root, rel, changed)
	devtoolGit(t, root, "add", rel)
	writeTestFile(t, root, rel, clean)
	requireGuardOK(t, root)
	report := guardForTest(t, root, guardOptions{Staged: true})
	for _, line := range []int{1, 2, 4, 7, 8} {
		expect(t, guardHasBlock(report, "DG007", rel, line), "missing block on line %d: %+v", line, report.Blocks)
	}
	require(t, !(len(report.Blocks) != 5 || !guardHasAudit(report, "contract_skip_exempted", rel, 10)), "report %+v", report)
	report = guardForTest(t, root, guardOptions{Staged: true, AllowContract: []string{rel}})
	count := slices.Collect(guardAuditLines(report, "approved_contract_change"))
	require(t, report.OK && len(count) == 6, "waived report %+v", report)
}

func requireGuardOK(t *testing.T, root string) {
	t.Helper()
	report := guardForTest(t, root, guardOptions{})
	require(t, report.OK, "worktree blocks: %+v", report.Blocks)
}

func guardAuditLines(report guardReport, kind string) iter.Seq[int] {
	return func(yield func(int) bool) {
		for _, a := range report.Audits {
			if a.Kind == kind && !yield(a.Line) {
				return
			}
		}
	}
}

func TestDiffGuardManagedHostAssetLegacyDigest(t *testing.T) {
	for _, tc := range []struct {
		name     string
		assetRel string
		regRel   string
	}{
		{"pi index", "core/hooks/assets/pi/index.ts", "core/hooks/pi.go"},
		{"recall skill", "core/hooks/assets/skills/memlane-recall/SKILL.md", "core/hooks/install_skill.go"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const oldAsset = "old official managed asset\n"
			const newAsset = "new official managed asset\n"
			oldSHA := fmt.Sprintf("%x", sha256.Sum256([]byte(oldAsset)))
			root := devtoolRepo(t, map[string]string{
				tc.assetRel: oldAsset,
				tc.regRel:   "package hooks\nvar digests = []string{}\n",
			})

			writeTestFile(t, root, tc.assetRel, newAsset)
			report := guardForTest(t, root, guardOptions{})
			require(t, !report.OK && guardHasBlock(report, "DG008", tc.assetRel, 1), "missing DG008 block: %+v", report.Blocks)

			writeTestFile(t, root, tc.regRel, fmt.Sprintf("package hooks\nvar digests = []string{%q}\n", oldSHA))
			requireGuardOK(t, root)

			devtoolGit(t, root, "add", tc.assetRel)
			stagedMissing := guardForTest(t, root, guardOptions{Staged: true})
			require(t, !stagedMissing.OK && guardHasBlock(stagedMissing, "DG008", tc.assetRel, 1), "missing staged DG008 block: %+v", stagedMissing.Blocks)

			devtoolGit(t, root, "add", tc.regRel)
			stagedOK := guardForTest(t, root, guardOptions{Staged: true})
			require(t, stagedOK.OK, "expected staged DG008 pass: %+v", stagedOK.Blocks)
		})
	}
}
