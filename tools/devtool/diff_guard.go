package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/scanner"
	"go/token"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

type guardBlock struct {
	Code    string `json:"code"`
	Path    string `json:"path"`
	Line    int    `json:"line"`
	Message string `json:"message"`
}

type guardAudit struct {
	Kind    string `json:"kind"`
	Path    string `json:"path"`
	Line    int    `json:"line"`
	Message string `json:"message"`
}

type guardReport struct {
	OK                bool         `json:"ok"`
	Mode              string       `json:"mode"`
	BaseRef           string       `json:"base_ref"`
	ChangedFiles      []string     `json:"changed_files"`
	ScannedTierAFiles []string     `json:"scanned_tier_a_files"`
	Blocks            []guardBlock `json:"blocks"`
	Audits            []guardAudit `json:"audits"`
}

type guardOptions struct {
	Staged                                 bool
	BaseRef                                string
	Lock, Allow, AllowNewPy, AllowContract []string
}

func hasPathPrefix(rel string, prefixes ...string) bool {
	for _, prefix := range prefixes {
		if strings.HasPrefix(rel, prefix) {
			return true
		}
	}
	return false
}

func isTierAProduction(rel string) bool {
	return strings.HasSuffix(rel, ".go") && !strings.HasSuffix(rel, "_test.go") &&
		hasPathPrefix(rel, "kit/", "core/", "app/", "cmd/", "internal/", "tools/devtool/")
}

func isProtectedContractPath(rel string) bool {
	name := path.Base(rel)
	return rel == "app/gateway_wire_parity_test.go" || strings.HasPrefix(rel, "core/hooks/testdata/") ||
		name == "contract_test.go" || name == "contract_regression_test.go" ||
		strings.HasSuffix(name, "_contract_test.go") || strings.HasSuffix(name, "_contract_regression_test.go")
}

func gitOutput(root string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = root
	output, err := cmd.Output()
	if failure, ok := err.(*exec.ExitError); ok {
		err = fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(failure.Stderr)))
	}
	return string(output), err
}

func gitComparison(root string, staged bool, ref string) ([]string, error) {
	if staged {
		return []string{"--cached"}, nil
	}
	if ref == "" {
		ref = "HEAD"
		if _, err := gitOutput(root, "rev-parse", "--verify", "HEAD"); err != nil {
			if _, symbolicErr := gitOutput(root, "symbolic-ref", "-q", "HEAD"); symbolicErr != nil {
				return nil, err
			}
			tree, treeErr := gitOutput(root, "hash-object", "-t", "tree", "--stdin")
			if treeErr != nil {
				return nil, treeErr
			}
			ref = strings.TrimSpace(tree)
		}
	}
	resolved, err := gitOutput(root, "rev-parse", "--verify", "--end-of-options", ref+"^{tree}")
	if err != nil {
		return nil, err
	}
	return []string{strings.TrimSpace(resolved)}, nil
}

func collectGitChanges(root string, staged bool, baseRef string) (map[string]string, error) {
	comparison, err := gitComparison(root, staged, baseRef)
	if err != nil {
		return nil, err
	}
	args := append([]string{"diff", "--name-status", "--no-renames", "-z"}, comparison...)
	raw, err := gitOutput(root, append(args, "--")...)
	if err != nil {
		return nil, err
	}
	changes := make(map[string]string)
	if raw != "" {
		fields := strings.Split(strings.TrimSuffix(raw, "\x00"), "\x00")
		if len(fields)%2 != 0 {
			return nil, fmt.Errorf("invalid git name-status output")
		}
		for i := 0; i < len(fields); i += 2 {
			changes[fields[i+1]] = fields[i]
		}
	}
	if !staged {
		raw, err = gitOutput(root, "ls-files", "--others", "--exclude-standard", "-z")
		if err != nil {
			return nil, err
		}
		for rel := range strings.SplitSeq(raw, "\x00") {
			if rel != "" {
				changes[rel] = "A"
			}
		}
	}
	return changes, nil
}

var addedHunk = regexp.MustCompile(`(?m)^@@ -\d+(?:,\d+)? \+(\d+)(?:,(\d+))? @@`)

func addedGoLines(root, rel, source string, newFile bool, comparison []string) (map[int]bool, error) {
	lines := make(map[int]bool)
	if newFile {
		for i := 1; i <= strings.Count(source, "\n")+1; i++ {
			lines[i] = true
		}
		return lines, nil
	}
	args := append([]string{"--literal-pathspecs", "diff", "--no-renames", "--no-color", "--no-ext-diff", "--no-textconv", "--unified=0", "--inter-hunk-context=0"}, comparison...)
	diff, err := gitOutput(root, append(args, "--", rel)...)
	if err != nil {
		return nil, err
	}
	for _, m := range addedHunk.FindAllStringSubmatch(diff, -1) {
		first, _ := strconv.Atoi(m[1])
		count := 1
		if m[2] != "" {
			count, _ = strconv.Atoi(m[2])
		}
		for i := range count {
			lines[first+i] = true
		}
	}
	return lines, nil
}

func matchesGuardPattern(rel, pattern string, acrossDirectories bool) bool {
	pattern = strings.TrimSpace(strings.ReplaceAll(pattern, "\\", "/"))
	for strings.HasPrefix(pattern, "./") {
		pattern = strings.TrimPrefix(pattern, "./")
	}
	if rel == pattern || (strings.HasSuffix(pattern, "/") && strings.HasPrefix(rel, pattern)) {
		return true
	}
	if acrossDirectories {
		// Waiver globs treat slashes like other characters. A Git path cannot contain NUL.
		pattern = strings.ReplaceAll(pattern, "/", "\x00")
		rel = strings.ReplaceAll(rel, "/", "\x00")
	}
	matched, _ := path.Match(pattern, rel)
	return matched
}

func matchesGuardPatterns(rel string, patterns []string, acrossDirectories bool) bool {
	return slices.ContainsFunc(patterns, func(pattern string) bool { return matchesGuardPattern(rel, pattern, acrossDirectories) })
}

const memlaneModule = "github.com/zwhu/memlane"

func devtoolImportAllowed(imported string) bool {
	const devtool = memlaneModule + "/tools/devtool"
	if imported == devtool || strings.HasPrefix(imported, devtool+"/") {
		return true
	}
	if imported == "" || imported == "C" || strings.Contains(strings.SplitN(imported, "/", 2)[0], ".") {
		return false
	}
	pkg, err := build.Default.Import(imported, "", build.FindOnly)
	return err == nil && pkg.Goroot
}

func goImportBoundary(rel, imported string) string {
	inPackage := func(pkg string) bool {
		prefix := memlaneModule + "/" + pkg
		return imported == prefix || strings.HasPrefix(imported, prefix+"/")
	}
	local := imported == memlaneModule || strings.HasPrefix(imported, memlaneModule+"/")
	switch {
	case inPackage("core/engine/cognee"):
		return "Cognee 引擎已退役，禁止导入 " + imported
	case strings.HasPrefix(rel, "core/engine/native/") && local && imported != memlaneModule+"/core/engine" && !inPackage("core/engine/native"):
		return "core/engine/native 禁止导入 " + imported
	case inPackage("core/engine/native") && !hasPathPrefix(rel, "core/engine/native/", "cmd/") && path.Dir(rel) != "core/engine":
		return "只有原生引擎、引擎工厂和 cmd 可以导入 " + imported
	case strings.HasPrefix(rel, "core/engine/") && inPackage("core/domain"):
		return "core/engine 禁止导入 " + imported
	case strings.HasPrefix(rel, "kit/") && (imported == memlaneModule || inPackage("core") || inPackage("app") || inPackage("internal")):
		return "kit 禁止导入 " + imported
	case strings.HasPrefix(rel, "core/") && (inPackage("app") || inPackage("kit/ui")):
		return "core 禁止导入 " + imported
	case strings.HasPrefix(rel, "tools/devtool/") && !devtoolImportAllowed(imported):
		return "tools/devtool 仅允许导入 Go 标准库或 tools/devtool 内部包，禁止导入 " + imported
	case !strings.HasPrefix(rel, "tools/devtool/") && inPackage("tools/devtool"):
		return "只有 tools/devtool 可以导入 " + imported
	}
	return ""
}

var (
	guardWaiver      = regexp.MustCompile(`memlane:allow-guard\(([^)]*)\)`)
	temporaryComment = regexp.MustCompile(`(?i)\b(?:TODO|FIXME|HACK|XXX|WORKAROUND)\b|\btemp(?:orary)?\s+(?:fix|hack|patch|workaround|fallback|compat)\b|临时补丁|临时兜底|临时方案|临时绕过|先凑合`)
	fallbackAudit    = regexp.MustCompile(`(?i)(?:^|[^a-z])(?:fallback|workaround|compat|legacy)(?:[^a-z]|$)|\btime\.sleep\s*\(`)
	buildTag         = regexp.MustCompile(`^//(?:go:build\b|\s+\+build\b)`)
)

func (r *guardReport) block(code, rel string, line int, message string) {
	r.Blocks = append(r.Blocks, guardBlock{code, rel, line, message})
}
func (r *guardReport) audit(kind, rel string, line int, message string) {
	r.Audits = append(r.Audits, guardAudit{kind, rel, line, message})
}

func goTestFunctions(file *ast.File, positions *token.FileSet) map[string]int {
	tests := make(map[string]int)
	if file != nil {
		for _, decl := range file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && strings.HasPrefix(fn.Name.Name, "Test") {
				tests[fn.Name.Name] = positions.PositionFor(fn.Name.Pos(), false).Line
			}
		}
	}
	return tests
}

func swallowsGoError(stmt ast.Stmt) bool {
	switch stmt := stmt.(type) {
	case *ast.BranchStmt:
		return stmt.Tok == token.CONTINUE || stmt.Tok == token.BREAK
	case *ast.ReturnStmt:
		if len(stmt.Results) == 0 {
			return true
		}
		if len(stmt.Results) == 1 {
			switch result := stmt.Results[0].(type) {
			case *ast.Ident:
				return result.Name == "nil" || result.Name == "false"
			case *ast.BasicLit:
				return result.Value == "0" || result.Value == `""`
			}
		}
	}
	return false
}

func (r *guardReport) analyzeGo(rel, source, baseline string, added map[int]bool, contractWaived bool) {
	tier := isTierAProduction(rel)
	test := strings.HasSuffix(rel, "_test.go")
	contract := test && isProtectedContractPath(rel)
	lines := strings.Split(source, "\n")
	clean := strings.Split(stripGoComments(source), "\n")
	waivers := map[int]string{}
	if tier || contract {
		positions := token.NewFileSet()
		file := positions.AddFile(rel, -1, len(source))
		var lexer scanner.Scanner
		lexer.Init(file, []byte(source), nil, scanner.ScanComments)
		for pos, tok, literal := lexer.Scan(); tok != token.EOF; pos, tok, literal = lexer.Scan() {
			if tok != token.COMMENT {
				continue
			}
			line := file.Line(pos)
			changed := false
			for i, commentLine := range strings.Split(literal, "\n") {
				changed = changed || added[line+i]
				for _, match := range guardWaiver.FindAllStringSubmatch(commentLine, -1) {
					reason := strings.TrimSpace(match[1])
					if reason != "" {
						waivers[line+i] = reason
					}
					if tier && added[line+i] && reason == "" {
						r.block("DG003", rel, line+i, "memlane:allow-guard() 必须填写具体理由，禁止空白豁免")
					}
				}
			}
			waiver := guardWaiver.FindStringSubmatch(literal)
			if tier && changed {
				reason := ""
				if waiver != nil {
					reason = strings.TrimSpace(waiver[1])
				}
				if reason != "" {
					r.audit("allow_guard", rel, line, "豁免声明: "+reason)
				} else if waiver == nil && temporaryComment.MatchString(literal) {
					first, _, _ := strings.Cut(literal, "\n")
					r.block("DG003", rel, line, "新增生产代码包含临时补丁/TODO 注释: "+strings.TrimSpace(first))
				}
			}
			if contract && added[line] && buildTag.MatchString(literal) {
				if contractWaived {
					r.audit("approved_contract_change", rel, line, "已通过 --allow-contract 放行受保护契约测试中的构建标签 "+strings.TrimSpace(literal))
				} else {
					r.block("DG007", rel, line, "禁止在受保护的契约测试中新增 //go:build 或 // +build 条件编译标签屏蔽执行；如确属契约重构请经确认并通过 --allow-contract 放行")
				}
			}
		}
	}
	exemption := func(line int) string {
		if waivers[line] != "" {
			return waivers[line]
		}
		return waivers[line-1]
	}
	importsAt := map[int]bool{}
	{
		positions := token.NewFileSet()
		file, _ := parser.ParseFile(positions, rel, source, parser.ImportsOnly|parser.SkipObjectResolution)
		if file != nil {
			for _, spec := range file.Imports {
				line := positions.PositionFor(spec.Path.Pos(), false).Line
				if !added[line] {
					continue
				}
				imported, err := strconv.Unquote(spec.Path.Value)
				if err != nil {
					continue
				}
				importsAt[line] = true
				r.audit("new_import", rel, line, strings.TrimSpace(lines[line-1]))
				if !test {
					if message := goImportBoundary(rel, imported); message != "" {
						r.block("DG006", rel, line, message)
					}
				}
			}
		}
	}
	if !tier && !contract {
		return
	}
	positions := token.NewFileSet()
	file, _ := parser.ParseFile(positions, rel, source, parser.SkipObjectResolution)
	if file != nil {
		physicalLine := func(pos token.Pos) int { return positions.PositionFor(pos, false).Line }
		ast.Inspect(file, func(node ast.Node) bool {
			switch node := node.(type) {
			case *ast.IfStmt:
				line := physicalLine(node.If)
				if !tier || !added[line] {
					break
				}
				cond, ok := ast.Unparen(node.Cond).(*ast.BinaryExpr)
				if !ok || cond.Op != token.NEQ || !isGoIdent(cond.X, "err") || !isGoIdent(cond.Y, "nil") {
					break
				}
				switch len(node.Body.List) {
				case 0:
					if exemption(line) == "" {
						braces := "{}"
						if physicalLine(node.Body.Rbrace) != physicalLine(node.Body.Lbrace) {
							braces = "{ }"
						}
						r.block("DG002", rel, line, "新增空的 if err != nil "+braces+" 静默吞错；请返回错误、显式处理或写明 memlane:allow-guard(理由)")
					}
				case 1:
					if stmt := node.Body.List[0]; swallowsGoError(stmt) {
						from := positions.PositionFor(stmt.Pos(), false).Offset
						to := positions.PositionFor(stmt.End(), false).Offset
						r.audit("go_err_swallow_candidate", rel, line, "if err != nil { "+source[from:to]+" }")
					}
				}
			case *ast.CallExpr:
				if !contract {
					break
				}
				selector, ok := ast.Unparen(node.Fun).(*ast.SelectorExpr)
				if !ok || !isGoIdent(selector.X, "t") {
					break
				}
				name := selector.Sel.Name
				line := physicalLine(selector.Sel.Pos())
				if !added[line] || (name != "Skip" && name != "Skipf" && name != "SkipNow") {
					break
				}
				if contractWaived {
					r.audit("approved_contract_change", rel, line, "已通过 --allow-contract 放行受保护契约测试中的 "+name)
				} else if reason := exemption(line); reason != "" {
					r.audit("contract_skip_exempted", rel, line, fmt.Sprintf("受保护契约测试 %s 已豁免 (%s)", name, reason))
				} else {
					r.block("DG007", rel, line, "禁止在受保护的契约测试中新增 t."+name+"() 跳过断言；如确需豁免请通过 --allow-contract 或写明 memlane:allow-guard(理由)")
				}
			}
			return true
		})
	}
	if tier {
		for _, line := range slices.Sorted(maps.Keys(added)) {
			if line < 1 || line > len(clean) || importsAt[line] || !fallbackAudit.MatchString(clean[line-1]) {
				continue
			}
			detail := []rune(strings.TrimSpace(lines[line-1]))
			r.audit("fallback_or_sleep", rel, line, string(detail[:min(120, len(detail))]))
		}
	}
	if contract && baseline != "" {
		oldPositions := token.NewFileSet()
		oldFile, _ := parser.ParseFile(oldPositions, rel, baseline, parser.SkipObjectResolution)
		before, after := goTestFunctions(oldFile, oldPositions), goTestFunctions(file, positions)
		for _, name := range slices.Sorted(maps.Keys(before)) {
			if _, ok := after[name]; ok {
				continue
			}
			if contractWaived {
				r.audit("approved_contract_change", rel, before[name], "已通过 --allow-contract 放行移除契约测试函数 "+name)
			} else {
				r.block("DG007", rel, before[name], "禁止从受保护的契约测试中删除测试函数 "+name+"；如确属契约重构请经确认并通过 --allow-contract 放行")
			}
		}
	}
}

func isGoIdent(expr ast.Expr, name string) bool {
	id, ok := ast.Unparen(expr).(*ast.Ident)
	return ok && id.Name == name
}

func diffGuard(root string, opts guardOptions) (guardReport, error) {
	report := guardReport{Mode: "worktree", BaseRef: opts.BaseRef, ChangedFiles: []string{}, ScannedTierAFiles: []string{}, Blocks: []guardBlock{}, Audits: []guardAudit{}}
	if opts.Staged {
		report.Mode = "staged"
	}
	changes, err := collectGitChanges(root, opts.Staged, opts.BaseRef)
	if err != nil {
		return report, err
	}
	comparison, err := gitComparison(root, opts.Staged, opts.BaseRef)
	if err != nil {
		return report, err
	}
	report.ChangedFiles = append(report.ChangedFiles, slices.Sorted(maps.Keys(changes))...)
	for _, rel := range report.ChangedFiles {
		status := changes[rel]
		for _, pattern := range opts.Lock {
			if matchesGuardPattern(rel, pattern, false) {
				report.block("DG004", rel, 1, fmt.Sprintf("禁止修改已锁定的骨架/契约文件 (匹配 --lock %s)；若架子撑不住请停下来找主控改设计", pattern))
				break
			}
		}
		if len(opts.Allow) > 0 && !matchesGuardPatterns(rel, opts.Allow, false) {
			report.block("DG004", rel, 1, fmt.Sprintf("改动越界：文件不在允许范围 (--allow %s) 内", strings.Join(opts.Allow, ", ")))
		}
		if status == "A" && strings.EqualFold(filepath.Ext(rel), ".py") {
			report.block("DG005", rel, 1, "全仓已实现零 Python，禁止新增 .py 文件")
		}
		waived := matchesGuardPatterns(rel, opts.AllowContract, true)
		if status == "D" {
			switch {
			case rel == "core/engine/cognee/contract_test.go":
				report.audit("retired_contract_deleted", rel, 1, "已放行删除退役引擎的契约测试文件")
			case isProtectedContractPath(rel) && waived:
				report.audit("approved_contract_change", rel, 1, "已通过 --allow-contract 放行删除/移走受保护契约文件")
			case isProtectedContractPath(rel):
				report.block("DG007", rel, 1, "禁止删除或重命名移走受保护的契约测试/黄金夹具文件；如确属契约重构请经确认并通过 --allow-contract 放行")
			}
			continue
		}
		test := strings.HasSuffix(rel, "_test.go")
		contract := test && isProtectedContractPath(rel)
		if !strings.HasSuffix(rel, ".go") {
			continue
		}
		var source string
		if opts.Staged {
			source, err = gitOutput(root, "show", ":"+rel)
		} else {
			var data []byte
			data, err = os.ReadFile(filepath.Join(root, rel))
			source = string(data)
		}
		if err != nil {
			return report, err
		}
		added, err := addedGoLines(root, rel, source, status == "A", comparison)
		if err != nil {
			return report, err
		}
		if len(added) > 0 && isTierAProduction(rel) {
			report.ScannedTierAFiles = append(report.ScannedTierAFiles, rel)
		}
		baseline := ""
		if contract && status != "A" {
			ref := "HEAD"
			if !opts.Staged {
				ref = comparison[0]
			}
			baseline, err = gitOutput(root, "show", ref+":"+rel)
			if err != nil {
				return report, err
			}
		}
		if len(added) > 0 || baseline != "" {
			report.analyzeGo(rel, source, baseline, added, waived)
		}
	}
	report.OK = len(report.Blocks) == 0
	return report, nil
}

func runDiffGuard(args []string) int {
	var opts guardOptions
	flags := flag.NewFlagSet("diff-guard", flag.ContinueOnError)
	flags.BoolVar(&opts.Staged, "staged", false, "inspect the index")
	flags.StringVar(&opts.BaseRef, "base", "", "compare against REF")
	jsonOutput := flags.Bool("json", false, "print a JSON report")
	for _, option := range []struct {
		name   string
		target *[]string
	}{
		{"lock", &opts.Lock}, {"allow", &opts.Allow}, {"allow-new-py", &opts.AllowNewPy}, {"allow-contract", &opts.AllowContract},
	} {
		flags.Func(option.name, "path pattern", func(value string) error {
			if strings.TrimSpace(value) != "" {
				*option.target = append(*option.target, value)
			}
			return nil
		})
	}
	if err := flags.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	baseSet := false
	flags.Visit(func(f *flag.Flag) { baseSet = baseSet || f.Name == "base" })
	if flags.NArg() != 0 || (opts.Staged && baseSet) {
		fmt.Fprintln(os.Stderr, "diff-guard: unexpected arguments or mutually exclusive --staged and --base")
		return 2
	}
	root, err := repoRoot()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	report, err := diffGuard(root, opts)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if *jsonOutput {
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		if err := encoder.Encode(report); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	} else {
		out := os.Stdout
		if report.OK {
			fmt.Fprintf(out, "diff_guard passed: 已扫描 %d 个新增/改动 A 类生产文件，无阻断项\n", len(report.ScannedTierAFiles))
		} else {
			out = os.Stderr
			fmt.Fprintf(out, "diff_guard FAILED: %d 项阻断违规（只查本次新增 A 类生产代码 / 边界锁）\n", len(report.Blocks))
		}
		for _, item := range report.Blocks {
			fmt.Fprintf(out, "  %s:%d: %s %s\n", item.Path, item.Line, item.Code, item.Message)
		}
		for _, item := range report.Audits[:min(40, len(report.Audits))] {
			fmt.Fprintf(out, "  [%s] %s:%d -> %s\n", item.Kind, item.Path, item.Line, item.Message)
		}
		if len(report.Audits) > 40 {
			fmt.Fprintf(out, "  ... 另有 %d 项（使用 --json 查看完整清单）\n", len(report.Audits)-40)
		}
	}
	if !report.OK {
		return 1
	}
	return 0
}
