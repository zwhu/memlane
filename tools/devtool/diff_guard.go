package main

import (
	"cmp"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/scanner"
	"go/token"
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

type guardPattern struct {
	flag   string
	values *[]string
}

func (opts *guardOptions) guardPatterns() [4]guardPattern {
	return [4]guardPattern{
		{"--lock", &opts.Lock}, {"--allow", &opts.Allow},
		{"--allow-new-py", &opts.AllowNewPy}, {"--allow-contract", &opts.AllowContract},
	}
}

func hasPathPrefix(rel string, prefixes ...string) bool {
	return slices.ContainsFunc(prefixes, func(prefix string) bool { return strings.HasPrefix(rel, prefix) })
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

// managedHostAssetDigestRegistry maps embedded host assets that rely on legacy
// SHA-256 allowlists for safe in-place upgrades to the Go file storing those digests.
var managedHostAssetDigestRegistry = map[string]string{
	"core/hooks/assets/pi/index.ts":                     "core/hooks/pi.go",
	"core/hooks/assets/pi/tools.ts":                     "core/hooks/pi.go",
	"core/hooks/assets/pi/LICENSE.pi-cognee":            "core/hooks/pi.go",
	"core/hooks/assets/skills/memlane-recall/SKILL.md": "core/hooks/install_skill.go",
}

func checkManagedHostAssetLegacyDigest(root, rel, baselineRef string, staged bool) (string, string, bool, error) {
	registryRel, tracked := managedHostAssetDigestRegistry[rel]
	if !tracked {
		return "", "", true, nil
	}
	baseline, err := gitOutput(root, "show", baselineRef+":"+rel)
	if err != nil {
		return "", "", true, err
	}
	oldSHA := fmt.Sprintf("%x", sha256.Sum256([]byte(baseline)))
	var registrySource string
	if staged {
		registrySource, err = gitOutput(root, "show", ":"+registryRel)
	} else {
		var data []byte
		data, err = os.ReadFile(filepath.Join(root, registryRel))
		registrySource = string(data)
	}
	if err != nil {
		return oldSHA, registryRel, false, err
	}
	return oldSHA, registryRel, strings.Contains(registrySource, `"`+oldSHA+`"`), nil
}

func gitOutput(root string, args ...string) (string, error) {
	cmd := commandIn(root, "git", args...)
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
	tree, err := gitOutput(root, "rev-parse", "--verify", "--end-of-options", cmp.Or(ref, "HEAD")+"^{tree}")
	if ref == "" && err != nil {
		if _, headErr := gitOutput(root, "rev-parse", "--verify", "HEAD"); headErr != nil {
			if _, symbolicErr := gitOutput(root, "symbolic-ref", "-q", "HEAD"); symbolicErr == nil {
				tree, err = gitOutput(root, "hash-object", "-t", "tree", "--stdin")
			}
		}
	}
	return []string{strings.TrimSpace(tree)}, err
}

func collectGitChanges(root string, staged bool, baseRef string) (map[string]string, error) {
	changes, _, err := gitChanges(root, staged, baseRef)
	return changes, err
}

func gitChanges(root string, staged bool, baseRef string) (map[string]string, []string, error) {
	comparison, err := gitComparison(root, staged, baseRef)
	if err != nil {
		return nil, nil, err
	}
	args := append([]string{"diff", "--name-status", "--no-renames", "-z"}, comparison...)
	raw, err := gitOutput(root, append(args, "--")...)
	if err != nil {
		return nil, nil, err
	}
	changes := make(map[string]string)
	for raw != "" {
		status, rest, _ := strings.Cut(raw, "\x00")
		rel, rest, ok := strings.Cut(rest, "\x00")
		if !ok {
			return nil, nil, fmt.Errorf("invalid git name-status output")
		}
		changes[rel], raw = status, rest
	}
	if !staged {
		raw, err = gitOutput(root, "ls-files", "--others", "--exclude-standard", "-z")
		if err != nil {
			return nil, nil, err
		}
		for rel := range strings.SplitSeq(raw, "\x00") {
			if rel != "" {
				changes[rel] = "A"
			}
		}
	}
	return changes, comparison, nil
}

var addedHunk = regexp.MustCompile(`(?m)^@@ -\d+(?:,\d+)? \+(\d+)(?:,(\d+))? @@`)

func addedGoLines(root, rel, source string, newFile bool, comparison []string) (map[int]bool, error) {
	lines := make(map[int]bool)
	if newFile {
		for i := range strings.Count(source, "\n") + 1 {
			lines[i+1] = true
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
		count, _ := strconv.Atoi(cmp.Or(m[2], "1"))
		for i := range count {
			lines[first+i] = true
		}
	}
	return lines, nil
}

func matchesGuardPattern(rel, pattern string, acrossDirectories bool) bool {
	pattern = strings.TrimSpace(strings.ReplaceAll(pattern, "\\", "/"))
	for strings.HasPrefix(pattern, "./") {
		pattern = pattern[2:]
	}
	if rel == pattern || strings.HasSuffix(pattern, "/") && strings.HasPrefix(rel, pattern) {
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
	first, _, _ := strings.Cut(imported, "/")
	if imported == "" || imported == "C" || strings.Contains(first, ".") {
		return false
	}
	pkg, err := build.Default.Import(imported, "", build.FindOnly)
	return err == nil && pkg.Goroot
}

func stdlibImportAllowed(imported string) bool {
	if imported == "C" {
		return false
	}
	if strings.Contains(strings.SplitN(imported, "/", 2)[0], ".") {
		return false
	}
	pkg, err := build.Default.Import(imported, "", build.FindOnly)
	return err == nil && pkg.Goroot
}

func goImportBoundary(rel, imported string) string {
	pkg, local := strings.CutPrefix(imported, memlaneModule+"/")
	inPackage := func(prefix string) bool {
		return local && (pkg == prefix || strings.HasPrefix(pkg, prefix+"/"))
	}
	devtool := strings.HasPrefix(rel, "tools/devtool/")
	native := strings.HasPrefix(rel, "core/engine/native/")
	switch {
	case strings.HasPrefix(rel, "core/wire/") && !stdlibImportAllowed(imported):
		return "core/wire 仅允许导入 Go 标准库，禁止导入 " + imported
	case inPackage("core/engine/cognee"):
		return "Cognee 引擎已退役，禁止导入 " + imported
	case native && (local || imported == memlaneModule) && pkg != "core/engine" && pkg != "kit/llm" && !inPackage("core/engine/native"):
		return "core/engine/native 禁止导入 " + imported
	case inPackage("core/engine/native") && !native && !strings.HasPrefix(rel, "cmd/") && path.Dir(rel) != "core/engine":
		return "只有原生引擎、引擎工厂和 cmd 可以导入 " + imported
	case strings.HasPrefix(rel, "core/engine/") && inPackage("core/domain"):
		return "core/engine 禁止导入 " + imported
	case strings.HasPrefix(rel, "kit/") && (imported == memlaneModule || inPackage("core") || inPackage("app") || inPackage("internal")):
		return "kit 禁止导入 " + imported
	case strings.HasPrefix(rel, "app/api/") && ((inPackage("core") && !inPackage("core/wire")) || inPackage("kit/ui") || inPackage("app")):
		return "app/api 传输客户端禁止导入 " + imported
	case strings.HasPrefix(rel, "core/") && (inPackage("app") || inPackage("kit/ui")):
		return "core 禁止导入 " + imported
	case devtool && !devtoolImportAllowed(imported):
		return "tools/devtool 仅允许导入 Go 标准库或 tools/devtool 内部包，禁止导入 " + imported
	case !devtool && inPackage("tools/devtool"):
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

func (r *guardReport) contractChange(rel string, line int, waived bool, change, message string) {
	if waived {
		r.audit("approved_contract_change", rel, line, "已通过 --allow-contract 放行"+change)
	} else {
		r.block("DG007", rel, line, message)
	}
}

func goTestFunctions(file *ast.File, positions *token.FileSet) map[string]int {
	if file == nil {
		return nil
	}
	tests := make(map[string]int)
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && strings.HasPrefix(fn.Name.Name, "Test") {
			tests[fn.Name.Name] = positions.PositionFor(fn.Name.Pos(), false).Line
		}
	}
	return tests
}

func swallowsGoError(stmt ast.Stmt) bool {
	switch stmt := stmt.(type) {
	case *ast.BranchStmt:
		return stmt.Tok == token.CONTINUE || stmt.Tok == token.BREAK
	case *ast.ReturnStmt:
		if len(stmt.Results) != 1 {
			return len(stmt.Results) == 0
		}
		switch result := stmt.Results[0].(type) {
		case *ast.Ident:
			return result.Name == "nil" || result.Name == "false"
		case *ast.BasicLit:
			return result.Value == "0" || result.Value == `""`
		}
	}
	return false
}

func (r *guardReport) analyzeGo(rel, source, baseline string, added map[int]bool, contractWaived bool) {
	tier := isTierAProduction(rel)
	test := strings.HasSuffix(rel, "_test.go")
	contract := test && isProtectedContractPath(rel)
	lines := strings.Split(source, "\n")
	waivers := map[int]string{}
	mode := parser.ImportsOnly
	if tier || contract {
		mode = 0
	}
	positions, file, parseErr := parseGuardGo(rel, source, mode)
	importPositions, importFile := positions, file
	if mode != parser.ImportsOnly && parseErr != nil {
		// Keep import checks independent of malformed declarations.
		importPositions, importFile, _ = parseGuardGo(rel, source, parser.ImportsOnly)
	}
	physicalLine := func(pos token.Pos) int { return positions.PositionFor(pos, false).Line }
	if tier || contract {
		var lexer scanner.Scanner
		lexFile := token.NewFileSet().AddFile(rel, -1, len(source))
		lexer.Init(lexFile, []byte(source), nil, scanner.ScanComments)
		for pos, tok, literal := lexer.Scan(); tok != token.EOF; pos, tok, literal = lexer.Scan() {
			if tok != token.COMMENT {
				continue
			}
			line := lexFile.Line(pos)
			changed := false
			for i, commentLine := range strings.Split(literal, "\n") {
				commentLineNo := line + i
				changed = changed || added[commentLineNo]
				for _, match := range guardWaiver.FindAllStringSubmatch(commentLine, -1) {
					reason := strings.TrimSpace(match[1])
					if reason != "" {
						waivers[commentLineNo] = reason
					}
					if tier && added[commentLineNo] && reason == "" {
						r.block("DG003", rel, commentLineNo, "memlane:allow-guard() 必须填写具体理由，禁止空白豁免")
					}
				}
			}
			if tier && changed {
				waiver := guardWaiver.FindStringSubmatch(literal)
				switch {
				case waiver != nil:
					if reason := strings.TrimSpace(waiver[1]); reason != "" {
						r.audit("allow_guard", rel, line, "豁免声明: "+reason)
					}
				case temporaryComment.MatchString(literal):
					first, _, _ := strings.Cut(literal, "\n")
					r.block("DG003", rel, line, "新增生产代码包含临时补丁/TODO 注释: "+strings.TrimSpace(first))
				}
			}
			if contract && added[line] && buildTag.MatchString(literal) {
				r.contractChange(rel, line, contractWaived, "受保护契约测试中的构建标签 "+strings.TrimSpace(literal),
					"禁止在受保护的契约测试中新增 //go:build 或 // +build 条件编译标签屏蔽执行；如确属契约重构请经确认并通过 --allow-contract 放行")
			}
		}
	}
	exemption := func(line int) string { return cmp.Or(waivers[line], waivers[line-1]) }
	importsAt := map[int]bool{}
	if importFile != nil {
		for _, spec := range importFile.Imports {
			line := importPositions.PositionFor(spec.Path.Pos(), false).Line
			imported, err := strconv.Unquote(spec.Path.Value)
			if !added[line] || err != nil {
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
	if file != nil && mode != parser.ImportsOnly {
		for node := range ast.Preorder(file) {
			switch node := node.(type) {
			case *ast.IfStmt:
				line := physicalLine(node.If)
				if !tier || !added[line] {
					continue
				}
				cond, ok := ast.Unparen(node.Cond).(*ast.BinaryExpr)
				if !ok || cond.Op != token.NEQ || !isGoIdent(cond.X, "err") || !isGoIdent(cond.Y, "nil") {
					continue
				}
				body := node.Body.List
				switch {
				case len(body) == 0 && exemption(line) == "":
					braces := "{}"
					if physicalLine(node.Body.Rbrace) != physicalLine(node.Body.Lbrace) {
						braces = "{ }"
					}
					r.block("DG002", rel, line, "新增空的 if err != nil "+braces+" 静默吞错；请返回错误、显式处理或写明 memlane:allow-guard(理由)")
				case len(body) == 1 && swallowsGoError(body[0]):
					from := positions.PositionFor(body[0].Pos(), false).Offset
					to := positions.PositionFor(body[0].End(), false).Offset
					r.audit("go_err_swallow_candidate", rel, line, "if err != nil { "+source[from:to]+" }")
				}
			case *ast.CallExpr:
				if !contract {
					continue
				}
				selector, ok := ast.Unparen(node.Fun).(*ast.SelectorExpr)
				if !ok || !isGoIdent(selector.X, "t") {
					continue
				}
				name := selector.Sel.Name
				line := physicalLine(selector.Sel.Pos())
				if !added[line] || (name != "Skip" && name != "Skipf" && name != "SkipNow") {
					continue
				}
				if reason := exemption(line); reason != "" && !contractWaived {
					r.audit("contract_skip_exempted", rel, line, fmt.Sprintf("受保护契约测试 %s 已豁免 (%s)", name, reason))
				} else {
					r.contractChange(rel, line, contractWaived, "受保护契约测试中的 "+name,
						"禁止在受保护的契约测试中新增 t."+name+"() 跳过断言；如确需豁免请通过 --allow-contract 或写明 memlane:allow-guard(理由)")
				}
			}
		}
	}
	if tier {
		clean := strings.Split(stripGoComments(source), "\n")
		for _, line := range sortedKeys(added) {
			if line >= 1 && line <= len(clean) && !importsAt[line] && fallbackAudit.MatchString(clean[line-1]) {
				detail := []rune(strings.TrimSpace(lines[line-1]))
				r.audit("fallback_or_sleep", rel, line, string(detail[:min(120, len(detail))]))
			}
		}
	}
	if contract && baseline != "" {
		oldPositions, oldFile, _ := parseGuardGo(rel, baseline, 0)
		before, after := goTestFunctions(oldFile, oldPositions), goTestFunctions(file, positions)
		for _, name := range sortedKeys(before) {
			if _, ok := after[name]; !ok {
				r.contractChange(rel, before[name], contractWaived, "移除契约测试函数 "+name,
					"禁止从受保护的契约测试中删除测试函数 "+name+"；如确属契约重构请经确认并通过 --allow-contract 放行")
			}
		}
	}
}

func parseGuardGo(rel, source string, mode parser.Mode) (*token.FileSet, *ast.File, error) {
	positions := token.NewFileSet()
	file, err := parser.ParseFile(positions, rel, source, mode|parser.SkipObjectResolution)
	return positions, file, err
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
	changes, comparison, err := gitChanges(root, opts.Staged, opts.BaseRef)
	if err != nil {
		return report, err
	}
	baselineRef := comparison[0]
	if opts.Staged {
		baselineRef = "HEAD"
	}
	report.ChangedFiles = sortedKeys(changes)
	for _, rel := range report.ChangedFiles {
		status := changes[rel]
		if index := slices.IndexFunc(opts.Lock, func(pattern string) bool { return matchesGuardPattern(rel, pattern, false) }); index >= 0 {
			report.block("DG004", rel, 1, fmt.Sprintf("禁止修改已锁定的骨架/契约文件 (匹配 --lock %s)；若架子撑不住请停下来找主控改设计", opts.Lock[index]))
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
			case isProtectedContractPath(rel):
				report.contractChange(rel, 1, waived, "删除/移走受保护契约文件",
					"禁止删除或重命名移走受保护的契约测试/黄金夹具文件；如确属契约重构请经确认并通过 --allow-contract 放行")
			}
			continue
		}
		if status == "M" {
			if oldSHA, registryRel, ok, checkErr := checkManagedHostAssetLegacyDigest(root, rel, baselineRef, opts.Staged); checkErr != nil {
				return report, checkErr
			} else if !ok {
				report.block("DG008", rel, 1, fmt.Sprintf("修改托管宿主资产后须将旧版 SHA-256 (%s) 登记到 %s，避免老用户升级连接失败", oldSHA, registryRel))
			}
		}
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
		var baseline string
		switch {
		case len(added) > 0 && isTierAProduction(rel):
			report.ScannedTierAFiles = append(report.ScannedTierAFiles, rel)
		case status != "A" && strings.HasSuffix(rel, "_test.go") && isProtectedContractPath(rel):
			if baseline, err = gitOutput(root, "show", baselineRef+":"+rel); err != nil {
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
	for _, pattern := range opts.guardPatterns() {
		flags.Func(pattern.flag[2:], "path pattern", func(value string) error {
			if strings.TrimSpace(value) != "" {
				*pattern.values = append(*pattern.values, value)
			}
			return nil
		})
	}
	if code, ok := parseFlags(flags, args); !ok {
		return code
	}
	baseSet := false
	flags.Visit(func(f *flag.Flag) { baseSet = baseSet || f.Name == "base" })
	if flags.NArg() != 0 || (opts.Staged && baseSet) {
		return printError(os.Stderr, 2, errors.New("diff-guard: unexpected arguments or mutually exclusive --staged and --base"))
	}
	return inRepo(func(root string) int {
		report, err := diffGuard(root, opts)
		if err != nil {
			return printError(os.Stderr, 1, err)
		}
		code := 0
		if !report.OK {
			code = 1
		}
		if *jsonOutput {
			return writeCommandReport(os.Stdout, os.Stderr, report, true, code)
		}
		printGuardReport(report)
		return code
	})
}

func printGuardReport(report guardReport) {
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
