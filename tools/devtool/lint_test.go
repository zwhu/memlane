package main

import (
	"cmp"
	"testing"
)

func TestLintGoRules(t *testing.T) {
	const motion = "kit/ui/motion_tokens.go"
	cases := []struct{ name, rel, source, want string }{
		{"wrong module", "app/motion.go", "func draw() { if style.ReduceMotion { return }; c.AnimationFrame() }", "ML008"},
		{"guarded app motion", "app/motion_tokens.go", "func draw() { if style.ReduceMotion { return }; c.AnimationFrame() }", ""},
		{"guarded settings motion", "app/settings/motion_tokens.go", "func draw() { if style.ReduceMotion { return }; c.AnimationFrame() }", ""},
		{"unguarded app motion", "app/motion_tokens.go", "func draw() { c.AnimationFrame() }", "ML008"},
		{"inverted app guard", "app/motion_tokens.go", "func draw() { if style.ReduceMotion { c.AnimationFrame() } }", "ML008"},
		{"no guard", motion, "func draw() { c.AnimationFrame() }", "ML008"},
		{"inverted", motion, "func draw() { if style.ReduceMotion { c.AnimationFrame() } }", "ML008"},
		{"inverted with inequality", motion, "func draw() { if x != 0 && style.ReduceMotion { c.AnimationFrame() } }", "ML008"},
		{"negated preference", motion, "func draw() { if !style.ReduceMotion { c.AnimationFrame() } }", ""},
		{"late return", motion, "func draw() { if style.ReduceMotion { c.AnimationFrame(); return } }", "ML008"},
		{"nested render callback", motion, "func draw() { reduce := c.ReduceMotion; c.Draw(func() { if !reduce { c.AnimationFrame() } }) }", ""},
		{"early return", motion, "func draw() { if style.ReduceMotion { return }; c.AnimationFrame() }", ""},
		{"short milliseconds", "", "c.After(499 * time.Millisecond)", "ML009"},
		{"short microseconds", "", "c.After(499999 * time.Microsecond)", "ML009"},
		{"short nanoseconds", "", "c.After(time.Nanosecond)", "ML009"},
		{"non-time receiver", "", "sometime.After(time.Millisecond)", "ML009"},
		{"permitted duration and standard timer", "", "c.After(500*time.Millisecond); time.After(time.Millisecond)", ""},
		{"other method", "", "func (a *App) refresh() { os.Open(filename) }", ""},
		{"cache literal", "", `name := "overview-ui-cache.json"`, "ML012"},
		{"cache loader", "", "a.hydrateOverviewFromCache()", "ML012"},
		{"cache writer", "", "a.saveOverviewCache()", "ML012"},
		{"bootstrap missing", "", "func (a *App) loadOverview() { a.getOverview() }", "ML012"},
		{"bootstrap used", "", "func (a *App) loadOverview() { a.overviewBootstrap() }", ""},
		{"startup direct", "", "func (a *App) Start() { a.RefreshIntegrations() }", "ML012"},
		{"different callback", "", "func (a *App) Start() { time.AfterFunc(delay, later); a.RefreshIntegrations() }", "ML012"},
		{"unrelated inline callback", "", "func (a *App) Start() { time.AfterFunc(delay, later); run(func() { a.RefreshIntegrations() }) }", "ML012"},
		{"scheduled after a separate call", "", "func (a *App) Start() { time.AfterFunc(delay, later); time.AfterFunc(delay, func() { a.RefreshIntegrations() }) }", ""},
		{"scheduled callback", "", "func (a *App) Start() { time.AfterFunc(delay, func() { a.RefreshIntegrations() }) }", ""},
		{"early startup path", "", "func (a *App) Start() { if setup { a.RefreshIntegrations(); return } }", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			requireLintRule(t, checkGoSource(tc.source, cmp.Or(tc.rel, "app/surface.go")), tc.want)
		})
	}
}

func TestLintDrawAndViewBlockingCalls(t *testing.T) {
	for _, call := range []string{
		"http.Get", "http.Post", "http.PostForm", "http.Head", "http.NewRequest", "http.NewRequestWithContext", "http.DefaultClient.Do",
		"hc.Do", "httpClient.Do", "client.Do",
		"os.ReadFile", "os.WriteFile", "os.Create", "os.CreateTemp", "os.Open", "os.OpenFile", "os.Stat", "os.Lstat", "os.ReadDir",
		"time.Sleep", "exec.Command", "exec.CommandContext",
	} {
		t.Run(call, func(t *testing.T) {
			for _, rule := range []struct{ prefix, suffix, code string }{
				{"c.Draw(func(p Painter) {", "})", "ML010"},
				{"c.DrawOver(func(p Painter) {", "})", "ML010"},
				{"func (a *App) View(c Context) {", "}", "ML011"},
			} {
				requireLintRule(t, checkGoSource(rule.prefix+call+"(arg)"+rule.suffix, "app/surface.go"), rule.code)
			}
		})
	}
}

func TestStripGoCommentsPreservesByteOffsets(t *testing.T) {
	source := "// 中文 c.AnimationFrame()\n" +
		"/* c.After(time.Millisecond)\n  a.saveOverviewCache() */\n" +
		"quoted := \"c.AnimationFrame() \\\"}\"\n" +
		"runeValue := '\\''\n" +
		"raw := `c.After(time.Millisecond)\n  os.Open(file)`\n" +
		"c.After(time.Millisecond)\n"
	masked := stripGoComments(source)
	require(t, len(masked) == len(source), "length %d, want %d", len(masked), len(source))
	for i := range len(source) {
		require(t, !((source[i] == '\n') != (masked[i] == '\n')), "newline moved at byte %d", i)
	}
	got := checkGoSource(source, "app/x.go")
	require(t, !(len(got) != 1 || got[0].Line != 8 || got[0].Code != "ML009"), "unexpected violations %+v", got)
}

func TestLintMarkdownLinks(t *testing.T) {
	for _, link := range []string{"docs/process/note.md", "[draft](../process/note.md)", "[draft](./process/note.md)", "[draft](process/note.md)", "[draft](../../process/note.md)"} {
		if got := lintMarkdown("", "Heading\n"+link); len(got) != 1 || got[0].Code != "ML018" || got[0].Line != 2 {
			t.Errorf("%q: %+v", link, got)
		}
	}
	for _, link := range []string{"[design](docs/design/ui.md)", "vendor/docs/process/note.md", "docs/procession/note.md"} {
		if got := lintMarkdown("", link); len(got) != 0 {
			t.Errorf("%q: %+v", link, got)
		}
	}
}

func TestLintScanRootsAndExclusions(t *testing.T) {
	root := t.TempDir()
	requireLintClean(t, root)
	putFiles(t, root, map[string]string{
		"scripts/test_unrelated.py":  "anything",
		"kit/ui/test_motion_test.go": "c.AnimationFrame()",
		"app/test_model_test.go":     "c.AnimationFrame()",
		"app/.local/file.go":         "c.AnimationFrame()",
		"kit/ui/__pycache__/file.go": "c.AnimationFrame()",
		"docs/README.md":             "docs/process/notes.md",
		"docs/process/notes.md":      "docs/process/notes.md",
		"docs/archive/notes.md":      "docs/process/notes.md",
	})
	requireLintClean(t, root)
	putFiles(t, root, map[string]string{
		"kit/ui/untested.go": "c.AnimationFrame()", "app/untested.go": "c.AnimationFrame()",
		"docs/design/guide.md": "docs/process/notes.md",
	})
	got := result(lintRepo(root)).must(t)
	var paths []string
	for _, issue := range got {
		paths = append(paths, issue.Path+":"+issue.Code)
	}
	requireEqual(t, paths, []string{"app/untested.go:ML008", "docs/design/guide.md:ML018", "kit/ui/untested.go:ML008"})
}

func requireLintClean(t *testing.T, root string) {
	t.Helper()
	got := result(lintRepo(root)).must(t)
	require(t, len(got) == 0, "unexpected lint issues: %+v", got)
}

func requireLintRule(t *testing.T, got []lintViolation, code string) {
	t.Helper()
	if code == "" {
		require(t, len(got) == 0, "unexpected violations: %+v", got)
		return
	}
	require(t, len(got) == 1 && got[0].Code == code, "got %+v, want %s", got, code)
}
