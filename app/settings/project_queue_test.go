package settings

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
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
		case "/v1/capabilities":
			json.NewEncoder(w).Encode(ControlCapabilities{ReadingContract: ReadingContract})
		case "/v1/projects/p/message-summary":
			if r.Method != http.MethodGet {
				t.Error("queue enumeration wrote data")
			}
			resp := ProjectMessageSummary{ProjectID: "p", DatasetID: "ds", Activity: []activityRow{{Outcome: "succeeded"}}}
			if missing {
				resp.Errors = map[string]string{"documents": "文档列表已变化，请重新读取"}
			} else if !completed {
				resp.PendingDocumentsCount = 1
			}
			json.NewEncoder(w).Encode(resp)
		default:
			t.Error("unexpected queue request", r.URL.Path)
			http.NotFound(w, r)
		}
	})

	a := newTestHost(Config{ServiceURL: server.URL}, nil)
	a.client.HTTP = server.client
	in := projectQueueFetchInput{client: a.client, project: AccessProject{ID: "p", Dataset: "ds"}, control: readingControlConfig(t, server.URL)}
	fetch := func() projectQueueSnapshot {
		var snap projectQueueSnapshot
		a.fetchProjectQueueSummary(context.Background(), in, &snap)
		return snap
	}
	snap := fetch()
	if snap.documentErr != nil || snap.pendingDocumentsCount != 1 {
		t.Fatalf("official pending document was lost: %+v", snap)
	}
	completed = true
	snap = fetch()
	if snap.documentErr != nil || snap.pendingDocumentsCount != 0 {
		t.Fatal("completed document kept pending", snap)
	}
	missing = true
	if snap = fetch(); snap.documentErr == nil {
		t.Fatal("missing metadata faked successful empty list")
	}
	in.control = nil
	if snap = fetch(); snap.documentErr == nil || snap.activityErr == nil {
		t.Fatal("queue did not report the unavailable control plane", snap)
	}
}

func projectQueueFixture() (*testHost, *ProjectQueueState) {
	a := settingsFixture()
	a.page = "设置"
	a.access.OpenProject = "p"
	p := a.access.Directory.Projects[0]
	q := a.projectQueue(p)
	q.BacklogLoaded = true
	q.Loaded, q.InboxPending, q.InboxFailed = true, 2, 1
	return a, q
}

func TestProjectQueueBothTypesAndCompactPermissionFeedback(t *testing.T) {
	for _, wh := range [][2]int{{1200, 820}, {1440, 900}} {
		t.Run(fmt.Sprint(wh), func(t *testing.T) {
			a, q := projectQueueFixture()
			tt := ui.NewTester(a.View, wh[0], wh[1])
			for _, label := range []string{"Agent 访问权限", "消息与采集状态", "采集队列有 1 项失败", "有 2 条原始记录等待处理", "一键重试"} {
				if !tt.HasText(label) {
					t.Fatal("missing queue distinction", label)
				}
			}
			fixtureImage(t, tt, fmt.Sprintf("project-settings-%dx%d-both", wh[0], wh[1]))
			a.access.CheckboxPending = map[string]*ProjectCheckboxPending{"p/agent": {Project: "p", Agent: "agent", Field: "access", Value: "read", Revision: 4}}
			a.access.Busy = true
			tt.Frame()
			if !tt.HasText("保存中…") || tt.HasText("重新核对") || tt.HasText("修改结果待确认") {
				t.Fatal("normal saving looks like unknown failure")
			}
			fixtureImage(t, tt, fmt.Sprintf("project-settings-%dx%d-saving", wh[0], wh[1]))
			a.access.Busy = false
			tt.Frame()
			if !tt.HasText("尚未确认保存") || !tt.HasText("重新核对") {
				t.Fatal("unknown save has no compact recovery")
			}
			link, ok := tt.Find("重新核对")
			if !ok || link.W > 120 {
				t.Fatal("recovery expanded into a full-width button")
			}
			a.access.CheckboxPending = nil
			q.InboxPending, q.InboxFailed = 0, 0
			tt.Frame()
			if !tt.HasText("自动采集已开启 · 正常") {
				t.Fatal("successful healthy collapsed row missing")
			}
			fixtureImage(t, tt, fmt.Sprintf("project-settings-%dx%d-empty", wh[0], wh[1]))
			q.Loaded = false
			q.Loading = true
			q.Next = time.Now().Add(time.Hour)
			tt.Frame()
			if tt.HasText("0 条记录") || tt.HasText("0 份文档") {
				t.Fatal("loading faked zero counts")
			}
		})
	}
}

func TestProjectQueueReconcileActivity(t *testing.T) {
	p := AccessProject{ID: "one", Name: "Project", Dataset: "ds-1"}
	const at = "2026-11-24T08:00:00Z"
	snap := projectQueueSnapshot{activity: []activityRow{
		{ID: "earlier", Run: "extract", Dataset: p.Dataset, Operation: "cognify", Created: at},
		{ID: "finished", Run: "extract", Dataset: p.Dataset, Operation: "cognify", Created: at, Outcome: "succeeded"},
		{ID: "unrelated", Run: "extract", Dataset: "ds-2", Operation: "memify", Created: "2026-11-24T09:00:00Z"},
		{ID: "global", Run: "extract", Operation: "memify", Created: "2026-11-24T10:00:00Z"},
		{ID: "ignored", Dataset: p.Dataset, Operation: "search", Created: at},
	}}
	before := append([]activityRow(nil), snap.activity...)
	rec := reconcileProjectQueueState(p, snap)
	if rec.ActivityError != "" || len(rec.Activity) != 1 || rec.Activity[0].Title != "提炼记忆" ||
		rec.Activity[0].Project != p.Name || rec.Activity[0].Record.ID != "finished" || !slices.Equal(snap.activity, before) {
		t.Fatalf("incorrect activity reconciliation: %+v", rec.Activity)
	}
}

func TestProjectQueueApplyReadErrorsAndRecovery(t *testing.T) {
	a := newTestHost(Config{}, nil)
	p := AccessProject{ID: "one", Dataset: "ds-1"}
	backlog := &BacklogJob{ProcessingFailed: 1}
	q := &ProjectQueueState{Loading: true, Backlog: backlog, BacklogLoaded: true}
	meta := projectQueueApplyMeta{baseIdentity: a.cachedBaseReadingIdentity()}
	snap := projectQueueSnapshot{v2SummaryOK: true, summaryBacklogErr: "unavailable", documentErr: fmt.Errorf("failed")}
	rec := reconcileProjectQueueState(p, snap)
	if rec.UpdateBacklog {
		t.Fatalf("partial failures made the backlog eligible for replacement: %+v", rec)
	}
	a.applyProjectQueueResult(q, p, meta, snap, rec)
	if q.Loading || !q.Loaded || q.BacklogError == "" || q.DocumentError == "" || q.Backlog != backlog || !q.BacklogLoaded {
		t.Fatal("failed read discarded an existing queue snapshot")
	}
	snap.documentErr = nil
	snap.summaryBacklogErr = ""
	a.applyProjectQueueResult(q, p, meta, snap, reconcileProjectQueueState(p, snap))
	if q.BacklogError != "" || q.DocumentError != "" || q.Backlog != nil {
		t.Fatal("successful read did not replace queue snapshots and clear errors")
	}
}

func TestProjectQueueApplyAuthorizationFences(t *testing.T) {
	p := AccessProject{ID: "one", Dataset: "ds-1"}
	q := &ProjectQueueState{Request: 7, Loading: true, Activity: []overviewEvent{{Key: "existing"}}, Documents: []Item{{ID: "private"}}}
	other := &ProjectQueueState{Documents: []Item{{ID: "other"}}}
	a := newTestHost(Config{}, nil)
	a.authVersion = 3
	a.access.Queues = map[string]*ProjectQueueState{"one/ds-1": q, "two/ds-2": other}
	snap := projectQueueSnapshot{authDenied: true, documentErr: &ControlResponseError{Status: 403, Code: "document_path_denied"}}
	rec := reconcileProjectQueueState(p, snap)
	a.applyProjectQueueResult(q, p, projectQueueApplyMeta{request: 6}, snap, rec)
	if !q.Loading || a.authVersion != 3 || len(q.Documents) != 1 {
		t.Fatal("stale request crossed the request fence")
	}
	// A current request's authorization denial must win over any stale epoch.
	a.applyProjectQueueResult(q, p, projectQueueApplyMeta{request: 7, authEpoch: 2}, snap, rec)
	if a.authVersion != 4 || q.Loading || q.Request != 8 || q.Documents != nil || q.Activity != nil ||
		q.DocumentError != "内容路径受限，无法读取" || len(other.Documents) != 1 {
		t.Fatal("authorization denial failed to withdraw only the affected dataset")
	}
}

func TestProjectInboxShowsFailureAndRetriesThroughGateway(t *testing.T) {
	a, q := projectQueueFixture()
	p := a.access.Directory.Projects[0]
	q.InboxPending, q.InboxFailed = 0, 0
	q.BacklogNext = time.Now().Add(time.Hour)
	const (
		token  = "0123456789012345678901234567890123456789"
		reason = "提炼服务连接超时"
	)
	retryCalls := make(chan struct{}, 4)
	transport := queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/capabilities":
			fmt.Fprint(w, `{"reading_contract":"catalog-cursor-v1","features":{"async_capture":true}}`)
		case "/api/projects/p":
			if r.Method != http.MethodGet {
				t.Errorf("project read used %s", r.Method)
			}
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
			if r.URL.RawQuery != "" {
				t.Error("normal retry sent unexpected query parameters")
			}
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
	if q.InboxPending != 3 || q.InboxFailed != 2 || q.LastError != reason || q.DocumentError != "" {
		t.Fatalf("queue did not load the gateway failure: pending=%d failed=%d reason=%q", q.InboxPending, q.InboxFailed, q.LastError)
	}
	tt := ui.NewTester(func(c *ui.Context) { a.projectQueueSection(c, p) }, 1200, 820)
	for _, label := range []string{"采集队列有 2 项失败", reason, "一键重试", "自动采集"} {
		if !tt.HasText(label) {
			t.Fatalf("missing %q: %v", label, tt.Texts())
		}
	}
	clickProjectUI(t, tt, "一键重试")
	if !q.InboxRetryBusy {
		t.Fatal("retry did not enter busy state")
	}
	a.RetryProjectInbox(q, p)
	drainReading(t, updates, func() bool { return !q.InboxRetryBusy })
	tt.Frame()
	if len(retryCalls) != 1 || !tt.HasText(reason) || !strings.Contains(q.InboxRetryError, "采集服务暂不可用") || !tt.HasText(q.InboxRetryError) {
		t.Fatalf("failed retry did not retain the original reason and show the retry error: %v", tt.Texts())
	}
	clickProjectUI(t, tt, "一键重试")
	if !q.InboxRetryBusy || q.InboxRetryError != "" {
		t.Fatal("another retry did not clear the previous retry error")
	}
	drainReading(t, updates, func() bool { return !q.InboxRetryBusy && !q.Loading })
	tt.Frame()
	if len(retryCalls) != 2 || q.InboxPending != 5 || q.InboxFailed != 0 || q.LastError != "" ||
		q.InboxRetryError != "" || tt.HasText(reason) || tt.HasText("一键重试") {
		t.Fatalf("successful retry did not refresh the failure row: pending=%d failed=%d texts=%v", q.InboxPending, q.InboxFailed, tt.Texts())
	}
}

func TestProjectInboxReconciliationShowsOnlyItsOwnTimeout(t *testing.T) {
	a, q := projectQueueFixture()
	p := a.access.Directory.Projects[0]
	q.ExtractionUnconfirmed = 2
	q.InboxFailed = 0
	q.BacklogNext = time.Now().Add(time.Hour)
	a.config.ProjectControl = readingControlConfig(t, "http://127.0.0.1:16529")
	a.client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/capabilities":
			fmt.Fprint(w, `{"reading_contract":"catalog-cursor-v1","features":{"async_capture":true}}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/projects/p":
			fmt.Fprint(w, `{"id":"p","dataset_id":"ds","inbox":{"extraction_unconfirmed":2,"extraction_checked":1,"extraction_checked_archived":1}}`)
		case r.Method == http.MethodPost && r.URL.Path == "/api/projects/p/reconcile-extractions" && r.URL.RawQuery == "":
			w.WriteHeader(http.StatusGatewayTimeout)
			fmt.Fprint(w, `{"error":"engine_timeout","message":"engine request timed out"}`)
		default:
			t.Errorf("unexpected reconciliation request %s %s", r.Method, r.URL)
		}
	})}
	updates := make(chan func(), 10)
	a.dispatch = func(fn func()) { updates <- fn }
	tt := ui.NewTester(func(c *ui.Context) { a.projectQueueSection(c, p) }, 1200, 820)
	clickProjectUI(t, tt, "核对提炼结果")
	drainReading(t, updates, func() bool { return !q.InboxRetryBusy && !q.Loading })
	tt.Frame()
	if q.InboxRetryError != "" || tt.HasText("最近采集失败") || tt.HasText("一键重试") ||
		!tt.HasText("读取引擎回执超时，原结果仍待核对。") || q.ExtractionChecked != 1 ||
		!tt.HasText("已核对 1 条，原文均已保存，未找到对应的提炼回执。") {
		t.Fatalf("unexpected reconciliation display %v", tt.Texts())
	}
}

func TestProjectInboxSuccessfulReconciliationRefreshesRowsWithoutErrors(t *testing.T) {
	for name, response := range map[string]string{
		"no_receipt": `{"project_id":"p","retried_count":0,"item_ids":[]}`,
		"partial":    `{"project_id":"p","retried_count":1,"item_ids":["checked"],"partial":true}`,
	} {
		t.Run(name, func(t *testing.T) {
			a, q := projectQueueFixture()
			p := a.access.Directory.Projects[0]
			q.ExtractionUnconfirmed, q.InboxFailed = 2, 0
			q.BacklogNext = time.Now().Add(time.Hour)
			a.config.ProjectControl = readingControlConfig(t, "http://127.0.0.1:16529")
			a.client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/projects/p/reconcile-extractions":
					fmt.Fprint(w, response)
				case "/api/projects/p":
					fmt.Fprint(w, `{"id":"p","dataset_id":"ds","inbox":{"extraction_unconfirmed":1,"extraction_checked":1,"extraction_checked_archived":1}}`)
				case "/v1/capabilities":
					fmt.Fprint(w, `{"reading_contract":"catalog-cursor-v1","features":{"async_capture":true}}`)
				default:
					http.NotFound(w, r)
				}
			})}
			updates := make(chan func(), 10)
			a.dispatch = func(fn func()) { updates <- fn }
			tt := ui.NewTester(func(c *ui.Context) { a.projectQueueSection(c, p) }, 1200, 820)
			clickProjectUI(t, tt, "核对提炼结果")
			drainReading(t, updates, func() bool { return !q.InboxRetryBusy && !q.Loading })
			tt.Frame()
			if q.ExtractionUnconfirmed != 1 || q.ExtractionCheckError != "" ||
				!tt.HasText("有 1 条消息缺少提炼回执") || !tt.HasText("已核对，原文已保存，未找到这条记录的提炼回执。") {
				t.Fatalf("partial update did not refresh remaining rows: %v", tt.Texts())
			}
			q.ExtractionUnconfirmed, q.ExtractionChecked, q.ExtractionCheckedArchived = 2, 2, 2
			tt.Frame()
			if !tt.HasText("有 2 条消息缺少提炼回执") || !tt.HasText("已核对 2 条，原文均已保存，未找到对应的提炼回执。") {
				t.Fatalf("checked records did not show their archived source: %v", tt.Texts())
			}
		})
	}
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
	meta := projectQueueApplyMeta{request: 1, baseIdentity: a.cachedBaseReadingIdentity()}
	snap := projectQueueSnapshot{gateway: true, inbox: &api.ProjectView{ID: p.ID, InboxPending: 2}}
	a.applyProjectQueueResult(q, p, meta, snap, reconcileProjectQueueState(p, snap))
	if q.InboxPending != 2 {
		t.Fatalf("expected InboxPending=2, got %d", q.InboxPending)
	}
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
	if !q.Loading {
		t.Fatal("RefreshVisibleStatus did not refresh the due currently-open project queue")
	}
	if until := time.Until(q.Next); until <= 0 || until > projectQueueActiveInterval+time.Second {
		t.Fatalf("LoadProjectQueue with InboxPending>0 did not use 5s interval: %v", until)
	}
	drainReading(t, updates, func() bool { return !q.Loading })
}

func TestProjectAutoCaptureSwitchWorksWithoutBacklogJob(t *testing.T) {
	a, q := projectQueueFixture()
	q.InboxPending, q.InboxFailed = 0, 0
	token := filepath.Join(t.TempDir(), "control.token")
	if err := os.WriteFile(token, []byte("private-test-control-credential-1234567890"), 0600); err != nil {
		t.Fatal(err)
	}
	var directory AccessDirectory
	payload, _ := json.Marshal(a.access.Directory)
	if err := json.Unmarshal(payload, &directory); err != nil {
		t.Fatal(err)
	}
	maintain := "maintain"
	directory.Projects[0].Overrides["agent"] = ProjectOverride{Access: &maintain}
	writes := make(chan bool, 2)
	transport := queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/v1/projects/p/auto-capture":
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
			_ = json.NewEncoder(w).Encode(p)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/projects":
			_ = json.NewEncoder(w).Encode(directory)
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
		q.BacklogNext = q.Next
	}
	deferPoll()
	tt := ui.NewTester(func(c *ui.Context) {
		a.projectQueueSection(c, a.access.Directory.Projects[0])
	}, 1200, 820)
	if !tt.HasText("自动采集已开启") {
		t.Fatal("old directory record did not default to enabled")
	}
	for _, enabled := range []bool{false, true} {
		clickProjectUI(t, tt, "自动采集")
		drainReading(t, updates, func() bool { return !q.AutoCaptureBusy && !a.access.Loading })
		if len(writes) != 1 || <-writes != enabled || q.Backlog != nil {
			t.Fatal("the project switch must write one setting and leave backlog empty")
		}
		stale := !enabled
		q.applyAutoCapture(&stale, q.AutoCaptureVersion-1)
		deferPoll()
		tt.Frame()
		label := "自动采集已关闭"
		if enabled {
			label = "自动采集已开启"
		}
		if !tt.HasText(label) || q.projectAutoCapture(a.access.Directory.Projects[0]) != enabled {
			t.Fatalf("switch did not show confirmed project setting %v", enabled)
		}
		reopened := New(a.CurrentConfig(), nil, Host{
			HTTP:       a.client.HTTP,
			Dispatcher: shell.DispatchFunc(func(fn func()) { updates <- fn }),
		})
		reopened.RefreshProjectDirectory()
		drainReading(t, updates, func() bool { return !reopened.access.Loading })
		if !reopened.access.Loaded {
			t.Fatal("reopened controller did not load the authoritative project directory")
		}
		project := reopened.access.Directory.Projects[0]
		if got := reopened.ProjectQueue(project).projectAutoCapture(project); got != enabled {
			t.Fatalf("reopened controller read automatic capture = %v, want %v", got, enabled)
		}
		if !project.PermissionsReady(reopened.access.Directory.Agents...) ||
			project.Overrides["agent"].Effective(reopened.access.Directory.Defaults).Access != "maintain" {
			t.Fatal("automatic capture changed the project's Effective manual access")
		}
	}
}

func writeRemoveTestToken(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "management.token")
	if err := os.WriteFile(path, []byte("test-management-token-value-1234567890"), 0o600); err != nil {
		t.Fatal(err)
	}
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
	a.host.Router = testRouterFunc{onOverview: func() { navigatedOverview = true }}
	a.client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/projects/p-rem":
			summaryCalls++
			if failSummary {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":"unavailable","message":"summary unavailable"}`))
				return
			}
			_, _ = w.Write([]byte(summaryBody))
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/projects/p-rem":
			if gotDS := r.URL.Query().Get("dataset_id"); gotDS != "ds-rem" {
				t.Errorf("DELETE /v1/projects/p-rem dataset_id = %q, want ds-rem", gotDS)
			}
			deleteCalls++
			if failDelete {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":"internal","message":"delete failed"}`))
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/projects":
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
		if !tt.HasText("危险操作") || !tt.HasText("移除项目") {
			t.Fatalf("missing remove project section in projectSettingsPage (dark=%v): %v", tok.Dark, tt.Texts())
		}
	}

	a.fallbackTokens = kitui.LightTokens()
	tt := ui.NewTester(render, 1200, 1200)
	tt.Frame()
	clickProjectUI(t, tt, "移除项目")
	tt.Frame()

	// 1. While summary is loading, show loading message and keep confirm disabled (clicking does not call DELETE).
	if !a.access.RemoveSummaryLoading || !tt.HasText("正在获取当前待处理任务数…") {
		t.Fatalf("expected loading state on modal open: loading=%v texts=%v", a.access.RemoveSummaryLoading, tt.Texts())
	}
	a.confirmRemoveProject()
	if deleteCalls != 0 {
		t.Fatalf("confirm must be blocked while summary is loading, got %d delete calls", deleteCalls)
	}

	// 2. When summary load fails, show error + Retry button and keep confirm disabled.
	drainReading(t, updates, func() bool { return !a.access.RemoveSummaryLoading })
	tt.Frame()
	if a.access.RemoveSummaryLoaded || a.access.RemoveSummaryError == "" || !tt.HasText("重试") {
		t.Fatalf("expected summary failure state with retry button: loaded=%v err=%q texts=%v",
			a.access.RemoveSummaryLoaded, a.access.RemoveSummaryError, tt.Texts())
	}
	a.confirmRemoveProject()
	if deleteCalls != 0 {
		t.Fatalf("confirm must be blocked when summary failed, got %d delete calls", deleteCalls)
	}

	// 3. Clicking Retry loads accurate pending/processing counts and enables confirm.
	failSummary = false
	clickProjectUI(t, tt, "重试")
	drainReading(t, updates, func() bool { return !a.access.RemoveSummaryLoading })
	tt.Frame()
	for _, want := range []string{
		"移除项目『Demo Project』？",
		"后续可在「新建项目」中选择已有数据组重新接回。",
		"待提炼 2 条：移除后将取消，不再启动提炼。",
		"正在提炼 1 条：已发出给模型的在途请求会自然结束，不会再写入当前项目目录。",
		"确认移除",
	} {
		if !tt.HasText(want) {
			t.Fatalf("remove modal missing %q; texts=%v", want, tt.Texts())
		}
	}
	if summaryCalls != 2 {
		t.Fatalf("expected 2 summary calls, got %d", summaryCalls)
	}

	// 4. Failure path keeps modal open and surfaces error.
	clickProjectUI(t, tt, "确认移除")
	drainReading(t, updates, func() bool { return !a.access.RemoveBusy })
	tt.Frame()
	if !a.access.RemoveOpen || a.access.RemoveError == "" || deleteCalls != 1 {
		t.Fatalf("failed delete should keep modal open with error: open=%v err=%q calls=%d", a.access.RemoveOpen, a.access.RemoveError, deleteCalls)
	}

	// 5. Success path closes modal, invalidates dataset, clears OpenProject, refreshes directory, and navigates overview.
	invalidated = nil
	failDelete = false
	clickProjectUI(t, tt, "确认移除")
	drainReading(t, updates, func() bool { return !a.access.RemoveBusy })
	tt.Frame()
	if a.access.RemoveOpen || a.access.RemoveTarget != nil || a.access.OpenProject != "" || len(a.access.Directory.Projects) != 0 || !navigatedOverview {
		t.Fatalf("successful delete did not reset state cleanly: open=%v target=%v openProj=%q projs=%d overview=%v",
			a.access.RemoveOpen, a.access.RemoveTarget, a.access.OpenProject, len(a.access.Directory.Projects), navigatedOverview)
	}
	if len(invalidated) == 0 || invalidated[0] != "ds-rem" {
		t.Fatalf("expected invalidateReading(ds-rem), got %v", invalidated)
	}

	// 6. Zero pending/processing shows explicit zero-task message; authoritative directory removal auto-closes modal (P2 #1).
	summaryBody = `{"id":"p-rem","dataset_id":"ds-rem","inbox_pending":0,"inbox_processing":0,"inbox":{"pending":0,"processing":0}}`
	a.ApplyAccessDirectory(AccessDirectory{Revision: 3, Projects: []AccessProject{p}})
	a.openProjectRemoveDialog(p)
	drainReading(t, updates, func() bool { return !a.access.RemoveSummaryLoading })
	tt.Frame()
	if !tt.HasText("当前无待提炼或进行中的任务。") {
		t.Fatalf("expected explicit zero-task copy: %v", tt.Texts())
	}
	a.ApplyAccessDirectory(AccessDirectory{Revision: 4, Projects: []AccessProject{{ID: "p-rem", Name: "Demo Project", Dataset: "ds-replaced"}}})
	if a.access.RemoveOpen || a.access.RemoveTarget != nil {
		t.Fatalf("modal should auto-close when authoritative directory replaces target project's dataset_id")
	}

	// 7. Protected project must NOT render the remove section.
	prot := AccessProject{ID: "ml-user-profiles", Name: "ml-user-profiles", Dataset: "prof-ds", Protected: true}
	a.access.Directory.Projects = []AccessProject{prot}
	a.access.OpenProject = prot.ID
	a.ProjectQueue(prot).Loaded = true
	a.ProjectQueue(prot).Next = time.Now().Add(time.Hour)
	ttProt := ui.NewTester(render, 1200, 1200)
	ttProt.Frame()
	if ttProt.HasText("移除项目") {
		t.Fatalf("protected project must not display 移除项目: %v", ttProt.Texts())
	}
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

	meta := projectQueueApplyMeta{request: 1, authEpoch: a.authEpoch(), baseIdentity: a.cachedBaseReadingIdentity()}
	snap := projectQueueSnapshot{
		gateway: true,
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
	}
	a.applyProjectQueueResult(q, p, meta, snap, reconcileProjectQueueState(p, snap))

	tt := ui.NewTester(func(c *ui.Context) { a.projectQueueSection(c, p) }, 1200, 820)
	tt.Frame()
	for _, want := range []string{
		"正在处理 1 条，另有 2 条等待处理",
		"记忆已生成，目录待更新",
		"记忆已保存，列表更新失败",
		"sqlite busy",
		"重试更新列表",
	} {
		if !tt.HasText(want) {
			t.Fatalf("queue UI missing %q; texts=%v", want, tt.Texts())
		}
	}

	tray := a.TrayQueueSummary()
	if !tray.HasErrorAlert || len(tray.Progress) != 1 || tray.Progress[0].Count != 4 {
		t.Fatalf("TrayQueueSummary did not reflect InboxProcessing/CatalogPublish states: %+v", tray)
	}

	// Clicking "重试更新列表" invokes RetryProjectInbox -> POST /api/projects/p-q/retry-failures.
	clickProjectUI(t, tt, "重试更新列表")
	drainReading(t, updates, func() bool { return !q.InboxRetryBusy })
	if retryCalls != 1 {
		t.Fatalf("expected 1 retry call from 重试更新列表, got %d", retryCalls)
	}

	// Processing-only state renders exact copy.
	q.InboxPending = 0
	q.InboxProcessing = 2
	q.CatalogPublishPending = 0
	q.CatalogPublishFailed = 0
	tt.Frame()
	if !tt.HasText("有 2 条原始记录正在处理") {
		t.Fatalf("processing-only copy missing: %v", tt.Texts())
	}
}

const sampleStatusTime = "2026-11-26T11:05:00.123456+00:00"

func TestCaptureStatusFormatting(t *testing.T) {
	ts, err := time.Parse(time.RFC3339Nano, sampleStatusTime)
	if err != nil {
		t.Fatal(err)
	}
	local := ts.Local().Format(eventTimeLayout)
	title, desc, tone := formatAutoCaptureStatus(false, sampleStatusTime, "user", "user_disabled")
	if title != "自动采集已关闭" || tone != "neutral" || !strings.Contains(desc, local+" · 由用户关闭") {
		t.Fatalf("%s / %s / %s", title, desc, tone)
	}
	_, desc, _ = formatAutoCaptureStatus(false, "", "", "")
	if !strings.Contains(desc, "时间未知 · 原因未记录") {
		t.Fatal(desc)
	}
	_, desc, _ = formatAutoCaptureStatus(false, sampleStatusTime, "system", "maintenance")
	if !strings.Contains(desc, "由系统暂停") {
		t.Fatal(desc)
	}
	title, desc, tone = formatAutoCaptureStatus(true, sampleStatusTime, "", "")
	if title != "自动采集已开启 · 正常" || tone != "ok" || !strings.Contains(desc, "开启于 "+local) {
		t.Fatalf("%s / %s / %s", title, desc, tone)
	}
	headline, detail, _ := formatInboxFailureUI("提炼服务连接超时", "", nil)
	if headline != "提炼服务连接超时" || !strings.Contains(detail, "时间未知") || !strings.Contains(detail, "一键重试") {
		t.Fatalf("%s / %s", headline, detail)
	}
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
		if !tt.HasText("打开提炼设置") || !tt.HasText("Codex 找不到当前提炼模型") {
			t.Fatalf("missing action in %s: %v", appearance, tt.Texts())
		}
		fixtureImage(t, tt, "missing-codex-model-"+appearance)
	}
	clickProjectUI(t, tt, "打开提炼设置")
	if a.access.SettingsSection != "记忆提炼" || a.access.OpenProject != "" || q.InboxRetryBusy || a.integrations.HandoffOpen {
		t.Fatal("expected navigation to model settings only")
	}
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
	if !tt.HasText("原文已保存在本机") || tt.HasText("ABCDEF2468") {
		t.Fatalf("unexpected failure summary: %v", tt.Texts())
	}
	clickProjectUI(t, tt, "查看技术详情")
	for _, text := range []string{"提炼尝试 ABCDEF2468 · engine_started", "bridge_request_id=0123abcd1234abcd0123abcd1234abcd", "一键重试"} {
		if !tt.HasText(text) {
			t.Fatalf("missing %q from %v", text, tt.Texts())
		}
	}
	fixtureImage(t, tt, "extraction-evidence-light")
	a.appearance = "dark"
	tt.SetDark(true)
	tt.Advance(time.Second)
	tt.Frame()
	fixtureImage(t, tt, "extraction-evidence-dark")

	headline, _, _ := formatInboxFailureUI("HTTP 503: official_extract_failed", "", nil)
	if headline != "记忆提炼失败，原因未记录" {
		t.Fatalf("legacy cause = %q", headline)
	}
}

func TestProjectQueueShowsReadableFilterAndExpandableFailure(t *testing.T) {
	a, q := projectQueueFixture()
	q.InboxPending, q.InboxFailed = 0, 1
	q.LastError = "dial tcp: connection refused"
	q.RecentFailures = []api.InboxFailure{{ID: "failure-id-1", Attempts: 2, LastError: q.LastError,
		ErrorCode: "engine_unavailable", Summary: "提炼服务暂时无法连接", LastErrorAt: sampleStatusTime}}
	const reason = "TRAE CLI 补丁路径命中 `*.key` 规则，记录保留在本机（规则命中本身不足以确认补丁包含密钥）"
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
	for _, text := range []string{"自动采集已开启 · 正常", "因采集规则未采集", reason, formatEventTimeLocal(sampleStatusTime),
		"记录未上传，无需手动重试", "提炼服务暂时无法连接", "一键重试"} {
		if !tt.HasText(text) {
			t.Fatalf("missing %q: %v", text, tt.Texts())
		}
	}
	for _, text := range []string{"failure-id-1", "engine_unavailable", "dial tcp", "certs/server.key", "-----BEGIN PRIVATE KEY-----"} {
		if tt.HasText(text) {
			t.Fatalf("exposed %q in summary", text)
		}
	}
	clickProjectUI(t, tt, "查看技术详情")
	for _, text := range []string{"failure-id-1", "尝试 2 次", "engine_unavailable", "dial tcp: connection refused"} {
		if !tt.HasText(text) {
			t.Fatalf("missing diagnostic %q", text)
		}
	}
	clickProjectUI(t, tt, "收起技术详情")
	clickProjectUI(t, tt, "查看近期记录")
	if !tt.HasText("*.pem") || !tt.HasText("时间未知") || tt.HasText("failure-id-1") {
		t.Fatalf("unexpected expanded filters: %v", tt.Texts())
	}
	q.ShowFilteredDetails = false
	a.appearance = "dark"
	tt.Frame()
	if !tt.HasText(reason) || !tt.HasText("提炼服务暂时无法连接") {
		t.Fatal("capture status is missing in dark appearance")
	}
	fixtureImage(t, tt, "capture-status-dark")
	q.InboxFailed, q.LastError = 0, ""
	tt.Frame()
	if !tt.HasText("自动采集已开启 · 正常") || !tt.HasText("因采集规则未采集") {
		t.Fatal("filtered-only project lost a status row")
	}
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
	if !tt.HasText("提炼服务暂时无法连接 · 时间未知 · 请检查服务状态") ||
		!tt.HasText("时间未知 · TRAE CLI 补丁路径命中") || tt.HasText("dial tcp") {
		t.Fatalf("unexpected monitor alerts: %v", tt.Texts())
	}
	report := a.ServiceDiagnosticText()
	for _, want := range []string{"最近检查时间：时间未知", "最近正常时间：时间未知", "*.key · 时间未知", "dial tcp"} {
		if !strings.Contains(report, want) {
			t.Fatalf("monitor diagnostic missing %q", want)
		}
	}
	if got := formatMonitorHookErrorLine(MonitorHookError{Kind: "traex", Reason: "apply_patch_key_rule"}); !strings.Contains(got, "TRAE CLI · 时间未知") || !strings.Contains(got, "*.key") {
		t.Fatal(got)
	}
	if got := captureSavedTip(AgentConnection{Capture: &AgentCaptureState{State: "healthy"}}); got != "最近采集：时间未知" {
		t.Fatal(got)
	}
	if got, _ := formatServiceLogLine("failed with Bearer [REDACTED]"); got != "时间未知 · failed with Bearer [REDACTED]" {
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
	if headline != "记忆提炼内部出错（文件句柄不足）" || strings.Contains(headline, "暂时无法连接") {
		t.Fatalf("unexpected headline: %q", headline)
	}
	if !strings.Contains(detail, "文件句柄上限") || !strings.Contains(tech, "engine_internal_error") || !strings.Contains(tech, "fd_limit_exceeded") {
		t.Fatalf("unexpected detail/tech: detail=%q tech=%q", detail, tech)
	}

	mon := &ServiceMonitorState{
		State:     "degraded",
		LastError: "HTTP 500: engine_internal_error: engine runner internal error (fd_limit_exceeded)",
	}
	alert := mon.alertText()
	if !strings.Contains(alert, "记忆提炼服务内部出错") || strings.Contains(alert, "提炼服务暂时无法连接") {
		t.Fatalf("unexpected monitor alert for HTTP 500: %q", alert)
	}
}

func TestProjectExtractionReminderDismissal(t *testing.T) {
	for _, scenario := range []string{"dismissed", "newly-arrived", "replaced"} {
		t.Run(scenario, func(t *testing.T) {
			a, q := projectQueueFixture()
			p := a.access.Directory.Projects[0]
			q.InboxFailed = 0
			q.ExtractionReminder = &api.ExtractionReminder{Fingerprint: "visible-attempts", Count: 22, Interrupted: 22, Archived: 22}
			q.BacklogNext = time.Now().Add(time.Hour)
			a.config.ProjectControl = readingControlConfig(t, "http://127.0.0.1:16529")
			a.client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/v1/capabilities":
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
			if !tt.HasText("整理记忆时与后台的连接中断了，可能是服务退出或电脑重启所致。原文已保存。") ||
				tt.HasText("核对提炼结果") || tt.HasText("一键重试") {
				t.Fatalf("unexpected reminder before dismissal: %v", tt.Texts())
			}
			clickProjectUI(t, tt, "忽略本次提醒")
			drainReading(t, updates, func() bool { return !q.InboxRetryBusy && !q.Loading })
			tt.Frame()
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
				if q.ExtractionUnconfirmed != 22 || q.hasExtractionReminder() || tt.HasText("忽略本次提醒") ||
					tt.HasText("核对提炼结果") || tt.HasText("有 22 条消息缺少提炼回执") {
					t.Fatalf("dismissed reminder returned after refresh: %v", tt.Texts())
				}
			}
		})
	}
}
