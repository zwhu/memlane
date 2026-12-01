package main

import (
	"path/filepath"
	"slices"
	"testing"
)

func writeDevtoolFixture(t *testing.T, root, rel, source string) {
	t.Helper()
	putTest(t, filepath.Join(root, rel), source)
}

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
			rel := tc.rel
			if rel == "" {
				rel = "app/surface.go"
			}
			got := checkGoSource(tc.source, rel)
			if tc.want == "" && len(got) == 0 {
				return
			}
			if len(got) != 1 || got[0].Code != tc.want {
				t.Fatalf("got %+v, want %q", got, tc.want)
			}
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
				issues := checkGoSource(rule.prefix+call+"(arg)"+rule.suffix, "app/surface.go")
				if len(issues) != 1 || issues[0].Code != rule.code {
					t.Fatalf("got %+v, want %s", issues, rule.code)
				}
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
	if len(masked) != len(source) {
		t.Fatalf("length %d, want %d", len(masked), len(source))
	}
	for i := range len(source) {
		if (source[i] == '\n') != (masked[i] == '\n') {
			t.Fatalf("newline moved at byte %d", i)
		}
	}
	got := checkGoSource(source, "app/x.go")
	if len(got) != 1 || got[0].Line != 8 || got[0].Code != "ML009" {
		t.Fatalf("unexpected violations %+v", got)
	}
}

func TestLintMarkdownLinks(t *testing.T) {
	for _, link := range []string{"docs/process/note.md", "[draft](../process/note.md)", "[draft](./process/note.md)", "[draft](process/note.md)", "[draft](../../process/note.md)"} {
		if got := checkMarkdownDoc("Heading\n" + link); len(got) != 1 || got[0].Code != "ML018" || got[0].Line != 2 {
			t.Errorf("%q: %+v", link, got)
		}
	}
	for _, link := range []string{"[design](docs/design/ui.md)", "vendor/docs/process/note.md", "docs/procession/note.md"} {
		if got := checkMarkdownDoc(link); len(got) != 0 {
			t.Errorf("%q: %+v", link, got)
		}
	}
}

func TestLintScanRootsAndExclusions(t *testing.T) {
	root := t.TempDir()
	if got, err := lintRepo(root); err != nil || len(got) != 0 {
		t.Fatalf("missing roots: %+v %v", got, err)
	}
	for rel, source := range map[string]string{
		"scripts/test_unrelated.py":  "anything",
		"kit/ui/test_motion_test.go": "c.AnimationFrame()",
		"app/test_model_test.go":     "c.AnimationFrame()",
		"app/.local/file.go":         "c.AnimationFrame()",
		"kit/ui/__pycache__/file.go": "c.AnimationFrame()",
		"docs/README.md":             "docs/process/notes.md",
		"docs/process/notes.md":      "docs/process/notes.md",
		"docs/archive/notes.md":      "docs/process/notes.md",
	} {
		writeDevtoolFixture(t, root, rel, source)
	}
	if got, err := lintRepo(root); err != nil || len(got) != 0 {
		t.Fatalf("exclusions: %+v %v", got, err)
	}
	writeDevtoolFixture(t, root, "kit/ui/untested.go", "c.AnimationFrame()")
	writeDevtoolFixture(t, root, "app/untested.go", "c.AnimationFrame()")
	writeDevtoolFixture(t, root, "docs/design/guide.md", "docs/process/notes.md")
	got, err := lintRepo(root)
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, issue := range got {
		paths = append(paths, issue.Path+":"+issue.Code)
	}
	if want := []string{"app/untested.go:ML008", "docs/design/guide.md:ML018", "kit/ui/untested.go:ML008"}; !slices.Equal(paths, want) {
		t.Fatalf("got %v, want %v", paths, want)
	}
}
