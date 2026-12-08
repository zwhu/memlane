package app

import (
	"image/png"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/settings"
)

func TestProjectNoticeBannerAboveTabsAcrossReadingAndGraph(t *testing.T) {
	mkApp := func() *App {
		a := projectUIFixture()
		a.Config.ConfigFile = "/synthetic/runtime.json"
		a.Config.ProjectControl = &ProjectControlConfig{URL: "http://127.0.0.1:18777"}
		a.syncSettingsTransport()
		a.monitor.ControlChecked = true
		a.monitor.ControlReachable = true
		a.monitor.State = "degraded"
		a.monitor.EngineStatus = "响应异常"
		a.monitor.LastError = "engine_timeout: engine request timed out"
		a.monitor.Snapshot = &ServiceMonitorSnapshot{
			GatewayOK:     settings.BoolPtr(true),
			EngineOK:      settings.BoolPtr(false),
			EnginePhase:   "degraded",
			State:         "degraded",
			LastError:     "engine_timeout: engine request timed out",
			StatusSummary: "提炼服务连接超时",
			Inbox:         &settings.MonitorInboxSummary{Pending: 3, Processing: 1},
		}
		return a
	}

	a := mkApp()
	a.page = "知识"
	a.kind = "知识"
	tt := ui.NewTester(a.View, 1200, 820)
	tt.Frame()

	readBanner, ok := tt.Find("原因：提炼服务连接超时")
	requiref(t, ok, "missing notice banner on reading page, got %v", tt.Texts())
	readTab, ok := tt.Find("图谱")
	requiref(t, ok, "missing 图谱 tab on reading page, got %v", tt.Texts())
	if !(readBanner.Y < readTab.Y) {
		t.Fatalf("reading page banner Y=%.1f must be above tabs Y=%.1f", readBanner.Y, readTab.Y)
	}

	a.page = "图谱"
	a.graphController.Mode = "实体关系"
	a.graphController.AssetsChecked = true
	tt.Frame()

	graphBanner, ok := tt.Find("原因：提炼服务连接超时")
	requiref(t, ok, "missing notice banner on graph page, got %v", tt.Texts())
	graphTab, ok := tt.Find("图谱")
	requiref(t, ok, "missing 图谱 tab on graph page, got %v", tt.Texts())
	if !(graphBanner.Y < graphTab.Y) {
		t.Fatalf("graph page banner Y=%.1f must be above tabs Y=%.1f", graphBanner.Y, graphTab.Y)
	}
	if math.Abs(float64(readBanner.Y-graphBanner.Y)) > 0.5 {
		t.Errorf("banner Y shifted between reading (%.1f) and graph (%.1f)", readBanner.Y, graphBanner.Y)
	}
	if math.Abs(float64(readTab.Y-graphTab.Y)) > 0.5 {
		t.Errorf("tabs Y shifted between reading (%.1f) and graph (%.1f)", readTab.Y, graphTab.Y)
	}
}

func TestSidebarNavigationAndProjectAlignment(t *testing.T) {
	a := projectUIFixture()
	a.page = "知识"
	tt := ui.NewTester(a.View, 1200, 820)
	tt.Frame()

	// 1. All sidebar text labels (Memlane brand, top nav items, and project rows) must share the exact 40px text axis.
	brandText, ok := tt.Find("Memlane")
	requiref(t, ok, "missing Memlane brand text")
	overviewText, ok := tt.Find("总览")
	requiref(t, ok, "missing 总览 nav text")
	commonText, ok := tt.Find("通用记忆")
	requiref(t, ok, "missing 通用记忆 nav text")
	profileText, ok := tt.Find("用户画像")
	requiref(t, ok, "missing 用户画像 nav text")
	projText1, ok := tt.Find("meml…hetic")
	requiref(t, ok, "missing first project label text, got %v", tt.Texts())
	projText2, ok := tt.Find("meml…other")
	requiref(t, ok, "missing second project label text, got %v", tt.Texts())

	for name, r := range map[string]ui.Rect{
		"总览":         overviewText,
		"通用记忆":       commonText,
		"用户画像":       profileText,
		"meml…hetic": projText1,
		"meml…other": projText2,
	} {
		if math.Abs(float64(r.X-brandText.X)) > 0.5 {
			t.Errorf("sidebar text %q X=%.1f does not align with Memlane X=%.1f", name, r.X, brandText.X)
		}
	}

	// 2. Project row containers and bottom 设置 button share identical outer X and width,
	// 项目 header aligns to the 16px icon axis, and icon-to-label gap stays compact (sp2=8px).
	projContainer, ok := tt.Find("memlane · synthetic")
	requiref(t, ok, "missing project row container")
	settingsContainer, ok := tt.Find("设置")
	requiref(t, ok, "missing 设置 button container")
	if math.Abs(float64(projContainer.X-settingsContainer.X)) > 0.5 || math.Abs(float64(projContainer.W-settingsContainer.W)) > 0.5 {
		t.Errorf("project row container (X=%.1f, W=%.1f) does not match 设置 (X=%.1f, W=%.1f)",
			projContainer.X, projContainer.W, settingsContainer.X, settingsContainer.W)
	}
	projHeader, ok := tt.Find("项目")
	requiref(t, ok, "missing 项目 section header")
	wantIconAxis := projContainer.X + sp2
	if math.Abs(float64(projHeader.X-wantIconAxis)) > 0.5 {
		t.Errorf("项目 section header X=%.1f, want icon axis %.1f", projHeader.X, wantIconAxis)
	}
	wantTextAxis := wantIconAxis + 16 + sp2
	if math.Abs(float64(overviewText.X-wantTextAxis)) > 0.5 {
		t.Errorf("sidebar text axis X=%.1f, want compact %.1f (icon axis %.1f + 16 + gap %.1f)",
			overviewText.X, wantTextAxis, wantIconAxis, sp2)
	}

	// 3. Rendered @2x pixels: sidebar icons must be vertically centered with their CJK labels
	// and keep a tight visual gap without double-inset shrinkage.
	a.SetAppearancePreferenceForTest(false)
	tt2 := ui.NewTester(a.View, 1200, 820)
	tt2.SetScale(2)
	tt2.SetDark(false)
	tt2.SetPreferences(ui.Preferences{ReduceMotion: true})
	tt2.Frame()
	img := tt2.Image()
	measureInk := func(x1, x2, y1, y2 float32) (minX, maxX, minY, maxY float64, count int) {
		bg := img.At(int(196*2), int(((y1+y2)/2)*2))
		br, bgc, bb, _ := bg.RGBA()
		minX, minY = 1e9, 1e9
		maxX, maxY = -1, -1
		for py := int(y1 * 2); py < int(y2*2); py++ {
			for px := int(x1 * 2); px < int(x2*2); px++ {
				r, g, bl, _ := img.At(px, py).RGBA()
				dr := int(r>>8) - int(br>>8)
				dg := int(g>>8) - int(bgc>>8)
				db := int(bl>>8) - int(bb>>8)
				if dr < 0 {
					dr = -dr
				}
				if dg < 0 {
					dg = -dg
				}
				if db < 0 {
					db = -db
				}
				if dr+dg+db > 35 {
					fx, fy := float64(px)/2.0, float64(py)/2.0
					if fx < minX {
						minX = fx
					}
					if fx > maxX {
						maxX = fx
					}
					if fy < minY {
						minY = fy
					}
					if fy > maxY {
						maxY = fy
					}
					count++
				}
			}
		}
		return
	}
	for _, label := range []string{"总览", "通用记忆", "用户画像"} {
		tr, ok := tt2.Find(label)
		requiref(t, ok, "missing %q in @2x frame", label)
		rowTop, rowBottom := tr.Y-8, tr.Y+tr.H+8
		_, ix2, iy1, iy2, ic := measureInk(wantIconAxis-2, wantIconAxis+18, rowTop, rowBottom)
		tx1, _, ty1, ty2, tc := measureInk(wantTextAxis-2, wantTextAxis+80, rowTop, rowBottom)
		requiref(t, ic > 0 && tc > 0, "%q rendered empty icon(%d) or text(%d)", label, ic, tc)
		icoMidY := (iy1 + iy2) / 2
		txtMidY := (ty1 + ty2) / 2
		if math.Abs(icoMidY-txtMidY) > 0.5 {
			t.Errorf("%q icon midY=%.2f not vertically centered with text midY=%.2f (diff=%.2f)", label, icoMidY, txtMidY, icoMidY-txtMidY)
		}
		if visGap := tx1 - ix2; visGap > 12.5 || visGap < 6.0 {
			t.Errorf("%q visual icon-to-text gap=%.2fpt out of compact range [6.0, 12.5]", label, visGap)
		}
	}
}

// TestCaptureGlobalUIFixScreenshots renders targeted @2x light/dark screenshots
// for global UI fixes (banner consistency across tabs, sidebar alignment, and
// soft fallback doc icon in list + reading header) when MEMLANE_CAPTURE_UI_DIR is set.
func TestCaptureGlobalUIFixScreenshots(t *testing.T) {
	outDir := os.Getenv("MEMLANE_CAPTURE_UI_DIR")
	if outDir == "" {
		t.Skip("set MEMLANE_CAPTURE_UI_DIR to capture global UI fix screenshots")
	}
	requireNoErr(t, os.MkdirAll(outDir, 0o755))

	save := func(name string, a *App, dark bool) {
		t.Helper()
		a.SetAppearancePreferenceForTest(dark)
		tt := ui.NewTester(a.View, 1200, 820)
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
		requireNoErr(t, f.Close())
	}

	for _, dark := range []bool{false, true} {
		// 1. Project reading with fallback unrecorded-agent doc icon in both list & detail header.
		pr := projectUIFixture()
		pr.page = "知识"
		pr.state().Items[0].SourceAgent = ""
		pr.state().Items[0].SourceAgentKind = ""
		pr.state().Items[0].Source = ""
		pr.state().Items[0].Document.Metadata = map[string]any{"category": "rule"}
		if pr.state().Selected != nil {
			*pr.state().Selected = pr.state().Items[0]
		}
		pr.state().Items = append(pr.state().Items,
			Item{
				ID: "k-unrecorded", Dataset: "ds", Kind: "知识",
				Title:      "未记录来源 Agent 时使用柔和中性文档图标",
				Date:       "2026-11-26T10:12:00Z",
				BodyLoaded: true,
				Body:       "当历史记忆没有记录来源 Agent 时，列表与详情顶栏回退的文档图标应使用柔和中性灰。",
				Document:   &Document{ID: "k-unrecorded", Dataset: "ds", Name: "未记录来源图标", Created: "2026-11-26T10:12:00Z", Metadata: map[string]any{"category": "decision"}},
			},
			Item{
				ID: "k-codex", Dataset: "ds", Kind: "知识",
				Title:           "已记录 Codex 来源时保留品牌图标与元数据对齐",
				Date:            "2026-11-25T09:30:00Z",
				SourceAgent:     "e2e-codex-agent",
				SourceAgentKind: "codex",
				BodyLoaded:      true,
				Body:            "品牌图标保持原有色彩与清晰度。",
				Document:        &Document{ID: "k-codex", Dataset: "ds", Name: "品牌图标对照", Created: "2026-11-25T09:30:00Z", Metadata: map[string]any{"category": "code_change"}},
			},
		)
		save("global-fallback-doc-icon", pr, dark)

		// 2. Notice banner position on 记忆 vs 图谱 (both must place banner above tabs at identical Y).
		bannerApp := projectUIFixture()
		bannerApp.Config.ConfigFile = "/synthetic/runtime.json"
		bannerApp.Config.ProjectControl = &ProjectControlConfig{URL: "http://127.0.0.1:18777"}
		bannerApp.syncSettingsTransport()
		bannerApp.monitor.ControlChecked = true
		bannerApp.monitor.ControlReachable = true
		bannerApp.monitor.State = "degraded"
		bannerApp.monitor.EngineStatus = "响应异常"
		bannerApp.monitor.LastError = "engine_timeout: engine request timed out"
		bannerApp.monitor.Snapshot = &ServiceMonitorSnapshot{
			GatewayOK:     settings.BoolPtr(true),
			EngineOK:      settings.BoolPtr(false),
			EnginePhase:   "degraded",
			State:         "degraded",
			LastError:     "engine_timeout: engine request timed out",
			StatusSummary: "提炼服务连接超时",
			Inbox:         &settings.MonitorInboxSummary{Pending: 3, Processing: 1},
		}
		bannerApp.page = "知识"
		bannerApp.kind = "知识"
		save("global-banner-reading", bannerApp, dark)
		bannerApp.page = "图谱"
		bannerApp.graphController.Mode = "实体关系"
		bannerApp.graphController.AssetsChecked = true
		save("global-banner-graph", bannerApp, dark)
	}
}
