package main

import (
	"cmp"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

type lintViolation struct {
	Path    string
	Line    int
	Code    string
	Message string
}

var goHidden = regexp.MustCompile("//[^\n]*|/\\*(?s:.*?)(?:\\*/|$)|`[^`]*(?:`|$)|\"(?:\\\\[^\n]|[^\"\\\\\n])*(?:\"|\\\\|)|'(?:\\\\[^\n]|[^'\\\\\n])*(?:'|\\\\|)")

func stripGoComments(source string) string {
	return goHidden.ReplaceAllStringFunc(source, func(hidden string) string {
		masked := []byte(hidden)
		for i, b := range masked {
			if b != '\n' {
				masked[i] = ' '
			}
		}
		return string(masked)
	})
}

var (
	animationFrame      = regexp.MustCompile(`\.AnimationFrame\s*\(`)
	goFunction          = regexp.MustCompile(`(?m)^[ \t]*func\b[^{]*\{`)
	reduceMotion        = regexp.MustCompile(`\bReduceMotion\b`)
	reduceMotionIf      = regexp.MustCompile(`\bif\b[^{}]*\bReduceMotion\b[^{}]*\{`)
	negatedReduceMotion = regexp.MustCompile(`!\s*[^&|=<>;{}]*\bReduceMotion\b`)
	returnWord          = regexp.MustCompile(`\breturn\b`)
	shortAfter          = regexp.MustCompile(`\.After\s*\(\s*(?:(\d+)\s*\*\s*)?time\.(Millisecond|Microsecond|Nanosecond)\b`)
	receiverAtEnd       = regexp.MustCompile(`[\pL\pN_]+$`)
	blockingCall        = regexp.MustCompile(`\b(?:http\.(?:Get|Post|PostForm|Head|NewRequest|NewRequestWithContext|DefaultClient\.Do)|(?:hc|httpClient|client)\.Do|os\.(?:ReadFile|WriteFile|Create|CreateTemp|Open|OpenFile|Stat|Lstat|ReadDir)|time\.Sleep|exec\.Command(?:Context)?)\s*\(`)
	drawCallback        = regexp.MustCompile(`\.(?:Draw|DrawOver)\s*\(\s*func\s*\([^)]*\)\s*\{`)
	viewMethod          = appMethod("View")
	overviewMethod      = appMethod("loadOverview")
	startMethod         = appMethod("Start")
	overviewCache       = regexp.MustCompile(`\b(?:hydrateOverviewFromCache|saveOverviewCache)\b`)
	overviewBootstrap   = regexp.MustCompile(`\boverviewBootstrap\s*\(`)
	refreshIntegrations = regexp.MustCompile(`\bRefreshIntegrations\s*\(`)
	afterFuncCall       = regexp.MustCompile(`\bAfterFunc\s*\(`)
	afterCallback       = regexp.MustCompile(`^[^{}]*?\bfunc\s*\([^)]*\)\s*\{`)
	ifHeader            = regexp.MustCompile(`\bif\b[^{}]*\{`)
	finalReturn         = regexp.MustCompile(`\breturn\s*;?\s*}$`)
	processReference    = regexp.MustCompile(`(?:^|[^A-Za-z0-9_/-])(?:docs/process|(?:\.\./)+process|\./process)(?:/|[^A-Za-z0-9_-]|$)|\]\(\s*(?:\./)?process(?:/|\s*\))`)
)

func appMethod(name string) *regexp.Regexp {
	return regexp.MustCompile(`\bfunc\s*\(\s*\w+\s+\*App\s*\)\s*` + name + `\s*\([^)]*\)\s*\{`)
}

func blockEnd(source string, start int, open, close byte) int {
	depth := 0
	for i := start; i < len(source); i++ {
		switch source[i] {
		case open:
			depth++
		case close:
			depth--
			if depth == 0 {
				return i + 1
			}
		}
	}
	return len(source)
}

func insideBlock(source string, header *regexp.Regexp, offset int, accepts func(string, string, int) bool) bool {
	for _, match := range header.FindAllStringIndex(source[:offset], -1) {
		start := match[1] - 1
		if end := blockEnd(source, start, '{', '}'); offset < end && accepts(source[match[0]:match[1]], source[start:end], offset-start) {
			return true
		}
	}
	return false
}

func insideAfterFuncCallback(source string, offset int) bool {
	prefix := source[:offset]
	for _, call := range afterFuncCall.FindAllStringIndex(prefix, -1) {
		args := prefix[call[1]:]
		callback := afterCallback.FindStringIndex(args)
		if callback == nil {
			continue
		}
		before := args[:callback[1]]
		start := call[1] + callback[1] - 1
		if strings.Count(before, "(") == strings.Count(before, ")") &&
			blockEnd(prefix, call[1]-1, '(', ')') > start && offset < blockEnd(source, start, '{', '}') {
			return true
		}
	}
	return false
}

func checkGoSource(source, relPath string) []lintViolation {
	clean := stripGoComments(source)
	var issues []lintViolation
	report := func(pos int, code, message string) {
		issues = append(issues, lintViolation{relPath, strings.Count(source[:pos], "\n") + 1, code, message})
	}
	for _, call := range animationFrame.FindAllStringIndex(clean, -1) {
		pos := call[0]
		if path.Base(relPath) != "motion_tokens.go" {
			report(pos, "ML008", "禁止在非动效模块直接调用 AnimationFrame()；集中到 motion_tokens.go 并受 ReduceMotion 守护")
			continue
		}
		start, end := 0, 0
		for _, header := range goFunction.FindAllStringIndex(clean[:pos], -1) {
			brace := header[1] - 1
			if limit := blockEnd(clean, brace, '{', '}'); pos < limit {
				start, end = brace, limit
			}
		}
		if end == 0 || !reduceMotion.MatchString(clean[start:end]) || insideBlock(clean[start:end], reduceMotionIf, pos-start, func(header, block string, offset int) bool {
			return !negatedReduceMotion.MatchString(header) && !returnWord.MatchString(block[:offset])
		}) {
			report(pos, "ML008", "AnimationFrame() 所在动效函数必须检查 ReduceMotion，禁止空闲无限刷帧")
		}
	}
	thresholds := map[string]uint64{"Millisecond": 500, "Microsecond": 500000, "Nanosecond": 500000000}
	for _, match := range shortAfter.FindAllStringSubmatchIndex(clean, -1) {
		if receiverAtEnd.FindString(strings.TrimRight(clean[:match[0]], " \t\r\n")) == "time" {
			continue
		}
		amount := uint64(1)
		if match[2] >= 0 {
			amount, _ = strconv.ParseUint(clean[match[2]:match[3]], 10, 64)
		}
		if amount < thresholds[clean[match[4]:match[5]]] {
			report(match[0], "ML009", "禁止使用低于 500ms 的 c.After 高频轮询重绘，避免主线程空转耗电")
		}
	}
	for _, rule := range []struct {
		header        *regexp.Regexp
		code, message string
	}{
		{drawCallback, "ML010", "Draw/DrawOver 渲染回调禁止执行磁盘 I/O、休眠或网络请求，确保高帧率绘制"},
		{viewMethod, "ML011", "App.View 渲染热路径禁止同步磁盘 I/O、休眠或网络调用"},
	} {
		for _, match := range rule.header.FindAllStringIndex(clean, -1) {
			start := match[1] - 1
			for _, call := range blockingCall.FindAllStringIndex(clean[start:blockEnd(clean, start, '{', '}')], -1) {
				report(start+call[0], rule.code, rule.message)
			}
		}
	}
	cacheMessage := "禁止在桌面端落盘 SWR 首页缓存副本；首页冷启动须走控制面单次只读聚合接口 overviewBootstrap"
	for _, match := range goHidden.FindAllStringIndex(source, -1) {
		if (source[match[0]] == '"' || source[match[0]] == '`') && strings.Contains(source[match[0]:match[1]], "overview-ui-cache") {
			report(match[0], "ML012", cacheMessage)
		}
	}
	for _, match := range overviewCache.FindAllStringIndex(clean, -1) {
		report(match[0], "ML012", cacheMessage)
	}
	for _, match := range overviewMethod.FindAllStringIndex(clean, -1) {
		start := match[1] - 1
		if !overviewBootstrap.MatchString(clean[start:blockEnd(clean, start, '{', '}')]) {
			report(match[0], "ML012", "loadOverview 必须优先走控制面单次只读聚合接口 overviewBootstrap，禁止冷启动直接扇出多库 HTTP")
		}
	}
	for _, match := range startMethod.FindAllStringIndex(clean, -1) {
		start := match[1] - 1
		body := clean[start:blockEnd(clean, start, '{', '}')]
		for _, call := range refreshIntegrations.FindAllStringIndex(body, -1) {
			if insideAfterFuncCallback(body, call[0]) ||
				insideBlock(body, ifHeader, call[0], func(_, block string, _ int) bool { return finalReturn.MatchString(block) }) {
				continue
			}
			report(start+call[0], "ML012", "App.Start() 首页冷启动必须延迟 RefreshIntegrations()，避免子进程探测与首屏加载争抢帧预算")
		}
	}
	sortLint(issues)
	return slices.Compact(issues)
}

func lintMarkdown(path, source string) []lintViolation {
	var issues []lintViolation
	for i, line := range strings.Split(source, "\n") {
		if processReference.MatchString(line) {
			issues = append(issues, lintViolation{path, i + 1, "ML018", "正式文档禁止引用本地忽略的 docs/process/ 路径；请将长期结论自包含写入正文，必要静态图移入 docs/images/"})
		}
	}
	return issues
}

func sortLint(issues []lintViolation) {
	slices.SortFunc(issues, func(a, b lintViolation) int {
		return cmp.Or(cmp.Compare(a.Path, b.Path), cmp.Compare(a.Line, b.Line), cmp.Compare(a.Code, b.Code), cmp.Compare(a.Message, b.Message))
	})
}

func lintRepo(root string) ([]lintViolation, error) {
	var issues []lintViolation
	root = filepath.Clean(root)
	for _, dir := range []string{"kit/ui", "app", "docs"} {
		base := filepath.Join(root, dir)
		if err := filepath.WalkDir(base, func(file string, entry fs.DirEntry, err error) error {
			switch {
			case file == base && os.IsNotExist(err):
				return nil
			case err != nil:
				return err
			}
			rel, err := filepath.Rel(root, file)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			switch {
			case entry.IsDir():
				if slices.Contains([]string{".local", "__pycache__"}, entry.Name()) || rel == "docs/process" || rel == "docs/archive" {
					return filepath.SkipDir
				}
			case !entry.Type().IsRegular():
			case dir == "docs" && rel != "docs/README.md" && strings.EqualFold(filepath.Ext(rel), ".md"),
				dir != "docs" && strings.HasSuffix(rel, ".go") && !strings.HasSuffix(rel, "_test.go"):
				source, err := os.ReadFile(file)
				if err != nil {
					return err
				}
				if dir == "docs" {
					issues = append(issues, lintMarkdown(rel, string(source))...)
				} else {
					issues = append(issues, checkGoSource(string(source), rel)...)
				}
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}
	sortLint(issues)
	return issues, nil
}

func runLint(args []string) int {
	switch len(args) {
	case 0:
		return inRepo(printLint)
	case 1:
		return printLint(args[0])
	default:
		return printError(os.Stderr, 2, fmt.Errorf("usage: devtool lint [ROOT]"))
	}
}

func printLint(root string) int {
	issues, err := lintRepo(root)
	if err != nil {
		return printError(os.Stderr, 1, err)
	}
	for _, item := range issues {
		fmt.Printf("%s:%d: %s %s\n", item.Path, item.Line, item.Code, item.Message)
	}
	if len(issues) > 0 {
		return 1
	}
	fmt.Println("lint: OK")
	return 0
}
