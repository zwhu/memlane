package settings

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/app/shell"
	kitui "github.com/zwhu/memlane/kit/ui"
)

func TestProjectQueueUsesOfficialPendingDocumentsAndPreservesSummaryErrors(t *testing.T) {
	var completed, missing bool
	server := newTestHTTP(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/capabilities":
			writeJSON(w, ControlCapabilities{ReadingContract: ReadingContract})
		case "/api/projects/p":
			check(t, r.Method == http.MethodGet, "queue enumeration wrote data")
			if missing {
				http.Error(w, `{"error":{"code":"internal_error","message":"文档列表已变化，请重新读取"}}`, http.StatusInternalServerError)
				return
			}
			resp := api.ProjectView{ID: "p", DatasetID: "ds"}
			if !completed {
				resp.InboxPending = 1
			}
			writeJSON(w, resp)
		default:
			t.Error("unexpected queue request", r.URL.Path)
			http.NotFound(w, r)
		}
	})

	a := newTestHost(Config{ServiceURL: server.URL}, nil)
	a.client.HTTP = server.client
	proj, ctrl := AccessProject{ID: "p", Dataset: "ds"}, readingControlConfig(t, server.URL)
	fetch := func() projectQueueFetchResult {
		var pc ProjectControlClient
		if ctrl != nil {
			pc = ProjectControlClient{Config: *ctrl, HTTP: a.client.HTTP}
		}
		return fetchProjectQueue(context.Background(), proj, a.client, pc, ctrl != nil, false)
	}
	res := fetch()
	requiref(t, !(res.err != nil || res.inbox == nil || res.inbox.InboxPending != 1), "official pending document was lost: %+v", res)
	completed = true
	res = fetch()
	require(t, !(res.err != nil || res.inbox == nil || res.inbox.InboxPending != 0), "completed document kept pending", res)
	missing = true
	if res = fetch(); res.err == nil {
		t.Fatal("missing metadata faked successful empty list")
	}
	ctrl = nil
	if res = fetch(); res.err == nil {
		t.Fatal("queue did not report the unavailable control plane", res)
	}
}

func projectQueueFixture() (*testHost, *ProjectQueueState) {
	a := settingsFixture()
	a.page = "设置"
	a.access.OpenProject = "p"
	p := a.access.Directory.Projects[0]
	q := a.projectQueue(p)
	q.Loaded, q.InboxPending, q.InboxFailed = true, 2, 1
	return a, q
}

func TestProjectQueueBothTypesAndCompactPermissionFeedback(t *testing.T) {
	for _, wh := range [][2]int{{1200, 820}, {1440, 900}} {
		t.Run(fmt.Sprint(wh), func(t *testing.T) {
			a, q := projectQueueFixture()
			tt := ui.NewTester(a.View, wh[0], wh[1])
			assertHasText(t, tt, "Agent 访问权限", "消息与采集状态", "自动采集已开启 · 存在异常", "记忆提炼有 1 项失败", "有 2 条原始记录等待处理", "一键重试")
			fixtureImage(t, tt, fmt.Sprintf("project-settings-%dx%d-both", wh[0], wh[1]))
			a.access.SavingAccess = map[string]string{"p/agent": "read"}
			a.access.Busy = true
			tt.Frame()
			require(t, tt.HasText("保存中…"), "normal saving indicator missing")
			fixtureImage(t, tt, fmt.Sprintf("project-settings-%dx%d-saving", wh[0], wh[1]))
			a.access.Busy = false
			a.access.SavingAccess = nil
			a.access.AccessErrors = map[string]string{"p/agent": "保存失败"}
			tt.Frame()
			require(t, tt.HasText("保存失败"), "inline save error missing")
			a.access.AccessErrors = nil
			q.InboxPending, q.InboxFailed = 0, 0
			tt.Frame()
			require(t, tt.HasText("自动采集已开启 · 正常"), "successful healthy collapsed row missing")
			fixtureImage(t, tt, fmt.Sprintf("project-settings-%dx%d-empty", wh[0], wh[1]))
			q.Loaded = false
			q.Loading = true
			q.Next = time.Now().Add(time.Hour)
			tt.Frame()
			require(t, !(tt.HasText("0 条记录") || tt.HasText("0 份文档")), "loading faked zero counts")
		})
	}
}

func TestProjectQueueApplyReadErrorsAndRecovery(t *testing.T) {
	a := newTestHost(Config{}, nil)
	p := AccessProject{ID: "one", Dataset: "ds-1"}
	q := &ProjectQueueState{Loading: true, InboxPending: 2}
	baseID := a.cachedBaseReadingIdentity()
	a.applyProjectQueueResult(q, p, 0, 0, 0, baseID, projectQueueFetchResult{err: fmt.Errorf("failed")})
	require(t, !(q.Loading || !q.Loaded || q.DocumentError == "" || q.InboxPending != 2), "failed read discarded an existing queue snapshot")
	a.applyProjectQueueResult(q, p, 0, 0, 0, baseID, projectQueueFetchResult{inbox: &api.ProjectView{ID: "one", DatasetID: "ds-1", CatalogVersion: "v2"}})
	require(t, !(q.DocumentError != "" || q.InboxPending != 0 || q.KnowledgeCatalogVersion != "v2"), "successful read did not replace queue snapshots and clear errors")
}

func TestProjectQueueApplyAuthorizationFences(t *testing.T) {
	p := AccessProject{ID: "one", Dataset: "ds-1"}
	q := &ProjectQueueState{Request: 7, Loading: true, Documents: []Item{{ID: "private"}}}
	other := &ProjectQueueState{Documents: []Item{{ID: "other"}}}
	a := newTestHost(Config{}, nil)
	a.authVersion = 3
	a.access.Queues = map[string]*ProjectQueueState{"one/ds-1": q, "two/ds-2": other}
	denied := projectQueueFetchResult{authDenied: true, err: &ControlResponseError{Status: 403, Code: "document_path_denied"}}
	a.applyProjectQueueResult(q, p, 6, 0, 0, "", denied)
	require(t, !(!q.Loading || a.authVersion != 3 || len(q.Documents) != 1), "stale request crossed the request fence")
	// A current request's authorization denial must win over any stale epoch.
	a.applyProjectQueueResult(q, p, 7, 2, 0, "", denied)
	require(t, !(a.authVersion != 4 || q.Loading || q.Request != 8 || q.Documents != nil || q.DocumentError != "内容路径受限，无法读取" || len(other.Documents) != 1), "authorization denial failed to withdraw only the affected dataset")
}

func TestProjectInboxShowsFailureAndRetriesThroughGateway(t *testing.T) {
	a, q := projectQueueFixture()
	p := a.access.Directory.Projects[0]
	q.InboxPending, q.InboxFailed = 0, 0
	const (
		token  = "0123456789012345678901234567890123456789"
		reason = "提炼服务连接超时"
	)
	retryCalls := make(chan struct{}, 4)
	transport := queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/capabilities":
			fmt.Fprint(w, `{"reading_contract":"catalog-cursor-v1","features":{"async_capture":true}}`)
		case "/api/projects/p":
			checkf(t, r.Method == http.MethodGet, "project read used %s", r.Method)
			if len(retryCalls) < 2 {
				fmt.Fprintf(w, `{"id":"p","dataset_id":"ds","inbox_pending":3,"inbox_failed":2,"last_error":%q}`, reason)
			} else {
				fmt.Fprint(w, `{"id":"p","dataset_id":"ds","inbox_pending":5,"inbox_failed":0,"last_error":""}`)
			}
		case "/api/projects/p/retry-failures":
			if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer "+token ||
				r.Header.Get("X-Memlane-Management") != token {
				t.Error("retry did not send the expected method and management credential")
			}
			check(t, r.URL.RawQuery == "", "normal retry sent unexpected query parameters")
			retryCalls <- struct{}{}
			if len(retryCalls) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				fmt.Fprint(w, `{"error":"engine_unavailable","message":"采集服务暂不可用"}`)
				return
			}
			fmt.Fprint(w, `{"project_id":"p","retried_count":2,"item_ids":["first","second"]}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
	a.config.ProjectControl = readingControlConfig(t, "http://127.0.0.1:16529")
	a.client.HTTP = &http.Client{Transport: transport}
	updates := make(chan func(), 10)
	a.dispatch = func(fn func()) { updates <- fn }

	a.LoadProjectQueue(q, p)
	drainReading(t, updates, func() bool { return !q.Loading })
	requiref(t, !(q.InboxPending != 3 || q.InboxFailed != 2 || q.LastError != reason || q.DocumentError != ""), "queue did not load the gateway failure: pending=%d failed=%d reason=%q", q.InboxPending, q.InboxFailed, q.LastError)
	tt := ui.NewTester(func(c *ui.Context) { a.projectQueueSection(c, p) }, 1200, 820)
	assertHasText(t, tt, "记忆提炼有 2 项失败", reason, "一键重试", "自动采集")
	clickProjectUI(t, tt, "一键重试")
	require(t, q.InboxRetryBusy, "retry did not enter busy state")
	a.RetryProjectInbox(q, p)
	drainAndFrame(t, tt, updates, func() bool { return !q.InboxRetryBusy })
	requiref(t, !(len(retryCalls) != 1 || !tt.HasText(reason) || !strings.Contains(q.InboxRetryError, "采集服务暂不可用") || !tt.HasText(q.InboxRetryError)), "failed retry did not retain the original reason and show the retry error: %v", tt.Texts())
	clickProjectUI(t, tt, "一键重试")
	require(t, !(!q.InboxRetryBusy || q.InboxRetryError != ""), "another retry did not clear the previous retry error")
	drainAndFrame(t, tt, updates, func() bool { return !q.InboxRetryBusy && !q.Loading })
	requiref(t, !(len(retryCalls) != 2 || q.InboxPending != 5 || q.InboxFailed != 0 || q.LastError != "" || q.InboxRetryError != "" || tt.HasText(reason) || tt.HasText("一键重试")), "successful retry did not refresh the failure row: pending=%d failed=%d texts=%v", q.InboxPending, q.InboxFailed, tt.Texts())
}

func TestProjectQueueActiveInboxTightensNextIntervalAndVisibleStatusRefreshesOpenProject(t *testing.T) {
	a := newTestHost(Config{}, nil)
	p := AccessProject{ID: "p-active", Name: "Active", Dataset: "ds-active"}
	a.access.Loaded = true
	a.access.Next = time.Now().Add(time.Hour)
	a.access.Directory.Projects = []AccessProject{
		{ID: "p-0", Dataset: "ds-0"},
		{ID: "p-1", Dataset: "ds-1"},
		{ID: "p-2", Dataset: "ds-2"},
		{ID: "p-3", Dataset: "ds-3"},
		p,
	}
	a.access.OpenProject = p.ID
	a.client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})}
	updates := make(chan func(), 16)
	a.dispatch = func(fn func()) { updates <- fn }

	// Idle queue gets 30s Next; transitioning 0 -> >0 in applyProjectQueueResult tightens Next to <= 5s.
	q := a.ProjectQueue(p)
	q.Loaded = true
	q.Next = time.Now().Add(30 * time.Second)
	q.Loading = true
	q.Request = 1
	a.applyProjectQueueResult(q, p, 1, 0, 0, a.cachedBaseReadingIdentity(), projectQueueFetchResult{inbox: &api.ProjectView{ID: p.ID, InboxPending: 2}})
	requiref(t, q.InboxPending == 2, "expected InboxPending=2, got %d", q.InboxPending)
	if until := time.Until(q.Next); until <= 0 || until > projectQueueActiveInterval+time.Second {
		t.Fatalf("applyProjectQueueResult did not tighten Next for pending inbox: %v", until)
	}

	// Mark the first 4 projects fresh; only the open project is due.
	for i := 0; i < 4; i++ {
		other := a.ProjectQueue(a.access.Directory.Projects[i])
		other.Loaded = true
		other.Next = time.Now().Add(time.Hour)
	}
	q.Next = time.Now().Add(-time.Second)
	a.RefreshVisibleStatus(time.Now())
	require(t, q.Loading, "RefreshVisibleStatus did not refresh the due currently-open project queue")
	if until := time.Until(q.Next); until <= 0 || until > projectQueueActiveInterval+time.Second {
		t.Fatalf("LoadProjectQueue with InboxPending>0 did not use 5s interval: %v", until)
	}
	drainReading(t, updates, func() bool { return !q.Loading })
}

func TestProjectAutoCaptureSwitchWorksWithoutBacklogJob(t *testing.T) {
	a, q := projectQueueFixture()
	q.InboxPending, q.InboxFailed = 0, 0
	token := filepath.Join(t.TempDir(), "control.token")
	requireNoErr(t, os.WriteFile(token, []byte("private-test-control-credential-1234567890"), 0600))
	var directory AccessDirectory
	payload, _ := json.Marshal(a.access.Directory)
	requireNoErr(t, json.Unmarshal(payload, &directory))
	maintain := "maintain"
	directory.Projects[0].Overrides["agent"] = ProjectOverride{Access: &maintain}
	writes := make(chan bool, 2)
	transport := queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/api/projects/p/auto-capture":
			var body struct {
				Enabled *bool `json:"enabled"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Enabled == nil {
				t.Error("missing automatic capture setting", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			p := &directory.Projects[0]
			if p.AutoCaptureVersion == 0 {
				p.AutoCaptureVersion = 1
			}
			p.AutoCapture = body.Enabled
			p.AutoCaptureVersion++
			directory.Revision++
			writes <- *body.Enabled
			_ = writeJSON(w, p)
		case r.Method == http.MethodGet && r.URL.Path == "/api/projects":
			_ = writeJSON(w, directory)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
	a.config.ProjectControl = &ProjectControlConfig{URL: coldStartTestURL, ManagementTokenFile: token}
	a.client.HTTP = &http.Client{Transport: transport}
	updates := make(chan func(), 10)
	a.dispatch = func(fn func()) { updates <- fn }
	deferPoll := func() {
		q.Next = time.Now().Add(time.Hour)
	}
	deferPoll()
	tt := ui.NewTester(func(c *ui.Context) {
		a.projectQueueSection(c, a.access.Directory.Projects[0])
	}, 1200, 820)
	require(t, tt.HasText("自动采集已开启"), "old directory record did not default to enabled")
	for _, enabled := range []bool{false, true} {
		clickProjectUI(t, tt, "自动采集")
		drainReading(t, updates, func() bool { return !q.AutoCaptureBusy && !a.access.Loading })
		require(t, !(len(writes) != 1 || <-writes != enabled), "the project switch must write one setting")
		stale := !enabled
		q.applyAutoCaptureMeta(&stale, q.AutoCaptureVersion-1, "", "", "")
		deferPoll()
		tt.Frame()
		label := "自动采集已关闭"
		if enabled {
			label = "自动采集已开启"
		}
		requiref(t, !(!tt.HasText(label) || q.projectAutoCapture(a.access.Directory.Projects[0]) != enabled), "switch did not show confirmed project setting %v", enabled)
		reopened := New(a.CurrentConfig(), nil, Host{
			HTTP:  a.client.HTTP,
			Shell: shell.Context{Dispatcher: shell.DispatchFunc(func(fn func()) { updates <- fn })},
		})
		reopened.RefreshProjectDirectory()
		drainReading(t, updates, func() bool { return !reopened.access.Loading })
		require(t, reopened.access.Loaded, "reopened controller did not load the authoritative project directory")
		project := reopened.access.Directory.Projects[0]
		if got := reopened.ProjectQueue(project).projectAutoCapture(project); got != enabled {
			t.Fatalf("reopened controller read automatic capture = %v, want %v", got, enabled)
		}
		require(t, !(!project.PermissionsReady(reopened.access.Directory.Agents...) || project.Overrides["agent"].Effective(reopened.access.Directory.Defaults).Access != "maintain"), "automatic capture changed the project's Effective manual access")
	}
}

func writeRemoveTestToken(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "management.token")
	requireNoErr(t, os.WriteFile(path, []byte("test-management-token-value-1234567890"), 0o600))
	return path
}

func TestProjectRemoveModalSemanticsPendingCountsAndSuccessFlow(t *testing.T) {
	tokenFile := writeRemoveTestToken(t)
	var deleteCalls, summaryCalls int
	failSummary := true
	failDelete := true
	summaryBody := `{"id":"p-rem","dataset_id":"ds-rem","inbox_pending":2,"inbox_processing":1,"inbox":{"pending":2,"processing":1}}`
	cfg := Config{
		ProjectControl: &ProjectControlConfig{URL: "http://127.0.0.1:1", ManagementTokenFile: tokenFile},
		Projects:       []Project{{ID: "p-rem", Name: "Demo Project", Dataset: "ds-rem"}},
	}
	a := newTestHost(cfg, nil)
	var invalidated []string
	var navigatedOverview bool
	a.host.InvalidateDataset = func(ds string) {
		invalidated = append(invalidated, ds)
		a.ClearProjectQueues(ds)
	}
	a.host.Shell.Router = testRouterFunc{onOverview: func() { navigatedOverview = true }}
	a.client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/projects/p-rem":
			summaryCalls++
			if failSummary {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":"unavailable","message":"summary unavailable"}`))
				return
			}
			_, _ = w.Write([]byte(summaryBody))
		case r.Method == http.MethodDelete && r.URL.Path == "/api/projects/p-rem":
			if gotDS := r.URL.Query().Get("dataset_id"); gotDS != "ds-rem" {
				t.Errorf("DELETE /api/projects/p-rem dataset_id = %q, want ds-rem", gotDS)
			}
			deleteCalls++
			if failDelete {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":"internal","message":"delete failed"}`))
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Path == "/api/projects":
			_, _ = w.Write([]byte(`{"revision":2,"defaults":{"access":"maintain","capture":true,"auto_process":true},"agents":[],"projects":[]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})}
	updates := make(chan func(), 32)
	a.dispatch = func(fn func()) { updates <- fn }

	p := AccessProject{ID: "p-rem", Name: "Demo Project", Dataset: "ds-rem", Status: "verified"}
	a.ApplyAccessDirectory(AccessDirectory{Revision: 1, Projects: []AccessProject{p}})
	a.access.OpenProject = p.ID
	q := a.ProjectQueue(p)
	q.Loaded = true
	q.Next = time.Now().Add(time.Hour)

	render := func(c *ui.Context) {
		a.projectSettingsPage(c)
		a.ViewDialogs(c)
	}
	// Verify light & dark token rendering.
	for _, tok := range []*kitui.Tokens{kitui.LightTokens(), kitui.DarkTokens()} {
		a.fallbackTokens = tok
		tt := ui.NewTester(render, 1200, 1200)
		tt.Frame()
		requiref(t, !(!tt.HasText("危险操作") || !tt.HasText("移除项目")), "missing remove project section in projectSettingsPage (dark=%v): %v", tok.Dark, tt.Texts())
	}

	a.fallbackTokens = kitui.LightTokens()
	tt := ui.NewTester(render, 1200, 1200)
	tt.Frame()
	clickProjectUI(t, tt, "移除项目")
	tt.Frame()

	// 1. While summary is loading, show loading message and keep confirm disabled (clicking does not call DELETE).
	requiref(t, !(!a.access.RemoveSummaryLoading || !tt.HasText("正在获取当前待处理任务数…")), "expected loading state on modal open: loading=%v texts=%v", a.access.RemoveSummaryLoading, tt.Texts())
	a.confirmRemoveProject()
	requiref(t, deleteCalls == 0, "confirm must be blocked while summary is loading, got %d delete calls", deleteCalls)

	// 2. When summary load fails, show error + Retry button and keep confirm disabled.
	drainAndFrame(t, tt, updates, func() bool { return !a.access.RemoveSummaryLoading })
	if a.access.RemoveSummaryLoaded || a.access.RemoveSummaryError == "" || !tt.HasText("重试") {
		t.Fatalf("expected summary failure state with retry button: loaded=%v err=%q texts=%v",
			a.access.RemoveSummaryLoaded, a.access.RemoveSummaryError, tt.Texts())
	}
	a.confirmRemoveProject()
	requiref(t, deleteCalls == 0, "confirm must be blocked when summary failed, got %d delete calls", deleteCalls)

	// 3. Clicking Retry loads accurate pending/processing counts and enables confirm.
	failSummary = false
	clickAndDrain(t, tt, updates, "重试", func() bool { return !a.access.RemoveSummaryLoading })
	assertHasText(t, tt, "移除项目『Demo Project』？", "待提炼 2 条：移除后将取消，不再启动提炼。", "正在提炼 1 条：已发出给模型的在途请求会自然结束，不会再写入当前项目目录。", "确认移除")
	requiref(t, summaryCalls == 2, "expected 2 summary calls, got %d", summaryCalls)

	// 4. Failure path keeps modal open and surfaces error.
	clickAndDrain(t, tt, updates, "确认移除", func() bool { return !a.access.RemoveBusy })
	requiref(t, !(!a.access.RemoveOpen || a.access.RemoveError == "" || deleteCalls != 1), "failed delete should keep modal open with error: open=%v err=%q calls=%d", a.access.RemoveOpen, a.access.RemoveError, deleteCalls)

	// 5. Success path closes modal, invalidates dataset, clears OpenProject, refreshes directory, and navigates overview.
	invalidated = nil
	failDelete = false
	clickAndDrain(t, tt, updates, "确认移除", func() bool { return !a.access.RemoveBusy })
	if a.access.RemoveOpen || a.access.RemoveTarget != nil || a.access.OpenProject != "" || len(a.access.Directory.Projects) != 0 || !navigatedOverview {
		t.Fatalf("successful delete did not reset state cleanly: open=%v target=%v openProj=%q projs=%d overview=%v",
			a.access.RemoveOpen, a.access.RemoveTarget, a.access.OpenProject, len(a.access.Directory.Projects), navigatedOverview)
	}
	requiref(t, !(len(invalidated) == 0 || invalidated[0] != "ds-rem"), "expected invalidateReading(ds-rem), got %v", invalidated)

	// 6. Zero pending/processing shows explicit zero-task message; authoritative directory removal auto-closes modal (P2 #1).
	summaryBody = `{"id":"p-rem","dataset_id":"ds-rem","inbox_pending":0,"inbox_processing":0,"inbox":{"pending":0,"processing":0}}`
	a.ApplyAccessDirectory(AccessDirectory{Revision: 3, Projects: []AccessProject{p}})
	a.openProjectRemoveDialog(p)
	drainAndFrame(t, tt, updates, func() bool { return !a.access.RemoveSummaryLoading })
	requiref(t, tt.HasText("当前无待提炼或进行中的任务。"), "expected explicit zero-task copy: %v", tt.Texts())
	a.ApplyAccessDirectory(AccessDirectory{Revision: 4, Projects: []AccessProject{{ID: "p-rem", Name: "Demo Project", Dataset: "ds-replaced"}}})
	requiref(t, !(a.access.RemoveOpen || a.access.RemoveTarget != nil), "modal should auto-close when authoritative directory replaces target project's dataset_id")

	// 7. Protected project must NOT render the remove section.
	prot := AccessProject{ID: "ml-user-profiles", Name: "ml-user-profiles", Dataset: "prof-ds", Protected: true}
	a.access.Directory.Projects = []AccessProject{prot}
	a.access.OpenProject = prot.ID
	a.ProjectQueue(prot).Loaded = true
	a.ProjectQueue(prot).Next = time.Now().Add(time.Hour)
	ttProt := ui.NewTester(render, 1200, 1200)
	ttProt.Frame()
	requiref(t, !(ttProt.HasText("移除项目")), "protected project must not display 移除项目: %v", ttProt.Texts())
}

type testRouterFunc struct {
	shell.Router
	onOverview func()
}

func (r testRouterFunc) NavigateOverview() {
	if r.onOverview != nil {
		r.onOverview()
	}
}

func TestProjectQueueUIProcessingAndCatalogPublishStates(t *testing.T) {
	tokenFile := writeRemoveTestToken(t)
	var retryCalls int
	a := newTestHost(Config{
		ProjectControl: &ProjectControlConfig{URL: "http://127.0.0.1:1", ManagementTokenFile: tokenFile},
		Projects:       []Project{{ID: "p-q", Name: "QueueProj", Dataset: "ds-q"}},
	}, nil)
	a.client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/retry-failures") {
			retryCalls++
			_, _ = w.Write([]byte(`{"project_id":"p-q","retried_count":1,"item_ids":["pub-1"]}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})}
	updates := make(chan func(), 16)
	a.dispatch = func(fn func()) { updates <- fn }

	p := AccessProject{ID: "p-q", Name: "QueueProj", Dataset: "ds-q", Status: "verified"}
	a.ApplyAccessDirectory(AccessDirectory{Revision: 1, Projects: []AccessProject{p}})
	q := a.ProjectQueue(p)
	q.Loaded = true
	q.Next = time.Now().Add(time.Hour)
	q.Loading = true
	q.Request = 1

	a.applyProjectQueueResult(q, p, 1, a.authEpoch(), 0, a.cachedBaseReadingIdentity(), projectQueueFetchResult{
		inbox: &api.ProjectView{
			ID: p.ID,
			ProjectSummary: api.ProjectSummary{
				InboxPending:    2,
				InboxProcessing: 1,
			},
			Inbox: api.InboxSummary{
				Pending:               2,
				Processing:            1,
				CatalogPublishPending: 1,
				CatalogPublishFailed:  1,
				CatalogPublishError:   "sqlite busy",
			},
		},
	})

	tt := ui.NewTester(func(c *ui.Context) { a.projectQueueSection(c, p) }, 1200, 820)
	tt.Frame()
	assertHasText(t, tt, "正在处理 1 条，另有 2 条等待处理", "记忆已生成，目录待更新", "记忆已保存，列表更新失败", "sqlite busy", "重试更新列表")

	tray := a.TrayQueueSummary()
	requiref(t, !(!tray.HasErrorAlert || len(tray.Progress) != 1 || tray.Progress[0].Count != 4), "TrayQueueSummary did not reflect InboxProcessing/CatalogPublish states: %+v", tray)

	// Clicking "重试更新列表" invokes RetryProjectInbox -> POST /api/projects/p-q/retry-failures.
	clickProjectUI(t, tt, "重试更新列表")
	drainReading(t, updates, func() bool { return !q.InboxRetryBusy })
	requiref(t, retryCalls == 1, "expected 1 retry call from 重试更新列表, got %d", retryCalls)

	// Processing-only state renders exact copy.
	q.InboxPending = 0
	q.InboxProcessing = 2
	q.CatalogPublishPending = 0
	q.CatalogPublishFailed = 0
	tt.Frame()
	requiref(t, tt.HasText("有 2 条原始记录正在处理"), "processing-only copy missing: %v", tt.Texts())
}

const sampleStatusTime = "2026-11-26T11:05:00.123456+00:00"

func TestCaptureStatusFormatting(t *testing.T) {
	ts, err := time.Parse(time.RFC3339Nano, sampleStatusTime)
	requireNoErr(t, err)
	local := ts.Local().Format(eventTimeLayout)
	title, desc, tone := formatAutoCaptureStatus(false, sampleStatusTime, "user", "user_disabled")
	requiref(t, !(title != "自动采集已关闭" || tone != "neutral" || !strings.Contains(desc, local+" · 由用户关闭")), "%s / %s / %s", title, desc, tone)
	_, desc, _ = formatAutoCaptureStatus(false, "", "", "")
	require(t, strings.Contains(desc, "时间未知 · 原因未记录"), desc)
	_, desc, _ = formatAutoCaptureStatus(false, sampleStatusTime, "system", "maintenance")
	require(t, strings.Contains(desc, "由系统暂停"), desc)
	title, desc, tone = formatAutoCaptureStatus(true, sampleStatusTime, "", "")
	requiref(t, !(title != "自动采集已开启 · 正常" || tone != "ok" || !strings.Contains(desc, "开启于 "+local)), "%s / %s / %s", title, desc, tone)
	title, _, tone = formatAutoCaptureStatusForState(true, true, false, sampleStatusTime, "", "")
	requiref(t, title == "自动采集已开启 · 存在异常" && tone == "fail", "%s / %s", title, tone)
	title, _, tone = formatAutoCaptureStatusForState(true, false, true, sampleStatusTime, "", "")
	requiref(t, title == "自动采集已开启 · 待确认" && tone == "warn", "%s / %s", title, tone)
	headline, detail, _ := formatInboxFailureUI("提炼服务连接超时", "", nil)
	requiref(t, !(headline != "提炼服务连接超时" || !strings.Contains(detail, "时间未知") || !strings.Contains(detail, "一键重试")), "%s / %s", headline, detail)
}

func TestMissingCodexModelOpensSettingsForManualChange(t *testing.T) {
	a, q := projectQueueFixture()
	q.InboxPending = 0
	q.LastError = "codex_model_unavailable"
	q.RecentFailures = []api.InboxFailure{{ErrorCode: q.LastError, LastError: q.LastError,
		Summary: "Codex 找不到当前提炼模型。原文已保存在本机", LastErrorAt: sampleStatusTime,
		NextAction: "请在「记忆提炼」设置中更换模型，启用后回到这里点「一键重试」。"}}
	p := a.access.Directory.Projects[0]
	t.Cleanup(func() { applyAppearance(false) })
	view := func(c *ui.Context) {
		applyAppearance(a.effectiveDark(c.Theme().Dark))
		ui.Themed(c, homeTheme).Fill().Background(a.tokens().Bg).Children(func() { a.projectQueueSection(c, p) })
	}
	var tt *ui.Tester
	for _, appearance := range []string{"light", "dark"} {
		a.appearance = appearance
		tt = ui.NewTester(view, 1200, 820)
		tt.SetScale(2)
		tt.SetDark(appearance == "dark")
		tt.SetPreferences(ui.Preferences{ReduceMotion: true})
		tt.Advance(time.Second)
		tt.Frame()
		requiref(t, !(!tt.HasText("打开提炼设置") || !tt.HasText("Codex 找不到当前提炼模型")), "missing action in %s: %v", appearance, tt.Texts())
		fixtureImage(t, tt, "missing-codex-model-"+appearance)
	}
	clickProjectUI(t, tt, "打开提炼设置")
	require(t, !(a.access.SettingsSection != "记忆提炼" || a.access.OpenProject != "" || q.InboxRetryBusy), "expected navigation to model settings only")
}

func TestProjectQueueShowsExtractionAttemptEvidence(t *testing.T) {
	a, q := projectQueueFixture()
	q.InboxFailed = 1
	q.LastError = "HTTP 502: codex_event_unrecognized: bridge_request_id=0123abcd1234abcd0123abcd1234abcd"
	q.RecentFailures = []api.InboxFailure{{
		ID: "flush:EXAMPLE", ExtractAttemptID: "ABCDEF2468", ExtractFailedPhase: "engine_started", Attempts: 2, LastError: q.LastError,
		LastErrorAt: sampleStatusTime, ErrorCode: "codex_event_unrecognized", Summary: "提炼时收到无法识别的宿主协议事件。原文已保存在本机",
	}}
	project := a.access.Directory.Projects[0]
	t.Cleanup(func() { applyAppearance(false) })
	tt := ui.NewTester(func(c *ui.Context) {
		applyAppearance(a.effectiveDark(c.Theme().Dark))
		ui.Themed(c, homeTheme).Fill().Background(a.tokens().Bg).Children(func() { a.projectQueueSection(c, project) })
	}, 1200, 820)
	tt.SetScale(2)
	tt.SetPreferences(ui.Preferences{ReduceMotion: true})
	requiref(t, !(!tt.HasText("原文已保存在本机") || tt.HasText("ABCDEF2468")), "unexpected failure summary: %v", tt.Texts())
	clickProjectUI(t, tt, "查看技术详情")
	assertHasText(t, tt, "提炼尝试 ABCDEF2468 · engine_started", "bridge_request_id=0123abcd1234abcd0123abcd1234abcd", "一键重试")
	fixtureImage(t, tt, "extraction-evidence-light")
	a.appearance = "dark"
	tt.SetDark(true)
	tt.Advance(time.Second)
	tt.Frame()
	fixtureImage(t, tt, "extraction-evidence-dark")

	headline, _, _ := formatInboxFailureUI("HTTP 503: official_extract_failed", "", nil)
	requiref(t, headline == "记忆提炼失败，原因未记录", "legacy cause = %q", headline)
}

func TestProjectQueueShowsReadableFilterAndExpandableFailure(t *testing.T) {
	a, q := projectQueueFixture()
	q.InboxPending, q.InboxFailed = 0, 1
	q.LastError = "dial tcp: connection refused"
	q.RecentFailures = []api.InboxFailure{{ID: "failure-id-1", Attempts: 2, LastError: q.LastError,
		ErrorCode: "engine_unavailable", Summary: "提炼服务暂时无法连接", LastErrorAt: sampleStatusTime}}
	const reason = "TRAE CLI 补丁路径命中 `*.key` 规则，记录保留在本机（规则命中本身不足以确认补丁包含密钥）"
	const normalizedReason = "TRAE CLI 补丁路径命中「*.key」规则，记录保留在本机（规则命中本身不足以确认补丁包含密钥）。"
	q.FilteredCount = 2
	q.RecentFiltered = []api.CaptureFilterEvent{
		{ID: "filter-1", Rule: "*.key", Reason: reason, NextAction: "记录未上传，无需手动重试。", OccurredAt: sampleStatusTime},
		{ID: "filter-2", Rule: "*.pem", Reason: "TRAE CLI 补丁路径命中 `*.pem` 规则"},
	}
	p := a.access.Directory.Projects[0]
	t.Cleanup(func() { applyAppearance(false) })
	tt := ui.NewTester(func(c *ui.Context) {
		applyAppearance(a.effectiveDark(c.Theme().Dark))
		ui.Themed(c, homeTheme).Fill().Background(a.tokens().Bg).Children(func() { a.projectQueueSection(c, p) })
	}, 1200, 820)
	fixtureImage(t, tt, "capture-status-light")
	assertHasText(t, tt, "自动采集已开启 · 存在异常", "因采集规则未采集", normalizedReason+"记录未写入记忆库，无需手动重试。", formatEventTimeLocal(sampleStatusTime), "提炼服务暂时无法连接", "一键重试")
	require(t, !tt.HasText("自动采集已开启 · 正常"), "alerted queue should not display healthy auto-capture title")
	require(t, !tt.HasText("`*.key`") && !tt.HasText("记录未上传"), "legacy markdown backticks or cloud-upload phrasing leaked to UI")
	for _, text := range []string{"failure-id-1", "engine_unavailable", "dial tcp", "certs/server.key", "-----BEGIN PRIVATE KEY-----"} {
		requiref(t, !(tt.HasText(text)), "exposed %q in summary", text)
	}
	clickProjectUI(t, tt, "查看技术详情")
	assertHasText(t, tt, "failure-id-1", "尝试 2 次", "engine_unavailable", "dial tcp: connection refused")
	clickProjectUI(t, tt, "收起技术详情")
	clickProjectUI(t, tt, "查看近期记录")
	requiref(t, !(!tt.HasText("*.pem") || !tt.HasText("时间未知") || tt.HasText("failure-id-1")), "unexpected expanded filters: %v", tt.Texts())
	q.ShowFilteredDetails = false
	a.appearance = "dark"
	tt.Frame()
	require(t, !(!tt.HasText(normalizedReason) || !tt.HasText("提炼服务暂时无法连接")), "capture status is missing in dark appearance")
	fixtureImage(t, tt, "capture-status-dark")
	q.InboxFailed, q.LastError = 0, ""
	tt.Frame()
	require(t, !(!tt.HasText("自动采集已开启 · 正常") || !tt.HasText("因采集规则未采集")), "filtered-only project lost a status row")
}

func TestMonitorAndHookMessagesShowUnknownTimes(t *testing.T) {
	a := settingsFixture()
	a.monitor.State = "degraded"
	a.monitor.LastError = "dial tcp: connection refused"
	a.monitor.Snapshot = &ServiceMonitorSnapshot{State: "degraded", StatusSummary: "提炼服务暂时无法连接",
		NextAction: "请检查服务状态", Summary: &MonitorBusinessSummary{FilteredCount: 1, RecentFiltered: []api.CaptureFilterEvent{
			{ID: "filtered", Rule: "*.key", Reason: "TRAE CLI 补丁路径命中 `*.key` 规则"},
		}}}
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Children(func() { a.serviceMonitorAlerts(c) })
	}, 1000, 650)
	requiref(t, !(!tt.HasText("提炼服务暂时无法连接 · 时间未知 · 请检查服务状态") || !tt.HasText("时间未知 · TRAE CLI 补丁路径命中") || tt.HasText("dial tcp")), "unexpected monitor alerts: %v", tt.Texts())
	report := a.ServiceDiagnosticText()
	for _, want := range []string{"最近检查时间：时间未知", "最近正常时间：时间未知", "*.key · 时间未知", "dial tcp"} {
		requiref(t, strings.Contains(report, want), "monitor diagnostic missing %q", want)
	}
	if got := formatMonitorHookErrorLine(MonitorHookError{Kind: "traex", Reason: "apply_patch_key_rule"}); !strings.Contains(got, "TRAE CLI · 时间未知") || !strings.Contains(got, "*.key") {
		t.Fatal(got)
	}
	if got := captureSavedTip(AgentConnection{Capture: &AgentCaptureState{State: "healthy"}}); got != "最近采集：时间未知" {
		t.Fatal(got)
	}
}

func TestEngineInternalErrorFormattingAvoidsUnavailableCopy(t *testing.T) {
	headline, detail, tech := formatInboxFailureUI(
		"extract inbox: HTTP 500: engine_internal_error: engine runner internal error (fd_limit_exceeded)",
		sampleStatusTime,
		[]api.InboxFailure{{
			ID:          "fail-500",
			Attempts:    1,
			LastError:   "extract inbox: HTTP 500: engine_internal_error: engine runner internal error (fd_limit_exceeded)",
			LastErrorAt: sampleStatusTime,
			ErrorCode:   "engine_internal_error",
			Summary:     "记忆提炼内部出错（文件句柄不足）",
			NextAction:  "请重启本地服务以刷新文件句柄上限，然后点击「一键重试」。",
		}},
	)
	requiref(t, !(headline != "记忆提炼内部出错（文件句柄不足）" || strings.Contains(headline, "暂时无法连接")), "unexpected headline: %q", headline)
	requiref(t, !(!strings.Contains(detail, "文件句柄上限") || !strings.Contains(tech, "engine_internal_error") || !strings.Contains(tech, "fd_limit_exceeded")), "unexpected detail/tech: detail=%q tech=%q", detail, tech)

	mon := &ServiceMonitorState{
		State:     "degraded",
		LastError: "HTTP 500: engine_internal_error: engine runner internal error (fd_limit_exceeded)",
	}
	alert := mon.alertText()
	requiref(t, !(!strings.Contains(alert, "记忆提炼服务内部出错") || strings.Contains(alert, "提炼服务暂时无法连接")), "unexpected monitor alert for HTTP 500: %q", alert)
}

func TestProjectExtractionReminderDismissal(t *testing.T) {
	for _, scenario := range []string{"dismissed", "newly-arrived", "replaced"} {
		t.Run(scenario, func(t *testing.T) {
			a, q := projectQueueFixture()
			p := a.access.Directory.Projects[0]
			q.InboxFailed = 0
			q.ExtractionReminder = &api.ExtractionReminder{Fingerprint: "visible-attempts", Count: 22, Interrupted: 22, Archived: 22}
			a.config.ProjectControl = readingControlConfig(t, "http://127.0.0.1:16529")
			a.client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/capabilities":
					fmt.Fprint(w, `{"reading_contract":"catalog-cursor-v1","features":{"async_capture":true}}`)
				case r.Method == http.MethodGet && r.URL.Path == "/api/projects/p":
					switch scenario {
					case "replaced":
						fmt.Fprint(w, `{"id":"p","dataset_id":"ds","inbox":{"extraction_unconfirmed":22,"extraction_reminder":{"count":22,"fingerprint":"current-attempts","interrupted":1,"archived":2}}}`)
					case "newly-arrived":
						fmt.Fprint(w, `{"id":"p","dataset_id":"ds","inbox":{"extraction_unconfirmed":23,"extraction_reminder":{"count":1,"fingerprint":"new-attempt"}}}`)
					default:
						fmt.Fprint(w, `{"id":"p","dataset_id":"ds","inbox":{"extraction_unconfirmed":22,"extraction_reminder":{}}}`)
					}
				case r.Method == http.MethodPost && r.URL.Path == "/api/projects/p/dismiss-extraction-reminder":
					var body map[string]string
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["fingerprint"] != "visible-attempts" {
						t.Errorf("unexpected dismissal payload %v: %v", body, err)
					}
					if scenario == "replaced" {
						w.WriteHeader(http.StatusConflict)
						fmt.Fprint(w, `{"error":"extraction_reminder_changed"}`)
					} else {
						w.WriteHeader(http.StatusNoContent)
					}
				default:
					t.Errorf("unexpected reminder request %s %s", r.Method, r.URL)
				}
			})}
			updates := make(chan func(), 10)
			a.dispatch = func(fn func()) { updates <- fn }
			tt := ui.NewTester(func(c *ui.Context) { a.projectQueueSection(c, p) }, 1200, 820)
			tt.Frame()
			requiref(t, !(!tt.HasText("整理记忆时与后台的连接中断了，可能是服务退出或电脑重启所致。原文已保存。") || tt.HasText("核对提炼结果") || tt.HasText("一键重试")), "unexpected reminder before dismissal: %v", tt.Texts())
			clickAndDrain(t, tt, updates, "忽略本次提醒", func() bool { return !q.InboxRetryBusy && !q.Loading })
			switch scenario {
			case "replaced":
				if q.ExtractionReminder.Fingerprint != "current-attempts" || !tt.HasText("忽略本次提醒") ||
					!tt.HasText("提醒内容已变化，请查看刷新后的提醒。") ||
					!tt.HasText("其中 1 条在整理记忆时与后台服务的连接中断，其余消息的提炼结果也暂未确认。其中 2 条原文已保存。") {
					t.Fatalf("changed reminder must remain actionable: %v", tt.Texts())
				}
			case "newly-arrived":
				if q.ExtractionReminder.Fingerprint != "new-attempt" || !tt.HasText("忽略本次提醒") ||
					!tt.HasText("有 1 条消息的提炼结果未确认") || !tt.HasText("后台没有留下可确认的提炼结果。") ||
					tt.HasText("有 22 条消息的提炼结果未确认") || q.ExtractionDismissError != "" {
					t.Fatalf("only the newly arrived reminder should remain: %v", tt.Texts())
				}
			default:
				requiref(t, !(q.hasExtractionReminder() || tt.HasText("忽略本次提醒") || tt.HasText("核对提炼结果") || tt.HasText("有 22 条消息缺少提炼回执")), "dismissed reminder returned after refresh: %v", tt.Texts())
			}
		})
	}
}

func TestProjectQueueFailureWrappedSubtitleAndTechDetailsSpacing(t *testing.T) {
	const (
		shortSummary = "提炼服务暂时无法连接"
		shortNextAct = "点击「一键重试」。"
		twoLineSum   = "等待模型提炼响应超时。原文已保存在本机"
		twoLineNext  = "请稍后点击「一键重试」；若持续超时，请检查模型响应速度或网络状态。"
		threeLineSum = "等待模型提炼响应超时，连续三次请求均未在限定时间内返回结构化结果。原文已保存在本机"
		threeLineAct = "请稍后点击「一键重试」；若持续超时，请检查模型响应速度、代理配置或当前网络状态，并在「记忆提炼」设置中确认所选模型可用。"
		techErr      = "codex_timeout · context deadline exceeded (bridge_request_id=0123abcd1234abcd0123abcd1234abcd)"
	)
	near := func(got, want, eps float32) bool {
		d := got - want
		if d < 0 {
			d = -d
		}
		return d <= eps
	}
	makeHost := func(summary, nextAct, retryErr string, expanded bool) (*testHost, *ProjectQueueState) {
		a, q := projectQueueFixture()
		q.InboxFailed = 3
		q.InboxPending = 2
		q.LastError = techErr
		q.LastErrorAt = "2026-12-07T02:44:00Z"
		q.InboxRetryError = retryErr
		q.RecentFailures = []api.InboxFailure{{
			ID:                 "flush:TIMEOUT-1",
			ExtractAttemptID:   "ATTEMPT9988",
			ExtractFailedPhase: "extract_call",
			Attempts:           3,
			LastError:          techErr,
			LastErrorAt:        "2026-12-07T02:44:00Z",
			ErrorCode:          "codex_timeout",
			Summary:            summary,
			NextAction:         nextAct,
		}}
		q.ShowFailureTech = expanded
		return a, q
	}
	renderPage := func(a *testHost, appearance string, w, h int) *ui.Tester {
		a.appearance = appearance
		tt := ui.NewTester(func(c *ui.Context) {
			applyAppearance(a.effectiveDark(c.Theme().Dark))
			ui.Themed(c, homeTheme).Fill().Background(a.tokens().Bg).Children(func() {
				a.projectSettingsPage(c)
			})
		}, w, h)
		tt.SetScale(2)
		tt.SetDark(appearance == "dark")
		tt.SetPreferences(ui.Preferences{ReduceMotion: true})
		tt.Advance(time.Second)
		tt.Frame()
		return tt
	}
	t.Cleanup(func() { applyAppearance(false) })

	// 1. Verify exact 2-line wrapped user-reported case across light/dark @2x, both collapsed and expanded.
	for _, appearance := range []string{"light", "dark"} {
		a, q := makeHost(twoLineSum, twoLineNext, "", false)
		tt := renderPage(a, appearance, 1200, 820)
		headline, detail, tech := formatInboxFailureUI(q.LastError, q.LastErrorAt, q.RecentFailures)

		autoTitle, ok := tt.Find("自动采集已开启 · 存在异常")
		require(t, ok, "missing auto-capture sibling title")
		failTitle, ok := tt.Find("记忆提炼有 3 项失败")
		require(t, ok, "missing failure title")
		failSub, ok := tt.Find(headline + " · " + detail)
		require(t, ok, "missing failure subtitle")
		pendTitle, ok := tt.Find("有 2 条原始记录等待处理")
		require(t, ok, "missing pending sibling title")
		requiref(t, failTitle.Y > autoTitle.Y+autoTitle.H, "[%s] failure row overlapped auto-capture row", appearance)
		requiref(t, failSub.Y >= failTitle.Y+failTitle.H+kitui.Sp1-0.5, "[%s] failure subtitle overlapped title", appearance)
		requiref(t, failSub.H >= 32, "[%s] expected 2-line wrapped failure subtitle, got height %.1f", appearance, failSub.H)
		collapsedGap := pendTitle.Y - (failSub.Y + failSub.H)
		requiref(t, near(collapsedGap, 2*kitui.Sp3+1, 1.0), "[%s] collapsed failure->pending gap=%.1f, want %.1f", appearance, collapsedGap, 2*kitui.Sp3+1)
		fixtureImage(t, tt, "failure-wrapped-collapsed-"+appearance)

		// Expand technical details.
		q.ShowFailureTech = true
		tt.Frame()
		fixtureImage(t, tt, "failure-wrapped-tech-"+appearance)

		failSubExp, ok := tt.Find(headline + " · " + detail)
		require(t, ok, "missing expanded failure subtitle")
		techBox, ok := tt.Find(tech)
		require(t, ok, "missing expanded technical details")
		pendExp, ok := tt.Find("有 2 条原始记录等待处理")
		require(t, ok, "missing pending sibling row after expand")

		subToTechGap := techBox.Y - (failSubExp.Y + failSubExp.H)
		requiref(t, near(subToTechGap, kitui.Sp3, 0.6), "[%s] gap between 2-line subtitle and expanded tech details = %.1f, want %.1f (Sp3, no stray divider)", appearance, subToTechGap, kitui.Sp3)
		techToPendGap := pendExp.Y - (techBox.Y + techBox.H)
		requiref(t, near(techToPendGap, 2*kitui.Sp3+1, 1.0), "[%s] gap between expanded tech details and pending sibling = %.1f, want %.1f", appearance, techToPendGap, 2*kitui.Sp3+1)

		// Verify no stray Group divider line is painted in the gap between the failure subtitle and tech details box.
		img := tt.Image()
		tok := kitui.TokensFor(appearance == "dark")
		wantFill := tok.Fill1
		gutterX := int((failSubExp.X - 24) * 2) // inside Group Fill1 background, left of status dot
		for y := int((failSubExp.Y+failSubExp.H+2)*2); y < int((techBox.Y-1)*2); y++ {
			px := img.RGBAAt(gutterX, y)
			if px.R != wantFill.R || px.G != wantFill.G || px.B != wantFill.B {
				t.Fatalf("[%s] unexpected non-Fill1 pixel (possible stray divider) at (%d,%d): got %+v want %+v", appearance, gutterX, y, px, wantFill)
			}
		}
	}

	// 2. Verify 1-line, 3-line, retry-error, and narrower viewport all preserve Sp3 spacing with zero overlap.
	var prevSubH float32
	for _, tc := range []struct {
		name     string
		summary  string
		nextAct  string
		retryErr string
		w        int
		minLines int
	}{
		{"one-line", shortSummary, shortNextAct, "", 1200, 1},
		{"two-line", twoLineSum, twoLineNext, "", 1200, 2},
		{"three-line", threeLineSum, threeLineAct, "", 1200, 3},
		{"two-line-with-retry-error", twoLineSum, twoLineNext, "采集服务暂不可用，请稍后重试。", 1200, 2},
		{"narrow-window", twoLineSum, twoLineNext, "", 760, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, q := makeHost(tc.summary, tc.nextAct, tc.retryErr, true)
			tt := renderPage(a, "light", tc.w, 820)
			headline, detail, tech := formatInboxFailureUI(q.LastError, q.LastErrorAt, q.RecentFailures)
			failSub, ok := tt.Find(headline + " · " + detail)
			require(t, ok, "missing subtitle")
			techBox, ok := tt.Find(tech)
			require(t, ok, "missing tech box")
			pendTitle, ok := tt.Find("有 2 条原始记录等待处理")
			require(t, ok, "missing pending row")

			anchorBottom := failSub.Y + failSub.H
			if tc.retryErr != "" {
				errRect, ok := tt.Find(tc.retryErr)
				require(t, ok, "missing retry error")
				requiref(t, errRect.Y >= anchorBottom+kitui.Sp1-0.5, "retry error overlapped subtitle: err=%+v sub=%+v", errRect, failSub)
				anchorBottom = errRect.Y + errRect.H
			}
			gap := techBox.Y - anchorBottom
			requiref(t, near(gap, kitui.Sp3, 0.6), "%s: gap to tech box = %.1f, want %.1f", tc.name, gap, kitui.Sp3)
			requiref(t, pendTitle.Y-(techBox.Y+techBox.H) >= 2*kitui.Sp3, "%s: pending row too close to tech box: %.1f", tc.name, pendTitle.Y-(techBox.Y+techBox.H))
			if tc.name == "three-line" {
				requiref(t, failSub.H > prevSubH+12, "expected 3-line subtitle taller than 2-line: %.1f vs %.1f", failSub.H, prevSubH)
				fixtureImage(t, tt, "failure-wrapped-3line-light")
			}
			if tc.name == "two-line" {
				prevSubH = failSub.H
			}
		})
	}
}

func TestFormatInboxFailureUISanitizesCodexModelFailed(t *testing.T) {
	headline, detail, tech := formatInboxFailureUI("codex_model_failed", "2026-12-11T15:43:37Z", []api.InboxFailure{
		{
			ID:                 "QIXUXABU6QWVBUOKZR2L5L3RCY",
			ErrorCode:          "cli_model_failed",
			Summary:            "本机 CLI 模型提炼请求失败。原文已保存在本机",
			NextAction:         "请点击「一键重试」，或在「设置 › 记忆提炼」核对所选 CLI 的登录状态与可用模型。",
			LastError:          "codex_model_failed",
			Attempts:           1,
			LastErrorAt:        "2026-12-11T15:43:37Z",
			ExtractAttemptID:   "987d5dcf-22e7-4485-82f7-549e725a5859",
			ExtractFailedPhase: "extract",
		},
	})
	requiref(t, !strings.Contains(headline, "codex_model_failed"), "headline must not expose codex_model_failed: %q", headline)
	requiref(t, !strings.Contains(detail, "codex_model_failed"), "detail must not expose codex_model_failed: %q", detail)
	requiref(t, !strings.Contains(tech, "codex_model_failed") && !strings.Contains(tech, "processing_failed"),
		"tech must not expose misleading processing_failed/codex_model_failed: %q", tech)
	requiref(t, strings.Contains(tech, "cli_model_failed"), "tech should show sanitized cli_model_failed: %q", tech)

	// Legacy fallback when RecentFailures is empty.
	h2, _, t2 := formatInboxFailureUI("codex_model_failed", "2026-12-11T15:43:37Z", nil)
	requiref(t, strings.Contains(h2, "本机 CLI") && !strings.Contains(t2, "codex_model_failed"),
		"fallback formatInboxFailureUI = (%q, %q)", h2, t2)
}

func TestFormatInboxFailureUIShowsExtractionMethod(t *testing.T) {
	_, detail, tech := formatInboxFailureUI("codex_timeout", "2026-12-12T08:08:00Z", []api.InboxFailure{
		{
			ID:                "TASK-1",
			ErrorCode:         "codex_timeout",
			Summary:           "等待模型提炼响应超时。原文已保存在本机",
			NextAction:        "请稍后点击「一键重试」。",
			LastError:         "codex_timeout",
			ExtractBridgeKind: "traex",
			ExtractModel:      "DeepSeek-V4.1-Flash",
			Attempts:          1,
			LastErrorAt:       "2026-12-12T08:08:00Z",
		},
	})
	requiref(t, strings.Contains(detail, "提炼方式：TRAE CLI · DeepSeek-V4.1-Flash"), "detail missing extraction method: %q", detail)
	requiref(t, strings.Contains(tech, "提炼方式：TRAE CLI · DeepSeek-V4.1-Flash"), "tech missing extraction method: %q", tech)
}
