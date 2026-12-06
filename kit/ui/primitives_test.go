package ui

import (
	"testing"
	"time"

	mygoui "github.com/egoist/mygo/ui"
)

func TestSplitReadingShellStates(t *testing.T) {
	for _, dark := range []bool{false, true} {
		tok := TokensFor(dark)
		var width float32
		var scroll mygoui.ScrollState
		retried := false

		// Normal state with header, toolbar, body, detail scroll, and footers.
		tt := mygoui.NewTester(func(c *mygoui.Context) {
			SplitReadingShell(c, tok, ReadingPaneOptions{
				Key:                "split-normal",
				ListWidth:          &width,
				ListTitle:          "记忆库",
				ListHeaderLabel:    "列表头部",
				ListActions:        func() { SmallButton(c, tok, "新增", IconPlus, nil) },
				ListToolbar:        func() { Text(c, tok, "筛选栏", RoleMeta) },
				ListBody:           func() { Text(c, tok, "条目一", RoleBody) },
				ListFooter:         func() { Text(c, tok, "共 1 条", RoleMeta) },
				ListFooterLabel:    "列表底栏",
				DetailHeader:       func() { Text(c, tok, "详情标题", RoleHeading) },
				DetailHeaderBorder: true,
				DetailScroll:       &scroll,
				DetailBody:         func() { Text(c, tok, "详情正文内容", RoleBody) },
				DetailFooter:       func() { Text(c, tok, "只读查看", RoleMeta) },
				DetailFooterLabel:  "详情底栏",
			})
		}, 1200, 820)
		reqf(t, width == ListPaneW, "expected default ListWidth=%v, got %v", ListPaneW, width)
		for _, want := range []string{"记忆库", "筛选栏", "条目一", "共 1 条", "详情标题", "详情正文内容", "只读查看"} {
			reqf(t, tt.HasText(want), "missing expected text %q (dark=%v)", want, dark)
		}

		// Loading, error, and empty states.
		ttState := mygoui.NewTester(func(c *mygoui.Context) {
			SplitReadingShell(c, tok, ReadingPaneOptions{
				Key:              "split-err",
				ListError:        "列表读取失败",
				ListErrorAction:  func() { SmallButton(c, tok, "重试列表", nil, func() { retried = true }) },
				DetailEmpty:      true,
				DetailEmptyTitle: "暂无选中项",
				DetailEmptyHint:  "从左侧选择一条记忆",
			})
		}, 1200, 820)
		req(t, ttState.HasText("列表读取失败") && ttState.HasText("暂无选中项"), "missing error/empty state text")
		ttState.Click("重试列表")
		req(t, retried, "list error retry action did not fire")

		ttLoading := mygoui.NewTester(func(c *mygoui.Context) {
			SplitReadingShell(c, tok, ReadingPaneOptions{
				Key:           "split-loading",
				ListLoading:   true,
				DetailLoading: true,
			})
		}, 1200, 820)
		req(t, ttLoading.FramePending(), "loading skeletons should animate when ReduceMotion is false")
	}
}

func TestListRowAndMetaListCard(t *testing.T) {
	tok := LightTokens()
	clickedRow, clickedCard := false, false
	tt := mygoui.NewTester(func(c *mygoui.Context) {
		mygoui.Column(c).FillWidth().Gap(Sp2).Children(func() {
			ListRow(c, tok, ListRowOptions{
				Key:             "row-1",
				Title:           "Codex",
				Subtitle:        "今天 · 自动生成",
				Selected:        true,
				IndicatorActive: true,
				Leading:         func() { StatusDot(c, tok, "ok") },
				Badges:          func() { Badge(c, tok, "已导入", "ok") },
				Trailing:        func() { Text(c, tok, "›", RoleMeta) },
				OnClick:         func() { clickedRow = true },
			})
			MetaListCard(c, tok, MetaListCardOptions{
				Key:      "card-1",
				Title:    "使用单向分层隔离 UI 与业务",
				Meta:     "2026-12-06",
				Selected: true,
				Badges:   func() { CategoryChip(c, tok, "项目约定", "") },
				Trailing: func() { RecallChip(c, tok, "3", "", 3) },
				OnClick:  func() { clickedCard = true },
			})
			MetaListCard(c, tok, MetaListCardOptions{
				Key:   "card-plain",
				Title: "非点击卡片",
				Meta:  "已遗忘",
			})
		})
	}, 400, 320)

	for _, want := range []string{"Codex", "今天 · 自动生成", "已导入", "使用单向分层隔离 UI 与业务", "项目约定", "非点击卡片"} {
		reqf(t, tt.HasText(want), "missing expected text %q", want)
	}
	tt.Click("Codex")
	tt.Click("使用单向分层隔离 UI 与业务")
	req(t, clickedRow && clickedCard, "ListRow or MetaListCard click handler did not fire")
}

func TestFormFieldSectionCardAndStatusMetricRows(t *testing.T) {
	tok := DarkTokens()
	actionFired := false
	val := "demo"
	tt := mygoui.NewTester(func(c *mygoui.Context) {
		mygoui.Column(c).FillWidth().Gap(Sp4).Children(func() {
			SectionCard(c, tok, "sec-1", "基础配置", "单层容器", nil, func() {
				FormField(c, tok, FormFieldOptions{
					Key:     "f-vert",
					Label:   "项目名称",
					Helper:  "用于侧栏展示",
					Control: func() { mygoui.TextInput(c.Key("in-1"), &val) },
				})
				FormField(c, tok, FormFieldOptions{
					Key:        "f-horiz",
					Label:      "路径",
					Error:      "目录不存在",
					Horizontal: true,
					Control:    func() { Text(c, tok, "/tmp/demo", RolePath) },
				})
			})
			Group(c, tok, "", "", nil, func() {
				Row(c, tok, RowOptions{Key: "gb-1", Title: "分组行"})
			})
			StatusRow(c, tok, StatusRowOptions{
				Key:        "sr-1",
				State:      "ok",
				Label:      "接入网关",
				Metric:     "已连接 · 12ms",
				MetricMono: true,
				Action:     func() { SmallButton(c, tok, "检查", nil, func() { actionFired = true }) },
			})
			MetricRow(c, tok, "今日新增记忆", "18 条", true, nil)
		})
	}, 600, 500)

	for _, want := range []string{"基础配置", "项目名称", "用于侧栏展示", "路径", "目录不存在", "分组行", "接入网关", "已连接 · 12ms", "今日新增记忆", "18 条"} {
		reqf(t, tt.HasText(want), "missing expected text %q", want)
	}
	tt.Click("检查")
	req(t, actionFired, "StatusRow action did not fire")
}

func TestSpringIndicatorAndBanners(t *testing.T) {
	tok := LightTokens()
	var lastY float32
	copied := false
	anim := mygoui.Animation{Spring: mygoui.SpringOptions{Duration: 240 * time.Millisecond, Bounce: 0}}

	tt := mygoui.NewTester(func(c *mygoui.Context) {
		mygoui.Column(c).FillWidth().Gap(Sp2).Children(func() {
			var ind, host, active mygoui.Element
			host = mygoui.Column(c.Key("ind-host")).FillWidth().Children(func() {
				mygoui.Box(c.Key("ind-bg")).Size(0, 0).PassThrough().Children(func() {
					ind = mygoui.Box(c.Key("ind-pill")).Width(200).Height(32).Radius(Radius).Background(tok.AccentSoft).PassThrough()
				})
				active = ListRow(c, tok, ListRowOptions{Key: "r-act", Title: "活跃项", Selected: true, IndicatorActive: true})
			})
			SyncSpringIndicator(c, ind, host, active, &lastY, SpringIndicatorOptions{
				MatchWidth: true,
				ClipToHost: true,
				Animation:  &anim,
			})
			AlertBanner(c, tok, "ab-ok", "ok", "已同步", "状态正常", nil)
			AlertBanner(c, tok, "", "warn", "待处理", "需要检查", nil)
			CopyableCodeBox(c, tok, "cb-1", "memlane status", "", func() { copied = true })
		})
	}, 480, 320)

	req(t, tt.HasText("已同步") && tt.HasText("待处理") && tt.HasText("memlane status"), "missing banner or code box text")
	tt.Click("复制")
	req(t, copied, "CopyableCodeBox onCopied callback did not fire")

	// ReduceMotion should settle indicator without pending frames.
	tt.SetPreferences(mygoui.Preferences{ReduceMotion: true})
	tt.Advance(time.Second)
	tt.Frame()
	req(t, !tt.FramePending(), "SyncSpringIndicator kept requesting frames under ReduceMotion")
}

func TestSyncSpringIndicatorProgrammaticAndInteractiveSync(t *testing.T) {
	// Reproduces 01-overview.png / 02-common-memory.png: programmatic or unfocused
	// sidebar selection changes must move the pill to the active row on Frame 1
	// rather than staying frozen one item behind.
	tok := LightTokens()
	pillColor := mygoui.RGB(94, 106, 210)
	labels := []string{"总览", "通用记忆", "memlane"}
	selected := 2
	var lastY float32
	anim := mygoui.Animation{Spring: mygoui.SpringOptions{Duration: 240 * time.Millisecond, Bounce: 0}}

	tt := mygoui.NewTester(func(c *mygoui.Context) {
		mygoui.Column(c).Fill().Background(tok.Bg).Padding(Sp4).Children(func() {
			var ind, host, active mygoui.Element
			host = mygoui.Column(c.Key("sb-host")).Width(200).Children(func() {
				mygoui.Box(c.Key("sb-bg")).Size(0, 0).Shrink(0).PassThrough().Children(func() {
					ind = mygoui.Box(c.Key("sb-pill")).Width(200).Height(32).Radius(Radius).Background(pillColor).PassThrough()
				})
				for i, name := range labels {
					idx := i
					row := ListRow(c, tok, ListRowOptions{
						Key:             "sb-row-" + name,
						Title:           name,
						Selected:        idx == selected,
						IndicatorActive: true,
						OnClick:         func() { selected = idx },
					})
					if idx == selected {
						active = row
					}
				}
			})
			SyncSpringIndicator(c, ind, host, active, &lastY, SpringIndicatorOptions{
				MatchWidth: true,
				ClipToHost: true,
				Animation:  &anim,
			})
		})
	}, 300, 260)

	// Settle initial mount on row 2 ("memlane").
	tt.Frame()
	rowRect := func(name string) mygoui.Rect {
		r, ok := tt.Find(name)
		reqf(t, ok, "missing sidebar row %q", name)
		return r
	}
	pillProbe := func(r mygoui.Rect) mygoui.Rect {
		// Right side of the 200px row (clear of text glyphs).
		return mygoui.Rect{X: r.X + 140, Y: r.Y + 4, W: 40, H: max(4, r.H-8)}
	}
	r0, r1, r2 := rowRect("总览"), rowRect("通用记忆"), rowRect("memlane")
	img := tt.Image()
	reqf(t, countMatchingPixels(img, pillProbe(r2), pillColor, 15) > 50, "initial pill missing on memlane")
	reqf(t, countMatchingPixels(img, pillProbe(r0), pillColor, 15) == 0, "unexpected initial pill on 总览")

	// Programmatic switch 2 -> 0 (no pointer hover/focus): snaps on Frame 1!
	selected = 0
	tt.Frame()
	req(t, !tt.FramePending(), "programmatic sidebar switch should snap immediately")
	img = tt.Image()
	reqf(t, countMatchingPixels(img, pillProbe(r0), pillColor, 15) > 50, "pill did not snap to 总览 on Frame 1")
	reqf(t, countMatchingPixels(img, pillProbe(r2), pillColor, 15) == 0, "stale pill remained stuck on memlane")

	// Programmatic switch 0 -> 1: snaps on Frame 1!
	selected = 1
	tt.Frame()
	req(t, !tt.FramePending(), "second programmatic sidebar switch left pending frames")
	img = tt.Image()
	reqf(t, countMatchingPixels(img, pillProbe(r1), pillColor, 15) > 50, "pill did not snap to 通用记忆 on Frame 1")
	reqf(t, countMatchingPixels(img, pillProbe(r0), pillColor, 15) == 0, "stale pill remained stuck on 总览")

	// Interactive hover + click to row 2 ("memlane"): slides smoothly and settles at row 2.
	tt.Move(r2.X+10, r2.Y+10)
	tt.Frame()
	req(t, tt.Click("memlane") == nil, "clicking memlane row failed")
	req(t, selected == 2, "clicking memlane did not update selected")
	req(t, tt.FramePending(), "interactive sidebar click did not start spring animation")
	tt.Advance(time.Second)
	req(t, !tt.FramePending(), "interactive sidebar slide did not settle")
	img = tt.Image()
	reqf(t, countMatchingPixels(img, pillProbe(r2), pillColor, 15) > 50, "settled pill missing on memlane")
	reqf(t, countMatchingPixels(img, pillProbe(r1), pillColor, 15) == 0, "stale pill left on 通用记忆")
}
