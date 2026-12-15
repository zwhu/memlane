package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/app/settings"
)

func TestDocIdentityNameAndDir(t *testing.T) {
	cases := []struct {
		path     string
		wantName string
		wantDir  string
	}{
		{"AGENTS.md", "AGENTS.md", "项目根目录"},
		{"core/AGENTS.md", "core/AGENTS.md", "core/"},
		{".agent/skills/dual-code-review/SKILL.md", "dual-code-review/SKILL.md", ".agent/skills/"},
		{"docs/architecture/boundaries.md", "boundaries.md", "docs/architecture/"},
		{"README.md", "README.md", "项目根目录"},
		{"packages/ui/README.md", "ui/README.md", "packages/"},
	}
	for _, tc := range cases {
		gotName, gotDir := docIdentityNameAndDir(tc.path)
		if gotName != tc.wantName || gotDir != tc.wantDir {
			t.Errorf("docIdentityNameAndDir(%q) = (%q, %q), want (%q, %q)", tc.path, gotName, gotDir, tc.wantName, tc.wantDir)
		}
	}
	if got := middleEllipsisPath("a/b/c/d/e/f/g/h/very-long-directory-segment", 24); !strings.Contains(got, "…") || len([]rune(got)) > 24 {
		t.Fatalf("middleEllipsisPath did not elide middle cleanly: %q", got)
	}
	if got := fitPrefixSegments("verify-continuous-scenarios/", 24); got == "…/" || !strings.Contains(got, "verify") || !strings.Contains(got, "scenarios/") {
		t.Fatalf("fitPrefixSegments single long seg lost identity: %q", got)
	}
	if got := fitPrefixSegments("a/b/verify-continuous-scenarios/", 22); got == "…/" || !strings.HasPrefix(got, "…/") || !strings.Contains(got, "verify") || !strings.Contains(got, "scenarios/") {
		t.Fatalf("fitPrefixSegments multi-seg long tail lost identity: %q", got)
	}
}

func TestSortDocReadMatrixItemsDescAndAsc(t *testing.T) {
	items := []api.ProjectDocReadItem{
		{Path: "docs/older.md", ExistsOnDisk: true, RootSessionCount: 2, Sessions30d: 0, Sessions90d: 2, LastReadAt90d: "2026-10-20T10:00:00Z"},
		{Path: "core/AGENTS.md", ExistsOnDisk: true, RootSessionCount: 12, Sessions30d: 12, Sessions90d: 12, LastReadAt30d: "2026-12-15T10:00:00Z"},
		{Path: "docs/unread.md", ExistsOnDisk: true, RootSessionCount: 0, Sessions30d: 0, Sessions90d: 0},
		{Path: "docs/removed.md", ExistsOnDisk: false, RootSessionCount: 1, Sessions30d: 1, Sessions90d: 1, LastReadAt30d: "2026-12-12T10:00:00Z"},
		{Path: "docs/arch.md", ExistsOnDisk: true, RootSessionCount: 3, Sessions30d: 3, Sessions90d: 3, LastReadAt30d: "2026-12-14T10:00:00Z"},
	}

	desc := append([]api.ProjectDocReadItem(nil), items...)
	sortDocReadMatrixItems(desc, 30, false)
	wantDesc := []string{"core/AGENTS.md", "docs/arch.md", "docs/removed.md", "docs/older.md", "docs/unread.md"}
	for i, want := range wantDesc {
		if desc[i].Path != want {
			t.Fatalf("desc[%d] = %q, want %q (all=%+v)", i, desc[i].Path, want, desc)
		}
	}

	asc := append([]api.ProjectDocReadItem(nil), items...)
	sortDocReadMatrixItems(asc, 30, true)
	// Unread all-time (docs/unread.md) pinned before previously-read-in-90d (docs/older.md), then ascending counts.
	wantAsc := []string{"docs/unread.md", "docs/older.md", "docs/removed.md", "docs/arch.md", "core/AGENTS.md"}
	for i, want := range wantAsc {
		if asc[i].Path != want {
			t.Fatalf("asc[%d] = %q, want %q (all=%+v)", i, asc[i].Path, want, asc)
		}
	}
}

func TestProjectDocReads3LevelDrillDownSortToggleAndEsc(t *testing.T) {
	const (
		projectID = "proj-v3"
		datasetID = "proj-v3-ds"
		sessionID = "sess-v3-1"
	)
	daily12 := make([]int, 91)
	daily12[90] = 5
	daily12[89] = 4
	daily12[85] = 3
	daily3 := make([]int, 91)
	daily3[88] = 2
	daily3[80] = 1
	dailyZero := make([]int, 91)
	dailyOlder := make([]int, 91)
	dailyOlder[20] = 2

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/capabilities":
			writeJSON(w, ControlCapabilities{ReadingContract: readingContract})
		case r.URL.Path == "/api/projects/"+projectID+"/doc-reads":
			writeJSON(w, api.ProjectDocReadsResponse{
				ProjectID:                        projectID,
				DatasetID:                        datasetID,
				TodayDate:                        "2026-12-15",
				ActiveSessions30d:                15,
				ActiveSessions90d:                22,
				LegacyWatermarksWithoutReadPaths: 4,
				Items: []api.ProjectDocReadItem{
					{Path: "core/AGENTS.md", ExistsOnDisk: true, RootSessionCount: 12, DailySessions: daily12, Sessions30d: 12, Sessions90d: 12, LastReadAt30d: "2026-12-15T09:00:00Z", LastReadAt90d: "2026-12-15T09:00:00Z"},
					{Path: "docs/architecture/boundaries.md", ExistsOnDisk: true, RootSessionCount: 3, DailySessions: daily3, Sessions30d: 3, Sessions90d: 3, LastReadAt30d: "2026-12-13T09:00:00Z", LastReadAt90d: "2026-12-13T09:00:00Z"},
					{Path: "docs/unread.md", ExistsOnDisk: true, RootSessionCount: 0, DailySessions: dailyZero, Sessions30d: 0, Sessions90d: 0},
					{Path: "docs/older.md", ExistsOnDisk: true, RootSessionCount: 2, DailySessions: dailyOlder, Sessions30d: 0, Sessions90d: 2, LastReadAt90d: "2026-10-05T09:00:00Z"},
				},
			})
		case r.URL.Path == "/api/projects/"+projectID+"/doc-reads/sessions":
			writeJSON(w, api.ProjectDocReadSessionsResponse{
				Path:  r.URL.Query().Get("path"),
				Total: 1,
				Items: []api.ProjectDocReadSessionItem{{
					ID:         sessionID,
					DatasetID:  datasetID,
					SessionID:  sessionID,
					UserID:     "codex-v3",
					AgentID:    "codex-v3",
					Agent:      "codex",
					Title:      "核对模块边界约束",
					ReadTurns:  []int{1},
					LastReadAt: "2026-12-15T09:00:00Z",
				}},
			})
		case r.URL.Path == "/api/raw-records/session-history":
			avail := true
			writeJSON(w, SessionHistoryPage{
				Paging: true,
				Limit:  20,
				SessionDetail: SessionDetail{
					Session: Session{
						ID: sessionID, Dataset: datasetID, User: "codex-v3", Agent: "codex-v3", AgentKind: "codex",
						ArchiveBacked: true, Updated: "2026-12-15T09:00:00Z",
					},
					Label:                  "核对模块边界约束",
					Count:                  1,
					HistoryAvailable:       &avail,
					SessionRecallsRecorded: true,
					QAs: []QA{{
						ID:                "qa-1",
						ArchiveID:         "arch-1",
						Question:          "检查 core/AGENTS.md 里的分层约束",
						Answer:            "已核对完成。",
						ReadPaths:         []string{"core/AGENTS.md"},
						SubagentReadPaths: []string{"docs/architecture/boundaries.md"},
					}},
				},
			})
		case r.URL.Path == "/api/raw-records":
			writeJSON(w, api.RawRecordsPage{Items: []api.RawItem{{
				Kind: "session", SessionID: sessionID, DatasetID: datasetID, UserID: "codex-v3", AgentID: "codex-v3",
				Label: "核对模块边界约束", ArchiveBacked: true, LastActivityAt: "2026-12-15T09:00:00Z",
			}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	a := New(Config{
		ServiceURL:     srv.URL,
		ProjectControl: readingControlConfig(t, srv.URL),
		Projects:       []Project{{ID: projectID, Name: "V3Proj", Path: "/tmp/v3", Dataset: datasetID}},
	}, nil)
	a.access.Loaded = true
	a.access.Directory = settings.AccessDirectory{
		Projects: []settings.AccessProject{{ID: projectID, Name: "V3Proj", Dataset: datasetID, Aliases: []string{"/tmp/v3"}}},
	}
	a.access.Next = time.Now().Add(time.Hour)
	a.monitor.EngineStatus = "已连接"
	updates := make(chan func(), 128)
	a.Update = func(fn func()) { updates <- fn }
	t.Cleanup(func() { a.cancelAndResetPanes() })

	a.navigateKind("知识", 0, "文档读取")
	st := a.docReadsStateFor(a.Config.Projects[0])
	tt := ui.NewTester(a.View, 1280, 900)
	tt.Frame()
	drainReading(t, updates, func() bool { return st.Loaded && !st.Loading })
	tt.Frame()

	// L1: Rule 1 tree keeps core/ and docs/ as directory rows, auto-expands hot paths, and shows sort toggle 会话 ↓.
	for _, want := range []string{"文档读取", "项目文档与 Skill", "会话 ↓", "core/", "docs/", "AGENTS.md", "unread.md", "4 场历史会话尚未补齐读取记录 ›"} {
		if !tt.HasText(want) {
			t.Fatalf("L1 doc-reads missing %q; texts=%v", want, tt.Texts())
		}
	}
	if tt.HasText("近 30 天未被读取") {
		t.Fatalf("L1 doc-reads must not render retired zero-read collapsible drawer: %v", tt.Texts())
	}

	// Verify sort order toggling: 会话 ↓ -> 会话 ↑ pins unread.md ahead of boundaries.md inside docs/ and resets scroll.
	st.L1Scroll.Y = 120
	clickProjectUI(t, tt, "会话 ↓")
	if !st.SortAsc || st.L1Scroll.Y != 0 {
		t.Fatalf("clicking 会话 ↓ did not switch to ascending sort & reset scroll: sortAsc=%v scrollY=%v", st.SortAsc, st.L1Scroll.Y)
	}
	tt.Frame()
	if !tt.HasText("会话 ↑") {
		t.Fatalf("expected 会话 ↑ label after toggling sort: %v", tt.Texts())
	}
	texts := tt.Texts()
	idxUnread, idxCoreDir := -1, -1
	for i, s := range texts {
		if s == "unread.md" && idxUnread < 0 {
			idxUnread = i
		}
		if s == "core/" && idxCoreDir < 0 {
			idxCoreDir = i
		}
	}
	if idxUnread < 0 || idxCoreDir < 0 {
		t.Fatalf("ascending sort missing unread.md (%d) or core/ (%d)", idxUnread, idxCoreDir)
	}

	// Toggle back to 会话 ↓.
	clickProjectUI(t, tt, "会话 ↑")
	if st.SortAsc {
		t.Fatalf("clicking 会话 ↑ did not restore descending sort")
	}

	// Drill down L1 -> L2 by clicking AGENTS.md inside auto-expanded core/.
	clickProjectUI(t, tt, "AGENTS.md")
	drainReading(t, updates, func() bool { return st.SessionsLoaded && !st.SessionsLoading })
	tt.Frame()
	if st.Level != 2 || st.SelectedPath != "core/AGENTS.md" {
		t.Fatalf("expected L2 for core/AGENTS.md, got level=%d path=%q", st.Level, st.SelectedPath)
	}
	for _, want := range []string{"‹ 文档读取", "核对模块边界约束", "Codex · 第 1 轮读取"} {
		if !tt.HasText(want) {
			t.Fatalf("L2 missing %q; texts=%v", want, tt.Texts())
		}
	}

	// Drill down L2 -> L3 by clicking session row.
	clickProjectUI(t, tt, "核对模块边界约束")
	drainReading(t, updates, func() bool { return !st.L3Loading && st.L3Pane.SourcePage != nil })
	tt.Frame()
	if st.Level != 3 || st.L3Pane.HighlightReadPath != "core/AGENTS.md" {
		t.Fatalf("expected L3 with HighlightReadPath=core/AGENTS.md, got level=%d hl=%q", st.Level, st.L3Pane.HighlightReadPath)
	}
	for _, want := range []string{"在原始记录中打开 ›", "本场没有召回记忆", "读取 2 个文件 · 含子会话 1 个"} {
		if !tt.HasText(want) {
			t.Fatalf("L3 session reading missing %q; texts=%v", want, tt.Texts())
		}
	}

	// Esc steps back L3 -> L2 -> L1.
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if st.Level != 2 {
		t.Fatalf("Esc from L3 did not return to L2: level=%d", st.Level)
	}
	// Re-clicking active「文档读取」tab from L2 returns to L1.
	clickProjectUI(t, tt, "文档读取")
	tt.Frame()
	if st.Level != 1 {
		t.Fatalf("re-clicking active 文档读取 tab from L2 did not return to L1: level=%d", st.Level)
	}

	// Re-enter L2 -> L3 -> click「在原始记录中打开 ›」-> verify async load preserves Selected & HighlightReadPath.
	clickProjectUI(t, tt, "AGENTS.md")
	drainReading(t, updates, func() bool { return st.SessionsLoaded && !st.SessionsLoading })
	tt.Frame()
	clickProjectUI(t, tt, "核对模块边界约束")
	drainReading(t, updates, func() bool { return !st.L3Loading && st.L3Pane.SourcePage != nil })
	tt.Frame()
	clickProjectUI(t, tt, "在原始记录中打开 ›")
	rawPane := a.state()
	drainReading(t, updates, func() bool { return rawPane.Loaded && !rawPane.Loading && !rawPane.Reading })
	if a.kind != "原始记录" || rawPane.Selected == nil || rawPane.Selected.ID != sessionID || rawPane.SourcePage == nil || rawPane.HighlightReadPath != "core/AGENTS.md" || rawPane.Error != "" {
		t.Fatalf("在原始记录中打开 › did not survive async load: kind=%q sel=%+v page=%v hl=%q err=%q",
			a.kind, rawPane.Selected, rawPane.SourcePage != nil, rawPane.HighlightReadPath, rawPane.Error)
	}
	// Selecting another session clears HighlightReadPath.
	a.selectReadingItem(rawPane, Item{ID: "sess-other", Dataset: datasetID, Kind: "会话", Session: &Session{ID: "sess-other", Dataset: datasetID}}, true)
	if rawPane.HighlightReadPath != "" {
		t.Fatalf("selecting another session did not clear HighlightReadPath: %q", rawPane.HighlightReadPath)
	}
}

func TestIsProjectDocReadPathAndNonDocReadPathsStayCopyOnly(t *testing.T) {
	for _, okPath := range []string{"AGENTS.md", "core/AGENTS.md", "docs/guide.mdx", "docs/process/draft.md", ".agent/skills/demo/SKILL.md", "CLAUDE.md", "CONTEXT.md", ".cursorrules", ".cursor/rules/go.mdc"} {
		if !isProjectDocReadPath(okPath) {
			t.Errorf("isProjectDocReadPath(%q) = false, want true", okPath)
		}
	}
	for _, badPath := range []string{"", "main.go", ".git/COMMIT_EDITMSG.md", "sub/.git/config.md", "../outside.md", "/etc/passwd.md", ".env", "config/secret.yaml"} {
		if isProjectDocReadPath(badPath) {
			t.Errorf("isProjectDocReadPath(%q) = true, want false", badPath)
		}
	}
	// Session with only .go and .git/* reads shows "没有读取项目文档" in top summary row.
	a := projectUIFixture()
	sessItem := Item{
		ID: "sess-go-only", Dataset: "ds", Kind: "会话", Title: "纯代码阅读",
		Session: &Session{ID: "sess-go-only", Dataset: "ds", ArchiveBacked: true},
	}
	page := &SessionHistoryPage{
		Paging: true,
		SessionDetail: SessionDetail{
			Session:                *sessItem.Session,
			Label:                  "纯代码阅读",
			Count:                  1,
			SessionRecallsRecorded: true,
			QAs: []QA{{
				ID:        "q1",
				Question:  "看下 main.go",
				Answer:    "看完了",
				ReadPaths: []string{"cmd/memlane/main.go", ".git/HEAD"},
			}},
		},
	}
	p := &pane{Selected: &sessItem, SourcePage: page}
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).FillWidth().Children(func() {
			a.renderSessionRecallsStrip(c, p, sessItem, page)
		})
	}, 720, 200)
	tt.Frame()
	if !tt.HasText("没有读取项目文档") {
		t.Fatalf("session reading only .go and docs/process/* should show 没有读取项目文档: %v", tt.Texts())
	}
}

func TestSessionSummaryPreFeatureNotRecordedAndKnowledgeRecallUsage4States(t *testing.T) {
	// 1. Pre-feature session (SessionRecallsRecorded=false, 0 recalls) shows muted non-expandable row.
	a := projectUIFixture()
	sessItem := Item{
		ID: "sess-old", Dataset: "ds", Kind: "会话", Title: "旧会话",
		Session: &Session{ID: "sess-old", Dataset: "ds", ArchiveBacked: true},
	}
	page := &SessionHistoryPage{
		Paging: true,
		SessionDetail: SessionDetail{
			Session:                *sessItem.Session,
			Label:                  "旧会话",
			Count:                  1,
			SessionRecallsRecorded: false,
			QAs: []QA{{
				ID:                "q1",
				Question:          "读一下",
				Answer:            "好的",
				ReadPaths:         []string{"AGENTS.md"},
				PostErrorReadPaths: []string{"AGENTS.md"},
				SubagentReadPaths: []string{"docs/sub.md"},
			}},
		},
	}
	p := &pane{Selected: &sessItem, SourcePage: page}
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).FillWidth().Children(func() {
			a.renderSessionRecallsStrip(c, p, sessItem, page)
		})
	}, 720, 320)
	tt.Frame()
	if !tt.HasText("召回记忆") || !tt.HasText("该会话早于召回记录功能，未记录") {
		t.Fatalf("pre-feature session missing unrecorded recall notice: %v", tt.Texts())
	}
	if !tt.HasText("读取 2 个文件 · 含子会话 1 个") {
		t.Fatalf("session summary missing reads row with subagent count: %v", tt.Texts())
	}
	// Expand reads row and verify subagent heading & zero Step 3 tags.
	clickProjectUI(t, tt, "读取 2 个文件 · 含子会话 1 个")
	if !tt.HasText("AGENTS.md") || !tt.HasText("子会话读取") || !tt.HasText("sub.md") {
		t.Fatalf("expanded reads row missing files or subagent heading: %v", tt.Texts())
	}
	if tt.HasText("报错后补读") {
		t.Fatalf("session reads row must not show Step 3 报错后补读 tag: %v", tt.Texts())
	}

	// 2. Knowledge detail 4-state「召回与使用」copy.
	cases := []struct {
		name      string
		st        *KnowledgeRecallStats
		wantL1    string
		wantL2Sub string
	}{
		{
			name:      "anchored_adopted",
			st:        &KnowledgeRecallStats{DetailLoaded: true, Count: 48, AutoCount: 41, ExplicitCount: 7, HasFileAnchors: true, AdoptedSessions: 12, AdoptedReads: 10, AdoptedEdits: 4, LastAdoptedAt: "2026-12-15T15:50:00Z"},
			wantL1:    "被召回 48 次 · 自动 41 · 主动 7",
			wantL2Sub: "其中 12 场会话随后读取或修改了它提到的文件（读 10 场 · 改 4 场）",
		},
		{
			name:      "anchored_unadopted",
			st:        &KnowledgeRecallStats{DetailLoaded: true, Count: 5, AutoCount: 4, ExplicitCount: 1, HasFileAnchors: true},
			wantL1:    "被召回 5 次 · 自动 4 · 主动 1",
			wantL2Sub: "召回后，还没有会话读取或修改它提到的文件。",
		},
		{
			name:      "no_file_anchors",
			st:        &KnowledgeRecallStats{DetailLoaded: true, Count: 3, AutoCount: 3, ExplicitCount: 0, HasFileAnchors: false},
			wantL1:    "被召回 3 次 · 自动 3 · 主动 0",
			wantL2Sub: "这条记忆不含文件路径，无法判断会话是否用到了它。",
		},
		{
			name:      "never_recalled",
			st:        &KnowledgeRecallStats{DetailLoaded: true, Count: 0},
			wantL1:    "尚未被召回。",
			wantL2Sub: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			it := Item{ID: "m-" + tc.name, Dataset: "ds", Kind: "知识", RecallStats: tc.st}
			ttSec := ui.NewTester(func(c *ui.Context) {
				knowledgeRecallUsageSection(c, it)
			}, 720, 200)
			ttSec.Frame()
			if !ttSec.HasText("召回与使用") || !ttSec.HasText(tc.wantL1) {
				t.Fatalf("%s missing heading or line1 %q: %v", tc.name, tc.wantL1, ttSec.Texts())
			}
			if tc.wantL2Sub != "" && !ttSec.HasText(tc.wantL2Sub) {
				t.Fatalf("%s missing line2 %q: %v", tc.name, tc.wantL2Sub, ttSec.Texts())
			}
		})
	}
	_ = json.Marshal
}

func TestProjectPagesWithTopBannerDoNotOverflowViewport(t *testing.T) {
	const (
		projectID = "proj-banner"
		datasetID = "proj-banner-ds"
		winW      = 1200
		winH      = 820
	)
	a := New(Config{
		Projects: []Project{{ID: projectID, Name: "BannerProj", Path: "/tmp/banner-proj", Dataset: datasetID}},
	}, nil)
	a.access.Loaded = true
	a.access.Directory = settings.AccessDirectory{
		Projects: []settings.AccessProject{{ID: projectID, Name: "BannerProj", Dataset: datasetID, Aliases: []string{"/tmp/banner-proj"}}},
		Agents:   []settings.AccessAgent{{ID: "codex", Name: "Codex", Kind: "codex"}},
	}
	a.access.Next = time.Now().Add(time.Hour)
	// Trigger top serviceDualStateBanner (~64px height).
	a.monitor.ControlReachable = true
	a.monitor.State = "degraded"
	a.monitor.EngineStatus = "异常"
	t.Cleanup(func() { a.cancelAndResetPanes() })

	// 1. Project「管理」page with top banner: must not overflow 820px viewport, and scrolling to bottom reveals 移除项目 button cleanly.
	a.openProjectSettings(0)
	tt := ui.NewTester(a.View, winW, winH)
	tt.Frame()
	if !tt.HasText("继续接收新消息，暂缓启动新提炼任务。") {
		t.Fatalf("expected top serviceDualStateBanner to be rendered; texts=%v", tt.Texts())
	}
	// Scroll project management to bottom and verify bottom danger action is completely inside viewport.
	q := a.settingsController.ProjectQueue(a.access.Directory.Projects[0])
	q.Scroll.Y = 1e6
	tt.Frame()
	removeBtn, ok := tt.Find("移除项目")
	if !ok {
		t.Fatalf("expected 移除项目 button in project management page; texts=%v", tt.Texts())
	}
	if removeBtn.Y < 0 || removeBtn.Y+removeBtn.H > winH {
		t.Fatalf("移除项目 button clipped outside viewport [0,%d]: bounds=%+v", winH, removeBtn)
	}

	// 2. Project「文档读取」L1 with 25 docs and top banner: 48px footer must be fully inside viewport,
	// and date axis ticks must not overlap "今天" (30d) or "本周" (90d).
	items := make([]api.ProjectDocReadItem, 0, 25)
	daily := make([]int, 91)
	daily[90] = 2
	for i := range 25 {
		items = append(items, api.ProjectDocReadItem{
			Path:             fmt.Sprintf("docs/doc-%02d.md", i+1),
			ExistsOnDisk:     true,
			RootSessionCount: 25 - i,
			DailySessions:    daily,
			Sessions30d:      25 - i,
			Sessions90d:      25 - i,
			LastReadAt30d:    "2026-12-15T10:00:00Z",
			LastReadAt90d:    "2026-12-15T10:00:00Z",
		})
	}
	a.navigateKind("知识", 0, "文档读取")
	st := a.docReadsStateFor(a.Config.Projects[0])
	st.Loaded = true
	st.Loading = false
	st.Resp = api.ProjectDocReadsResponse{
		ProjectID:         projectID,
		DatasetID:         datasetID,
		TodayDate:         "2026-12-15",
		ActiveSessions30d: 30,
		ActiveSessions90d: 30,
		Items:             items,
	}
	tt.Frame()
	footerRect, ok := tt.Find("25 / 25 篇被读取 · 来自 30 场会话 · 当前显示 5 行")
	if !ok {
		t.Fatalf("expected L1 footer summary text; texts=%v", tt.Texts())
	}
	if footerRect.Y < 0 || footerRect.Y+footerRect.H > winH {
		t.Fatalf("L1 footer clipped outside viewport [0,%d]: bounds=%+v", winH, footerRect)
	}

	checkNoTickOverlap := func(rangeDays int, endLabel string) {
		t.Helper()
		st.RangeDays = rangeDays
		tt.Frame()
		endRect, ok := tt.Find(endLabel)
		if !ok {
			t.Fatalf("range %dd missing end tick %q", rangeDays, endLabel)
		}
		today := parseDocReadsToday(st.Resp.TodayDate)
		for _, b := range buildDocReadBuckets(nil, today, rangeDays) {
			if b.Tick == "" || b.Tick == endLabel {
				continue
			}
			tickRect, ok := tt.Find(b.Tick)
			if !ok {
				continue
			}
			if tickRect.X+tickRect.W > endRect.X-4 {
				t.Fatalf("range %dd tick %q (%+v) overlaps/crowds %q (%+v)", rangeDays, b.Tick, tickRect, endLabel, endRect)
			}
		}
	}
	checkNoTickOverlap(30, "今天")
	checkNoTickOverlap(90, "本周")
}

func TestDocReadTreeRule1CompressionTailFoldAndSort(t *testing.T) {
	daily1 := make([]int, 91)
	daily1[90] = 3
	resp := api.ProjectDocReadsResponse{
		TodayDate:         "2026-12-15",
		ActiveSessions30d: 100,
		IgnoredRoots:      []string{"docs/process"},
		Dirs: []api.ProjectDocReadDir{
			{Path: ".agent/skills", Sessions30d: 36, Sessions90d: 36, DailySessions: daily1},
			{Path: ".agents/skills", Sessions30d: 25, Sessions90d: 25, DailySessions: daily1},
			{Path: "kit", Sessions30d: 9, Sessions90d: 9, DailySessions: daily1},
			{Path: "docs", Sessions30d: 40, Sessions90d: 40, DailySessions: daily1},
			{Path: "docs/process", Sessions30d: 12, Sessions90d: 12, DailySessions: daily1, GitIgnored: true},
		},
		Items: []api.ProjectDocReadItem{
			{Path: "AGENTS.md", ExistsOnDisk: true, Sessions30d: 45, Sessions90d: 45, DailySessions: daily1},
			{Path: "README.md", ExistsOnDisk: true, Sessions30d: 0, Sessions90d: 0},
			{Path: "kit/AGENTS.md", ExistsOnDisk: true, Sessions30d: 9, Sessions90d: 9, DailySessions: daily1},
			{Path: ".agent/skills/dual-code-review/SKILL.md", ExistsOnDisk: true, Sessions30d: 36, Sessions90d: 36, DailySessions: daily1},
			{Path: ".agents/skills/verify-continuous-scenarios/SKILL.md", ExistsOnDisk: true, Sessions30d: 18, Sessions90d: 18, DailySessions: daily1},
			{Path: ".agents/skills/plan-change-impact/SKILL.md", ExistsOnDisk: true, Sessions30d: 12, Sessions90d: 12, DailySessions: daily1},
			{Path: "docs/a.md", ExistsOnDisk: true, Sessions30d: 5, Sessions90d: 5, DailySessions: daily1},
			{Path: "docs/z1.md", ExistsOnDisk: true, Sessions30d: 0, Sessions90d: 0},
			{Path: "docs/z2.md", ExistsOnDisk: true, Sessions30d: 0, Sessions90d: 0},
			{Path: "docs/z3.md", ExistsOnDisk: true, Sessions30d: 0, Sessions90d: 0},
			{Path: "docs/z4.md", ExistsOnDisk: true, Sessions30d: 0, Sessions90d: 0},
			{Path: "docs/process/plan.md", ExistsOnDisk: true, Sessions30d: 12, Sessions90d: 12, DailySessions: daily1, GitIgnored: true},
		},
	}

	root := buildDocReadTree(resp, 30)
	// Rule 1 check: top-level files are ONLY root files (AGENTS.md, README.md);
	// .agent/skills and kit MUST remain directory rows (never flattened into root files).
	topFiles := map[string]bool{}
	topDirs := map[string]*docReadTreeNode{}
	for _, c := range root.Children {
		if c.IsFile {
			topFiles[c.Path] = true
		} else {
			topDirs[c.Name] = c
		}
	}
	if !topFiles["AGENTS.md"] || !topFiles["README.md"] || len(topFiles) != 2 {
		t.Fatalf("top-level files must only contain repo root files, got %v", topFiles)
	}
	if topDirs[".agent/skills"] == nil || topDirs["kit"] == nil || topDirs[".agents/skills"] == nil || topDirs["docs"] == nil {
		t.Fatalf("Rule 1 violation: expected .agent/skills, kit, .agents/skills, docs as top-level dirs; got %v", topDirs)
	}
	// Deduplicated dir count from resp.Dirs (25, not sum 30 or max 18).
	if topDirs[".agents/skills"].Sessions30d != 25 {
		t.Fatalf("expected .agents/skills dedup Sessions30d=25 from resp.Dirs, got %d", topDirs[".agents/skills"].Sessions30d)
	}
	// Inside .agents/skills (depth >= 1), single-file subdirs compress to prefixed file rows!
	for _, c := range topDirs[".agents/skills"].Children {
		if !c.IsFile || c.Name != "SKILL.md" || c.Pre == "" {
			t.Fatalf("expected compressed prefixed file row inside .agents/skills/, got %+v", c)
		}
	}

	// Tail folding for >3 zero-read files inside docs/ (desc: at end; asc: at start).
	openDesc := map[string]string{"": "all", "docs": "full"}
	rowsDesc := flattenDocReadTree(root, openDesc, 30, false)
	var docsChildrenDesc []docReadTreeRow
	for _, r := range rowsDesc {
		if r.ParentPath == "docs" {
			docsChildrenDesc = append(docsChildrenDesc, r)
		}
	}
	if len(docsChildrenDesc) == 0 || docsChildrenDesc[len(docsChildrenDesc)-1].Kind != docRowTailZero || docsChildrenDesc[len(docsChildrenDesc)-1].ZeroCount != 4 {
		t.Fatalf("expected 4 unread files folded at end of docs/ in desc mode, got %+v", docsChildrenDesc)
	}

	rowsAsc := flattenDocReadTree(root, openDesc, 30, true)
	var docsChildrenAsc []docReadTreeRow
	for _, r := range rowsAsc {
		if r.ParentPath == "docs" {
			docsChildrenAsc = append(docsChildrenAsc, r)
		}
	}
	if len(docsChildrenAsc) == 0 || docsChildrenAsc[0].Kind != docRowTailZero || docsChildrenAsc[0].ZeroCount != 4 {
		t.Fatalf("expected 4 unread files folded at start of docs/ in asc mode, got %+v", docsChildrenAsc)
	}
	// Same-level sort: root files remain before dirs in both desc and asc; in asc README.md (0) precedes AGENTS.md (45).
	if !rowsAsc[0].Node.IsFile || rowsAsc[0].Node.Path != "README.md" || rowsAsc[1].Node.Path != "AGENTS.md" {
		t.Fatalf("asc sort did not put README.md before AGENTS.md while keeping files before dirs: %+v, %+v", rowsAsc[0].Node, rowsAsc[1].Node)
	}
}

func TestDocReadsTreeUserTouchedAutoExpandOnSSERefillAndRespectsManualCollapse(t *testing.T) {
	stage := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/capabilities":
			writeJSON(w, ControlCapabilities{ReadingContract: readingContract})
		case "/api/projects/p-touch/doc-reads":
			daily := make([]int, 91)
			cnt := 0
			if stage > 0 {
				cnt = 5
				daily[90] = 5
			}
			writeJSON(w, api.ProjectDocReadsResponse{
				ProjectID:         "p-touch",
				DatasetID:         "ds-touch",
				TodayDate:         "2026-12-15",
				ActiveSessions30d: 10,
				Dirs:              []api.ProjectDocReadDir{{Path: "docs", Sessions30d: cnt, DailySessions: daily}},
				Items:             []api.ProjectDocReadItem{{Path: "docs/guide.md", ExistsOnDisk: true, Sessions30d: cnt, DailySessions: daily}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	a := New(Config{
		ServiceURL:     srv.URL,
		ProjectControl: readingControlConfig(t, srv.URL),
		Projects:       []Project{{ID: "p-touch", Name: "TouchProj", Path: "/tmp/touch", Dataset: "ds-touch"}},
	}, nil)
	a.access.Loaded = true
	a.access.Next = time.Now().Add(time.Hour)
	a.monitor.EngineStatus = "已连接"
	updates := make(chan func(), 64)
	a.Update = func(fn func()) { updates <- fn }
	t.Cleanup(func() { a.cancelAndResetPanes() })

	a.navigateKind("知识", 0, "文档读取")
	st := a.docReadsStateFor(a.Config.Projects[0])
	drainReading(t, updates, func() bool { return st.Loaded && !st.Loading })
	if st.TreeOpen["docs"] != "" {
		t.Fatalf("0-read docs/ should stay collapsed initially, got %v", st.TreeOpen)
	}

	// Stage 1: SSE brings real non-zero reads while !TreeUserTouched -> docs/ auto-expands!
	stage = 1
	a.handleGatewayEvent(api.GatewayEvent{Kind: "session_updated", ProjectID: "p-touch", DatasetID: "ds-touch"})
	drainReading(t, updates, func() bool { return !st.Loading && st.Resp.Items[0].Sessions30d == 5 })
	if st.TreeOpen["docs"] == "" {
		t.Fatalf("expected docs/ to auto-expand when SSE delivers non-zero reads while !TreeUserTouched; treeOpen=%v", st.TreeOpen)
	}

	// User manually collapses docs/ -> TreeUserTouched=true -> subsequent SSE must respect manual collapse!
	tt := ui.NewTester(a.View, 1200, 820)
	tt.Frame()
	clickProjectUI(t, tt, "docs/")
	if !st.TreeUserTouched || st.TreeOpen["docs"] != "" {
		t.Fatalf("manual collapse should set TreeUserTouched=true and close docs/: touched=%v open=%v", st.TreeUserTouched, st.TreeOpen)
	}
	stage = 2
	a.handleGatewayEvent(api.GatewayEvent{Kind: "session_updated", ProjectID: "p-touch", DatasetID: "ds-touch"})
	drainReading(t, updates, func() bool { return !st.Loading })
	if st.TreeOpen["docs"] != "" {
		t.Fatalf("SSE after manual collapse must keep docs/ collapsed, got %v", st.TreeOpen)
	}
}

func TestDocReadsL1LongFilenameNoOverlapAndCountRightAligned(t *testing.T) {
	daily := make([]int, 91)
	daily[90] = 9
	a := New(Config{
		Projects: []Project{{ID: "p-long", Name: "LongProj", Path: "/tmp/long", Dataset: "ds-long"}},
	}, nil)
	t.Cleanup(func() { a.cancelAndResetPanes() })
	a.navigateKind("知识", 0, "文档读取")
	st := a.docReadsStateFor(a.Config.Projects[0])
	st.Loaded = true
	st.Loading = false
	st.Resp = api.ProjectDocReadsResponse{
		ProjectID:         "p-long",
		DatasetID:         "ds-long",
		TodayDate:         "2026-12-15",
		ActiveSessions30d: 100,
		Dirs: []api.ProjectDocReadDir{
			{Path: "docs", Sessions30d: 9, DailySessions: daily},
			{Path: "docs/engineering", Sessions30d: 9, DailySessions: daily},
			{Path: ".agents/skills", Sessions30d: 5, DailySessions: daily},
		},
		Items: []api.ProjectDocReadItem{
			{Path: "AGENTS.md", ExistsOnDisk: true, Sessions30d: 45, DailySessions: daily},
			{Path: ".agents/skills/verify-continuous-scenarios/SKILL.md", ExistsOnDisk: true, Sessions30d: 5, DailySessions: daily},
			{Path: ".agents/skills/plan-change-impact/SKILL.md", ExistsOnDisk: true, Sessions30d: 3, DailySessions: daily},
			{Path: "docs/a.md", ExistsOnDisk: true, Sessions30d: 2, DailySessions: daily},
			{Path: "docs/engineering/runtime-package-cleanup-incident-20261111.md", ExistsOnDisk: false, Sessions30d: 9, DailySessions: daily},
			{Path: "docs/engineering/workflow.md", ExistsOnDisk: true, Sessions30d: 7, DailySessions: daily},
		},
	}
	st.TreeOpen = map[string]string{"": "all", "docs": "full", "docs/engineering": "full", ".agents/skills": "full"}
	st.TreeUserTouched = true

	tt := ui.NewTester(a.View, 1200, 820)
	tt.Frame()
	if tt.HasText("…/") {
		t.Fatalf("expanded .agents/skills/ rendered anonymous '…/' prefix; texts=%v", tt.Texts())
	}
	foundVerifyPrefix, foundExactSkill := false, false
	for _, txt := range tt.Texts() {
		if strings.HasPrefix(txt, "verify-") && strings.HasSuffix(txt, "/") {
			foundVerifyPrefix = true
		}
		if txt == "SKILL.md" {
			foundExactSkill = true
		}
	}
	if !foundVerifyPrefix {
		t.Fatalf("expanded .agents/skills/ lost verify-* trailing '/' prefix; texts=%v", tt.Texts())
	}
	if !foundExactSkill {
		t.Fatalf("expanded .agents/skills/ truncated SKILL.md filename; texts=%v", tt.Texts())
	}
	// Check that no rendered text in the long filename row intrudes into the heatmap strip (starts at 11-16 tick X).
	tickRect, ok := tt.Find("11-16")
	if !ok {
		t.Fatalf("missing 11-16 axis tick; texts=%v", tt.Texts())
	}
	goneRect, ok := tt.Find(" · 已不在仓库")
	if !ok {
		t.Fatalf("missing removed suffix for long filename; texts=%v", tt.Texts())
	}
	if goneRect.X+goneRect.W > tickRect.X {
		t.Fatalf("long filename row intruded into heatmap strip: suffix right=%.1f > heat start=%.1f", goneRect.X+goneRect.W, tickRect.X)
	}
	// Check right-alignment of count numbers (45 vs 7) under right edge of right column.
	r45, ok45 := tt.Find("45")
	r7, ok7 := tt.Find("7")
	if !ok45 || !ok7 {
		t.Fatalf("missing session counts 45 (%v) or 7 (%v)", ok45, ok7)
	}
	diff := (r45.X + r45.W) - (r7.X + r7.W)
	if diff < -1.5 || diff > 1.5 {
		t.Fatalf("count right edges not aligned: 45 right=%.1f, 7 right=%.1f", r45.X+r45.W, r7.X+r7.W)
	}
}

func TestProjectFiveTabsUnifiedTransitionMotionAndIdleZeroCPU(t *testing.T) {
	a := projectUIFixture()
	a.access.Loaded = true
	a.access.Next = time.Now().Add(time.Hour)
	a.access.Directory = settings.AccessDirectory{
		Projects: []settings.AccessProject{{ID: a.Config.Projects[0].ID, Name: a.Config.Projects[0].Name, Dataset: a.Config.Projects[0].Dataset}},
	}
	q := a.settingsController.ProjectQueue(a.access.Directory.Projects[0])
	q.Loaded = true
	q.Next = time.Now().Add(time.Hour)
	// Seed docReads and forgotten panes so transitions render cleanly without network.
	daily := make([]int, 91)
	daily[90] = 3
	stDoc := a.docReadsStateFor(a.Config.Projects[0])
	stDoc.Loaded = true
	stDoc.Resp = api.ProjectDocReadsResponse{
		ProjectID:         a.Config.Projects[0].ID,
		DatasetID:         a.Config.Projects[0].Dataset,
		TodayDate:         "2026-12-15",
		ActiveSessions30d: 10,
		Items:             []api.ProjectDocReadItem{{Path: "AGENTS.md", ExistsOnDisk: true, Sessions30d: 3, DailySessions: daily}},
	}
	// Seed raw records and forgotten panes with loaded items so idle-settle checks measure
	// transition motion (empty states intentionally run ambient floating blocks).
	a.page, a.kind = "知识", "原始记录"
	rPane := a.state()
	rawSess := Item{ID: "sess-1", Dataset: a.Config.Projects[0].Dataset, Kind: "会话", Title: "示例会话", BodyLoaded: true, Session: &Session{ID: "sess-1", Dataset: a.Config.Projects[0].Dataset}}
	rPane.Loaded, rPane.Items, rPane.Selected = true, []Item{rawSess}, &rawSess
	a.page, a.kind = "知识", "遗忘盒子"
	fPane := a.state()
	fItem := Item{ID: "f-1", Dataset: a.Config.Projects[0].Dataset, Kind: "遗忘盒子", Title: "已遗忘旧结论", Body: "旧内容", BodyLoaded: true, ReadingState: "ready"}
	fPane.Loaded, fPane.Items, fPane.Selected = true, []Item{fItem}, &fItem
	a.page, a.kind = "知识", "知识"

	tt := ui.NewTester(a.View, 1200, 820)
	tt.Frame()
	// Settle initial frames.
	for range 80 {
		tt.Advance(20 * time.Millisecond)
		tt.Frame()
	}

	checkTabTransition := func(tabLabel string) {
		t.Helper()
		clickProjectUI(t, tt, tabLabel)
		if !tt.FramePending() {
			t.Fatalf("switching to tab %q did not trigger transition animation frame", tabLabel)
		}
		for range 100 {
			tt.Advance(20 * time.Millisecond)
			tt.Frame()
			if !tt.FramePending() {
				break
			}
		}
		if tt.FramePending() {
			t.Fatalf("tab %q transition did not settle to 0%% idle CPU after 2s", tabLabel)
		}
	}

	checkTabTransition("原始记录")
	checkTabTransition("文档读取")
	// Drill into L2 inside 文档读取, then switch directly to 遗忘盒子 — must keep unified UnderlineTabs + animate!
	a.openDocReadLevel2(a.Config.Projects[0], "AGENTS.md", "", "", "")
	tt.Frame()
	if stDoc.Level != 2 {
		t.Fatalf("expected L2 inside 文档读取")
	}
	// Check tab transition for 遗忘盒子 in both empty state (animates on enter) and populated state (settles to 0% idle CPU).
	clickProjectUI(t, tt, "遗忘盒子")
	if !tt.FramePending() {
		t.Fatalf("switching to empty 遗忘盒子 did not trigger transition animation frame")
	}
	// Now populate 遗忘盒子 directly (simulating loaded data) and verify it settles to 0% idle CPU.
	fPane = a.state()
	fPane.Loaded, fPane.Loading, fPane.Items, fPane.Selected = true, false, []Item{fItem}, &fItem
	tt.Frame()
	for range 100 {
		tt.Advance(20 * time.Millisecond)
		tt.Frame()
		if !tt.FramePending() {
			break
		}
	}
	if tt.FramePending() {
		t.Fatalf("populated 遗忘盒子 transition did not settle to 0%% idle CPU after 2s")
	}
	checkTabTransition("管理")
	checkTabTransition("文档读取")
	// Re-clicking active 文档读取 tab while on L2 returns to L1 via UnderlineTabsWithReselect!
	clickProjectUI(t, tt, "文档读取")
	tt.Frame()
	if stDoc.Level != 1 {
		t.Fatalf("re-clicking active 文档读取 tab from L2 did not return to L1: level=%d", stDoc.Level)
	}
}
