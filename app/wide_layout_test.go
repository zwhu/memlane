package app

import (
	"fmt"
	"image"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
)

func TestHeatmapUsesAvailableWidth(t *testing.T) {
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	for _, width := range []int{900, 1200, 1600} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			a := overviewFixture(t)
			a.overviewState.Snapshot.Knowledge = []Item{{Document: &Document{Created: now.Format(time.RFC3339)}}}
			tt := ui.NewTester(func(c *ui.Context) { ui.Column(c).Fill().Children(func() { a.overviewHeatmap(c, now) }) }, width, 600)
			day, ok := tt.Find("2026-11-17 · 新增 1 条记忆")
			if !ok {
				t.Fatal("last calendar cell missing")
			}
			if day.X+day.W > float32(width) {
				t.Fatal("calendar overflows")
			}
			today, ok := tt.Find("今天新增 1 条")
			if !ok || today.X <= day.X+day.W {
				t.Fatalf("V4 heatmap right summary misplaced: day=%+v today=%+v", day, today)
			}
		})
	}
}

func TestReaderInfoFollowsBodyWidth(t *testing.T) {
	for _, width := range []int{700, 1100, 1500} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			a := projectUIFixture()
			tt := ui.NewTester(func(c *ui.Context) { a.projectDetail(c, a.state()) }, width, 820)
			tt.Advance(600 * time.Millisecond)
			tt.Frame()
			info, ok := tt.Find("内容信息")
			if !ok {
				t.Fatal("information action missing")
			}
			right := sp10 + min(float32(width)-2*sp10, readerMaxW)
			if math.Abs(float64(info.X+info.W-right)) > 2 {
				t.Fatalf("information action detached from body edge: %+v expected right %v", info, right)
			}
		})
	}
}

func TestThreePaneUnifiedGeometry(t *testing.T) {
	type pageProbe struct {
		name      string
		makeApp   func(t *testing.T) *App
		listHead  string
		readerBar string
		footers   []string
	}
	pages := []pageProbe{
		{
			name: "project-knowledge",
			makeApp: func(t *testing.T) *App {
				a := projectUIFixture()
				a.Config.ClientStateFile = filepath.Join(t.TempDir(), "client.json")
				return a
			},
			listHead:  "项目列表头部",
			readerBar: "项目内容工具栏",
			footers:   []string{"侧栏状态栏", "记忆加载状态", "项目阅读栏"},
		},
		{
			name: "common-knowledge",
			makeApp: func(t *testing.T) *App {
				a := commonUIFixture()
				a.Config.ClientStateFile = filepath.Join(t.TempDir(), "client.json")
				return a
			},
			listHead:  "通用记忆列表头部",
			readerBar: "通用记忆内容工具栏",
			footers:   []string{"侧栏状态栏", "通用记忆分页栏", "通用记忆阅读栏"},
		},
		{
			name: "user-profiles",
			makeApp: func(t *testing.T) *App {
				a := profileUIFixture(t)
				a.Config.ClientStateFile = filepath.Join(t.TempDir(), "client.json")
				return a
			},
			listHead:  "用户画像来源头部",
			readerBar: "用户画像内容工具栏",
			footers:   []string{"侧栏状态栏", "用户画像来源状态", "用户画像操作栏"},
		},
	}

	for _, wh := range [][2]int{{1200, 820}, {1440, 900}} {
		t.Run(fmt.Sprintf("%dx%d", wh[0], wh[1]), func(t *testing.T) {
			var wantDividerX, wantListHeadY, wantListHeadH, wantReaderBarY float32
			for idx, pg := range pages {
				a := pg.makeApp(t)
				a.setAppearancePreference(appearanceLight)
				tt := ui.NewTester(a.View, wh[0], wh[1])
				tt.Advance(600 * time.Millisecond)
				tt.Frame()

				tb, ok := tt.Find("页面工具栏")
				if !ok || math.Abs(float64(tb.H-titlebarH)) > 1 {
					t.Fatalf("%s titlebar geometry mismatch: found=%v rect=%+v", pg.name, ok, tb)
				}
				div, ok := tt.Find("Divider")
				if !ok {
					t.Fatalf("%s missing split divider", pg.name)
				}
				lh, ok := tt.Find(pg.listHead)
				if !ok || math.Abs(float64(lh.Y-titlebarH)) > 1 || math.Abs(float64(lh.H-listHeaderH)) > 1 {
					t.Fatalf("%s list header geometry mismatch: found=%v rect=%+v", pg.name, ok, lh)
				}
				rb, ok := tt.Find(pg.readerBar)
				if !ok {
					t.Fatalf("%s missing reader meta bar %q", pg.name, pg.readerBar)
				}
				if math.Abs(float64(rb.Y-(titlebarH+sp6))) > 2 {
					t.Fatalf("%s reader meta bar top mismatch: got %v want ~%v", pg.name, rb.Y, titlebarH+sp6)
				}
				for _, fl := range pg.footers {
					fr, ok := tt.Find(fl)
					if !ok {
						t.Fatalf("%s missing footer %q", pg.name, fl)
					}
					if math.Abs(float64(fr.H-appFooterHeight)) > 1 || math.Abs(float64(fr.Y+fr.H-float32(wh[1]))) > 1 {
						t.Fatalf("%s footer %q misaligned: %+v", pg.name, fl, fr)
					}
				}
				if idx == 0 {
					wantDividerX = div.X
					wantListHeadY = lh.Y
					wantListHeadH = lh.H
					wantReaderBarY = rb.Y
				} else {
					if math.Abs(float64(div.X-wantDividerX)) > 1 {
						t.Fatalf("%s split divider X=%v != baseline %v", pg.name, div.X, wantDividerX)
					}
					if math.Abs(float64(lh.Y-wantListHeadY)) > 1 || math.Abs(float64(lh.H-wantListHeadH)) > 1 {
						t.Fatalf("%s list header %+v != baseline Y=%v H=%v", pg.name, lh, wantListHeadY, wantListHeadH)
					}
					if math.Abs(float64(rb.Y-wantReaderBarY)) > 2 {
						t.Fatalf("%s reader meta bar Y=%v != baseline %v", pg.name, rb.Y, wantReaderBarY)
					}
				}
				if wh[0] == 1200 && wh[1] == 820 {
					fixtureImage(t, tt, pg.name+"-light")
					a.setAppearancePreference(appearanceDark)
					tt.Advance(600 * time.Millisecond)
					tt.Frame()
					fixtureImage(t, tt, pg.name+"-dark")
				}
			}

			// Verify inline common editor header matches the 36px list header height too.
			ca := commonUIFixture()
			ca.Config.ClientStateFile = filepath.Join(t.TempDir(), "client.json")
			ca.beginCommonDraft(nil)
			tt := ui.NewTester(ca.View, wh[0], wh[1])
			tt.Advance(600 * time.Millisecond)
			tt.Frame()
			ed, ok := tt.Find("通用记忆编辑工具栏")
			if !ok || math.Abs(float64(ed.Y-titlebarH)) > 1 || math.Abs(float64(ed.H-listHeaderH)) > 1 {
				t.Fatalf("common editor header geometry mismatch: found=%v rect=%+v", ok, ed)
			}
			ef, ok := tt.Find("通用记忆编辑栏")
			if !ok || math.Abs(float64(ef.H-appFooterHeight)) > 1 || math.Abs(float64(ef.Y+ef.H-float32(wh[1]))) > 1 {
				t.Fatalf("common editor footer misaligned: found=%v rect=%+v", ok, ef)
			}

			// Verify project raw-records three-pane aligns identically as well.
			ra := projectUIFixture()
			ra.Config.ClientStateFile = filepath.Join(t.TempDir(), "client.json")
			ra.kind = "原始记录"
			rs := ra.state()
			rs.Loaded = true
			ri := Item{ID: "s1", Dataset: "ds", Kind: "会话", Title: "Raw session", Date: "2026-11-13T10:00:00Z", Session: &Session{ID: "s1", Dataset: "ds"}}
			rs.Items = []Item{ri}
			rs.Selected = &ri
			rtt := ui.NewTester(ra.View, wh[0], wh[1])
			rtt.Advance(600 * time.Millisecond)
			rtt.Frame()
			rdiv, ok := rtt.Find("Divider")
			if !ok || math.Abs(float64(rdiv.X-wantDividerX)) > 1 {
				t.Fatalf("project raw-records divider mismatch: found=%v rect=%+v wantX=%v", ok, rdiv, wantDividerX)
			}
			rlh, ok := rtt.Find("项目列表头部")
			if !ok || math.Abs(float64(rlh.Y-wantListHeadY)) > 1 || math.Abs(float64(rlh.H-wantListHeadH)) > 1 {
				t.Fatalf("project raw-records header mismatch: found=%v rect=%+v", ok, rlh)
			}
			rrb, ok := rtt.Find("项目内容工具栏")
			if !ok || math.Abs(float64(rrb.Y-wantReaderBarY)) > 2 {
				t.Fatalf("project raw-records reader meta bar mismatch: found=%v rect=%+v wantY=%v", ok, rrb, wantReaderBarY)
			}
		})
	}
}

func sameActionPixels(a, b image.Image, r ui.Rect) bool {
	for y := int(r.Y); y < int(r.Y+r.H); y++ {
		for x := int(r.X); x < int(r.X+r.W); x++ {
			ar, ag, ab, aa := a.At(x, y).RGBA()
			br, bg, bb, ba := b.At(x, y).RGBA()
			if ar != br || ag != bg || ab != bb || aa != ba {
				return false
			}
		}
	}
	return true
}

func TestInlineCopyHoverFocusGeometryAndClipboard(t *testing.T) {
	const raw = "/synthetic/project/path"
	disabled := false
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Padding(20).Children(func() {
			row := ui.Row(c).MinWidth(0).AlignItems(ui.Center).Gap(4)
			row.Children(func() {
				homeText(c, raw, homePath).SingleLine().MinWidth(0)
				hoverCopyAction(c, row, "复制项目路径", func() { c.WriteClipboard(raw) }).Disabled(disabled)
			})
		})
	}, 600, 100)
	text, _ := tt.Find(raw)
	button, ok := tt.Find("复制项目路径")
	if !ok || button.W != 24 || button.H != 24 || button.X-text.X-text.W > 5 {
		t.Fatalf("copy is not a small inline action: text=%v copy=%v", text, button)
	}
	hidden := tt.Image()
	tt.Move(text.X+2, text.Y+2)
	tt.Frame()
	if sameActionPixels(hidden, tt.Image(), button) {
		t.Fatal("hover did not reveal the copy icon")
	}
	if after, _ := tt.Find(raw); text != after {
		t.Fatal("hover moved text")
	}
	if err := tt.Click("复制项目路径"); err != nil || tt.Clipboard() != raw {
		t.Fatalf("copy changed the original value: %v", err)
	}
	// A fresh tester gives keyboard focus without pointer hover.
	tt = ui.NewTester(func(c *ui.Context) {
		copyableText(c, "短显示", raw, "复制字段", homeMeta, func() { c.WriteClipboard(raw) })
	}, 300, 80)
	button, _ = tt.Find("复制字段")
	hidden = tt.Image()
	tt.Key(0, ui.KeyTab)
	tt.Frame()
	if !tt.Focused("复制字段") || sameActionPixels(hidden, tt.Image(), button) {
		t.Fatal("keyboard focus did not reveal the copy action")
	}
	tt.Key(0, ui.KeyEnter)
	if tt.Clipboard() != raw {
		t.Fatal("keyboard copied the shortened display instead of raw value")
	}
}

func TestRefreshIconKeepsLabelKeyboardAndDisabledState(t *testing.T) {
	count, disabled := 0, false
	tt := ui.NewTester(func(c *ui.Context) {
		refreshAction(c, "刷新待处理文档", func() { count++ }).Disabled(disabled)
	}, 160, 80)
	r, ok := tt.Find("刷新待处理文档")
	if !ok || r.W != 24 || r.H != 24 {
		t.Fatal("refresh icon or accessible label missing", r)
	}
	tt.Key(0, ui.KeyTab)
	tt.Key(0, ui.KeyEnter)
	if count != 1 {
		t.Fatal("refresh lost keyboard activation")
	}
	disabled = true
	tt.Frame()
	tt.Click("刷新待处理文档")
	if count != 1 {
		t.Fatal("disabled refresh ran")
	}
}

func TestRefreshIconLoadingKeepsGeometryAndDisablesClicks(t *testing.T) {
	count, loading := 0, true
	tt := ui.NewTester(func(c *ui.Context) {
		refreshActionLoading(c, "重新检测", loading, func() { count++ })
	}, 160, 80)
	r, ok := tt.Find("重新检测")
	if !ok || r.W != 24 || r.H != 24 {
		t.Fatal("loading refresh icon or accessible label missing", r)
	}
	tt.Click("重新检测")
	if count != 0 {
		t.Fatal("loading refresh triggered callback")
	}
	loading = false
	tt.Frame()
	tt.Click("重新检测")
	if count != 1 {
		t.Fatal("idle refresh did not trigger callback")
	}
}

func TestNavigationEntriesShowPointerCursor(t *testing.T) {
	a := settingsFixture()
	tt := ui.NewTester(a.View, 1200, 820)
	for _, label := range []string{"总览", "通用记忆", "设置", "新建项目", "搜索记忆与原始记录"} {
		r, ok := tt.Find(label)
		if !ok {
			t.Fatal("missing navigation entry", label)
		}
		tt.Move(r.X+r.W/2, r.Y+r.H/2)
		if tt.Cursor() != ui.CursorPointer {
			t.Fatalf("%s has cursor %v instead of pointer", label, tt.Cursor())
		}
	}
}

func TestOfficialFooterBaselinesAndSplitKeepDraft(t *testing.T) {
	for _, size := range [][2]int{{1200, 820}, {1440, 900}} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			a := commonUIFixture()
			a.beginCommonDraft(nil)
			a.commonEdit.Draft.Title = "保留这个草稿"
			tt := ui.NewTester(a.View, size[0], size[1])
			assertFooters := func() {
				var baseline float32
				for n, label := range []string{"侧栏状态栏", "通用记忆分页栏", "通用记忆编辑栏"} {
					r, ok := tt.Find(label)
					if !ok {
						t.Fatal("missing footer", label)
					}
					if n == 0 {
						baseline = r.Y
					}
					// Visual V4: no floating workspace panel, so content footers share
					// the sidebar footer's baseline and the window's bottom edge.
					wantBottom := float32(size[1])
					wantY := baseline
					if math.Abs(float64(r.Y-wantY)) > 1 || r.H != 48 || r.Y+r.H != wantBottom {
						t.Fatalf("misaligned footer %s: %+v baseline=%v", label, r, baseline)
					}
				}
			}
			assertFooters()
			cancel, _ := tt.Find("放弃草稿")
			back, _ := tt.Find("返回阅读")
			save, _ := tt.Find("保存")
			for _, r := range []ui.Rect{back, save} {
				if math.Abs(float64((cancel.Y+cancel.H/2)-(r.Y+r.H/2))) > 1 {
					t.Fatal("footer actions not centered together", cancel, r)
				}
			}
			divider, ok := tt.Find("Divider")
			if !ok {
				t.Fatal("official split missing")
			}
			tt.ClickAt(divider.X+divider.W/2, divider.Y+divider.H/2)
			tt.Key(0, ui.KeyRight)
			if a.layout.CommonListWidth <= 300 || a.commonEdit.Draft.Title != "保留这个草稿" {
				t.Fatal("resizing lost draft or split did not move")
			}
			assertFooters()
			fixtureImage(t, tt, fmt.Sprintf("official-%dx%d-editor-aligned", size[0], size[1]))
			clickProjectUI(t, tt, "放弃草稿")
			if !tt.HasText("放弃未保存的草稿？") {
				t.Fatal("official alert missing")
			}
			tt.Key(0, ui.KeyEscape)
			if a.commonPage.Discard || a.commonEdit.Draft.Title != "保留这个草稿" {
				t.Fatal("escape discarded draft")
			}
		})
	}
}

func TestOfficialListAndSidebarKeyboard(t *testing.T) {
	a := commonUIFixture()
	tt := ui.NewTester(a.View, 1200, 820)
	clickProjectUI(t, tt, a.state().Items[0].Title)
	tt.Key(0, ui.KeyDown)
	if a.state().Selected == nil || a.state().Selected.ID != a.state().Items[1].ID {
		t.Fatal("official list keyboard selection lost")
	}
	clickProjectUI(t, tt, "总览")
	tt.Key(0, ui.KeyDown)
	if a.page != "通用知识" {
		t.Fatal("official sidebar keyboard did not navigate")
	}
}

func TestDirectoryDropFillsDraftOnlyAndCannotChangeLinkedProject(t *testing.T) {
	a := settingsFixture()
	dir := t.TempDir()
	file := filepath.Join(dir, "file.txt")
	os.WriteFile(file, []byte("fixture"), 0600)
	a.projectCreate = projectCreateState{Open: true}
	a.acceptProjectFolderDrop([]string{file})
	if a.projectCreate.Folder != "" {
		t.Fatal("file accepted as directory")
	}
	a.acceptProjectFolderDrop([]string{dir, dir})
	if a.projectCreate.Folder != "" {
		t.Fatal("multiple directories accepted")
	}
	a.acceptProjectFolderDrop([]string{dir})
	if a.projectCreate.Folder != dir || a.projectCreate.Submitted {
		t.Fatal("directory drop submitted or failed to fill draft")
	}
	a.projectCreate.TargetProject = "p"
	a.projectCreate.Folder = "fixed"
	a.acceptProjectFolderDrop([]string{dir})
	if a.projectCreate.Folder != "fixed" {
		t.Fatal("drop mutated linked project")
	}
}

func TestTextButtonKeepsKeyboardActivationAndDisabledState(t *testing.T) {
	clicks, disabled := 0, false
	tt := ui.NewTester(func(c *ui.Context) {
		textButton(c, "查看项目", func() { clicks++ }).Disabled(disabled)
	}, 300, 100)
	tt.Key(0, ui.KeyTab)
	if !tt.Focused("查看项目") {
		t.Fatal("text action is not keyboard focusable")
	}
	tt.Key(0, ui.KeyEnter)
	tt.Key(0, ui.KeySpace)
	if clicks != 2 {
		t.Fatal("keyboard activation was lost", clicks)
	}
	disabled = true
	tt.Frame()
	tt.Key(0, ui.KeyEnter)
	tt.Click("查看项目")
	if clicks != 2 {
		t.Fatal("disabled text action ran", clicks)
	}
}
