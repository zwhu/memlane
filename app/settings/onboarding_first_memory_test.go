package settings

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/app/shell"
	"github.com/zwhu/memlane/internal/bootstrap"
)

type guideRouter struct {
	shell.Router
	target shell.ItemTarget
}

func (r *guideRouter) OpenItem(target shell.ItemTarget) error { r.target = target; return nil }

func TestFirstMemoryGuideContinuesAcrossOverviewAndOpensExactTargets(t *testing.T) {
	var stage atomic.Value
	stage.Store("queued")
	since := time.Now().UTC().Add(-time.Minute)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/overview/first-memory" || r.URL.Query().Get("since") != since.Format(time.RFC3339Nano) {
			http.NotFound(w, r)
			return
		}
		p := api.FirstMemoryProgress{State: stage.Load().(string), ProjectID: "p", DatasetID: "ds", UserID: "u", AgentID: "pi-1", SessionID: "sess"}
		if p.State == "ready" {
			p.DocID = "memory-1"
		}
		_ = writeJSON(w, p)
	}))
	defer server.Close()
	a := newTestHost(Config{ConfigFile: filepath.Join(t.TempDir(), "runtime.json")}, nil)
	a.initialSetup = false
	a.config.FirstInstall = &bootstrap.FirstInstallation{StoreID: "store"}
	a.config.ProjectControl = readingControlConfig(t, server.URL)
	a.config.Projects = []Project{{ID: "p", Dataset: "ds"}}
	a.firstMemory = firstMemoryGuide{since: since, store: "store", path: a.config.ConfigFile}
	router := &guideRouter{Router: a.host.Shell.Router}
	a.host.Shell.Router = router
	updates := make(chan func(), 8)
	a.dispatch = func(fn func()) { updates <- fn }
	tt := ui.NewTester(func(c *ui.Context) {
		a.ViewFirstMemoryGuide(c)
	}, 1200, 820)
	nextStartupUpdate(t, updates)()
	tt.Frame()
	require(t, tt.HasText("已采集这条会话，正在等待提炼。"), tt.Texts())
	a.initialSetup = false
	for _, state := range []struct{ phase, text string }{{"processing", "正在从这条会话中提炼记忆。"}, {"ready", "第一条记忆已生成"}} {
		stage.Store(state.phase)
		a.firstMemory.probe.next = time.Time{}
		tt.Frame()
		nextStartupUpdate(t, updates)()
		tt.Frame()
		require(t, tt.HasText(state.text), tt.Texts())
	}
	clickProjectUI(t, tt, "查看来源会话")
	if target := router.target; !target.ArchiveSession || target.ProjectID != "p" || target.DatasetID != "ds" || target.ItemID != "sess" || target.UserID != "u" || target.AgentID != "pi-1" {
		t.Fatal(target)
	}
	clickProjectUI(t, tt, "查看记忆")
	if target := router.target; target.ArchiveSession || target.SourceDocument != "memory-1" || target.ItemID != "memory-1" {
		t.Fatal(target)
	}
	a.authVersion++
	a.windowHidden = true
	tt.Frame()
	require(t, !(tt.HasText("查看来源会话") || tt.HasText("第一条记忆已生成")), "old reading identity still visible")
}

func TestFirstMemoryGuideShowsReceiptFailuresAndConnectionReadErrors(t *testing.T) {
	a := newTestHost(Config{ConfigFile: filepath.Join(t.TempDir(), "runtime.json")}, nil)
	a.initialSetup = true
	a.initialSetup = false
	a.integrations = IntegrationState{Loaded: true, GenerationLoaded: true}
	check := func(state, hint, action string) {
		t.Helper()
		gotHint, gotAction := a.firstMemoryHint(api.FirstMemoryProgress{State: state})
		requiref(t, !(gotHint != hint || gotAction != action), "%s showed %q / %q, want %q / %q", state, gotHint, gotAction, hint, action)
	}
	check("waiting_session", "正在核对 Agent 接入状态…", "")
	a.integrations.ConnectionsError = "timeout"
	check("waiting_session", "暂时无法读取 Agent 接入状态。", "重新检测")
	check("capture_failed", "这条会话采集失败，可在项目管理中查看原因。", "")
	check("publish_failed", "提炼已完成，记忆目录更新失败。", "")
	a.integrations.ConnectionsLoaded = true
	a.integrations.ConnectionsError = ""
	check("waiting_session", "接入 Agent 后即可采集项目会话。", "接入第一个 Agent")
}
