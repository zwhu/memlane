package app

import (
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"github.com/egoist/mygo/ui"
)

func TestDiskUpdateBannerRendersAndTriggersRelaunch(t *testing.T) {
	a := New(Config{
		ProjectControl: &ProjectControlConfig{URL: "http://127.0.0.1:18790"},
	}, nil)
	a.settingsController.SetInitialSetupForHost(false)

	var relaunched bool
	a.RelaunchAppFn = func() { relaunched = true }

	if a.DiskUpdatePending() {
		t.Fatal("expected DiskUpdatePending to default to false")
	}
	a.SetDiskUpdatePending(true)
	if !a.DiskUpdatePending() {
		t.Fatal("expected DiskUpdatePending to be true")
	}

	tt := ui.NewTester(func(c *ui.Context) {
		a.diskUpdateBanner(c)
	}, 1200, 120)
	tt.Frame()

	if !tt.HasText("检测到新版本已写入磁盘") {
		t.Fatalf("expected disk update headline in banner, texts=%v", tt.Texts())
	}
	if !tt.HasText("立即重启生效") {
		t.Fatalf("expected relaunch button in banner, texts=%v", tt.Texts())
	}
	if err := tt.Click("立即重启生效"); err != nil {
		t.Fatalf("failed to click relaunch button: %v", err)
	}
	if !relaunched {
		t.Fatal("clicking relaunch button did not invoke RelaunchAppFn")
	}
}

func TestAppHasPendingUserWorkAndCheckForUpdatesHook(t *testing.T) {
	a := New(Config{
		ProjectControl: &ProjectControlConfig{URL: "http://127.0.0.1:18790"},
	}, nil)
	a.settingsController.SetInitialSetupForHost(false)

	if a.HasPendingUserWork() {
		t.Fatal("expected idle app to have no pending work")
	}
	a.projectCreate.Open = true
	if !a.HasPendingUserWork() {
		t.Fatal("expected open project create dialog to count as pending work")
	}
	a.projectCreate.Open = false

	a.commonEdit.Open = true
	if !a.HasPendingUserWork() {
		t.Fatal("expected open common memory editor to count as pending work")
	}
	a.commonEdit.Open = false

	a.userProfiles.Open = true
	if !a.HasPendingUserWork() {
		t.Fatal("expected open user profile import dialog to count as pending work")
	}
	a.userProfiles.Open = false

	a.userProfiles.Draft = "unsaved profile draft"
	if !a.HasPendingUserWork() {
		t.Fatal("expected unsaved user profile draft to count as pending work")
	}
	a.userProfiles.Draft = ""

	a.userProfiles.DeleteOpen = true
	if !a.HasPendingUserWork() {
		t.Fatal("expected open user profile delete dialog to count as pending work")
	}
	a.userProfiles.DeleteOpen = false

	var hookCalled bool
	a.OnCheckForUpdatesFn = func() { hookCalled = true }
	a.CheckForUpdates()
	if !hookCalled {
		t.Fatal("expected CheckForUpdates to trigger OnCheckForUpdatesFn")
	}
}

func TestCaptureDiskUpdateBannerScreenshots(t *testing.T) {
	outDir := os.Getenv("MEMLANE_CAPTURE_UI_DIR")
	if outDir == "" {
		t.Skip("set MEMLANE_CAPTURE_UI_DIR to capture disk update banner screenshots")
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", outDir, err)
	}
	a := New(Config{
		ProjectControl: &ProjectControlConfig{URL: "http://127.0.0.1:18790"},
	}, nil)
	a.settingsController.SetInitialSetupForHost(false)
	a.SetDiskUpdatePending(true)

	for _, tc := range []struct {
		suffix string
		dark   bool
	}{
		{suffix: "light", dark: false},
		{suffix: "dark", dark: true},
	} {
		tt := ui.NewTester(a.View, 1200, 820)
		tt.SetScale(2)
		tt.SetDark(tc.dark)
		tt.SetPreferences(ui.Preferences{ReduceMotion: true})
		tt.Frame()
		tt.Frame()
		path := filepath.Join(outDir, "disk-update-banner-"+tc.suffix+".png")
		f, err := os.Create(path)
		if err != nil {
			t.Fatalf("create %s: %v", path, err)
		}
		if err := png.Encode(f, tt.Image()); err != nil {
			_ = f.Close()
			t.Fatalf("encode %s: %v", path, err)
		}
		if err := f.Close(); err != nil {
			t.Fatalf("close %s: %v", path, err)
		}

		// Also capture the local-runtime-starting banner in light/dark @2x.
		st := ui.NewTester(func(c *ui.Context) {
			applyAppearance(tc.dark)
			ui.Themed(c, homeTheme).Fill().Background(tok.Bg).Children(func() {
				renderLocalRuntimeStartingBanner(c)
			})
		}, 1200, 120)
		st.SetScale(2)
		st.SetDark(tc.dark)
		st.SetPreferences(ui.Preferences{ReduceMotion: true})
		st.Frame()
		st.Frame()
		stPath := filepath.Join(outDir, "local-runtime-starting-banner-"+tc.suffix+".png")
		sf, err := os.Create(stPath)
		if err != nil {
			t.Fatalf("create %s: %v", stPath, err)
		}
		if err := png.Encode(sf, st.Image()); err != nil {
			_ = sf.Close()
			t.Fatalf("encode %s: %v", stPath, err)
		}
		if err := sf.Close(); err != nil {
			t.Fatalf("close %s: %v", stPath, err)
		}
	}
}
