package app

import (
	"encoding/json"
	"fmt"
	"image/png"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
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
		{"core/AGENTS.md", "core/AGENTS.md", ""},
		{"docs/README.md", "docs/README.md", ""},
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
	// File row rendering for 1-level identity docs ("docs/README.md", "core/AGENTS.md") must NOT repeat "docs/" or "core/".
	a := projectUIFixture()
	ttRow := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).FillWidth().Children(func() {
			a.renderSessionFileRow(c, "row-docs-readme", "ds", "docs/README.md", "")
			a.renderSessionFileRow(c, "row-core-agents", "ds", "core/AGENTS.md", "core/AGENTS.md")
		})
	}, 680, 120)
	ttRow.Frame()
	if !slices.Contains(ttRow.Texts(), "docs/README.md") || slices.Contains(ttRow.Texts(), "docs/") {
		t.Fatalf("renderSessionFileRow duplicated docs/ suffix for docs/README.md: %v", ttRow.Texts())
	}
	if !slices.Contains(ttRow.Texts(), "core/AGENTS.md") || slices.Contains(ttRow.Texts(), "core/") {
		t.Fatalf("renderSessionFileRow duplicated core/ suffix for core/AGENTS.md: %v", ttRow.Texts())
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
	if tt.HasText("在原始记录中打开 ›") || tt.HasText("在原始记录中打开") {
		t.Fatalf("L3 must not render removed '在原始记录中打开 ›' button; texts=%v", tt.Texts())
	}
	for _, want := range []string{docReadPromptButtonLabel, "召回记忆", "读取 2 个文件"} {
		if !tt.HasText(want) {
			t.Fatalf("L3 session reading missing %q; texts=%v", want, tt.Texts())
		}
	}
	clickProjectUI(t, tt, "召回记忆")
	tt.Frame()
	if !tt.HasText("本场没有召回记忆") {
		t.Fatalf("L3 Recall tab missing '本场没有召回记忆'; texts=%v", tt.Texts())
	}
	clickProjectUI(t, tt, "读取 2 个文件")
	tt.Frame()
	for _, want := range []string{"共 2 个项目文档 · 含子会话 1 个", "core/AGENTS.md", "子会话读取", "boundaries.md"} {
		if !tt.HasText(want) {
			t.Fatalf("L3 Doc Reads tab missing %q; texts=%v", want, tt.Texts())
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
	// Session with only .go and .git/* reads shows "读取文档" tab and "没有读取项目文档" empty state.
	a := projectUIFixture()
	rawSess := Item{
		ID: "sess-go-only", Dataset: "ds", Kind: "会话", Title: "纯代码阅读",
		Session: &Session{ID: "sess-go-only", Dataset: "ds", ArchiveBacked: true},
	}
	sessItem, page := sessionItemFromHistoryPage(rawSess, SessionHistoryPage{
		Paging: true,
		SessionDetail: SessionDetail{
			Session:                *rawSess.Session,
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
	})
	p := &pane{Selected: &sessItem, SourcePage: page}
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Grow(1).MinHeight(0).FillWidth().Children(func() {
			a.renderGlobalSessionDetail(c, p, "Demo", sessItem, nil)
		})
	}, 900, 480)
	tt.Frame()
	clickProjectUI(t, tt, "读取文档")
	tt.Frame()
	if !tt.HasText("没有读取项目文档") {
		t.Fatalf("session reading only .go and .git/* should show 没有读取项目文档: %v", tt.Texts())
	}
}

func TestSessionSummaryPreFeatureNotRecordedAndKnowledgeRecallUsage4States(t *testing.T) {
	// 1. Pre-feature session (SessionRecallsRecorded=false, 0 recalls) shows unrecorded notice in Recall tab and subagent reads in Doc Reads tab.
	a := projectUIFixture()
	rawSess := Item{
		ID: "sess-old", Dataset: "ds", Kind: "会话", Title: "旧会话",
		Session: &Session{ID: "sess-old", Dataset: "ds", ArchiveBacked: true},
	}
	sessItem, page := sessionItemFromHistoryPage(rawSess, SessionHistoryPage{
		Paging: true,
		SessionDetail: SessionDetail{
			Session:                *rawSess.Session,
			Label:                  "旧会话",
			Count:                  1,
			SessionRecallsRecorded: false,
			QAs: []QA{{
				ID:                 "q1",
				Question:           "读一下",
				Answer:             "好的",
				ReadPaths:          []string{"AGENTS.md"},
				PostErrorReadPaths: []string{"AGENTS.md"},
				SubagentReadPaths:  []string{"docs/sub.md"},
			}},
		},
	})
	p := &pane{Selected: &sessItem, SourcePage: page}
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Grow(1).MinHeight(0).FillWidth().Children(func() {
			a.renderGlobalSessionDetail(c, p, "Demo", sessItem, nil)
		})
	}, 900, 520)
	tt.Frame()
	if !tt.HasText("召回记忆") || !tt.HasText("读取 2 个文件") {
		t.Fatalf("session tabs missing 召回记忆 or 读取 2 个文件: %v", tt.Texts())
	}
	clickProjectUI(t, tt, "召回记忆")
	tt.Frame()
	if !tt.HasText("该会话早于召回记录功能，未记录") {
		t.Fatalf("pre-feature session Recall tab missing unrecorded recall notice: %v", tt.Texts())
	}
	clickProjectUI(t, tt, "读取 2 个文件")
	tt.Frame()
	if !tt.HasText("共 2 个项目文档 · 含子会话 1 个") || !tt.HasText("AGENTS.md") || !tt.HasText("子会话读取") || !tt.HasText("sub.md") {
		t.Fatalf("Doc Reads tab missing files or subagent heading: %v", tt.Texts())
	}
	if tt.HasText("报错后补读") {
		t.Fatalf("Doc Reads tab must not show Step 3 报错后补读 tag: %v", tt.Texts())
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

func TestDocReadsAnalysisPromptCopyL2AndL3(t *testing.T) {
	const (
		projectID = "proj-prompt"
		datasetID = "proj-prompt-ds"
		sessionID = "sess-prompt-1"
	)
	daily12 := make([]int, 91)
	daily12[90] = 6
	daily12[88] = 6

	a := New(Config{
		Projects: []Project{{ID: projectID, Name: "Memlane", Path: "/tmp/memlane", Dataset: datasetID}},
	}, nil)
	t.Cleanup(func() { a.cancelAndResetPanes() })
	a.navigateKind("知识", 0, "文档读取")
	p := a.Config.Projects[0]
	st := a.docReadsStateFor(p)
	st.Loaded = true
	st.Loading = false
	st.Resp = api.ProjectDocReadsResponse{
		ProjectID:         projectID,
		DatasetID:         datasetID,
		TodayDate:         "2026-12-15",
		ActiveSessions30d: 15,
		ActiveSessions90d: 25,
		Items: []api.ProjectDocReadItem{
			{Path: "core/AGENTS.md", ExistsOnDisk: true, RootSessionCount: 16, DailySessions: daily12, Sessions30d: 12, Sessions90d: 16, LastReadAt30d: "2026-12-15T09:00:00Z", LastReadAt90d: "2026-12-15T09:00:00Z"},
			{Path: ".trae/skills/handoff/SKILL.md", ExistsOnDisk: true, RootSessionCount: 0, Sessions30d: 0, Sessions90d: 0},
			{Path: "docs/removed.md", ExistsOnDisk: false, GitIgnored: true, RootSessionCount: 2, Sessions30d: 2, Sessions90d: 2, LastReadAt30d: "2026-12-10T09:00:00Z"},
		},
	}

	// 1. L2 0-hit Skill document: EmptyState hint + tooltip + copied feedback + adaptive zero-hit & Skill checks.
	st.Level = 2
	st.SelectedPath = ".trae/skills/handoff/SKILL.md"
	st.SessionsLoaded = true
	st.SessionsLoading = false
	st.Sessions = nil
	st.SessionsTotal = 0

	tt := ui.NewTester(a.View, 1200, 820)
	tt.SetPreferences(ui.Preferences{ReduceMotion: true})
	tt.Frame()

	if !tt.HasText(docReadPromptButtonLabel) {
		t.Fatalf("L2 0-hit view missing %q button; texts=%v", docReadPromptButtonLabel, tt.Texts())
	}
	if !tt.HasText("切换到 90 天可查看更早的记录。也可点击右上角「复制分析 Prompt」，粘贴到编码 Agent 排查未命中原因。") {
		t.Fatalf("L2 0-hit EmptyState missing diagnostic prompt guidance; texts=%v", tt.Texts())
	}
	btnRect, ok := tt.Find(docReadPromptButtonLabel)
	if !ok {
		t.Fatalf("could not locate L2 %q button", docReadPromptButtonLabel)
	}
	tt.Move(btnRect.X+btnRect.W/2, btnRect.Y+btnRect.H/2)
	tt.Advance(800 * time.Millisecond)
	tt.Frame()
	if !tt.HasText(docReadPromptL2Tooltip) {
		t.Fatalf("hovering L2 prompt button did not display L2 tooltip; texts=%v", tt.Texts())
	}

	clickProjectUI(t, tt, docReadPromptButtonLabel)
	tt.Frame()
	l2ZeroClip := tt.Clipboard()
	for _, want := range []string{
		"`.trae/skills/handoff/SKILL.md`",
		"Memlane（近 30 天共 3 篇项目文档/Skill，其中 2 篇被读取）",
		"0 / 15 场读文档会话（0.0%）",
		"统计口径：Memlane 仅统计 Agent 的**显式读文件工具调用**",
		"新建/改名核查",
		"Skill 触发核查",
		"disable-model-invocation: true",
		"零命中原因排查",
		"保持现状，无需修改",
	} {
		if !strings.Contains(l2ZeroClip, want) {
			t.Fatalf("L2 0-hit Skill prompt missing %q:\n%s", want, l2ZeroClip)
		}
	}
	if !tt.HasText("已复制") || !tt.HasText(docReadPromptCopiedHint) {
		t.Fatalf("L2 copied state or inline hint missing after clicking prompt button; texts=%v", tt.Texts())
	}
	// Move pointer off button so tooltip closes, advance past 3.5s, and verify idle settle (0% CPU).
	tt.Move(10, 10)
	tt.Advance(4 * time.Second)
	tt.Frame()
	if tt.HasText("已复制") || tt.HasText(docReadPromptCopiedHint) || !tt.HasText(docReadPromptButtonLabel) {
		t.Fatalf("L2 copied feedback did not expire cleanly after 3.5s; texts=%v", tt.Texts())
	}
	if tt.FramePending() {
		t.Fatalf("L2 prompt button left pending animation/timer frame after expiry")
	}

	// 2. L2 populated rule document (core/AGENTS.md): 90d comparison + recent session sample + rule-hierarchy hint.
	st.SelectedPath = "core/AGENTS.md"
	st.SessionsTotal = 1
	st.Sessions = []api.ProjectDocReadSessionItem{{
		ID: sessionID, DatasetID: datasetID, SessionID: sessionID,
		UserID: "codex-1", AgentID: "codex-1", Agent: "codex",
		Title: "核对模块边界约束", ReadTurns: []int{1}, LastReadAt: "2026-12-15T09:00:00Z",
	}}
	tt.Frame()
	clickProjectUI(t, tt, docReadPromptButtonLabel)
	tt.Frame()
	l2RuleClip := tt.Clipboard()
	for _, want := range []string{
		"`core/AGENTS.md`",
		"12 / 15 场读文档会话（80.0%）",
		"近 90 天对照：16 / 25 场（64.0%）",
		"Codex · 第 1 轮读取：《核对模块边界约束》",
		"规则层级核查",
		"会话意图对照",
	} {
		if !strings.Contains(l2RuleClip, want) {
			t.Fatalf("L2 rule prompt missing %q:\n%s", want, l2RuleClip)
		}
	}

	// 3. L3 session view: breadcrumb button + tooltip + turn/co-read/post-error/recall context + revocation guard.
	avail := true
	sessItem := Item{
		ID: sessionID, Dataset: datasetID, Kind: "会话", Title: "核对模块边界约束",
		Date: "2026-12-15T09:00:00Z",
		Session: &Session{
			ID: sessionID, Dataset: datasetID, User: "codex-1", Agent: "codex-1", AgentKind: "codex",
			ArchiveBacked: true,
		},
	}
	page := SessionHistoryPage{
		Paging: true,
		Limit:  20,
		SessionDetail: SessionDetail{
			Session:                *sessItem.Session,
			Label:                  "核对模块边界约束",
			Count:                  1,
			HistoryAvailable:       &avail,
			SessionRecallsRecorded: true,
			SessionRecalls: []api.SessionRecallHit{{
				DatasetID: datasetID, DocumentID: "mem-1", Title: "core 与 kit 单向分层边界",
			}},
			QAs: []QA{{
				ID:                 "qa-1",
				ArchiveID:          "arch-1",
				Question:           "修改 core/engine 前先检查分层红线并修复编译报错",
				Answer:             "已阅读 core/AGENTS.md 与 boundaries.md。",
				ReadPaths:          []string{"core/AGENTS.md"},
				PostErrorReadPaths: []string{"core/AGENTS.md"},
				SubagentReadPaths:  []string{"docs/architecture/boundaries.md"},
			}},
		},
	}
	loadedItem, loadedPage := sessionItemFromHistoryPage(sessItem, page)
	st.Level = 3
	st.L3Loading = false
	st.L3Error = ""
	st.SelectedSession = &st.Sessions[0]
	st.L3Pane = pane{
		Selected:          &loadedItem,
		SourcePage:        loadedPage,
		HighlightReadPath: "core/AGENTS.md",
		Tools:             map[string]bool{},
	}
	tt.Move(10, 10)
	tt.Advance(4 * time.Second)
	tt.Frame()

	if tt.HasText("在原始记录中打开 ›") || tt.HasText("在原始记录中打开") {
		t.Fatalf("L3 must not render '在原始记录中打开 ›'; texts=%v", tt.Texts())
	}
	l3BtnRect, ok := tt.Find(docReadPromptButtonLabel)
	if !ok {
		t.Fatalf("L3 breadcrumb missing %q button; texts=%v", docReadPromptButtonLabel, tt.Texts())
	}
	// Verify button sits inside the 36px breadcrumb bar on the right side.
	crumbBack, ok := tt.Find("‹ 文档读取")
	if !ok || l3BtnRect.X <= crumbBack.X+200 || math.Abs(float64((l3BtnRect.Y+l3BtnRect.H/2)-(crumbBack.Y+crumbBack.H/2))) > 4 {
		t.Fatalf("L3 prompt button (%+v) not aligned on right side of 36px breadcrumb (%+v)", l3BtnRect, crumbBack)
	}
	tt.Move(l3BtnRect.X+l3BtnRect.W/2, l3BtnRect.Y+l3BtnRect.H/2)
	tt.Advance(800 * time.Millisecond)
	tt.Frame()
	if !tt.HasText(docReadPromptL3Tooltip) {
		t.Fatalf("hovering L3 prompt button did not display L3 tooltip; texts=%v", tt.Texts())
	}

	clickProjectUI(t, tt, docReadPromptButtonLabel)
	tt.Frame()
	l3Clip := tt.Clipboard()
	for _, want := range []string{
		"`core/AGENTS.md` **为什么在这场会话中被命中**",
		"会话：《核对模块边界约束》（Agent：Codex）",
		"首轮提问：「修改 core/engine 前先检查分层红线并修复编译报错」",
		"同场文档广度：本场会话共读取 2 篇项目文档",
		"第 1 轮（直接读取/报错后补读）：同轮还读取 `docs/architecture/boundaries.md` 共 1 篇",
		"本场召回记忆（可能包含路径线索）：core 与 kit 单向分层边界",
		"12 / 15 场读文档会话（80.0%）",
		"评估 `80.0%` 的命中率是否符合该文档定位",
	} {
		if !strings.Contains(l3Clip, want) {
			t.Fatalf("L3 diagnostic prompt missing %q:\n%s", want, l3Clip)
		}
	}
	if !tt.HasText("已复制") || !tt.HasText(docReadPromptCopiedHint) {
		t.Fatalf("L3 copied feedback or inline hint missing; texts=%v", tt.Texts())
	}

	// Revocation / unavailable history guard: button must immediately disappear.
	unavail := false
	loadedItem.Detail.HistoryAvailable = &unavail
	tt.Frame()
	if tt.HasText(docReadPromptButtonLabel) || tt.HasText("已复制") {
		t.Fatalf("L3 prompt button must be withdrawn when session history is unavailable; texts=%v", tt.Texts())
	}
}

func TestDocReadsL3GlobalScrollAlignmentAndSubagentMargins(t *testing.T) {
	const (
		projectID = "proj-l3-geom"
		datasetID = "proj-l3-geom-ds"
		sessionID = "sess-sub-1"
		winW      = 1200
		winH      = 820
	)
	avail := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/capabilities":
			writeJSON(w, ControlCapabilities{ReadingContract: readingContract})
		case "/api/raw-records/session-history":
			qas := make([]QA, 0, 8)
			for i := range 8 {
				rp := []string(nil)
				subRP := []string(nil)
				if i == 0 {
					// Subagent-only read so openDocReadLevel3 exercises !directMatched -> sessionTabDocReads!
					subRP = []string{"docs/README.md"}
				}
				qas = append(qas, QA{
					ID:                fmt.Sprintf("qa-%d", i+1),
					ArchiveID:         fmt.Sprintf("arch-%d", i+1),
					Question:          fmt.Sprintf("第 %d 轮：请核对 docs/README.md 索引与模块架构说明", i+1),
					Answer:            "已完成文档核对并保持单向分层边界与 680px 阅读列几何严格一致。",
					ReadPaths:         rp,
					SubagentReadPaths: subRP,
				})
			}
			writeJSON(w, SessionHistoryPage{
				Paging:      true,
				Limit:       20,
				ParentLabel: "主控会话：全局视觉与对齐收口",
				SessionDetail: SessionDetail{
					Session: Session{
						ID: sessionID, Dataset: datasetID, User: "agy-1", Agent: "agy-1", AgentKind: "antigravity",
						ArchiveBacked: true, IsSubagent: true, ParentSessionID: "sess-parent-1", Updated: "2026-12-15T10:00:00Z",
					},
					Label:                  "子会话：审查 docs/README.md 路由",
					Count:                  len(qas),
					HistoryAvailable:       &avail,
					SessionRecallsRecorded: true,
					QAs:                    qas,
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	a := New(Config{
		ServiceURL:     srv.URL,
		ProjectControl: readingControlConfig(t, srv.URL),
		Projects:       []Project{{ID: projectID, Name: "Memlane", Path: "/tmp/geom", Dataset: datasetID}},
	}, nil)
	a.access.Loaded = true
	a.access.Next = time.Now().Add(time.Hour)
	a.monitor.EngineStatus = "已连接"
	updates := make(chan func(), 64)
	a.Update = func(fn func()) { updates <- fn }
	t.Cleanup(func() { a.cancelAndResetPanes() })

	a.navigateKind("知识", 0, "文档读取")
	p := a.Config.Projects[0]
	st := a.docReadsStateFor(p)
	st.Loaded = true
	st.SelectedPath = "docs/README.md"
	a.openDocReadLevel3(st, p, api.ProjectDocReadSessionItem{
		ID: sessionID, DatasetID: datasetID, SessionID: sessionID,
		UserID: "agy-1", AgentID: "agy-1", Agent: "antigravity",
		Title: "子会话：审查 docs/README.md 路由", ViaSubagent: true, IsSubagent: true, ParentSessionID: "sess-parent-1",
	})
	drainReading(t, updates, func() bool { return !st.L3Loading && st.L3Pane.SourcePage != nil })

	// 1. Verify !directMatched automatically selected sessionTabDocReads ("读取 1 个文件"), and "docs/README.md" has NO duplicate "docs/".
	if activeSessionTab(&st.L3Pane, *st.L3Pane.Selected) != sessionTabDocReads {
		t.Fatalf("expected !directMatched to auto-select sessionTabDocReads, got %q", activeSessionTab(&st.L3Pane, *st.L3Pane.Selected))
	}
	tt := ui.NewTester(a.View, winW, winH)
	tt.SetPreferences(ui.Preferences{ReduceMotion: true})
	tt.Frame()
	if !slices.Contains(tt.Texts(), "docs/README.md") || slices.Contains(tt.Texts(), "docs/") {
		t.Fatalf("L3 Doc Reads tab rendered duplicate docs/ suffix for docs/README.md: %v", tt.Texts())
	}

	// Switch to 问答 tab to measure 680px alignment across subagent banner, toolbar, controls, and QA cards!
	clickProjectUI(t, tt, "问答")
	tt.Frame()

	// Expected centered 680px column inside 980px right pane (winW=1200 - sidebarW=220): X=370, W=680, Right=1050.
	const wantLeft = 370.0
	const wantRight = 1050.0

	toolbarRect, ok := tt.Find("会话内容工具栏")
	if !ok {
		t.Fatalf("missing 会话内容工具栏 in L3; texts=%v", tt.Texts())
	}
	segRect, ok := tt.Find("会话内容类型")
	if !ok {
		t.Fatalf("missing 会话内容类型 segmented control in L3")
	}
	refreshRect, ok := tt.Find("重新读取会话")
	if !ok {
		t.Fatalf("missing 重新读取会话 button in L3")
	}
	toggleRect, ok := tt.Find("读取 1 个文件 · docs/README.md")
	if !ok {
		t.Fatalf("missing per-QA read paths toggle in L3; texts=%v", tt.Texts())
	}
	userLabelRect, ok := tt.Find("上游消息")
	if !ok {
		userLabelRect, ok = tt.Find("用户")
	}
	if !ok {
		t.Fatalf("missing QA prompt role label in L3; texts=%v", tt.Texts())
	}

	// Check strict 680px left & right alignment (Item 5: zero double Sp10=40px shrinkage!).
	if math.Abs(float64(toolbarRect.X)-wantLeft) > 1.0 || math.Abs(float64(toolbarRect.X+toolbarRect.W)-wantRight) > 1.0 {
		t.Fatalf("L3 toolbar misaligned: rect=%+v, want X=%.1f..%.1f", toolbarRect, wantLeft, wantRight)
	}
	if math.Abs(float64(segRect.X)-wantLeft) > 1.0 {
		t.Fatalf("L3 segmented tabs left X=%.1f, want %.1f", segRect.X, wantLeft)
	}
	if math.Abs(float64(refreshRect.X+refreshRect.W)-wantRight) > 1.0 {
		t.Fatalf("L3 refresh button right X=%.1f, want %.1f", refreshRect.X+refreshRect.W, wantRight)
	}
	if math.Abs(float64(toggleRect.X)-wantLeft) > 1.0 || math.Abs(float64(toggleRect.X+toggleRect.W)-wantRight) > 1.0 {
		t.Fatalf("L3 QA row width shrunk by double padding: rect=%+v, want X=%.1f..%.1f (W=680)", toggleRect, wantLeft, wantRight)
	}
	// QA prompt card has 16px internal horizontal padding around role label, so roleLabel.X == wantLeft + 16 + 1px border (387).
	if userLabelRect.X < wantLeft+14 || userLabelRect.X > wantLeft+20 {
		t.Fatalf("L3 QA prompt card text X=%.1f does not match 680px card left border %.1f + 16px pad", userLabelRect.X, wantLeft)
	}

	// Check Item 6: symmetric sp4 (16px) vertical spacing around subagentContext (< 返回主会话 banner).
	// subagentContext has 12px (sp3) internal padding + 1px border around the 24px back button ("返回主会话"):
	// bannerTop = backBtn.Y - 13, bannerBot = backBtn.Y + backBtn.H + 13.
	crumbBack, ok := tt.Find("‹ 文档读取")
	if !ok {
		t.Fatalf("missing breadcrumb back button")
	}
	subBack, ok := tt.Find("返回主会话")
	if !ok {
		t.Fatalf("missing 返回主会话 button in subagent banner")
	}
	crumbBottom := (crumbBack.Y + crumbBack.H/2) + listHeaderH/2
	bannerTop := subBack.Y - (sp3 + 1)
	bannerBottom := subBack.Y + subBack.H + (sp3 + 1)
	topGap := bannerTop - crumbBottom
	botGap := toolbarRect.Y - bannerBottom
	if math.Abs(float64(topGap-sp4)) > 2.0 || math.Abs(float64(botGap-sp4)) > 2.0 {
		t.Fatalf("subagentContext vertical margins not symmetric sp4 (16px): topGap=%.1f botGap=%.1f (crumbBot=%.1f banner=%.1f..%.1f toolbarY=%.1f)",
			topGap, botGap, crumbBottom, bannerTop, bannerBottom, toolbarRect.Y)
	}

	// Check Item 4: global scrolling moves header + tabs + QA together inside one full-height list!
	scrollKey := sessionDetailScrollKey(&st.L3Pane, *st.L3Pane.Selected)
	scroll := projectDetailScroll(&st.L3Pane, scrollKey)
	beforeToolbarY := toolbarRect.Y
	scroll.Y = 90
	tt.Frame()
	afterToolbarRect, ok := tt.Find("会话内容工具栏")
	if !ok || afterToolbarRect.Y >= beforeToolbarY-40 {
		t.Fatalf("L3 header did not scroll globally with body: beforeY=%.1f afterY=%.1f", beforeToolbarY, afterToolbarRect.Y)
	}
}

func TestCaptureDocReadsVisualCheckScreenshots(t *testing.T) {
	outDir := os.Getenv("MEMLANE_CAPTURE_DOC_READS_DIR")
	if outDir == "" {
		t.Skip("set MEMLANE_CAPTURE_DOC_READS_DIR to render doc-reads L2/L3 @2x visual verification PNGs")
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", outDir, err)
	}
	save := func(name string, a *App, tt *ui.Tester, dark bool) {
		t.Helper()
		a.SetAppearancePreferenceForTest(dark)
		tt.SetScale(2)
		tt.SetDark(dark)
		tt.SetPreferences(ui.Preferences{ReduceMotion: true})
		tt.Frame()
		tt.Frame()
		suffix := "light"
		if dark {
			suffix = "dark"
		}
		p := filepath.Join(outDir, name+"-"+suffix+".png")
		f, err := os.Create(p)
		if err != nil {
			t.Fatalf("create %s: %v", p, err)
		}
		if err := png.Encode(f, tt.Image()); err != nil {
			_ = f.Close()
			t.Fatalf("encode %s: %v", p, err)
		}
		_ = f.Close()
	}

	daily := make([]int, 91)
	daily[90] = 5
	daily[89] = 3
	daily[86] = 4
	daily[82] = 2

	for _, dark := range []bool{false, true} {
		a := New(Config{
			Projects: []Project{{ID: "p-vis", Name: "Memlane", Path: "/tmp/vis", Dataset: "ds-vis"}},
		}, nil)
		a.navigateKind("知识", 0, "文档读取")
		proj := a.Config.Projects[0]
		st := a.docReadsStateFor(proj)
		st.Loaded = true
		st.Resp = api.ProjectDocReadsResponse{
			ProjectID: "p-vis", DatasetID: "ds-vis", TodayDate: "2026-12-15",
			ActiveSessions30d: 24, ActiveSessions90d: 40,
			Items: []api.ProjectDocReadItem{
				{Path: "docs/README.md", ExistsOnDisk: true, RootSessionCount: 14, DailySessions: daily, Sessions30d: 14, Sessions90d: 18, LastReadAt30d: "2026-12-15T10:00:00Z"},
				{Path: ".trae/skills/handoff/SKILL.md", ExistsOnDisk: true},
			},
		}

		// 1. L2 zero-hit
		st.Level = 2
		st.SelectedPath = ".trae/skills/handoff/SKILL.md"
		st.SessionsLoaded = true
		tt := ui.NewTester(a.View, 1200, 820)
		save("doc-reads-l2-zero", a, tt, dark)

		// 2. L2 populated + copied inline feedback
		st.SelectedPath = "docs/README.md"
		st.SessionsTotal = 2
		st.Sessions = []api.ProjectDocReadSessionItem{
			{ID: "s1", DatasetID: "ds-vis", SessionID: "s1", Agent: "antigravity", Title: "收口文档读取 L3 全局滚动与 680px 对齐", ReadTurns: []int{1, 3}, LastReadAt: "2026-12-15T10:00:00Z"},
			{ID: "s2", DatasetID: "ds-vis", SessionID: "s2", Agent: "codex", Title: "核对架构索引与模块护栏路由", ViaSubagent: true, IsSubagent: true, LastReadAt: "2026-12-14T16:20:00Z"},
		}
		save("doc-reads-l2-populated", a, tt, dark)
		clickProjectUI(t, tt, docReadPromptButtonLabel)
		save("doc-reads-l2-copied", a, tt, dark)

		// 3. L3 subagent session (QA tab with expanded read paths + Doc Reads tab)
		avail := true
		rawSess := Item{
			ID: "s2", Dataset: "ds-vis", Kind: "会话", Title: "收口文档读取 L3 全局滚动与 680px 对齐",
			Date: "2026-12-15T10:00:00Z", ParentTitle: "主控会话：全局视觉与交互打磨",
			Session: &Session{
				ID: "s2", Dataset: "ds-vis", User: "agy", Agent: "agy", AgentKind: "antigravity",
				ArchiveBacked: true, IsSubagent: true, ParentSessionID: "s-parent",
			},
		}
		item, page := sessionItemFromHistoryPage(rawSess, SessionHistoryPage{
			Paging: true, Limit: 20, ParentLabel: "主控会话：全局视觉与交互打磨",
			SessionDetail: SessionDetail{
				Session: *rawSess.Session, Label: rawSess.Title, Count: 2, HistoryAvailable: &avail, SessionRecallsRecorded: true,
				SessionRecalls: []api.SessionRecallHit{{DatasetID: "ds-vis", DocumentID: "m1", Title: "三栏与单栏阅读区统一 680px 正文最大宽度"}},
				QAs: []QA{
					{
						ID: "q1", ArchiveID: "a1",
						Question:          "检查文档读取 L3 的滚动条为什么只有半截，以及子会话返回横幅为什么贴着 Gemini App 图标？",
						Answer:            "已定位根因：将头部与问答列表统一收拢进全宽 `VirtualizedList`，保证滚动条贴紧窗口最右侧，且所有行严格居中对齐 `680px`。",
						ReadPaths:         []string{"docs/README.md", "app/AGENTS.md"},
						SubagentReadPaths: []string{"docs/design/visual-standards-v4-20261120.md"},
					},
					{
						ID: "q2", ArchiveID: "a2",
						Question:  "顺便确认 `docs/README.md` 在文件列表里不会重复显示 `docs/` 后缀。",
						Answer:    "已修复 `docIdentityNameAndDir`，一级子目录同名标识文档不再重复输出目录后缀。",
						ReadPaths: []string{"docs/README.md"},
					},
				},
			},
		})
		st.Level = 3
		st.SelectedSession = &st.Sessions[0]
		st.PromptCopiedKey, st.PromptCopiedAt = "", time.Time{}
		st.L3Pane = pane{
			Selected:          &item,
			SourcePage:        page,
			HighlightReadPath: "docs/README.md",
			Tools:             map[string]bool{item.Key() + "/rp/q:q1": true},
		}
		save("doc-reads-l3-subagent-qa", a, tt, dark)
		clickProjectUI(t, tt, "读取 3 个文件")
		save("doc-reads-l3-subagent-files", a, tt, dark)
		a.cancelAndResetPanes()
	}
}

func TestDocReadsR1ReviewP1Regressions(t *testing.T) {
	const (
		projectID = "proj-r1-reg"
		datasetID = "proj-r1-reg-ds"
	)
	docReadsGate := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/capabilities":
			writeJSON(w, ControlCapabilities{ReadingContract: readingContract})
		case "/api/projects/" + projectID + "/doc-reads":
			<-docReadsGate
			daily := make([]int, 91)
			daily[90] = 6
			daily[88] = 6
			writeJSON(w, api.ProjectDocReadsResponse{
				ProjectID:         projectID,
				DatasetID:         datasetID,
				TodayDate:         "2026-12-15",
				ActiveSessions30d: 15,
				ActiveSessions90d: 25,
				Items: []api.ProjectDocReadItem{
					{Path: "core/AGENTS.md", ExistsOnDisk: true, RootSessionCount: 12, DailySessions: daily, Sessions30d: 12, Sessions90d: 16, LastReadAt30d: "2026-12-15T09:00:00Z"},
				},
			})
		case "/api/projects/" + projectID + "/doc-reads/sessions":
			writeJSON(w, api.ProjectDocReadSessionsResponse{
				Path:  r.URL.Query().Get("path"),
				Total: 1,
				Items: []api.ProjectDocReadSessionItem{{
					ID: "sess-sub", DatasetID: datasetID, SessionID: "sess-sub",
					UserID: "agy", AgentID: "agy", Agent: "antigravity",
					Title: "子会话：核对分层", ReadTurns: []int{4}, IsSubagent: true, LastReadAt: "2026-12-15T09:00:00Z",
				}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	a := New(Config{
		ServiceURL:     srv.URL,
		ProjectControl: readingControlConfig(t, srv.URL),
		Projects:       []Project{{ID: projectID, Name: "Memlane", Path: "/tmp/r1", Dataset: datasetID}},
	}, nil)
	a.access.Loaded = true
	a.access.Next = time.Now().Add(time.Hour)
	a.monitor.EngineStatus = "已连接"
	updates := make(chan func(), 64)
	a.Update = func(fn func()) { updates <- fn }
	t.Cleanup(func() { a.cancelAndResetPanes() })

	// 1. P1-5 (R1-B2): openDocReadsForPath with "./Core/AGENTS.md" before st.Resp finishes must NOT render 复制分析 Prompt
	// (preventing fake 0-hit prompt copy), and once st.Resp arrives must match "core/AGENTS.md" case-insensitively!
	a.openDocReadsForPath(datasetID, "./Core/AGENTS.md")
	p := a.Config.Projects[0]
	st := a.docReadsStateFor(p)
	if st.SelectedPath != "Core/AGENTS.md" {
		t.Fatalf("openDocReadsForPath did not normalize leading ./ prefix: got %q", st.SelectedPath)
	}
	drainReading(t, updates, func() bool { return st.SessionsLoaded && !st.SessionsLoading })
	tt := ui.NewTester(a.View, 1200, 820)
	tt.SetPreferences(ui.Preferences{ReduceMotion: true})
	tt.Frame()
	if st.Loaded || !st.Loading {
		t.Fatalf("expected doc-reads matrix still loading before gate release: loaded=%v loading=%v", st.Loaded, st.Loading)
	}
	if tt.HasText(docReadPromptButtonLabel) {
		t.Fatalf("L2 must gate %q while st.Resp is still loading; texts=%v", docReadPromptButtonLabel, tt.Texts())
	}

	close(docReadsGate)
	drainReading(t, updates, func() bool { return st.Loaded && !st.Loading })
	tt.Frame()
	if !tt.HasText(docReadPromptButtonLabel) {
		t.Fatalf("L2 missing %q after st.Resp finished loading; texts=%v", docReadPromptButtonLabel, tt.Texts())
	}
	clickProjectUI(t, tt, docReadPromptButtonLabel)
	tt.Frame()
	l2Prompt := tt.Clipboard()
	if !strings.Contains(l2Prompt, "`core/AGENTS.md`") || !strings.Contains(l2Prompt, "12 / 15 场读文档会话（80.0%）") {
		t.Fatalf("L2 normalized path match failed for ./Core/AGENTS.md:\n%s", l2Prompt)
	}

	// 2. P1-6 (R1-B3): L3 subagent -> "< 返回主会话" must NOT leak initial subagent's IsSubagent or ReadTurns into parent prompt.
	avail := true
	parentRaw := Item{
		ID: "sess-root", Dataset: datasetID, Kind: "会话", Title: "主控会话：架构巡检",
		Date: "2026-12-15T09:00:00Z",
		Session: &Session{
			ID: "sess-root", Dataset: datasetID, User: "agy", Agent: "agy", AgentKind: "antigravity",
			ArchiveBacked: true, IsSubagent: false,
		},
	}
	parentItem, parentPage := sessionItemFromHistoryPage(parentRaw, SessionHistoryPage{
		Paging: true, Limit: 20,
		SessionDetail: SessionDetail{
			Session: *parentRaw.Session, Label: parentRaw.Title, Count: 1, HistoryAvailable: &avail, SessionRecallsRecorded: true,
			QAs: []QA{{ID: "q-root", ArchiveID: "a-root", Question: "派发子代理检查分层约束", Answer: "已派发。"}},
		},
	})
	subRaw := Item{
		ID: "sess-sub", Dataset: datasetID, Kind: "会话", Title: "子会话：核对分层",
		Date: "2026-12-15T09:05:00Z", ParentTitle: parentRaw.Title,
		Session: &Session{
			ID: "sess-sub", Dataset: datasetID, User: "agy", Agent: "agy", AgentKind: "antigravity",
			ArchiveBacked: true, IsSubagent: true, ParentSessionID: "sess-root",
		},
	}
	subItem, subPage := sessionItemFromHistoryPage(subRaw, SessionHistoryPage{
		Paging: true, Limit: 20, ParentLabel: parentRaw.Title,
		SessionDetail: SessionDetail{
			Session: *subRaw.Session, Label: subRaw.Title, Count: 1, HistoryAvailable: &avail, SessionRecallsRecorded: true,
			QAs: []QA{{ID: "q-sub", ArchiveID: "a-sub", Question: "检查 core/AGENTS.md", Answer: "完成。", ReadPaths: []string{"core/AGENTS.md"}}},
		},
	})
	st.Level = 3
	st.SelectedPath = "core/AGENTS.md"
	st.SelectedSession = &st.Sessions[0] // SessionID="sess-sub", IsSubagent=true, ReadTurns=[4]
	st.PromptCopiedKey, st.PromptCopiedAt = "", time.Time{}
	st.L3Pane = pane{
		Selected:           &subItem,
		SourcePage:         subPage,
		SubagentParent:     &parentItem,
		SubagentParentPage: parentPage,
		HighlightReadPath:  "core/AGENTS.md",
		Tools:              map[string]bool{},
	}
	tt.Frame()
	clickProjectUI(t, tt, "返回主会话")
	tt.Frame()
	if st.L3Pane.Selected == nil || st.L3Pane.Selected.ID != "sess-root" {
		t.Fatalf("clicking 返回主会话 did not switch L3Pane.Selected to sess-root: %+v", st.L3Pane.Selected)
	}
	clickProjectUI(t, tt, docReadPromptButtonLabel)
	tt.Frame()
	parentPrompt := tt.Clipboard()
	if !strings.Contains(parentPrompt, "会话：《主控会话：架构巡检》（Agent：Gemini App）") || strings.Contains(parentPrompt, "Gemini App · 子会话") {
		t.Fatalf("parent session L3 prompt leaked stale IsSubagent from SelectedSession:\n%s", parentPrompt)
	}
	if strings.Contains(parentPrompt, "第 4 轮读取") || !strings.Contains(parentPrompt, "命中方式：当前加载轮次未见显式读取记录") {
		t.Fatalf("parent session L3 prompt leaked stale ReadTurns=[4] from SelectedSession:\n%s", parentPrompt)
	}

	// 3. P1-4b (R1-A1): failed subagent load inside L3 renders error + 返回主会话 (never hangs on "正在加载会话原文…"),
	// single-item revocation withdraws L3 body & prompt button immediately, and invalidateDocReads scrubs PromptCopiedKey.
	st.L3Pane.SubagentParent = &parentItem
	st.L3Pane.SubagentParentPage = parentPage
	st.L3Pane.Selected = &subItem
	st.L3Pane.SourcePage = nil
	st.L3Pane.Reading = false
	st.L3Pane.Error = "读取子会话失败：403 Forbidden"
	tt.Frame()
	if !tt.HasText("读取子会话失败：403 Forbidden") || tt.HasText("正在加载会话原文…") || tt.HasText(docReadPromptButtonLabel) {
		t.Fatalf("failed subagent load in L3 must render error immediately and hide prompt button; texts=%v", tt.Texts())
	}
	clickProjectUI(t, tt, "返回主会话")
	tt.Frame()
	if !tt.HasText("主控会话：架构巡检") || !tt.HasText(docReadPromptButtonLabel) {
		t.Fatalf("clicking 返回主会话 from failed subagent state did not recover parent session; texts=%v", tt.Texts())
	}

	// Single-item revocation from another view scrubs L3Pane and renders revocation error immediately.
	a.unavailableReadingItem(parentItem)
	tt.Frame()
	if !tt.HasText("内容已失效或无权读取，请刷新") || tt.HasText("正在加载会话原文…") || tt.HasText(docReadPromptButtonLabel) || tt.HasText("派发子代理检查分层约束") {
		t.Fatalf("unavailableReadingItem must withdraw L3 body & prompt button and render revocation error; texts=%v", tt.Texts())
	}

	st.PromptCopiedKey = "L2:core/AGENTS.md"
	st.PromptCopiedAt = time.Now()
	a.invalidateDocReads(datasetID)
	if st.PromptCopiedKey != "" || !st.PromptCopiedAt.IsZero() {
		t.Fatalf("invalidateDocReads did not clear PromptCopiedKey/PromptCopiedAt: key=%q at=%v", st.PromptCopiedKey, st.PromptCopiedAt)
	}
}
