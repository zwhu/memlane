package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/egoist/mygo/ui"
)

func lessonDocument() Document {
	return Document{ID: "doc", Dataset: "dataset", Name: "text_0123456789abcdef0123456789abcdef", Updated: "2026-11-13T00:00:00Z", Metadata: map[string]any{"node_set": []any{"session_learnings", "session_learnings:s"}, "session_id": "s", "lesson_type": "pitfall", "state_key": "k"}}
}

func TestReadingPresentationStrictWrapperAndRaw(t *testing.T) {
	d := lessonDocument()
	raw := "Lesson-Type: pitfall\nState-Key: k\n# Session learning (session s)\n\nKeep docs/development.md intact. Next sentence.\n\nLesson-Type: actual user content\n```go\nx := 1\n```\n"
	p := presentKnowledge(d, raw)
	want := strings.SplitN(raw, "\n\n", 2)[1]
	if !p.WrapperRecognized || p.VisibleBody != want || p.DisplayTitle != "Keep docs/development.md intact." {
		t.Fatalf("unexpected presentation: %+v", p)
	}
	i := Item{Kind: "知识", Document: &d, Body: raw}
	if itemPresentation(i).VisibleBody == i.Body || i.Body != raw {
		t.Fatal("visible/raw copy contract broken")
	}
	for _, mutate := range []func(*Document, *string){
		func(d *Document, raw *string) { d.Metadata["session_id"] = "other" },
		func(d *Document, raw *string) {
			d.Metadata["node_set"] = []any{"session_learnings", "session_learnings:s", "session_learnings:other"}
		},
		func(d *Document, raw *string) {
			*raw = strings.Replace(*raw, "State-Key: k", "State-Key: different", 1)
		},
		func(d *Document, raw *string) { *raw = "Lesson-Type: pitfall\n" + *raw },
		func(d *Document, raw *string) {
			*raw = strings.Replace(*raw, "# Session learning", "## Session learning", 1)
		},
		func(d *Document, raw *string) { d.Metadata["node_set"] = []any{"session_learnings"} },
	} {
		d := lessonDocument()
		d.FirstSourceDate = "2026-11-13"
		copy := raw
		mutate(&d, &copy)
		p := presentKnowledge(d, copy)
		if p.WrapperRecognized || p.VisibleBody != copy || !p.Unrecognized || p.DisplayTitle != "记忆 · 2026-11-13" {
			t.Fatalf("unsafe cleanup: %+v", p)
		}
	}
	d = lessonDocument()
	d.Metadata = map[string]any{}
	if p := presentKnowledge(d, raw); p.VisibleBody != raw || p.WrapperRecognized {
		t.Fatal("ordinary document stripped")
	}
}

func TestReadingTitlePriorityAndUnicode(t *testing.T) {
	d := lessonDocument()
	label := "Readable label"
	d.Label = &label
	if p := presentKnowledge(d, ""); p.DisplayTitle != label {
		t.Fatal(p)
	}
	label = d.Name
	d.Name = "Unknown technical-looking name.txt"
	if p := presentKnowledge(d, ""); p.DisplayTitle != d.Name {
		t.Fatal(p)
	}
	for _, name := range []string{"text_0123456789abcdef0123456789abcdef.md", "6f3dc3b3-0a4b-419c-ab4d-aba7e3e1e980"} {
		if readableName(name) != "" {
			t.Fatal(name)
		}
	}
	for _, name := range []string{"text_short", "text_0123456789abcdef0123456789abcdef.json", "An English title"} {
		if readableName(name) != name {
			t.Fatal(name)
		}
	}
	cases := map[string]string{
		"# 中文第一句。第二句":                                                    "中文第一句。",
		"docs/development.md documents config/daily-runtime.json. More.": "docs/development.md documents config/daily-runtime.json.",
		"```go\nx:=1\n```\n\nEnglish sentence! Next":                     "English sentence!",
		"```\nx\n```": "",
		"  \n\n":      "",
		"![image](x)": "",
	}
	for raw, want := range cases {
		if got := firstReadingSentence(raw); got != want {
			t.Errorf("%q => %q want %q", raw, got, want)
		}
	}
	got := firstReadingSentence(strings.Repeat("中", 100))
	if utf8.RuneCountInString(got) != 81 || !strings.HasSuffix(got, "…") {
		t.Fatal(got)
	}
}

func TestReadingSearchSnippetRemainsPartial(t *testing.T) {
	i := Item{ID: "chunk", Kind: "知识片段", Title: lessonDocument().Name, Body: "A partial passage. Remaining fragment", Preview: "A partial passage.", SourceDocument: "real-document"}
	p := itemPresentation(i)
	if p.DisplayTitle != "A partial passage." || p.VisibleBody != i.Body || i.Document != nil {
		t.Fatal("snippet treated as full document")
	}
	i.Body = "Lesson-Type: state\n# Session learning (session opaque)\n\nUnknown fragment"
	if p := itemPresentation(i); p.DisplayTitle != "检索片段" || p.VisibleBody != i.Body {
		t.Fatal("fragment wrapper mistaken for readable title or stripped")
	}
}

func TestKnowledgePlaceholderFormatsCalendarDateAndTimestamp(t *testing.T) {
	ts := "2026-11-13T12:30:00Z"
	parsed, err := time.Parse(time.RFC3339, ts)
	if err != nil {
		t.Fatal(err)
	}
	wantLocalDay := parsed.In(time.Local).Format("2006-01-02")

	for _, tc := range []struct {
		in, want string
	}{
		{"2026-11-13", "记忆 · 2026-11-13"},
		{" 2026-11-13 ", "记忆 · 2026-11-13"},
		{ts, "记忆 · " + wantLocalDay},
		{"", "记忆"},
		{"2026-02-30", "记忆"},
		{"not-a-date", "记忆"},
	} {
		if got := knowledgePlaceholder(tc.in); got != tc.want {
			t.Errorf("knowledgePlaceholder(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	sessionDoc := lessonDocument()
	sessionDoc.FirstSourceDate = "2026-11-21"
	if p := presentKnowledge(sessionDoc, ""); p.DisplayTitle != "记忆 · 2026-11-21" {
		t.Fatalf("session knowledge placeholder = %q, want 记忆 · 2026-11-21", p.DisplayTitle)
	}

	directDoc := Document{
		ID:              "direct-1",
		Dataset:         "dataset",
		Name:            "user_context-0123456789abcdef0123456789abcdef.txt",
		FirstSourceDate: "2026-11-22",
		Metadata:        map[string]any{"node_set": []any{"user_context"}},
	}
	if p := presentKnowledge(directDoc, ""); p.DisplayTitle != "记忆 · 2026-11-22" {
		t.Fatalf("direct memory placeholder = %q, want 记忆 · 2026-11-22", p.DisplayTitle)
	}

	commonDoc := Document{
		ID:       "common-1",
		Dataset:  "dataset",
		Name:     "text_0123456789abcdef0123456789abcdef",
		Created:  ts,
		Metadata: map[string]any{"memlane_kind": "common_knowledge", "category": "规范"},
	}
	if p := presentKnowledge(commonDoc, ""); p.DisplayTitle != "记忆 · "+wantLocalDay {
		t.Fatalf("common knowledge placeholder = %q, want %q", p.DisplayTitle, "记忆 · "+wantLocalDay)
	}
}

func TestKnowledgeBasisRecordedDataOnly(t *testing.T) {
	d := Document{Metadata: map[string]any{"node_set": []any{"session_learnings"}, "lesson_type": "state", "state_key": "test-baseline", "why_learned": "While fixing retry_limit=0."}}
	i := Item{Kind: "知识", Document: &d}
	fields := knowledgeBasisFields(i)
	if len(fields) != 4 || fields[0].Value != "项目状态" || fields[2].Value != "While fixing retry_limit=0." || fields[3].Value != "未记录" {
		t.Fatal(fields)
	}
	delete(d.Metadata, "why_learned")
	d.Metadata["lesson_type"] = "pitfall"
	fields = knowledgeBasisFields(i)
	if len(fields) != 3 || fields[0].Value != "踩坑经验" || fields[1].Value != "未记录" {
		t.Fatal("stale state key or missing context fabricated a reason", fields)
	}
	d.Metadata["lesson_type"] = "future-kind"
	if fields = knowledgeBasisFields(i); fields[0].Value != "未识别分类（future-kind）" {
		t.Fatal(fields)
	}
	i.Kind = "原始记录"
	if knowledgeBasisFields(i) != nil {
		t.Fatal("raw record acquired knowledge classification")
	}
}

func TestKnowledgeBasisReader(t *testing.T) {
	a := projectUIFixture()
	s := a.state()
	s.Knowledge.Detail = true
	i := s.Selected
	i.Document.Metadata["node_set"] = []any{"session_learnings", "session_learnings:s"}
	i.Document.Metadata["lesson_type"] = "state"
	i.Document.Metadata["state_key"] = "test-baseline"
	i.Document.Name = ""
	i.Title = "python3 -m unittest -v passes 4 tests with 0 failures"
	i.Body = i.Title
	s.Items = []Item{*i}
	tt := ui.NewTester(a.View, 1200, 820)
	for _, want := range []string{"记忆点", "项目状态", "测试基线：", "学习情境、接受理由未记录", "查看来源会话"} {
		if !tt.HasText(want) {
			t.Fatal("reader missing", want)
		}
	}
	if tt.HasText("测试结果：") || projectDisplayTitle(*i) != "" || i.Body != i.Title {
		t.Fatal("source statement was rewritten")
	}
	fixtureImage(t, tt, "knowledge-basis")
}

func sourceLesson(id, day string) Document {
	return Document{ID: id, Dataset: "project-a", Created: "2026-11-16T04:30:00Z",
		Metadata: map[string]any{"node_set": []any{"session_learnings"}, "session_date": day,
			"state_key": "example-state", "lesson_type": "state"}}
}

func TestKnowledgeOptionBDatePriorityAndCreatedAtFallback(t *testing.T) {
	d := sourceLesson("unlinked", "2026-11-15")
	d.Metadata["source_date_status"] = "unconfirmed"
	if day, ok := documentKnowledgeDay(d, time.Local); !ok || day != "2026-11-15" {
		t.Fatalf("legacy unconfirmed session_date was blocked under Option B: day=%q ok=%v", day, ok)
	}
	d.Metadata["first_source_date"] = "2026-11-14"
	d.Metadata["source_date_status"] = "linked_qa"
	if day, ok := documentKnowledgeDay(d, time.Local); !ok || day != "2026-11-14" {
		t.Fatal("explicit QA origin was ignored", day)
	}
}

func TestKnowledgeDayUsesOwnTurnDateAndFallsBackToLocalCreatedTime(t *testing.T) {
	d := sourceLesson("lesson", "2026-11-15")
	location := time.FixedZone("UTC-10", -10*3600)
	day, ok := documentKnowledgeDay(d, location)
	if !ok || day != "2026-11-15" {
		t.Fatalf("source day = %q, %v", day, ok)
	}
	if d.Created != "2026-11-16T04:30:00Z" {
		t.Fatal("actual creation time changed")
	}
	buckets := overviewBuckets(overviewSnapshot{Knowledge: []Item{{Document: &d}}}, location)
	if buckets["2026-11-15"] != 1 || buckets["2026-11-16"] != 0 {
		t.Fatalf("buckets = %#v", buckets)
	}
	for _, missing := range []string{"", "2026-02-30", "not-a-date"} {
		x := sourceLesson("fallback", missing)
		if day, ok := documentKnowledgeDay(x, location); !ok || day != "2026-11-15" {
			t.Fatalf("expected createdAt local fallback 2026-11-15, got %q %v", day, ok)
		}
		x.Created = ""
		if _, ok := documentKnowledgeDay(x, location); ok {
			t.Fatal("empty createdAt produced a date")
		}
	}
}

func TestKnowledgeFirstSourceSurvivesReprocessingAndProjectBoundaries(t *testing.T) {
	root := t.TempDir()
	c := Client{Config: Config{ClientStateFile: filepath.Join(root, "client-state.json"), ServiceURL: "http://127.0.0.1:1"}}
	rows := []Document{sourceLesson("first-id", "2026-11-15")}
	if err := c.rememberKnowledgeDays(rows); err != nil {
		t.Fatal(err)
	}
	rows = []Document{sourceLesson("replacement-id", "2026-11-16"), sourceLesson("other-project", "2026-11-16")}
	rows[1].Dataset = "project-b"
	if err := c.rememberKnowledgeDays(rows); err != nil {
		t.Fatal(err)
	}
	if rows[0].FirstSourceDate != "2026-11-15" || rows[1].FirstSourceDate != "2026-11-16" {
		t.Fatalf("source dates = %#v", rows)
	}
	for _, path := range mustGlob(t, root, "knowledge-source-dates-*.json") {
		data, _ := os.ReadFile(path)
		if strings.Contains(string(data), "example-state") || strings.Contains(string(data), "replacement-id") {
			t.Fatal("date cache retained original identifiers/text instead of hashed identity")
		}
	}
}

func mustGlob(t *testing.T, root, pattern string) []string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(root, pattern))
	if err != nil || len(paths) != 1 {
		t.Fatalf("date cache: %v %v", paths, err)
	}
	return paths
}

func TestUntitledKnowledgeRendersOnlyOriginalBody(t *testing.T) {
	a := projectUIFixture()
	s := a.state()
	d := lessonDocument()
	body := "app/tool_graph_ui.go 的创建弹框已精简文案并移除重新核对范围按钮，待处理数量仅在打开弹框时读取，无手动刷新入口。"
	raw := "Lesson-Type: pitfall\nState-Key: k\n# Session learning (session s)\n\n" + body
	i := Item{ID: d.ID, Dataset: d.Dataset, Kind: "知识", Title: body, Document: &d, Body: raw, BodyLoaded: true}
	s.Selected = &i
	tt := ui.NewTester(func(c *ui.Context) { a.projectDetail(c, s) }, 1200, 820)
	if projectDisplayTitle(i) != "" || tt.HasText("展开完整标题") || tt.HasText("原文") {
		t.Fatal("body-derived title still rendered")
	}
	if i.Body != raw || itemPresentation(i).VisibleBody != body {
		t.Fatal("original knowledge content changed")
	}
	if !strings.Contains(strings.Join(tt.Texts(), "\n"), "tool_graph_ui.go") {
		t.Fatal("knowledge body disappeared")
	}
	label := "真实独立标题"
	i.Document.Label = &label
	if projectDisplayTitle(i) != label {
		t.Fatal("official title was removed")
	}
}
