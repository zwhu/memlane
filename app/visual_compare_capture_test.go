package app

import (
	"image/png"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/app/settings"
	"github.com/zwhu/memlane/core/wire"
)

// TestCaptureVisualCompareScreenshots renders 1200x820 @2x PNG snapshots across
// key views in both light and dark appearances when MEMLANE_CAPTURE_UI_DIR is set.
// Normal `go test` runs skip this immediately with zero overhead.
func TestCaptureVisualCompareScreenshots(t *testing.T) {
	outDir := os.Getenv("MEMLANE_CAPTURE_UI_DIR")
	if outDir == "" {
		t.Skip("set MEMLANE_CAPTURE_UI_DIR to capture visual comparison screenshots")
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", outDir, err)
	}

	save := func(name string, tt *ui.Tester, dark bool) {
		t.Helper()
		tt.SetScale(2)
		tt.SetDark(dark)
		tt.SetPreferences(ui.Preferences{ReduceMotion: true})
		tt.Advance(time.Second)
		tt.Frame()
		tt.Advance(time.Second)
		tt.Frame()
		img := tt.Image()
		suffix := "light"
		if dark {
			suffix = "dark"
		}
		path := filepath.Join(outDir, name+"-"+suffix+".png")
		f, err := os.Create(path)
		requiref(t, err == nil, "create %s: %v", path, err)
		if err := png.Encode(f, img); err != nil {
			_ = f.Close()
			t.Fatalf("encode %s: %v", path, err)
		}
		if err := f.Close(); err != nil {
			t.Fatalf("close %s: %v", path, err)
		}
	}

	for _, dark := range []bool{false, true} {
		// 1. Overview (populated with memories, heatmap dates, and activity)
		ov := overviewSelectedAFixture(t)
		ov.overviewState.Loaded = true
		ov.overviewState.Loading = false
		ov.overviewState.RawLoaded = true
		ov.overviewState.ActivityLoaded = true
		ov.overviewState.ScopeKey = ov.overviewScope()
		ov.overviewState.Snapshot.Raw = 42
		// Add realistic historical memory dates so the heatmap shows multi-level activity
		// while keeping overviewSelectedAFixture's rich recent titles at the top.
		now := time.Now()
		receipt := RecallEvent{ID: "mixed", AgentID: "codex", AgentKind: "codex", Channel: "automatic",
			Received: now.Format(time.RFC3339), Hits: []RecallHit{
				{Dataset: "0", Document: "memory", Kind: "knowledge"},
				{Dataset: "0", Document: "rawqa:entry", Kind: "qa"},
			}}
		ov.overviewState.Events, _ = mergeRecallActivity(ov.overviewState.Events, []RecallEvent{receipt}, ov.Config.Projects, 10)
		for _, spec := range []struct {
			daysAgo int
			count   int
		}{
			{2, 2}, {4, 4}, {7, 2}, {9, 3}, {12, 1},
			{15, 5}, {18, 2}, {21, 3}, {26, 1}, {33, 4}, {41, 2}, {55, 3},
			{68, 2}, {82, 4}, {97, 1}, {114, 3}, {132, 2}, {158, 5}, {180, 2},
		} {
			at := now.AddDate(0, 0, -spec.daysAgo)
			for n := 0; n < spec.count; n++ {
				id := "hm-" + at.Format("20060102") + "-" + string(rune('a'+n))
				d := Document{ID: id, Dataset: "0", Name: "历史记忆 " + at.Format("01-02"), Created: at.Format(time.RFC3339)}
				ov.overviewState.Snapshot.Knowledge = append(ov.overviewState.Snapshot.Knowledge, Item{
					ID: d.ID, Dataset: d.Dataset, Kind: "知识", Title: d.Name, Date: d.Created, Document: &d,
				})
			}
		}
		ov.SetAppearancePreferenceForTest(dark)
		ttOv := ui.NewTester(ov.View, 1200, 820)
		save("overview", ttOv, dark)
		if err := ttOv.Click("失败操作：failed"); err == nil {
			save("overview-failure-detail", ttOv, dark)
			if err := ttOv.Click("展开技术信息"); err == nil {
				save("overview-failure-detail-expanded", ttOv, dark)
			}
		}

		// 2. Project 3-column reading (populated list + markdown reader with non-prefix agent_kind)
		pr := projectUIFixture()
		pr.SetAppearancePreferenceForTest(dark)
		pr.page = "知识"
		pr.state().Items[0].SourceAgent = "e2e-codex-agent"
		pr.state().Items[0].SourceAgentKind = "codex"
		pr.state().Items[0].Source = "e2e-sess-reversal-3"
		if pr.state().Selected != nil {
			pr.state().Selected.SourceAgent = "e2e-codex-agent"
			pr.state().Selected.SourceAgentKind = "codex"
			pr.state().Selected.Source = "e2e-sess-reversal-3"
		}
		pr.state().Items = append(pr.state().Items,
			Item{
				ID: "k2", Dataset: "ds", Kind: "知识",
				Title:           "Hook 接入统一走 Go 子命令 `memlane hook`，长尾宿主走标准 `/mcp`",
				Date:            "2026-11-26T10:12:00Z",
				SourceAgent:     "x9k2m8p1",
				SourceAgentKind: "claude_code",
				BodyLoaded:      true,
				Body:            "宿主侧彻底与 Cognee 官方插件解耦：核心宿主走 `memlane hook`，`pi` 保留极薄无状态扩展，长尾宿主走 `/mcp`。",
				Document:        &Document{ID: "k2", Dataset: "ds", Name: "方案 C 宿主接入", Created: "2026-11-26T10:12:00Z"},
			},
			Item{
				ID: "k3", Dataset: "ds", Kind: "知识",
				Title:           "严格禁止清空 `build/` 目录，清理前先核对进程与配置依赖",
				Date:            "2026-11-24T09:30:00Z",
				SourceAgent:     "custom-trae",
				SourceAgentKind: "trae_ide",
				BodyLoaded:      true,
				Body:            "`sh scripts/devtool.sh disk-space` 依赖 `build/disk-cleanup/` 中的保留清单与清理回执。",
				Document:        &Document{ID: "k3", Dataset: "ds", Name: "目录保护红线", Created: "2026-11-24T09:30:00Z"},
			},
		)
		ttPr := ui.NewTester(pr.View, 1200, 820)
		save("project", ttPr, dark)

		prEmpty := projectUIFixture()
		prEmpty.SetAppearancePreferenceForTest(dark)
		prEmpty.page = "知识"
		prEmpty.kind = "知识"
		kEmpty := prEmpty.state()
		kEmpty.Items, kEmpty.Selected, kEmpty.Loading, kEmpty.Loaded = nil, nil, false, true
		kEmpty.Knowledge.Initialized = true
		ttPrEmpty := ui.NewTester(prEmpty.View, 1200, 820)
		save("project-empty", ttPrEmpty, dark)

		prEmpty.kind = "原始记录"
		rEmpty := prEmpty.state()
		rEmpty.Items, rEmpty.RawCatalog, rEmpty.Selected, rEmpty.Loading, rEmpty.Loaded = nil, nil, nil, false, true
		save("project-raw-empty", ttPrEmpty, dark)

		// 2a. Project Forgotten Box (populated + empty state)
		fg := projectUIFixture()
		fg.SetAppearancePreferenceForTest(dark)
		fg.Config.ProjectControl = &ProjectControlConfig{URL: "http://127.0.0.1:18777"}
		fg.page = "知识"
		fg.kind = "遗忘盒子"
		fgPane := fg.state()
		fgPane.Loaded = true
		fgPane.Items = []Item{
			{
				ID: "mem-old-model", Dataset: "ds", Kind: "遗忘盒子",
				Title:               "项目默认提炼模型使用 A（已由 B 替代）",
				Date:                "2026-11-18",
				SourceDocument:      "mem-new-model",
				ParentTitle:         "项目默认提炼模型升级为 B，并将桥接空闲超时放宽至 25s",
				SupersededByContent: "后台单趟提炼统一升级至模型 **B**，同时将 `kit/agents/bridge/model_catalog.go` 的 `IdleTimeout` 放宽至 `25s`、前端请求超时提升至 `35s`，消除 `model/list` 12s 返回导致的 `503` 中断。",
				SupersededByState:   "active",
				SupersededByDate:    "2026-12-11",
				BodyLoaded:          true,
				Body:                "早期约定在后台提炼时默认使用模型 A。\n\n后续团队切换为模型 B 并确认全量生效，因此本结论已自动收纳进遗忘盒子，停止参与普通快查与自动召回。",
				ReadingState:        "ready",
			},
			{
				ID: "mem-old-port", Dataset: "ds", Kind: "遗忘盒子",
				Title:          "旧版网关监听固定端口 18080",
				SourceDocument: "mem-new-port",
				ReadingState:   "ready",
			},
		}
		fgPane.Selected = &fgPane.Items[0]
		ttFg := ui.NewTester(fg.View, 1200, 820)
		save("project-forgotten", ttFg, dark)
		fg.forgottenPopover.TargetKey = fgPane.Items[0].Key() + "->" + fgPane.Items[0].SourceDocument
		fg.forgottenPopover.PopoverOpen = true
		fg.forgottenPopover.hoverIntent().SetOpen(true)
		save("project-forgotten-hover", ttFg, dark)
		fg.closeForgottenReplacementPopover()
		fgPane.Items = nil
		fgPane.Selected = nil
		save("project-forgotten-empty", ttFg, dark)

		// 2a2. Project Document Reads (L1 heatmap showing active 4th tab 文档读取)
		dr := projectUIFixture()
		dr.SetAppearancePreferenceForTest(dark)
		dr.page = "知识"
		dr.kind = "文档读取"
		drProj := dr.Config.Projects[0]
		drSt := dr.docReadsStateFor(drProj)
		drSt.Loaded = true
		drDaily := make([]int, 91)
		drDaily[90], drDaily[88], drDaily[85], drDaily[80] = 4, 2, 3, 1
		drSt.Resp = api.ProjectDocReadsResponse{
			ProjectID: drProj.ID, DatasetID: drProj.Dataset, TodayDate: "2026-12-16",
			ActiveSessions30d: 18, ActiveSessions90d: 32,
			Items: []api.ProjectDocReadItem{
				{Path: "AGENTS.md", ExistsOnDisk: true, RootSessionCount: 15, DailySessions: drDaily, Sessions30d: 15, Sessions90d: 26, LastReadAt30d: "2026-12-16T09:00:00Z"},
				{Path: "app/AGENTS.md", ExistsOnDisk: true, RootSessionCount: 9, DailySessions: drDaily, Sessions30d: 9, Sessions90d: 14, LastReadAt30d: "2026-12-16T08:30:00Z"},
				{Path: "docs/design/visual-standards-v4-20261120.md", ExistsOnDisk: true, RootSessionCount: 6, DailySessions: drDaily, Sessions30d: 6, Sessions90d: 11, LastReadAt30d: "2026-12-15T18:00:00Z"},
			},
		}
		ttDr := ui.NewTester(dr.View, 1200, 820)
		save("project-doc-reads", ttDr, dark)

		// 2b. New Project dialog with discovered workspace candidates
		pc := settingsFixture()
		pc.SetAppearancePreferenceForTest(dark)
		pc.projectCreate = projectCreateState{
			Open:   true,
			Loaded: true,
			Workspaces: []DiscoveredWorkspace{
				{Path: "/Users/demo/work/my-new-service", Name: "my-new-service", AgentID: "e2e-codex-agent", AgentKind: "codex", SeenCount: 3},
				{Path: "/Users/demo/work/docs-portal", Name: "docs-portal", AgentID: "x9k2m8p1", AgentKind: "claude_code", SeenCount: 1},
			},
		}
		ttPC := ui.NewTester(pc.View, 1200, 820)
		save("project-create-discovered", ttPC, dark)

		archive := projectUIFixture()
		archive.SetAppearancePreferenceForTest(dark)
		archive.kind = "原始记录"
		archive.Config.ProjectControl = &ProjectControlConfig{}
		panel := archive.state()
		session := Session{ID: "archived", Dataset: "ds", Agent: "codex", User: "owner", ArchiveBacked: true}
		history := SessionHistoryPage{Paging: true, SessionDetail: SessionDetail{Session: session, Count: 1, ToolCount: 3,
			QAs: []QA{{ArchiveID: "109", ID: "turn-1", Question: "怎样验证受理后原文仍可阅读？",
				Answer: "从本地归档打开会话，核对问答、分页和来源。", ManualExtractState: "available"}},
			Traces: []Trace{
				{
					ArchiveID: "201", ID: "tr-1", Name: "read_file", Status: "error",
					Params: []byte(`{"Path":"/repo/core/engine/types.go","StartLine":1,"EndLine":120}`),
					Result: []byte(`"file does not exist"`),
					Error:  "file does not exist",
				},
				{
					ArchiveID: "202", ID: "tr-2", Name: "run_command", Status: "success",
					Params: []byte(`{"CommandLine":"git commit -m \"feat(trace): keep high-signal actions\""}`),
					Result: []byte(`"[main 1a2b3c4] feat(trace): keep high-signal actions\n 3 files changed"`),
				},
				{
					ArchiveID: "203", ID: "tr-3", Name: "edit_file", Status: "success",
					Params: []byte(`{"Path":"/repo/app/detail_virtualized.go","Target":"⟦file content omitted; chars=420⟧","Replacement":"⟦file content omitted; chars=510⟧"}`),
					Result: []byte(`null`),
				},
			},
		}}
		panel.Loaded = true
		record, page := sessionItemFromHistoryPage(Item{Session: &session}, history)
		panel.Items, panel.Selected, panel.SourcePage = []Item{record}, &record, page
		tArchive := ui.NewTester(archive.View, 1200, 820)
		save("session-archive", tArchive, dark)
		require(t, !(!tArchive.HasText("Memlane 本地归档") || !tArchive.HasText("提炼这条问答")), "archived read surface is missing its source label or per-QA action")
		panel.SessionTools = true
		save("session-traces-collapsed", tArchive, dark)
		panel.Tools = map[string]bool{
			record.Key() + "/201": true,
			record.Key() + "/202": true,
			record.Key() + "/203": true,
		}
		save("session-traces-expanded", tArchive, dark)
		_ = tArchive.Click(itemSessionIdentity(record))
		tArchive.SetWindowActive(false)
		save("session-traces-error-inactive", tArchive, dark)
		tArchive.SetWindowActive(true)
		panel.SessionTools = false
		panel.Tools = nil
		archive.projectUI.DeleteTarget = panel.Selected
		save("session-archive-clear-confirmation", tArchive, dark)
		require(t, !(!tArchive.HasText("清除会话原文？") || !tArchive.HasText("已生成的记忆会保留。")), "archive clear confirmation is missing its scope")
		archive.projectUI.DeleteTarget = nil
		panel.RawRecall = &rawRecallContext{
			Dataset: session.Dataset, SessionID: session.ID, UserID: session.User, AgentID: session.Agent,
			ArchiveBacked: true, ArchiveIDs: map[string]bool{"109": true}, TotalHits: 1, RevealMessage: true,
		}
		save("raw-recall-session", tArchive, dark)
		if _, ok := tArchive.Find("本次召回"); !ok || !tArchive.HasText("本次召回 · 1 条原始问答") {
			t.Fatal("raw recall screenshot is missing the banner or prompt highlight")
		}
		panel.Items = nil
		withdrawRawRecallSession(panel)
		save("raw-recall-unavailable", tArchive, dark)
		require(t, tArchive.HasText("本次召回的原始问答已清除或暂不可用"), "raw recall screenshot is missing the unavailable banner")

		// 2b. Session tabs (Recalls & Doc Reads) + L3 centered subagent global scroll
		tabsApp := projectUIFixture()
		tabsApp.SetAppearancePreferenceForTest(dark)
		tabsApp.kind = "原始记录"
		tabsPane := tabsApp.state()
		tabsSess := Session{ID: "codex_tabs", Dataset: "ds", Agent: "codex", AgentKind: "codex", User: "owner", ArchiveBacked: true}
		tabsHist := SessionHistoryPage{
			Paging: true,
			SessionDetail: SessionDetail{
				Session:                tabsSess,
				Label:                  "重构会话标签与全局滚动对齐",
				Count:                  2,
				ToolCount:              1,
				SessionRecallsRecorded: true,
				SessionRecalls: []api.SessionRecallHit{
					{DatasetID: "ds", DocumentID: "m1", Title: "三栏几何与阅读栏最大宽 680px 规范"},
					{DatasetID: "ds", DocumentID: "m2", Title: "异步状态撤权与后台刷新不变量"},
					{DatasetID: "ds", DocumentID: "m3", Title: "早期已换版视觉约定", LifecycleState: "superseded"},
				},
				QAs: []QA{
					{
						ArchiveID:         "301",
						ID:                "q-1",
						Question:          "把召回记忆和读取文件合并到会话分段标签，并保持左右严格对齐。",
						Answer:            "已完成五标签整合、去除被用到标注，并将头部收入全局滚动容器。",
						ReadPaths:         []string{"AGENTS.md", "app/AGENTS.md", "docs/design/visual-standards-v4-20261120.md"},
						SubagentReadPaths: []string{".agents/skills/ui-motion-craft/SKILL.md"},
					},
				},
			},
		}
		tabsPane.Loaded = true
		tabsItem, tabsPage := sessionItemFromHistoryPage(Item{Session: &tabsSess}, tabsHist)
		tabsItem.Subagents = []Item{{ID: "sub-1", Dataset: "ds", Kind: "会话", Title: "核对双外观截图对比度", Session: &Session{ID: "sub-1", Dataset: "ds", IsSubagent: true, SubagentRole: "verifier"}}}
		tabsItem.SubagentTotalCount = 1
		tabsPane.Items, tabsPane.Selected, tabsPane.SourcePage = []Item{tabsItem}, &tabsItem, tabsPage
		tabsPane.Tools = map[string]bool{tabsItem.Key() + "/rp/q:q-1": true}
		ttTabs := ui.NewTester(tabsApp.View, 1200, 820)
		save("session-tabs-qa-expanded", ttTabs, dark)
		setSessionExtraTab(tabsPane, tabsItem, sessionTabRecalls)
		save("session-recalls-tab", ttTabs, dark)
		setSessionExtraTab(tabsPane, tabsItem, sessionTabDocReads)
		tabsPane.HighlightReadPath = "app/AGENTS.md"
		save("session-doc-reads-tab", ttTabs, dark)

		l3SubSess := tabsSess
		l3SubSess.ID = "codex_sub_l3"
		l3SubSess.IsSubagent = true
		l3SubSess.ParentSessionID = "codex_tabs"
		l3SubSess.SubagentRole = "session-ui"
		l3Hist := tabsHist
		l3Hist.Session = l3SubSess
		l3Hist.ParentLabel = "重构会话标签与全局滚动对齐"
		l3Item, l3Page := sessionItemFromHistoryPage(Item{Session: &l3SubSess}, l3Hist)
		l3Pane := &pane{Selected: &l3Item, SourcePage: l3Page, HighlightReadPath: "app/AGENTS.md", Tools: map[string]bool{l3Item.Key() + "/rp/q:q-1": true}}
		ttL3 := ui.NewTester(func(c *ui.Context) {
			ui.Column(c).Fill().Background(tok.Bg).Children(func() {
				tabsApp.renderGlobalSessionDetail(c, l3Pane, "Memlane", l3Item, nil)
			})
		}, 980, 820)
		save("session-l3-subagent-align", ttL3, dark)

		// 3. Common knowledge 3-column
		cm := commonUIFixture()
		cm.SetAppearancePreferenceForTest(dark)
		ttCm := ui.NewTester(cm.View, 1200, 820)
		save("common", ttCm, dark)

		// 4. Settings (通用 + 服务)
		st := settingsFixture()
		st.SetAppearancePreferenceForTest(dark)
		st.desktopPrefs.Loaded = true
		st.desktopPrefs.KeepAliveOnQuit = true
		st.page = "设置"
		st.access.SettingsSection = "通用"
		ttSt := ui.NewTester(st.View, 1200, 820)
		save("settings-general", ttSt, dark)

		// Show the recording policy in both settings surfaces.
		const toolEvidenceOff = "关闭后，新的自动工具轨迹不再保存。已归档轨迹仍可查看。"
		st.access.SettingsSection = "记忆提炼"
		ttSt.SetDark(dark)
		ttSt.Frame()
		ttSt.Scroll(900, 650, 0, 2000)
		save("settings-global-tool-evidence", ttSt, dark)
		require(t, ttSt.HasText(toolEvidenceOff), "global tool settings are missing the recording policy")

		projectSettings, _ := projectQueueFixture()
		projectSettings.Config.ProjectControl = &ProjectControlConfig{URL: "http://127.0.0.1:18777"}
		projectSettings.syncSettingsTransport()
		projectSettings.SetAppearancePreferenceForTest(dark)
		ttProject := ui.NewTester(projectSettings.View, 1200, 820)
		ttProject.SetDark(dark)
		ttProject.Frame()
		ttProject.Scroll(900, 650, 0, 680)
		save("settings-project-tool-evidence", ttProject, dark)
		require(t, ttProject.HasText(toolEvidenceOff), "project tool settings are missing the recording policy")
		require(t, ttProject.HasText("历史对话导入") && ttProject.HasText("扫描本机记录"), "project settings are missing the history import section")

		if len(projectSettings.access.Directory.Projects) > 0 {
			proj0 := projectSettings.access.Directory.Projects[0]
			if projectSettings.access.HistoryImports == nil {
				projectSettings.access.HistoryImports = make(map[string]*settings.ProjectHistoryImportState)
			}
			projectSettings.access.HistoryImports[proj0.ID] = &settings.ProjectHistoryImportState{
				ProjectID: proj0.ID,
				DatasetID: proj0.Dataset,
				ScanDone:  true,
				Preview: &wire.HistoryImportProjectPreview{
					ProjectID:       proj0.ID,
					ProjectName:     proj0.Name,
					DatasetID:       proj0.Dataset,
					NewSessions:     2,
					UpdatedSessions: 1,
					NewQACount:      14,
				},
			}
			ttProject.Frame()
			save("settings-project-history-import-preview", ttProject, dark)
			require(t, ttProject.HasText("导入归档"), "project history import preview is missing the confirm action")
		}

		st.access.SettingsSection = "服务"
		tokenDir, err := filepath.EvalSymlinks(t.TempDir())
		requireNoErr(t, err)
		requireNoErr(t, os.Chmod(tokenDir, 0o700))
		tokenFile := filepath.Join(tokenDir, "mgmt.token")
		requireNoErr(t, os.WriteFile(tokenFile, []byte("visual-capture-service-management-token-0123"), 0o600))
		st.Config.OfficialData = "/Users/demo/.memlane/library-native"
		st.Config.ProjectControl = &ProjectControlConfig{URL: "http://127.0.0.1:18777", ManagementTokenFile: tokenFile}
		st.Config.CompletionURL = "http://127.0.0.1:18777"
		st.Client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/health" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"ok":true,"status":"ready","engine_ok":true}`))
				return
			}
			http.NotFound(w, r)
		})}
		st.syncSettingsTransport()
		stUpdates := make(chan func(), 16)
		st.Update = func(fn func()) { stUpdates <- fn }
		st.monitor.State = "ready"
		st.monitor.ControlChecked = true
		st.monitor.ControlReachable = true
		st.monitor.HasControlLatency = true
		st.monitor.ControlLatencyMs = 5
		st.monitor.CompletionStatus = "端点已连接"
		st.monitor.CompletionProvider = "codex"
		st.monitor.CompletionModel = "gpt-6.2-sol"
		st.monitor.HasCompletionLatency = true
		st.monitor.CompletionLatencyMs = 3
		st.monitor.LastCheckedAt = time.Date(2026, 12, 2, 10, 57, 23, 0, time.Local)
		st.monitor.Snapshot = &ServiceMonitorSnapshot{
			State:   "ready",
			Summary: &MonitorBusinessSummary{ProjectsCount: 1},
			Disk: &settings.DiskMonitorState{
				FreeBytes:        82*1024*1024*1024 + 400*1024*1024,
				StopFreeBytes:    55 * 1024 * 1024 * 1024,
				MinimumFreeBytes: 50 * 1024 * 1024 * 1024,
			},
			LogTail: []string{
				"10:57:23 [gateway] health ready · latency=5ms · projects=2 · schema=v31",
				"10:57:18 [proxy] completion probe ok · provider=codex · model=gpt-6.2-sol · 3ms",
				"10:54:02 [inbox] session=sess_94af extracted 3 memories (duration=1.8s)",
			},
		}
		ttSt.Frame()
		save("settings-service", ttSt, dark)
		clickProjectUI(t, ttSt, "服务日志与诊断信息")
		save("settings-service-details", ttSt, dark)

		// 4b. Settings full-chrome redesign coverage: Agent 连接, 记忆提炼 (CLI / inline picker / API), Provider 配置弹窗
		stFull := settingsFixture()
		stFull.SetAppearancePreferenceForTest(dark)
		stFull.desktopPrefs.Loaded = true
		stFull.desktopPrefs.KeepAliveOnQuit = true
		stFull.Config.ProjectControl = &ProjectControlConfig{URL: "http://127.0.0.1:18777", ManagementTokenFile: tokenFile}
		stFull.Client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/api/generation/agent-models" {
				if r.URL.Query().Get("kind") == "antigravity" {
					t.Errorf("antigravity model catalog should not be requested")
					http.Error(w, "disabled", http.StatusBadRequest)
					return
				}
				_, _ = w.Write([]byte(`{"models":[{"model":"DeepSeek-V4.1-Flash","display_name":"DeepSeek-V4.1-Flash","reasoning_efforts":["low","medium","high","max"],"default_reasoning_effort":"max"}]}`))
				return
			}
			http.NotFound(w, r)
		})}
		stFull.syncSettingsTransport()
		stFullUpdates := make(chan func(), 16)
		stFull.Update = func(fn func()) { stFullUpdates <- fn }
		stFull.page = "设置"
		stFull.access.SettingsSection = "Agent 连接"
		stFull.access.Directory.ToolEvidence.GlobalEnabled = true
		intFull := stFull.settingsController.IntegrationState()
		intFull.Loaded = true
		intFull.ConnectionsLoaded = true
		intFull.GenerationLoaded = true
		intFull.Connections = settings.ConnectionsDirectory{
			Connections: []settings.AgentConnection{
				{ID: "agy", Kind: "antigravity", Detected: true, Status: "configured_pending_new_session", HostVersion: "1.150.1", Profile: "/Users/demo/.gemini/config", Capture: &settings.AgentCaptureState{State: "healthy", LastSavedAt: 1795700000}},
				{ID: "codex", Kind: "codex", Detected: true, Status: "configured_pending_new_session", HostVersion: "26.1120", Profile: "/Users/demo/.codex", Capture: &settings.AgentCaptureState{State: "healthy", LastSavedAt: 1795650000}},
				{ID: "pi", Kind: "pi", Detected: true, Status: "configured_pending_new_session", HostVersion: "0.84.1", Profile: "/Users/demo/.pi/agent", Capture: &settings.AgentCaptureState{State: "waiting_session"}},
				{ID: "trae-cn", Kind: "trae_ide", Detected: true, Status: "not_connected", HostVersion: "1.8.2", Profile: "/Users/demo/.trae"},
				{ID: "claude", Kind: "claude_code", Detected: false, Status: "not_connected"},
				{ID: "cursor", Kind: "cursor", Detected: false, Status: "not_connected"},
			},
		}
		intFull.Generation = settings.GenerationDirectory{
			Active: &settings.GenerationRef{ID: "agent-traex", Revision: 1},
			AgentBridges: map[string]settings.GenerationProfile{
				"codex":       {Mode: "agent_bridge", BridgeKind: "codex", Model: "gpt-6.2-sol"},
				"pi":          {Mode: "agent_bridge", BridgeKind: "pi", BridgeProvider: "deepseek", Model: "deepseek-flash"},
				"traex":       {Mode: "agent_bridge", BridgeKind: "traex", Model: "DeepSeek-V4.1-Flash"},
				"antigravity": {Mode: "agent_bridge", BridgeKind: "antigravity", Model: "Gemini 4 Neon (XHigh)"},
			},
			AgentDefaults: map[string]settings.AgentModelDefaults{
				"codex":       {Model: "gpt-6.2-sol", ReasoningEffort: "low"},
				"pi":          {Model: "deepseek-flash", ThinkingLevel: "low"},
				"traex":       {Model: "DeepSeek-V4.1-Flash", ReasoningEffort: "low"},
				"antigravity": {Model: "Gemini 4 Neon (XHigh)", Provider: "google", ReasoningEffort: "xhigh", ConfigurationSource: "agy_cli_settings"},
			},
			AgentCatalogKinds: []string{"codex", "pi", "traex", "antigravity"},
			Profiles: map[string][]settings.GenerationRow{
				"agent-traex":   {{Revision: 1, Profile: settings.GenerationProfile{Mode: "agent_bridge", BridgeKind: "traex", Model: "DeepSeek-V4.1-Flash"}}},
				"current-api":   {{Revision: 1, Digest: "d-cur", Profile: settings.GenerationProfile{Mode: "provider", Provider: "ollama", Endpoint: "http://127.0.0.1:11434", Model: "qwen3:4b-instruct"}}},
				"candidate-api": {{Revision: 1, Digest: "d-cand", Profile: settings.GenerationProfile{Mode: "provider", Provider: "custom", Endpoint: "https://api.deepseek.com/v1", Model: "deepseek-chat"}}},
				"unchecked-api": {{Revision: 1, Digest: "d-raw", Profile: settings.GenerationProfile{Mode: "provider", Provider: "ollama", Endpoint: "http://127.0.0.1:11434", Model: "qwen3:4b-thinking"}}},
			},
			Validations: map[string]settings.GenerationValidation{
				"v-cur":  {Digest: "d-cur", Status: "passed", Plain: true, Schema: true, Quality: true},
				"v-cand": {Digest: "d-cand", Status: "passed", Plain: true, Schema: true, Quality: true},
			},
		}
		ttFull := ui.NewTester(stFull.View, 1200, 820)
		save("settings-agents", ttFull, dark)

		stFull.access.SettingsSection = "记忆提炼"
		intFull.DraftMode = "agent_bridge"
		intFull.Editor = true
		save("settings-generation-cli", ttFull, dark)

		clickProjectUI(t, ttFull, "配置模型：agent-traex")
		drainReading(t, stFullUpdates, func() bool { return !intFull.AgentModelPicker.Loading })
		intFull.AgentModelPicker.Draft = settings.GenerationProfile{Mode: "agent_bridge", BridgeKind: "traex", AgentModelMode: "custom", Model: "DeepSeek-V4.1-Flash"}
		save("settings-generation-picker", ttFull, dark)

		clickProjectUI(t, ttFull, "配置模型：agent-antigravity")
		ttFull.Frame()
		save("settings-generation-antigravity-picker", ttFull, dark)

		clickProjectUI(t, ttFull, "模型 API")
		intFull.Generation.Active = &settings.GenerationRef{ID: "current-api", Revision: 1}
		ttFull.Frame()
		clickProjectUI(t, ttFull, "选择模型：candidate-api")
		save("settings-generation-api", ttFull, dark)

		clickProjectUI(t, ttFull, "配置模型：candidate-api")
		save("settings-provider-dialog", ttFull, dark)

		// 5. Command Palette (⌘K) with populated search hits
		sr := projectUIFixture()
		sr.SetAppearancePreferenceForTest(dark)
		sr.OpenSearch()
		sr.searchUI.Query = "Cognee"
		sr.searchUI.Rows = []Item{
			{
				ID: "s1", Dataset: "ds", Kind: "知识片段",
				Title:      "Cognee 1.6.7 采用零侵入薄壳，禁止修改上游源码与绕过 SHA-256 校验",
				Body:       "Cognee 1.6.7 采用零侵入薄壳，禁止修改上游源码与绕过 SHA-256 校验",
				Preview:    "Cognee 1.6.7 采用零侵入薄壳，禁止修改上游源码与绕过 SHA-256 校验",
				Date:       "2026-11-26T10:00:00Z",
				BodyLoaded: true,
			},
			{
				ID: "s2", Dataset: "ds", Kind: "知识片段",
				Title:      "Hybrid 检索并联向量切片与 1-hop 实体图谱，单库单通道上限 10",
				Body:       "Hybrid 检索并联向量切片与 1-hop 实体图谱，单库单通道上限 10",
				Preview:    "Hybrid 检索并联向量切片与 1-hop 实体图谱，单库单通道上限 10",
				Date:       "2026-11-27T14:20:00Z",
				BodyLoaded: true,
			},
			{
				ID: "s3", Dataset: "ds", Kind: "原始材料片段",
				Title:      "讨论 Cognee 相对传统 RAG 的优势与图谱命中边界",
				Body:       "讨论 Cognee 相对传统 RAG 的优势与图谱命中边界",
				Preview:    "讨论 Cognee 相对传统 RAG 的优势与图谱命中边界",
				Date:       "2026-11-27T22:08:00Z",
				BodyLoaded: true,
			},
		}
		sr.searchUI.Loaded = true
		sr.searchUI.Loading = false
		sr.searchUI.Submitted = sr.searchSignature()
		ttSr := ui.NewTester(sr.View, 1200, 820)
		save("search", ttSr, dark)

		srErr := projectUIFixture()
		srErr.SetAppearancePreferenceForTest(dark)
		srErr.OpenSearch()
		srErr.searchUI.Query = "gemma-2"
		srErr.searchUI.Rows = nil
		srErr.searchUI.Loaded = false
		srErr.searchUI.Loading = false
		srErr.searchUI.Submitted = srErr.searchSignature()
		srErr.searchUI.Error = "搜索超时，本地记忆服务响应较慢，请稍后重试"
		ttSrErr := ui.NewTester(srErr.View, 1200, 820)
		save("search-error", ttSrErr, dark)

		// 6. Tray flyout
		tr := settingsFixture()
		tr.SetAppearancePreferenceForTest(dark)
		tr.desktopPrefs.Loaded = true
		tr.desktopPrefs.KeepAliveOnQuit = true
		tr.monitor.LastCheckedAt = time.Date(2026, 11, 28, 10, 30, 0, 0, time.Local)
		ttTr := ui.NewTester(tr.TrayFlyoutView, TrayFlyoutWidth, tr.TrayFlyoutHeight())
		save("tray", ttTr, dark)
	}
}

// TestCaptureDualStateBannerScreenshots renders 1200x820 @2x PNG snapshots of the
// dual-state and external-store banners in both light and dark appearances when
// MEMLANE_CAPTURE_UI_DIR is set.
func TestCaptureDualStateBannerScreenshots(t *testing.T) {
	outDir := os.Getenv("MEMLANE_CAPTURE_UI_DIR")
	if outDir == "" {
		t.Skip("set MEMLANE_CAPTURE_UI_DIR to capture banner visual screenshots")
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", outDir, err)
	}
	save := func(name string, tt *ui.Tester, dark bool) {
		t.Helper()
		tt.SetScale(2)
		tt.SetDark(dark)
		tt.SetPreferences(ui.Preferences{ReduceMotion: true})
		tt.Advance(time.Second)
		tt.Frame()
		tt.Advance(time.Second)
		tt.Frame()
		suffix := "light"
		if dark {
			suffix = "dark"
		}
		path := filepath.Join(outDir, name+"-"+suffix+".png")
		f, err := os.Create(path)
		requiref(t, err == nil, "create %s: %v", path, err)
		if err := png.Encode(f, tt.Image()); err != nil {
			_ = f.Close()
			t.Fatalf("encode %s: %v", path, err)
		}
		if err := f.Close(); err != nil {
			t.Fatalf("close %s: %v", path, err)
		}
	}

	for _, dark := range []bool{false, true} {
		// 1. Project 管理 tab with engine fault strip (exact layout context from user report)
		faultApp := settingsFixture()
		faultApp.Config.ConfigFile = "/synthetic/runtime.json"
		faultApp.Config.ProjectControl = &ProjectControlConfig{URL: "http://127.0.0.1:18777"}
		faultApp.syncSettingsTransport()
		faultApp.SetAppearancePreferenceForTest(dark)
		faultApp.page = "知识"
		faultApp.kind = "管理"
		faultApp.access.OpenProject = faultApp.access.Directory.Projects[0].ID
		faultApp.monitor.ControlChecked = true
		faultApp.monitor.ControlReachable = true
		faultApp.monitor.State = "degraded"
		faultApp.monitor.EngineStatus = "响应异常"
		faultApp.monitor.LastError = "engine_timeout: engine request timed out"
		faultApp.monitor.Snapshot = &ServiceMonitorSnapshot{
			GatewayOK:     settings.BoolPtr(true),
			EngineOK:      settings.BoolPtr(false),
			EnginePhase:   "degraded",
			State:         "degraded",
			LastError:     "engine_timeout: engine request timed out",
			StatusSummary: "提炼服务连接超时",
			Inbox:         &settings.MonitorInboxSummary{Pending: 15, Processing: 1, ExtractionPaused: false},
		}
		save("banner-fault-manage", ui.NewTester(faultApp.View, 1200, 820), dark)

		// 2. Project 管理 tab with warning-tone extraction paused strip
		pausedApp := settingsFixture()
		pausedApp.Config.ConfigFile = "/synthetic/runtime.json"
		pausedApp.Config.ProjectControl = &ProjectControlConfig{URL: "http://127.0.0.1:18777"}
		pausedApp.syncSettingsTransport()
		pausedApp.SetAppearancePreferenceForTest(dark)
		pausedApp.page = "知识"
		pausedApp.kind = "管理"
		pausedApp.access.OpenProject = pausedApp.access.Directory.Projects[0].ID
		pausedApp.monitor.ControlChecked = true
		pausedApp.monitor.ControlReachable = true
		pausedApp.monitor.State = "ready"
		pausedApp.monitor.EngineStatus = "已连接"
		pausedApp.monitor.Snapshot = &ServiceMonitorSnapshot{
			GatewayOK:   settings.BoolPtr(true),
			EngineOK:    settings.BoolPtr(true),
			EnginePhase: "ready",
			State:       "ready",
			Inbox: &settings.MonitorInboxSummary{
				Pending: 1, Processing: 464, ExtractionPaused: true, PauseReason: "no_active_profile",
				Work: &api.InboxWorkCounts{ExtractionBatches: 1, ExtractionRecords: 464, CapturePending: 1},
			},
		}
		save("banner-paused-manage", ui.NewTester(pausedApp.View, 1200, 820), dark)
		save("tray-paused", ui.NewTester(pausedApp.TrayFlyoutView, TrayFlyoutWidth, pausedApp.TrayFlyoutHeight()), dark)

		// 3. Project 3-column view with accent-tone engine starting strip
		startApp := projectUIFixture()
		startApp.Config.ConfigFile = "/synthetic/runtime.json"
		startApp.Config.ProjectControl = &ProjectControlConfig{URL: "http://127.0.0.1:18777"}
		startApp.syncSettingsTransport()
		startApp.SetAppearancePreferenceForTest(dark)
		startApp.page = "知识"
		startApp.monitor.ControlChecked = true
		startApp.monitor.ControlReachable = true
		startApp.monitor.State = "starting"
		startApp.monitor.EngineStatus = "启动中"
		startApp.monitor.Snapshot = &ServiceMonitorSnapshot{
			GatewayOK:   settings.BoolPtr(true),
			EngineOK:    settings.BoolPtr(false),
			EnginePhase: "starting",
			State:       "starting",
			Inbox:       &settings.MonitorInboxSummary{Pending: 3, ExtractionPaused: true, PauseReason: "engine_starting"},
		}
		save("banner-starting-project", ui.NewTester(startApp.View, 1200, 820), dark)

		// 4. Tray flyout with fault dual-state strip
		faultApp.desktopPrefs.KeepAliveOnQuit = true
		faultApp.monitor.LastCheckedAt = time.Date(2026, 11, 28, 18, 52, 0, 0, time.Local)
		save("tray-fault", ui.NewTester(faultApp.TrayFlyoutView, TrayFlyoutWidth, faultApp.TrayFlyoutHeight()), dark)

		// 5. External managed store stopped warning strip
		extApp := New(Config{
			ConfigFile: "/Users/bytedance/work/AI/memlane/.local/daily/runtime.json",
			ServiceURL: "http://127.0.0.1:18777",
		}, nil)
		extApp.SetAppearancePreferenceForTest(dark)
		extApp.monitor.State = "exited"
		save("banner-external-stopped", ui.NewTester(extApp.View, 1200, 820), dark)
	}
}

func (a *App) SetAppearancePreferenceForTest(dark bool) {
	if dark {
		a.setAppearancePreference(appearanceDark)
	} else {
		a.setAppearancePreference(appearanceLight)
	}
	a.desktopPrefs.Loaded = true
}

// TestCaptureReadingAndTrayScreenshots renders 1200x820 @2x PNG snapshots of
// anchored knowledge locate and tray flyout states in both light and dark modes
// when MEMLANE_CAPTURE_UI_DIR is set.
func TestCaptureReadingAndTrayScreenshots(t *testing.T) {
	outDir := os.Getenv("MEMLANE_CAPTURE_UI_DIR")
	if outDir == "" {
		t.Skip("set MEMLANE_CAPTURE_UI_DIR to capture reading and tray screenshots")
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", outDir, err)
	}
	save := func(name string, tt *ui.Tester, dark bool) {
		t.Helper()
		tt.SetScale(2)
		tt.SetDark(dark)
		tt.SetPreferences(ui.Preferences{ReduceMotion: true})
		tt.Advance(time.Second)
		tt.Frame()
		tt.Advance(time.Second)
		tt.Frame()
		suffix := "light"
		if dark {
			suffix = "dark"
		}
		path := filepath.Join(outDir, name+"-"+suffix+".png")
		f, err := os.Create(path)
		requiref(t, err == nil, "create %s: %v", path, err)
		if err := png.Encode(f, tt.Image()); err != nil {
			_ = f.Close()
			t.Fatalf("encode %s: %v", path, err)
		}
		if err := f.Close(); err != nil {
			t.Fatalf("close %s: %v", path, err)
		}
	}

	for _, dark := range []bool{false, true} {
		// 1. Project knowledge list anchored cleanly on target row 0 with HasPrev banner and zero stale refresh banner
		locApp := projectUIFixture()
		locApp.SetAppearancePreferenceForTest(dark)
		locApp.page = "知识"
		locApp.kind = "知识"
		ls := locApp.state()
		ls.Loaded = true
		ls.Knowledge.Initialized = true
		ls.Knowledge.HasPrev = true
		ls.Knowledge.TotalFiltered = 126
		ls.Items = []Item{
			{ID: "d3af674c", Dataset: "ds", Kind: "知识", Title: "只读沙箱中，zsh here-document 无法创建临时文件", Body: "只读沙箱中，zsh here-document 无法创建临时文件 → 可改用管道或 `jq` 直接读取 `.local/daily/runtime.json`。", BodyLoaded: true, Date: "2026-11-28", SourceAgent: "codex", Document: &Document{ID: "d3af674c", Dataset: "ds", Metadata: map[string]any{"category": "code_change"}}},
			{ID: "0910f9b2", Dataset: "ds", Kind: "知识", Title: "session_flush_jobs.attempts 统计认领而非失败", Body: "head:core/domain/capture.go 中的 session_flush_jobs.attempts 统计认领而非失败，恢复回队或取消不会递减。", BodyLoaded: true, Date: "2026-11-28", SourceAgent: "codex", Document: &Document{ID: "0910f9b2", Dataset: "ds", Metadata: map[string]any{"category": "code_change"}}},
		}
		ls.Selected = &ls.Items[0]
		ls.RevealItem = ls.Items[0].Key()
		save("knowledge-anchored-locate", ui.NewTester(locApp.View, 1200, 820), dark)

		// 8. Tray flyout aligned with live /api/runtime/monitor today count (overview unloaded)
		trayApp := settingsFixture()
		trayApp.SetAppearancePreferenceForTest(dark)
		trayApp.desktopPrefs.Loaded = true
		trayApp.desktopPrefs.KeepAliveOnQuit = true
		trayApp.monitor.EngineStatus = "已连接"
		trayApp.monitor.State = "ready"
		trayApp.monitor.HasLatency = true
		trayApp.monitor.LastLatencyMs = 3
		trayApp.monitor.ControlChecked = true
		trayApp.monitor.ControlReachable = true
		trayApp.monitor.HasControlLatency = true
		trayApp.monitor.ControlLatencyMs = 8
		trayApp.monitor.CompletionStatus = "端点已连接"
		trayApp.monitor.HasCompletionLatency = true
		trayApp.monitor.CompletionLatencyMs = 3
		trayApp.monitor.LastCheckedAt = time.Now()
		todayCnt := 20
		trayApp.monitor.Snapshot = &ServiceMonitorSnapshot{
			GatewayOK:   settings.BoolPtr(true),
			EngineOK:    settings.BoolPtr(true),
			EnginePhase: "ready",
			State:       "ready",
			Summary: &settings.MonitorBusinessSummary{
				ProjectsCount:       4,
				TodayDay:            time.Now().Format("2006-01-02"),
				TodayKnowledgeCount: &todayCnt,
			},
		}
		trayApp.overviewState.Loaded = false
		save("tray-aligned-live", ui.NewTester(trayApp.TrayFlyoutView, TrayFlyoutWidth, trayApp.TrayFlyoutHeight()), dark)

		// 9. User profiles aligned with detected local coding agents (no duplicate manual AI rows)
		profApp := profileUIFixture(t)
		profApp.SetAppearancePreferenceForTest(dark)
		profApp.userProfiles.Directory.Profiles = []userProfile{
			{ID: "codex", Kind: "codex", Name: "Codex", Status: "ready", Method: "automatic", CanGenerate: true, Updated: float64(time.Now().Unix()), Document: &userProfileDocument{Dataset: "ml-user-profiles", ID: "doc-1"}},
			{ID: "claude_code", Kind: "claude_code", Name: "Claude Code", Status: "manual", CanGenerate: true},
			{ID: "traex", Kind: "traex", Name: "TRAE CLI", Status: "manual", CanGenerate: true},
			{ID: "antigravity", Kind: "antigravity", Name: "Gemini App", Status: "manual", CanGenerate: true},
			{ID: "pi", Kind: "pi", Name: "pi", Status: "manual", CanGenerate: true},
			{ID: "trae_ide", Kind: "trae_ide", Name: "TRAE CN", Status: "manual", CanGenerate: false},
		}
		profApp.userProfiles.Selected = "codex"
		profApp.userProfiles.BodyKey = "codex/ml-user-profiles/doc-1"
		save("user-profiles-detected", ui.NewTester(profApp.View, 1200, 820), dark)

		emptyProfApp := profileUIFixture(t)
		emptyProfApp.SetAppearancePreferenceForTest(dark)
		emptyProfApp.userProfiles.Directory.Profiles = nil
		emptyProfApp.userProfiles.Selected = ""
		emptyProfApp.userProfiles.Body, emptyProfApp.userProfiles.BodyKey = "", ""
		save("user-profiles-empty", ui.NewTester(emptyProfApp.View, 1200, 820), dark)
	}
}
