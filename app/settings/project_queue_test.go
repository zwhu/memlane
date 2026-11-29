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

func TestProjectQueueActionsStayCloseToTheirText(t *testing.T) {
	for _, width := range []int{1200, 1512, 2400} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			a, _ := projectQueueFixture()
			tt := ui.NewTester(func(c *ui.Context) {
				ui.Column(c).FillWidth().MaxWidth(900).Children(func() { a.projectQueueSection(c, a.access.Directory.Projects[0]) })
			}, width, 1200)
			details, ok := tt.Find("一键重试")
			if !ok || details.X+details.W > 900 {
				t.Fatal("retry drifted outside bounded V4 container", details)
			}
			if tt.HasText("归档此异常") || tt.HasText("继续采集") {
				t.Fatal("ambiguous recovery controls remain")
			}
			fixtureImage(t, tt, fmt.Sprintf("message-status-%d", width))
		})
	}
}

func TestProjectQueueBothTypesAndCompactPermissionFeedback(t *testing.T) {
	for _, wh := range [][2]int{{1200, 820}, {1440, 900}} {
		t.Run(fmt.Sprint(wh), func(t *testing.T) {
			a, q := projectQueueFixture()
			tt := ui.NewTester(a.View, wh[0], wh[1])
			for _, label := range []string{"Agent 访问权限", "消息与采集状态", "采集队列有 1 项失败", "有 2 条原始记录等待提炼", "一键重试"} {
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
	identity, err := readingIdentity(a.client)
	if err != nil {
		t.Fatal(err)
	}
	transport := queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/capabilities":
			fmt.Fprint(w, `{"reading_contract":"catalog-cursor-v1","features":{"async_capture":true}}`)
		case "/api/reading-state":
			fmt.Fprint(w, `{"projects":[{"project_id":"p","dataset_id":"ds","unread_count":2,"state_rev":1}]}`)
		case "/api/projects/p":
			if r.Method != http.MethodGet {
				t.Errorf("project read used %s", r.Method)
			}
			if len(retryCalls) < 2 {
				fmt.Fprintf(w, `{"id":"p","dataset_id":"ds","inbox_pending":3,"inbox_failed":2,"last_error":%q}`, reason)
			} else {
				fmt.Fprint(w, `{"id":"p","dataset_id":"ds","inbox_pending":5,"inbox_failed":0,"last_error":""}`)
			}
		case "/api/projects/p/retry":
			if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer "+token ||
				r.Header.Get("X-Memlane-Management") != token || r.Header.Get("X-Memlane-Reading-Identity") != identity {
				t.Error("retry did not send the expected method and identity")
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
	if q.InboxPending != 3 || q.InboxFailed != 2 || q.LastError != reason || q.DocumentError != "" || !q.ServerUnreadKnown || q.ServerUnreadCount != 2 {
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

func TestProjectQueueGatewayUnreadPreviewAndSummaryDateNormalization(t *testing.T) {
	createdTS := "2026-11-21T12:30:00Z"
	parsed, err := time.Parse(time.RFC3339, createdTS)
	if err != nil {
		t.Fatal(err)
	}
	wantLocalDay := parsed.In(time.Local).Format("2006-01-02")

	var sawKnowledgeQuery string
	transport := queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/capabilities":
			fmt.Fprint(w, `{"reading_contract":"catalog-cursor-v1","features":{"async_capture":true}}`)
		case "/api/reading-state":
			fmt.Fprint(w, `{"projects":[{"project_id":"p","dataset_id":"ds","unread_count":12,"state_rev":7}]}`)
		case "/api/knowledge":
			sawKnowledgeQuery = r.URL.RawQuery
			_ = json.NewEncoder(w).Encode(api.KnowledgePage{
				ProjectID:      "p",
				DatasetID:      "ds",
				UnreadCount:    12,
				UnreadStateRev: 7,
				Items: []api.CatalogItem{
					{DocID: "k-1", DatasetID: "ds", Kind: "knowledge", Title: "可读标题", EffectiveDate: "2026-11-20", IsUnread: true},
					{DocumentID: "k-2", DatasetID: "ds", Kind: "direct_memory", Title: "text_0123456789abcdef0123456789abcdef", DocName: "text_0123456789abcdef0123456789abcdef", EffectiveDate: "2026-11-21", IsUnread: true},
					{DocID: "k-3", DatasetID: "ds", Kind: "knowledge", Title: "", DocName: "user_context-0123456789abcdef0123456789abcdef.txt", CreatedAt: createdTS, IsUnread: true},
					{DocID: "foreign", DatasetID: "other-ds", Kind: "knowledge", Title: "不应该出现", EffectiveDate: "2026-11-21", IsUnread: true},
				},
			})
		case "/api/projects/p":
			fmt.Fprint(w, `{"id":"p","dataset_id":"ds","catalog_version":"cv-7"}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})

	a := newTestHost(Config{ProjectControl: readingControlConfig(t, "http://127.0.0.1:16531")}, nil)
	a.client.HTTP = &http.Client{Transport: transport}
	p := AccessProject{ID: "p", Dataset: "ds"}
	in := projectQueueFetchInput{client: a.client, project: p, control: a.config.ProjectControl}
	snap := a.fetchProjectQueueSnapshot(context.Background(), in)
	rec := reconcileProjectQueueState(p, snap)

	if !strings.Contains(sawKnowledgeQuery, "unread_only=true") || !strings.Contains(sawKnowledgeQuery, "limit=10") {
		t.Fatalf("unexpected /api/knowledge query: %q", sawKnowledgeQuery)
	}
	if rec.ServerUnreadCount != 12 || rec.ServerUnreadStateRev != 7 || !rec.UnreadHasMore {
		t.Fatalf("unexpected unread summary: %+v", rec)
	}
	if len(rec.UnreadKnowledge) != 3 {
		t.Fatalf("expected 3 scoped unread preview items, got %d: %+v", len(rec.UnreadKnowledge), rec.UnreadKnowledge)
	}
	if rec.UnreadKnowledge[0].ID != "k-1" || rec.UnreadKnowledge[0].Title != "可读标题" || rec.UnreadKnowledge[0].Date != "2026-11-20" || rec.UnreadKnowledge[0].Kind != "知识" || !rec.UnreadKnowledge[0].ServerUnread {
		t.Fatalf("unexpected first unread item: %+v", rec.UnreadKnowledge[0])
	}
	if rec.UnreadKnowledge[1].ID != "k-2" || rec.UnreadKnowledge[1].Title != "记忆 · 2026-11-21" || rec.UnreadKnowledge[1].Date != "2026-11-21" {
		t.Fatalf("machine name was not replaced with date placeholder: %+v", rec.UnreadKnowledge[1])
	}
	if rec.UnreadKnowledge[2].ID != "k-3" || rec.UnreadKnowledge[2].Date != wantLocalDay || rec.UnreadKnowledge[2].Title != "记忆 · "+wantLocalDay {
		t.Fatalf("created_at fallback did not normalize to YYYY-MM-DD: %+v", rec.UnreadKnowledge[2])
	}

	summary := ProjectMessageSummary{
		ProjectID: "p",
		DatasetID: "ds",
		UnreadPreview: []UnreadPreviewItem{
			{DocID: "s-1", Title: "", EffectiveDate: "", CreatedAt: createdTS},
			{DocID: "s-2", Title: "text_0123456789abcdef0123456789abcdef", EffectiveDate: "2026-11-22"},
		},
	}
	items := summary.unreadPreviewItems("ds")
	if len(items) != 2 {
		t.Fatalf("expected 2 summary preview items, got %d", len(items))
	}
	if items[0].Date != wantLocalDay || items[0].Title != "记忆 · "+wantLocalDay {
		t.Fatalf("summary fallback leaked raw timestamp or dropped date placeholder: %+v", items[0])
	}
	if items[1].Date != "2026-11-22" || items[1].Title != "记忆 · 2026-11-22" {
		t.Fatalf("summary machine title or calendar date placeholder failed: %+v", items[1])
	}
}

func TestBacklogUIStartsOneOwnedJobThenOnlyPollsAndShowsIsolatedCounts(t *testing.T) {
	a, q := projectQueueFixture()
	token := filepath.Join(t.TempDir(), "control.token")
	os.WriteFile(token, []byte("private-test-control-credential-1234567890"), 0600)
	posts := 0
	job := &BacklogJob{Operation: "server-operation", Status: "running", Saved: 20, Remaining: 75, Total: 95, Isolated: 20}
	transport := queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer private-test-control-credential-1234567890" {
			t.Error("wrong management identity")
		}
		if r.Method == "POST" {
			posts++
			var input map[string]string
			json.NewDecoder(r.Body).Decode(&input)
			if len(input["operation_id"]) != 36 {
				t.Error("missing stable operation identity")
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"job": job})
	})
	a.config.ProjectControl = &ProjectControlConfig{URL: coldStartTestURL, ManagementTokenFile: token}
	a.client.HTTP = &http.Client{Transport: transport}
	updates := make(chan func(), 20)
	a.dispatch = func(fn func()) { updates <- fn }
	p := a.access.Directory.Projects[0]
	a.changeBacklog(q, p, false)
	drainReading(t, updates, func() bool { return !q.BacklogBusy })
	if posts != 1 || q.Backlog == nil || !q.Backlog.active() {
		t.Fatal("job not started")
	}
	for n := 0; n < 2; n++ {
		q.BacklogOperation = job.Operation
		a.refreshBacklog(q, p)
		drainReading(t, updates, func() bool { return !q.BacklogLoading })
		if q.BacklogOperation != "" {
			t.Fatal("confirmed original job left a stale start request")
		}
	}
	if posts != 1 {
		t.Fatal("polling restarted a content job")
	}
	q.Next = time.Now().Add(time.Hour)
	q.BacklogNext = time.Now().Add(time.Hour)
	q.InboxPending, q.InboxFailed = 75, 20
	tt := ui.NewTester(a.View, 1200, 820)
	for _, label := range []string{"自动采集", "有 75 条原始记录等待提炼", "采集队列有 20 项失败"} {
		if !tt.HasText(label) {
			t.Fatal("missing inbox status", label)
		}
	}
	if tt.HasText("保存一批") {
		t.Fatal("manual batch controls remain")
	}
	q.Backlog = &BacklogJob{Operation: "server-operation", Status: "completed", Saved: 95, Total: 95}
	q.InboxPending = 0
	tt.Frame()
	if tt.HasText("有 75 条原始记录等待提炼") || !tt.HasText("采集队列有 20 项失败") {
		t.Fatal("completion replaced the separate inbox failure")
	}
	q.Backlog = job
	a.page = "总览"
	if !q.Backlog.active() || posts != 1 {
		t.Fatal("leaving page cancelled or restarted background job")
	}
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
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/retry") {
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
		"正在提炼 1 条，另有 2 条等待提炼",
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

	// Clicking "重试更新列表" invokes RetryProjectInbox -> POST /api/projects/p-q/retry.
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
	if !tt.HasText("有 2 条原始记录正在提炼") {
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
