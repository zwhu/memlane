package ui

import (
	"bytes"
	"fmt"
	"image"
	"math"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	mygoui "github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"
)

func TestThemesAndTypography(t *testing.T) {
	for _, dark := range []bool{false, true} {
		tok := TokensFor(dark)
		reqf(t, !(tok.Dark != dark || tok.Heat[0] != tok.Fill2), "incorrect palette for dark=%v: %+v", dark, tok)
		reqf(t, tok.ChipBg.A > 0 && tok.ChipBg.A < 255, "ChipBg must be translucent so chips stay visible on AccentSoft, dark=%v got=%+v", dark, tok.ChipBg)
		home, sidebar, selected, list := HomeTheme(tok), SidebarTheme(tok), SidebarSelectedTheme(tok), ListTheme(tok)
		if home.Background != tok.Bg || home.Text != tok.Text1 || home.FontSize != FSBody ||
			sidebar.Accent != tok.Text2 || sidebar.InactiveAccent != tok.Text2 ||
			selected.Accent != tok.Accent || selected.InactiveAccent != tok.Accent ||
			list.Accent != tok.AccentSoft || list.InactiveAccent != tok.AccentSoft {
			t.Fatalf("incorrect theme colors for dark=%v", dark)
		}
		if md := MarkdownOptions(tok, 0, nil); md.Theme.FontSize != FSReading || md.Theme.Text != tok.Text1 ||
			md.Theme.CodeBlockBackground != tok.Fill1 || md.Theme.LineHeight != 1.8 {
			t.Fatalf("incorrect Markdown theme for dark=%v", dark)
		}
		roles := BuildTypography(tok)
		reqf(t, !(roles[RoleHeading].Size != FSHeading || roles[RoleMeta].Color != tok.Text3 || roles[RoleAction].Color != tok.Accent), "incorrect typography for dark=%v: %+v", dark, roles)
		tt := mygoui.NewTester(func(c *mygoui.Context) { Text(c, tok, "Heading", RoleHeading) }, 160, 50)
		req(t, tt.HasText("Heading"), "typography helper did not render text")
	}
	light := LightTokens()
	light.Accent = mygoui.Transparent
	req(t, !(LightTokens().Accent == light.Accent || DarkTokens().Accent == LightTokens().Accent), "palette factories shared mutable colors")
}

func TestPoseTrackerArmsLaunchesAndHonorsReduceMotion(t *testing.T) {
	var tracker PoseTracker
	var run uint64
	tt := mygoui.NewTester(func(c *mygoui.Context) {
		mygoui.Column(c).Children(func() {
			tracker.PageEnter(c, mygoui.Box(c.Key(fmt.Sprintf("page:%d", run))).Size(30, 12), "page", run)
			tracker.StaggerEnter(c, mygoui.Box(c.Key(fmt.Sprintf("row:%d", run))).Size(30, 12), "row", 2, run, true)
			tracker.StaggerEnter(c, mygoui.Box(c.Key(fmt.Sprintf("outside:%d", run))).Size(30, 12), "outside", 8, run, false)
			tracker.ContentFade(c, mygoui.Box(c.Key(fmt.Sprintf("fade:%d", run))).Size(30, 12), "content", run)
		})
	}, 160, 100)

	req(t, !(len(tracker.armed) != 0 || tt.FramePending()), "run zero armed an entrance")
	run = 1
	tt.Frame()
	for _, key := range []string{"page:page", "row:row", "fade:content"} {
		reqf(t, !(tracker.armed[key] != 1 || tracker.launched[key] != 1), "entrance %q did not arm and launch", key)
	}
	if _, ok := tracker.armed["row:outside"]; ok {
		t.Fatal("staggered entrance armed outside the animated range")
	}
	tt.Advance(time.Second)
	req(t, !(tt.FramePending()), "entrance requested frames after settling")
	tt.SetPreferences(mygoui.Preferences{ReduceMotion: true})
	run = 2
	tt.Frame()
	req(t, !(tracker.armed["page:page"] != 1 || tracker.launched["fade:content"] != 1 || tt.FramePending()), "reduced motion armed another entrance")
}

func TestAnimatedWidgetsAndHeatmapWave(t *testing.T) {
	tok := DarkTokens()
	widgets := map[string]func(*mygoui.Context){
		"spinner":  func(c *mygoui.Context) { Spinner(c, tok) },
		"skeleton": func(c *mygoui.Context) { SkeletonBar(c, tok, 120, 12, 3) },
		"stage":    func(c *mygoui.Context) { StageBlocks(c, tok) },
		"empty":    func(c *mygoui.Context) { EmptyState(c, tok, "empty", "Empty", "Hint") },
	}
	for name, widget := range widgets {
		t.Run(name, func(t *testing.T) {
			tt := mygoui.NewTester(widget, 400, 220)
			req(t, tt.FramePending(), "visible animation did not request a frame")
			tt.SetPreferences(mygoui.Preferences{ReduceMotion: true})
			before := tt.Image()
			tt.Advance(150 * time.Millisecond)
			req(t, !(tt.FramePending() || !bytes.Equal(before.Pix, tt.Image().Pix)), "reduced motion did not stabilize the widget")
		})
	}

	var start time.Time
	var elapsed float64
	var playing bool
	const duration = 500 * time.Millisecond
	tt := mygoui.NewTester(func(c *mygoui.Context) {
		mygoui.Box(c).Size(20, 20).Draw(func(p *mygoui.Painter, r mygoui.Rect) {
			elapsed, playing = HeatmapWaveElapsed(c, p, start, duration)
		})
	}, 80, 80)
	req(t, !(playing || elapsed != duration.Seconds()), "zero start time should show the settled wave")
	start = tt.Now()
	tt.Frame()
	tt.Advance(100 * time.Millisecond)
	reqf(t, !(!playing || math.Abs(elapsed-0.1) > 1e-6 || !tt.FramePending()), "wave did not advance: playing=%v elapsed=%v", playing, elapsed)
	tt.SetPreferences(mygoui.Preferences{ReduceMotion: true})
	req(t, !(playing || elapsed != duration.Seconds() || tt.FramePending()), "reduced motion did not settle the wave")
	req(t, !(BouncyScale(0) != 0 || BouncyScale(1) != 1 || BouncyScale(0.21) <= 0 || SmoothPoseProgress(1) != 1), "spring curves lost their endpoints or motion")
}

func TestButtonsTabsAndSelect(t *testing.T) {
	tok := LightTokens()
	var on bool
	var tab, segment, clicks, switches, tabChanges, segmentChanges int
	value := "one"
	tt := mygoui.NewTester(func(c *mygoui.Context) {
		mygoui.Column(c).AlignItems(mygoui.Start).Gap(4).Children(func() {
			click := func() { clicks++ }
			Switch(c, tok, "toggle", &on, "Enable", func() { switches++ })
			Select(c, tok, "picker", "Choose", value, []SelectOption{{"one", "First option"}, {"two", "Second option"}},
				false, false, func(next string) { value = next })
			OutlineButton(c, tok, "Outline action", IconPlus, click)
			PrimaryButton(c, tok, "Primary action", click)
			SmallButton(c, tok, "Small action", nil, click)
			DangerButton(c, tok, "Danger action", click)
			GhostButton(c, tok, "Ghost action", nil, click)
			TextButton(c, tok, "Text action ›", click)
			UnderlineTabs(c, tok, "tabs", "Tabs", &tab, []string{"First tab", "Second tab"}, func() { tabChanges++ })
			Segmented(c, tok, "segments", "Segments", &segment, []string{"First segment", "Second segment"}, func() { segmentChanges++ })
			RefreshAction(c, tok, "Refresh", click)
		})
	}, 600, 650)
	tt.SetPreferences(mygoui.Preferences{ReduceMotion: true})
	click := func(label string) {
		t.Helper()
		if err := tt.Click(label); err != nil {
			t.Fatal(err)
		}
	}
	for _, label := range []string{"Outline action", "Primary action", "Small action", "Danger action", "Ghost action", "Text action ›", "Refresh"} {
		click(label)
	}
	click("Enable")
	click("Second tab")
	click("Second segment")
	click("Choose")
	click("Second option")
	if clicks != 7 || !on || switches != 1 || tab != 1 || segment != 1 || tabChanges != 1 || segmentChanges != 1 || value != "two" {
		t.Fatalf("incorrect control state: clicks=%d on=%v switches=%d tab=%d/%d segment=%d/%d value=%q",
			clicks, on, switches, tab, tabChanges, segment, segmentChanges, value)
	}
}

func TestRecallChipAndHoverCopy(t *testing.T) {
	tok := DarkTokens()
	count := 0
	row := func(c *mygoui.Context) {
		mygoui.Column(c).AlignItems(mygoui.Start).Children(func() {
			RecallChip(c, tok, "Recalls", "Recall count", count)
			line := mygoui.Row(c)
			line.Children(func() {
				mygoui.Text(c, "Original")
				HoverCopyAction(c, tok, line, IconCopy24, "Copy", func() { c.WriteClipboard("original value") })
			})
		})
	}
	tt := mygoui.NewTester(row, 300, 120)
	plain, ok := tt.Find("Recalls")
	req(t, ok, "zero-count recall label missing")
	count = 3
	tt.Frame()
	pill, ok := tt.Find("Recalls")
	reqf(t, !(!ok || pill.X <= plain.X), "positive count did not add the leading icon and inset: plain=%v pill=%v", plain, pill)

	text, _ := tt.Find("Original")
	copyButton, ok := tt.Find("Copy")
	reqf(t, !(!ok || copyButton.W != IconBox || copyButton.H != IconBox), "copy button lost its hit target: %v", copyButton)
	hidden := tt.Image()
	tt.Move(text.X+2, text.Y+2)
	tt.Frame()
	if shown, _ := tt.Find("Original"); shown != text || bytes.Equal(hidden.Pix, tt.Image().Pix) {
		t.Fatal("hover did not reveal the copy icon at fixed geometry")
	}
	if err := tt.Click("Copy"); err != nil || tt.Clipboard() != "original value" {
		t.Fatalf("copy action failed: %v, clipboard=%q", err, tt.Clipboard())
	}
}

func TestDialogAndGroupedRow(t *testing.T) {
	tok := DarkTokens()
	open, danger := true, false
	confirmations, clicks := 0, 0
	tt := mygoui.NewTester(func(c *mygoui.Context) {
		Dialog(c, tok, &open, DialogOptions{
			Key: "confirm", Title: "Confirm changes", ConfirmText: "Apply",
			Danger: danger, HideCancel: danger, OnConfirm: func() { confirmations++; open = false },
			Body: func() {
				Group(c, tok, "Settings", "One row", nil, func() {
					Row(c, tok, RowOptions{Title: "Editable", Desc: "Description", Clickable: true, OnClick: func() { clicks++ }})
				})
			},
		})
	}, 800, 600)
	for _, text := range []string{"Confirm changes", "Settings", "One row", "Description"} {
		reqf(t, tt.HasText(text), "dialog or group missing %q", text)
	}
	if err := tt.Click("Editable"); err != nil || clicks != 1 {
		t.Fatalf("group row did not activate: %v, clicks=%d", err, clicks)
	}
	if err := tt.Click("Apply"); err != nil || confirmations != 1 || open {
		t.Fatalf("normal confirm failed: %v, confirmations=%d open=%v", err, confirmations, open)
	}
	open, danger = true, true
	tt.Frame()
	tt.Key(0, mygoui.KeyEnter)
	req(t, !(confirmations != 1 || !open), "Enter activated danger confirm")
	if err := tt.Click("Apply"); err != nil || confirmations != 2 || open {
		t.Fatalf("explicit danger confirm failed: %v, confirmations=%d open=%v", err, confirmations, open)
	}
}

func TestInlineMarkdownUsesExplicitAppearance(t *testing.T) {
	const raw = "# Intro\n> `snake_case` [link](https://example.org) ~~old~~"
	preview := PreviewMarkdownSource(raw)
	reqf(t, preview == "Intro `snake_case` [link](https://example.org) ~~old~~", "unexpected preview: %q", preview)
	for _, tok := range []*Tokens{LightTokens(), DarkTokens()} {
		spans := ParseInlineMarkdown(preview, FSBody, tok.Text1, tok.Fill2, tok.Accent)
		if len(spans) != 6 || spans[1].Text != "snake_case" || spans[1].Color != tok.Text1 || spans[1].Background != tok.Fill2 ||
			spans[3].Text != "link" || spans[3].Color != tok.Accent || !spans[5].Strikethrough {
			t.Fatalf("incorrect spans with dark=%v: %+v", tok.Dark, spans)
		}
		tt := mygoui.NewTester(func(c *mygoui.Context) {
			InlineMarkdown(c, tok, raw, FSBody, 400, 1.4, tok.Text1)
		}, 480, 60)
		reqf(t, !(!tt.HasText("snake_case") || !tt.HasText("link")), "inline preview did not render with dark=%v: %v", tok.Dark, tt.Texts())
	}
}

func TestChunkCacheBoundsAndInvalidation(t *testing.T) {
	cache := NewChunkCacheWithLimits(4, 10)
	loads := 0
	load := func(dataset, id, text string) []string {
		return cache.GetOrSplit(dataset, id, "body", MarkdownContentKey(text), func() []string {
			loads++
			return []string{text}
		})
	}
	load("a", "old", "1111")
	load("a", "recent", "2222")
	load("a", "old", "1111")
	load("b", "new", "3333")
	reqf(t, !(loads != 3 || cache.Clock() != 4 || cache.Len() != 2 || cache.TotalBytes() != 8), "unexpected cache accounting: loads=%d clock=%d len=%d bytes=%d", loads, cache.Clock(), cache.Len(), cache.TotalBytes())
	load("a", "old", "1111")
	req(t, loads == 3, "LRU eviction dropped the recently reused entry")
	load("a", "recent", "2222")
	req(t, loads == 4, "stale entry survived eviction")
	if got := load("a", "old", "too-large-for-cache"); got[0] != "too-large-for-cache" || cache.TotalBytes() > cache.MaxBytes() {
		t.Fatalf("oversize entry did not bypass the cache: %v", got)
	}
	load("b", "new", "3333")
	cache.InvalidateObject("a", "recent")
	req(t, !(cache.HasDataset("a") || !cache.HasDataset("b")), "object invalidation affected the wrong cache entries")
	cache.Invalidate("b")
	req(t, !(cache.Len() != 0 || cache.TotalBytes() != 0), "dataset invalidation left cached bytes")
	req(t, PartsContentKey([]byte("ab"), []byte("c")) != PartsContentKey([]byte("a"), []byte("bc")), "content key lost part boundaries")
}

func TestVirtualizedMarkdownAndTrace(t *testing.T) {
	const table = "| Name | Value |\n| --- | --- |\n| a | b |"
	src := "```go\n" + strings.Repeat("var sample = 1\n", 80) + "```\n\n" + table + "\n\n" + strings.Repeat("界", 3000)
	chunks := SplitMarkdownChunks(src)
	reqf(t, !(len(chunks) < 4 || !IsFenceSplitBoundary(chunks[0], chunks[1])), "fenced content was not split into renderable chunks: %d chunks", len(chunks))
	foundTable := false
	for _, chunk := range chunks {
		req(t, !(!utf8.ValidString(chunk) || strings.Count(chunk, "```")%2 != 0), "chunk has broken UTF-8 or unbalanced fences")
		foundTable = foundTable || strings.Contains(chunk, table)
	}
	req(t, foundTable, "Markdown table was split across chunks")
	cache := NewChunkCache()
	trace := cache.GetOrSplitJSONTrace("docs", "trace", "body", []byte(`{"input":1}`), []byte(`{"output":2}`), "trace error")
	if len(trace) != 1 || !strings.Contains(trace[0], "```json\n{\"output\":2}\n```\n\ntrace error") {
		t.Fatalf("unexpected trace chunks: %q", trace)
	}
	if traceChunks := SplitJSONTraceChunks([]byte(strings.Repeat("界", 3000)), nil, "tail"); len(traceChunks) < 3 || traceChunks[len(traceChunks)-1] != "tail" {
		t.Fatalf("long trace lost its chunked payload or error: %d chunks", len(traceChunks))
	}

	var lists map[string]*mygoui.ListState
	var scrolls map[string]*mygoui.ScrollState
	list, scroll := ListStateFor(&lists, "doc"), ScrollStateFor(&scrolls, "doc")
	req(t, !(list != ListStateFor(&lists, "doc") || scroll != ScrollStateFor(&scrolls, "doc")), "scroll/list state was recreated for the same key")
	opts := VirtualizedMarkdownOptions{
		Cache: cache, Dataset: "docs", ID: "doc", Slot: "body", MaxWidth: 500,
		Markdown: MarkdownOptions(DarkTokens(), 15, func(c *mygoui.Context, block *markdown.CodeBlockView) {
			mygoui.Text(c, "Injected code renderer")
		}),
	}
	tt := mygoui.NewTester(func(c *mygoui.Context) {
		RenderVirtualizedMarkdownList(c, "doc", list, scroll, src, opts)
	}, 650, 480)
	reqf(t, !(!tt.HasText("Injected code renderer") || cache.Len() != 2 || !cache.HasDataset("docs")), "injected cache or Markdown options were not used: %v, cache len=%d", tt.Texts(), cache.Len())
	clock := cache.Clock()
	tt.Frame()
	req(t, !(cache.Clock() <= clock || cache.Len() != 2), "rendering another frame did not reuse the cached chunks")
}

func TestGroupedRowMultilineDescAndNoBorder(t *testing.T) {
	for _, dark := range []bool{false, true} {
		tok := TokensFor(dark)
		selected := 0
		desc := "使用本机已登录的 Codex、pi、TRAE CLI、Gemini 等 CLI 提炼记忆，无需 API Key"
		tt := mygoui.NewTester(func(c *mygoui.Context) {
			mygoui.Column(c).Fill().Background(tok.Bg).Padding(Sp4).Children(func() {
				GroupWrap(c, func() {
					Group(c, tok, "提炼方式", "", nil, func() {
						Row(c, tok, RowOptions{
							Key:   "source-row",
							Label: "source-row",
							Title: "提炼来源",
							Desc:  desc,
							Control: func() {
								Segmented(c, tok, "gen-src", "提炼来源", &selected, []string{"用本机 Agent CLI 提炼", "直接调用模型 API"}, nil)
							},
						})
					})
				})
			})
		}, 1200, 300)
		rowBox, ok := tt.Find("source-row")
		reqf(t, ok, "dark=%v missing source-row", dark)
		descBox, ok := tt.Find(desc)
		reqf(t, ok, "dark=%v missing wrapped description text", dark)
		reqf(t, rowBox.H > 52, "dark=%v multiline row did not expand beyond 52px: row=%+v desc=%+v", dark, rowBox, descBox)
		reqf(t, descBox.Y+descBox.H <= rowBox.Y+rowBox.H-8, "dark=%v multiline description crowded row bottom: row=%+v desc=%+v", dark, rowBox, descBox)
	}
}

func TestPointInSafeTriangle(t *testing.T) {
	submenu := mygoui.Rect{X: 200, Y: 100, W: 180, H: 160}
	anchor := Point{X: 120, Y: 150}

	if !PointInSafeTriangle(Point{X: 160, Y: 140}, anchor, submenu) {
		t.Fatal("expected diagonal midpoint toward submenu to be inside safe triangle")
	}
	if !PointInSafeTriangle(Point{X: 195, Y: 250}, anchor, submenu) {
		t.Fatal("expected lower diagonal path toward submenu bottom corner to be inside safe triangle")
	}
	if PointInSafeTriangle(Point{X: 140, Y: 240}, anchor, submenu) {
		t.Fatal("expected downward movement away from submenu to be outside safe triangle")
	}
	if PointInSafeTriangle(Point{X: 80, Y: 150}, anchor, submenu) {
		t.Fatal("expected backward movement away from submenu to be outside safe triangle")
	}
}

func TestHoverIntentSafeTriangleDefersClose(t *testing.T) {
	h := &HoverIntent{
		OpenDelay:  15 * time.Millisecond,
		CloseDelay: 20 * time.Millisecond,
	}
	submenu := mygoui.Rect{X: 200, Y: 100, W: 180, H: 160}
	done := make(chan struct{}, 4)
	update := func(fn func()) {
		fn()
		done <- struct{}{}
	}

	start := Point{X: 120, Y: 150}
	h.Sync(true, false, false, &start, submenu, update)
	select {
	case <-done:
	case <-time.After(200 * time.Millisecond):
		t.Fatal("timed out waiting for open delay")
	}
	req(t, h.Open(), "expected HoverIntent to open after OpenDelay")

	// Move diagonally toward submenu: safe triangle keeps it open.
	mid := Point{X: 165, Y: 145}
	h.Sync(false, false, false, &mid, submenu, update)
	time.Sleep(40 * time.Millisecond)
	req(t, h.Open(), "expected safe triangle to hold HoverIntent open")

	// Move clearly outside triangle: closes after CloseDelay.
	away := Point{X: 120, Y: 290}
	h.Sync(false, false, false, &away, submenu, update)
	select {
	case <-done:
	case <-time.After(200 * time.Millisecond):
		t.Fatal("timed out waiting for close delay")
	}
	req(t, !(h.Open()), "expected HoverIntent to close after leaving safe triangle")
}

func TestUnderlineTabsAnimatesFromCurrentToNextAcrossRemount(t *testing.T) {
	tok := LightTokens()
	labels := []string{"记忆", "原始记录", "遗忘盒子", "图谱", "管理"}
	const tabKey = "test-remount-tabs"
	cacheKey := horizontalIndicatorKey("tabs", tabKey, labels)
	horizontalIndicatorMu.Lock()
	delete(horizontalIndicatorCache, cacheKey)
	horizontalIndicatorMu.Unlock()

	selected := 3 // Start directly on 4th tab ("图谱")
	hostKey := "subtree-a"
	var lastBar mygoui.Element
	tt := mygoui.NewTester(func(c *mygoui.Context) {
		mygoui.Column(c.Key(hostKey)).Fill().AlignItems(mygoui.Start).Children(func() {
			UnderlineTabs(c, tok, tabKey, "项目视图", &selected, labels, nil)
		})
	}, 600, 120)
	_ = lastBar

	// Frame 1 & 2: initial mount directly on tab 3 must settle at tab 3 without sliding from tab 0.
	tt.Frame()
	tt.Advance(2 * time.Millisecond)
	tt.Frame()
	tab3Rect, ok := tt.Find("图谱")
	req(t, ok, "expected tab 3 bounds")
	tab1Rect, ok := tt.Find("原始记录")
	req(t, ok, "expected tab 1 bounds")
	reqf(t, tab3Rect.X > tab1Rect.X+20, "expected tab 3 to the right of tab 1: tab1=%+v tab3=%+v", tab1Rect, tab3Rect)

	horizontalIndicatorMu.Lock()
	cached := horizontalIndicatorCache[cacheKey]
	horizontalIndicatorMu.Unlock()
	reqf(t, cached.x > tab1Rect.X, "expected cached x at tab 3, got %+v", cached)

	// Switch to tab 1 ("原始记录") inside a brand-new subtree (simulating cross-page remount).
	selected = 1
	hostKey = "subtree-b"
	tt.Frame()
	tt.Advance(500 * time.Millisecond)
	tt.Frame()
	horizontalIndicatorMu.Lock()
	settled := horizontalIndicatorCache[cacheKey]
	horizontalIndicatorMu.Unlock()
	reqf(t, settled != nil && settled.x >= tab1Rect.X-2 && settled.x <= tab1Rect.X+2 && settled.w >= tab1Rect.W-2 && settled.w <= tab1Rect.W+2,
		"expected settled bounds near tab 1 (x=%.1f w=%.1f), got %+v", tab1Rect.X, tab1Rect.W, settled)
}

func countMatchingPixels(img *image.RGBA, rect mygoui.Rect, want mygoui.Color, tol int) int {
	b := img.Bounds()
	x0 := max(b.Min.X, int(math.Floor(float64(rect.X))))
	y0 := max(b.Min.Y, int(math.Floor(float64(rect.Y))))
	x1 := min(b.Max.X, int(math.Ceil(float64(rect.X+rect.W))))
	y1 := min(b.Max.Y, int(math.Ceil(float64(rect.Y+rect.H))))
	absDiff := func(a, b uint8) int {
		if a > b {
			return int(a - b)
		}
		return int(b - a)
	}
	hits := 0
	for y := y0; y < y1; y++ {
		for x := x0; x < x1; x++ {
			c := img.RGBAAt(x, y)
			if absDiff(c.R, want.R) <= tol && absDiff(c.G, want.G) <= tol && absDiff(c.B, want.B) <= tol {
				hits++
			}
		}
	}
	return hits
}

func TestPoseTrackerPreventsInvisibleFrameAndClampsStalledLaunch(t *testing.T) {
	// 1. Frame 1 opacity floor: even with start.Fade = 1.0 (or PageEnter/StaggerEnter/ContentFade),
	// a paused/occluded frame-1 render must remain >= 85% opaque (never blank white or ~15% ghost).
	var tracker PoseTracker
	var run uint64 = 1
	instant := false
	tt := mygoui.NewTester(func(c *mygoui.Context) {
		if instant {
			c.DisableAnimations()
		}
		mygoui.Row(c).Fill().Background(mygoui.RGB(255, 255, 255)).Gap(8).Padding(8).AlignItems(mygoui.Start).Children(func() {
			b1 := mygoui.Box(c.Key(fmt.Sprintf("p:%d", run))).Label("box-0").Size(40, 40).Background(mygoui.RGB(0, 0, 0))
			tracker.PageEnter(c, b1, "page", run)
			b2 := mygoui.Box(c.Key(fmt.Sprintf("s:%d", run))).Label("box-1").Size(40, 40).Background(mygoui.RGB(0, 0, 0))
			tracker.StaggerEnter(c, b2, "row", 0, run, false)
			b3 := mygoui.Box(c.Key(fmt.Sprintf("f:%d", run))).Label("box-2").Size(40, 40).Background(mygoui.RGB(0, 0, 0))
			tracker.ContentFade(c, b3, "detail", run)
			b4 := mygoui.Box(c.Key(fmt.Sprintf("d:%d", run))).Label("box-3").Size(40, 40).Background(mygoui.RGB(0, 0, 0))
			tracker.Apply(c, b4, "direct", run, mygoui.Pose{Y: 6, Scale: 1, Fade: 1}, mygoui.Pose{Scale: 1}, 0, Smooth)
		})
	}, 240, 80)

	// Inspect pixel darkness inside each black square immediately (even before advancing time):
	// at >=85% opacity over white, RGB must be <= 45 (never 255 blank white or ~217 washed out).
	img := tt.Image()
	for i := 0; i < 4; i++ {
		r, ok := tt.Find(fmt.Sprintf("box-%d", i))
		reqf(t, ok, "missing box-%d", i)
		cx := int(r.X + r.W/2)
		cy := int(r.Y + r.H/2)
		px := img.RGBAAt(cx, cy)
		reqf(t, px.R <= 50 && px.G <= 50 && px.B <= 50,
			"box %d trapped at washed-out/invisible opacity: rect=%+v img=%+v rgb=(%d,%d,%d)", i, r, img.Bounds(), px.R, px.G, px.B)
	}
	tt.Advance(time.Second)
	req(t, !tt.FramePending(), "entrances failed to settle")

	// 2. Wall-clock clamping when frame 2 is stalled past maxPoseArmWindow:
	// pre-arm key at a past timestamp, then trigger frame 2 and verify immediate snap with 0 pending frames.
	run = 2
	tracker.armed["page:page"] = run
	tracker.armed["row:row"] = run
	tracker.armed["fade:detail"] = run
	tracker.armed["direct"] = run
	delete(tracker.launched, "page:page")
	delete(tracker.launched, "row:row")
	delete(tracker.launched, "fade:detail")
	delete(tracker.launched, "direct")
	past := tt.Now().Add(-maxPoseArmWindow - 50*time.Millisecond)
	tracker.armedAt["page:page"] = past
	tracker.armedAt["row:row"] = past
	tracker.armedAt["fade:detail"] = past
	tracker.armedAt["direct"] = past
	tt.Frame()
	req(t, !tt.FramePending(), "stalled pose entrance did not snap cleanly to rest")
	snappedImg := tt.Image()
	for i := 0; i < 4; i++ {
		px := snappedImg.RGBAAt(8+i*48+20, 8+20)
		reqf(t, px.R == 0 && px.G == 0 && px.B == 0,
			"stalled box %d did not snap to full opacity: rgb=(%d,%d,%d)", i, px.R, px.G, px.B)
	}

	// 3. DisableAnimations (c.Instant()) must not arm or leave pending frames.
	instant = true
	run = 3
	tt.Frame()
	req(t, !tt.FramePending(), "c.Instant() armed entrance frames")
	req(t, tracker.armed["page:page"] == 2, "c.Instant() mutated armed run")

	// 4. High-volume key churn (>512 keys) must not evict active keys.
	instant = false
	for i := 0; i < 600; i++ {
		k := fmt.Sprintf("stale-%d", i)
		tracker.armed[k] = 1
		tracker.launched[k] = 1
		tracker.seen[k] = 1
	}
	tracker.seen["page:page"] = tracker.tick + 1000
	tracker.tick += 1000
	run = 2
	tt.Frame()
	req(t, tracker.armed["page:page"] == 2 && tracker.launched["page:page"] == 2,
		"key churn evicted currently active key")
}

func TestUnderlineTabsProgrammaticAndInteractiveSync(t *testing.T) {
	tok := LightTokens()
	labels := []string{"记忆", "原始记录", "遗忘盒子", "图谱", "管理"}
	const tabKey = "test-prog-tabs"
	selected := 3 // Start directly on "图谱"
	hostKey := "sub-a"
	tt := mygoui.NewTester(func(c *mygoui.Context) {
		mygoui.Column(c.Key(hostKey)).Fill().Background(tok.Bg).AlignItems(mygoui.Start).Children(func() {
			UnderlineTabs(c, tok, tabKey, "项目视图", &selected, labels, nil)
		})
	}, 600, 120)

	tabRect := func(name string) mygoui.Rect {
		r, ok := tt.Find(name)
		reqf(t, ok, "missing tab %q", name)
		return r
	}
	barStrip := func(r mygoui.Rect) mygoui.Rect {
		return mygoui.Rect{X: r.X, Y: float32(ListHeaderH - 4), W: r.W, H: 4}
	}

	// Frame 1: mounted directly on "图谱" — underline must already be under "图谱", not "记忆".
	r0, r1, r3, r4 := tabRect("记忆"), tabRect("原始记录"), tabRect("图谱"), tabRect("管理")
	img := tt.Image()
	req(t, !tt.FramePending(), "initial mount should settle immediately without sliding from 0")
	reqf(t, countMatchingPixels(img, barStrip(r3), tok.Accent, 20) > 10, "missing underline under initial tab 图谱")
	reqf(t, countMatchingPixels(img, barStrip(r0), tok.Accent, 20) == 0, "unexpected underline under inactive tab 记忆")

	// Programmatic switch back to "记忆" (same subtree): snaps on Frame 1 with 0 pending frames.
	selected = 0
	tt.Frame()
	req(t, !tt.FramePending(), "programmatic tab switch should snap without getting stuck mid-animation")
	img = tt.Image()
	reqf(t, countMatchingPixels(img, barStrip(r0), tok.Accent, 20) > 10, "programmatic switch failed to place underline under 记忆")
	reqf(t, countMatchingPixels(img, barStrip(r3), tok.Accent, 20) == 0, "stale underline remained under 图谱")

	// Programmatic switch to "原始记录" across subtree remount: snaps on Frame 1 to exact width.
	selected = 1
	hostKey = "sub-b"
	tt.Frame()
	req(t, !tt.FramePending(), "remount programmatic tab switch left pending animation")
	img = tt.Image()
	reqf(t, countMatchingPixels(img, barStrip(r1), tok.Accent, 20) > 20, "remount programmatic switch missing underline under 原始记录")
	reqf(t, countMatchingPixels(img, barStrip(r0), tok.Accent, 20) == 0, "stale underline remained under 记忆 after remount")

	// Interactive click on "管理": animates smoothly and settles at exact "管理" bounds.
	req(t, tt.Click("管理") == nil, "clicking 管理 tab failed")
	req(t, selected == 4, "clicking 管理 tab did not update selection")
	req(t, tt.FramePending(), "interactive tab click did not start spring animation")
	tt.Advance(80 * time.Millisecond)
	tt.Advance(700 * time.Millisecond)
	req(t, !tt.FramePending(), "interactive tab slide did not settle")
	img = tt.Image()
	reqf(t, countMatchingPixels(img, barStrip(r4), tok.Accent, 20) > 10, "settled underline missing under 管理")
	reqf(t, countMatchingPixels(img, barStrip(r1), tok.Accent, 20) == 0, "stale underline left under 原始记录 after settling")
}

func TestSegmentedExternalChangeAcrossRemountSnapsExactBounds(t *testing.T) {
	// Reproduces 17b-dark-settings.png: mounted on "跟随系统", unmounted, externally
	// toggled to "深色" via sidebar button, then remounted in Settings -> 通用.
	tok := DarkTokens()
	labels := []string{"跟随系统", "浅色", "深色"}
	const segKey = "test-settings-appearance"
	selected := 0
	mounted := true
	tt := mygoui.NewTester(func(c *mygoui.Context) {
		mygoui.Column(c).Fill().Background(tok.Bg).Padding(Sp4).AlignItems(mygoui.Start).Children(func() {
			if mounted {
				Segmented(c, tok, segKey, "外观模式", &selected, labels, nil)
			}
		})
	}, 420, 100)

	segRect := func(name string) mygoui.Rect {
		r, ok := tt.Find(name)
		reqf(t, ok, "missing segment %q", name)
		return r
	}
	thumbProbe := func(r mygoui.Rect) mygoui.Rect {
		// Sample top 3px strip of the 24px segment pill (above centered text glyphs).
		return mygoui.Rect{X: r.X + 2, Y: r.Y - 2, W: max(4, r.W-4), H: 3}
	}

	rSys := segRect("跟随系统")
	rDark := segRect("深色")
	img := tt.Image()
	reqf(t, countMatchingPixels(img, thumbProbe(rSys), tok.SegThumb, 4) > 10, "initial thumb missing on 跟随系统")
	reqf(t, countMatchingPixels(img, thumbProbe(rDark), tok.SegThumb, 4) == 0, "unexpected initial thumb on 深色")

	// Unmount Settings, toggle appearance externally to "深色", and remount Settings.
	mounted = false
	tt.Frame()
	selected = 2
	mounted = true
	tt.Frame()

	// Must snap on Frame 1 to exact "深色" bounds (never stuck on "跟随系统" or clipping text!).
	req(t, !tt.FramePending(), "external remount segmented change should snap immediately")
	rSys = segRect("跟随系统")
	rLight := segRect("浅色")
	rDark = segRect("深色")
	img = tt.Image()
	reqf(t, countMatchingPixels(img, thumbProbe(rDark), tok.SegThumb, 4) > 10, "remounted thumb missing on 深色")
	reqf(t, countMatchingPixels(img, thumbProbe(rSys), tok.SegThumb, 4) == 0, "stale thumb stuck on 跟随系统 after external toggle")
	reqf(t, countMatchingPixels(img, thumbProbe(rLight), tok.SegThumb, 4) == 0, "unexpected thumb on 浅色")

	// Interactive click to "浅色": animates smoothly (both X and W) and settles cleanly.
	req(t, tt.Click("浅色") == nil, "clicking 浅色 segment failed")
	req(t, selected == 1, "clicking 浅色 did not update selection")
	req(t, tt.FramePending(), "interactive segment click did not animate")
	tt.Advance(700 * time.Millisecond)
	req(t, !tt.FramePending(), "interactive segment slide did not settle")
	img = tt.Image()
	reqf(t, countMatchingPixels(img, thumbProbe(rLight), tok.SegThumb, 4) > 10, "settled thumb missing on 浅色")
	reqf(t, countMatchingPixels(img, thumbProbe(rDark), tok.SegThumb, 4) == 0, "stale thumb remained on 深色")
}

func TestDropdownMenuAlignEndStaysInsidePane(t *testing.T) {
	tok := LightTokens()
	open := true
	chosen := ""
	tt := mygoui.NewTester(func(c *mygoui.Context) {
		mygoui.Row(c).Fill().Background(tok.Bg).Children(func() {
			// 360px list pane with a right-aligned trigger near the splitter edge.
			mygoui.Column(c).Width(ListPaneW).FillHeight().Padding(Sp4).Children(func() {
				mygoui.Row(c).FillWidth().AlignItems(mygoui.Center).Children(func() {
					mygoui.Spacer(c)
					btn := DropdownButton(c, tok, "sort-btn", "记忆排序", "", "按时间", false)
					DropdownMenu(c, tok, btn, "sort-menu", &open, true, []MenuItem{
						{Label: "按时间", Checked: true, OnSelect: func() { chosen = "time" }},
						{Label: "按召回次数", OnSelect: func() { chosen = "recalls" }},
					})
				})
			})
			mygoui.Box(c).Grow(1).FillHeight()
		})
	}, 900, 320)

	btnRect, ok := tt.Find("记忆排序")
	req(t, ok, "missing dropdown button")
	itemRect, ok := tt.Find("按召回次数")
	req(t, ok, "missing right-aligned dropdown menu item")
	reqf(t, itemRect.X+itemRect.W <= ListPaneW,
		"alignEnd menu overflowed right past 360px pane splitter: btn=%+v item=%+v", btnRect, itemRect)
	reqf(t, itemRect.X+itemRect.W <= btnRect.X+btnRect.W+2,
		"alignEnd menu trailing edge did not align with trigger: btn=%+v item=%+v", btnRect, itemRect)

	req(t, tt.Click("按召回次数") == nil, "clicking menu item failed")
	reqf(t, chosen == "recalls" && !open, "menu selection failed: chosen=%q open=%v", chosen, open)
}

func TestListThemeSelectedRowStaysSoftWhenWindowInactive(t *testing.T) {
	for _, dark := range []bool{false, true} {
		tok := TokensFor(dark)
		listTheme := ListTheme(tok)
		sel := 0
		var state mygoui.ListState
		items := []string{"第一条会话", "第二条会话"}
		tt := mygoui.NewTester(func(c *mygoui.Context) {
			state.Selected = &sel
			state.Label = func(n int) string { return items[n] }
			mygoui.Themed(c, listTheme).Fill().Background(tok.Bg).Children(func() {
				mygoui.List(c.Key("inactive-list"), &state, len(items), func(n int) {
					mygoui.Column(c).FillWidth().Padding(Sp3).Children(func() {
						mygoui.Text(c, items[n]).Font(FontUI).FontSize(FSFootnote).TextColor(tok.Text1)
					})
				}).Grow(1).FillWidth().Padding(Sp2).Gap(Sp1)
			})
		}, 360, 180)
		tt.SetDark(dark)
		tt.SetPreferences(mygoui.Preferences{ReduceMotion: true})
		req(t, tt.Click("第二条会话") == nil, "clicking second row failed")
		tt.Frame()
		activeImg := tt.Image()

		tt.SetWindowActive(false)
		tt.Frame()
		inactiveImg := tt.Image()

		reqf(t, bytes.Equal(activeImg.Pix, inactiveImg.Pix),
			"dark=%v: selected list row changed appearance (e.g. dark fallback gray) when window became inactive", dark)
	}
}

func req(t *testing.T, cond bool, args ...any) {
	t.Helper()
	if !cond {
		t.Fatal(args...)
	}
}

func reqf(t *testing.T, cond bool, format string, args ...any) {
	t.Helper()
	if !cond {
		t.Fatalf(format, args...)
	}
}
