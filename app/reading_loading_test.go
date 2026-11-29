package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/shell"
)

func TestPolicyRevisionWithdrawsCommonBodyWithoutClaimingDenial(t *testing.T) {
	a := New(Config{ServiceURL: "http://127.0.0.1:60000"}, nil)
	a.syncReadingIdentity()
	a.commonEdit = commonEditorState{Open: true, Submitted: true, SaveVerified: true,
		Existing: &Document{ID: "saved", Dataset: "common"}, Target: Project{Dataset: "common"},
		Draft:   CommonDraft{Title: "Saved title", Body: "Previous body"},
		Receipt: CommonWriteReceipt{DataID: "saved", PipelineRunID: "original-operation"}}
	a.SetReadingPolicyRevision("unrelated-project-revision")
	if a.commonEdit.Open || a.commonEdit.Existing != nil || a.commonEdit.Draft.Body != "" {
		t.Fatal("configuration change retained old editable content")
	}
	if !a.commonEdit.Submitted || !a.commonEdit.SaveVerified || a.commonEdit.Receipt.PipelineRunID != "original-operation" {
		t.Fatal("configuration change lost the original save receipt")
	}
	if !strings.Contains(a.commonEdit.Message, "配置已变化") || strings.Contains(a.commonEdit.Message, "无权") {
		t.Fatal("an identity revision was reported as a confirmed denial")
	}
}

func drainReading(t *testing.T, updates chan func(), ready func() bool) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for !ready() {
		select {
		case fn := <-updates:
			fn()
		case <-deadline.C:
			t.Fatal("reading update deadline")
		}
	}
}

func TestReadingPaneAutomaticBoundedAndContinuous(t *testing.T) {
	var rawCalls atomic.Int32
	var deny atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.HasSuffix(req.URL.Path, "/body") {
			rawCalls.Add(1)
			if deny.Load() {
				w.WriteHeader(403)
				return
			}
			parts := strings.Split(strings.TrimPrefix(req.URL.Path, "/api/knowledge/"), "/")
			docID := ""
			if len(parts) >= 2 {
				docID = parts[1]
			}
			json.NewEncoder(w).Encode(map[string]any{
				"dataset_id":  "dataset",
				"document_id": docID,
				"content":     "# Session learning (session s)\n\nReadable knowledge. More content.",
				"mime_type":   "text/markdown",
			})
			return
		}
		items := make([]map[string]any, 0, 30)
		for n := 0; n < 30; n++ {
			items = append(items, map[string]any{
				"doc_id": fmt.Sprint(n), "dataset_id": "dataset", "kind": "knowledge",
				"doc_name": "text_0123456789abcdef0123456789abcdef", "content_hash": "v", "session_id": "s",
			})
		}
		json.NewEncoder(w).Encode(map[string]any{
			"project_id": "p", "dataset_id": "dataset", "has_more": true, "items": items,
		})
	}))
	defer server.Close()
	a := New(Config{ProjectControl: readingControlConfig(t, server.URL), Projects: []Project{{ID: "p", Dataset: "dataset"}}}, nil)
	updates := make(chan func(), 100)
	a.Update = func(fn func()) { updates <- fn }
	a.page = "知识"
	s := a.state()
	s.ListScroll.Y = 45
	s.Technical["saved"] = true
	s.Tools["tool"] = true
	a.load(s)
	drainReading(t, updates, func() bool {
		if !s.Loaded {
			return false
		}
		for _, i := range s.Items {
			if i.ReadingState != "ready" {
				return false
			}
		}
		return true
	})
	if len(s.Items) != 30 || rawCalls.Load() != 30 || !s.More || s.ListScroll.Y != 45 || !s.Technical["saved"] || !s.Tools["tool"] {
		t.Fatalf("auto title altered continuity/count: %d calls%d", len(s.Items), rawCalls.Load())
	}
	for _, i := range s.Items {
		if i.Title != "Readable knowledge." || i.Body != "" {
			t.Fatal("title incomplete or raw copied into row")
		}
	}
	a.selectItem(s, s.Items[0])
	drainReading(t, updates, func() bool { return !s.Reading })
	if s.Selected == nil || !s.Selected.BodyLoaded || itemPresentation(*s.Selected).VisibleBody == s.Selected.Body {
		t.Fatal("detail/visible copy missing")
	}
	s.DetailScroll[s.Selected.Key()] = &ui.ScrollState{Y: 80}
	selectedKey := s.Selected.Key()
	a.load(s)
	drainReading(t, updates, func() bool { return !s.Loading && !s.Reading })
	if s.Selected == nil || s.Selected.Key() != selectedKey || s.DetailScroll[selectedKey].Y != 80 {
		t.Fatal("refresh lost reader")
	}
	deny.Store(true)
	a.selectItem(s, *s.Selected)
	drainReading(t, updates, func() bool { return !s.Reading })
	if s.Selected != nil || s.Items[0].ReadingState != "unavailable" || len(s.Items) != 30 || s.Items[1].ReadingState == "unavailable" {
		t.Fatal("denial retained body/copy or affected unrelated rows")
	}
	a.SetReadingPolicyRevision("revoked")
	if s.Selected != nil || s.Loaded {
		t.Fatal("policy revision not invalidated")
	}
}

func TestReadingLateReplyDoesNotCrossPaneOrRefillCache(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		entered <- struct{}{}
		<-release
		json.NewEncoder(w).Encode(map[string]any{"dataset_id": "dataset", "document_id": "old", "content": "# Session learning (session s)\n\nOld content."})
	}))
	defer server.Close()
	a := New(Config{ProjectControl: readingControlConfig(t, server.URL)}, nil)
	updates := make(chan func(), 20)
	a.Update = func(fn func()) { updates <- fn }
	s := a.state()
	s.Items = []Item{readingTestItem("old", "v")}
	s.Items[0].Title = "知识"
	a.startTitles(s)
	<-entered
	a.epoch++
	a.cancelTitles(s)
	s.Items = []Item{readingTestItem("new", "v")}
	s.Items[0].Title = "New page"
	close(release)
	select {
	case fn := <-updates:
		fn()
	case <-time.After(5 * time.Second):
		t.Fatal("no canceled completion")
	}
	for len(updates) > 0 {
		fn := <-updates
		fn()
	}
	if s.Items[0].Title != "New page" {
		t.Fatal("late result replaced page")
	}
	a.titles.mu.Lock()
	count := len(a.titles.cache)
	a.titles.mu.Unlock()
	if count != 0 {
		t.Fatal("canceled result refilled cache")
	}
}

func TestReadingVersionlessRefreshAndOversize(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		json.NewEncoder(w).Encode(map[string]any{"dataset_id": "dataset", "document_id": "d", "content": strings.Repeat("x", 256*1024+1)})
	}))
	defer server.Close()
	r := newReadingTitles()
	c := Client{Config: Config{ProjectControl: readingControlConfig(t, server.URL)}}
	i := readingTestItem("d", "")
	i.Document.Updated = ""
	if keyForReading("s", i, "1") == keyForReading("s", i, "2") {
		t.Fatal("versionless reused across catalogs")
	}
	for n := 0; n < 2; n++ {
		if _, e := r.read(context.Background(), c, i, "1", false, true); e != nil {
			t.Fatal(e)
		}
	}
	if calls.Load() != 2 {
		t.Fatal("oversize cached")
	}
}

func TestReadingTimeoutKeepsConfirmedBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) { <-req.Context().Done() }))
	defer server.Close()
	a := New(Config{ProjectControl: readingControlConfig(t, server.URL)}, nil)
	a.titles.timeout = 5 * time.Millisecond
	updates := make(chan func(), 10)
	a.Update = func(fn func()) { updates <- fn }
	i := readingTestItem("d", "v")
	i.Body = "# Session learning (session s)\n\nConfirmed content."
	i.BodyLoaded = true
	s := a.state()
	s.Items = []Item{i}
	s.Selected = &i
	a.selectItem(s, i)
	drainReading(t, updates, func() bool { return !s.Reading })
	if s.Selected == nil || s.Selected.Body != i.Body || !s.Selected.BodyLoaded || s.Error == "" || len(s.Items) != 1 {
		t.Fatal("timeout erased valid body or claimed success")
	}
}

func TestRevocationAndIdentityChangeClearAllMemoryCopiesGraphAndProfile(t *testing.T) {
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "official.token")
	if err := os.WriteFile(tokenFile, []byte("initial-secret-token\n"), 0600); err != nil {
		t.Fatal(err)
	}

	makePopulatedApp := func() (*App, *pane, Item, Item) {
		a := New(Config{
			ServiceURL: "http://127.0.0.1:61255",
			TokenFile:  tokenFile,
			Projects:   []Project{{ID: "p1", Name: "memlane", Dataset: "ds1"}, {ID: "p2", Name: "other", Dataset: "ds2"}},
		}, nil)
		a.Update = func(func()) {}
		a.syncReadingIdentity()

		parentSess := Session{ID: "parent-sess", Dataset: "ds1", User: "u1"}
		childSess := Session{ID: "child-sess", Dataset: "ds1", User: "u1", IsSubagent: true, ParentSessionID: "parent-sess"}
		childItem := Item{
			ID: "child-sess", Dataset: "ds1", Kind: "会话", Title: "child",
			Body: "secret child body", BodyLoaded: true, Preview: "child preview",
			Session: &childSess,
			Detail:  &SessionDetail{Session: childSess, Count: 1, QAs: []QA{{ID: "q-c", Question: "cq", Answer: "ca"}}},
		}
		parentItem := Item{
			ID: "parent-sess", Dataset: "ds1", Kind: "会话", Title: "parent",
			Body: "secret parent body", BodyLoaded: true, Preview: "parent preview",
			Session:   &parentSess,
			Detail:    &SessionDetail{Session: parentSess, Count: 1, QAs: []QA{{ID: "q-p", Question: "pq", Answer: "pa"}}},
			Subagents: []Item{childItem},
		}
		otherDoc := Document{ID: "doc-ds2", Dataset: "ds2", Name: "Keep.md"}
		otherItem := Item{
			ID: "doc-ds2", Dataset: "ds2", Kind: "知识", Title: "Keep.md",
			Body: "ds2 body", BodyLoaded: true, Preview: "ds2 preview",
			Document: &otherDoc,
		}

		a.page = "知识"
		s := a.state()
		parentCopy := parentItem
		childCopy := childItem
		s.Selected = &childCopy
		s.SourcePage = &SessionHistoryPage{SessionDetail: *childItem.Detail, Paging: true}
		s.SubagentParent = &parentCopy
		s.SubagentParentPage = &SessionHistoryPage{SessionDetail: *parentItem.Detail, Paging: true}
		homeAnchor := parentItem
		s.HomeAnchor = &homeAnchor
		s.Items = []Item{parentItem, otherItem}
		s.RawCatalog = []Item{parentItem}
		s.Knowledge.Catalog = []Item{parentItem, otherItem}
		s.Knowledge.Measurements = map[string]knowledgeCardMeasurement{
			parentItem.Key(): {Body: "secret card body"},
			otherItem.Key():  {Body: "ds2 card body"},
		}

		anchor := parentItem
		a.searchAnchor = &anchor
		a.searchPane = s
		a.searchOrigin = &readingLocation{Page: "总览"}
		a.searchUI.Rows = []Item{parentItem, otherItem}

		// Overview snapshot contains both a nil-Document row (must not panic!) and a loaded body row.
		a.overviewState.Snapshot.Knowledge = []Item{
			{ID: parentItem.ID, Dataset: "ds1", Kind: "会话", Title: "no-doc-row", Body: "secret overview body", BodyLoaded: true, Preview: "ov preview", Document: nil},
			otherItem,
		}

		// Graph canvas + selection.
		a.graphController.Host = graphFixtureHost(t, "ds1")
		a.graphController.Host.Clear()
		if err := a.graphController.Host.ApplyRaw(context.Background(), shell.ProjectRef{ID: "p1"}, "ds1", json.RawMessage(`{"nodes":[{"id":"n1"}],"links":[],"color_maps":{}}`), nil); err != nil {
			t.Fatal(err)
		}
		a.graphController.Selection = `{"id":"n1","dataset":"ds1"}`
		a.graphController.Loading = true

		// User profile cached body.
		a.userProfiles = userProfilesState{
			Loaded:         true,
			Next:           time.Now().Add(time.Hour),
			Selected:       "codex",
			Body:           "# Secret Profile Body",
			BodyKey:        "codex/ml-user-profiles/prof-1",
			ReadAt:         time.Now(),
			ReadGeneration: 5,
			Directory: userProfilesDirectory{
				Profiles: []userProfile{{
					ID: "codex", Kind: "codex", Name: "Codex", Status: "ready",
					Document: &userProfileDocument{Dataset: "ml-user-profiles", ID: "prof-1"},
				}},
			},
		}
		return a, s, parentItem, otherItem
	}

	// 1. Object-level revocation (unavailableReadingItem) clears parent subagent cache, item Detail/Preview/Subagents,
	//    HomeAnchor, searchAnchor, and overview body WITHOUT panicking on nil Document.
	a, s, parentItem, _ := makePopulatedApp()
	a.unavailableReadingItem(parentItem)
	if s.SubagentParent != nil || s.SubagentParentPage != nil {
		t.Fatal("unavailableReadingItem retained SubagentParent or SubagentParentPage")
	}
	if s.HomeAnchor != nil || a.searchAnchor != nil {
		t.Fatal("unavailableReadingItem retained HomeAnchor or searchAnchor")
	}
	if s.Items[0].Body != "" || s.Items[0].BodyLoaded || s.Items[0].Detail != nil || s.Items[0].Preview != "" || len(s.Items[0].Subagents) != 0 {
		t.Fatalf("unavailableReadingItem retained item content copies: %+v", s.Items[0])
	}
	if a.overviewState.Snapshot.Knowledge[0].Body != "" || a.overviewState.Snapshot.Knowledge[0].BodyLoaded {
		t.Fatalf("unavailableReadingItem retained overview knowledge body: %+v", a.overviewState.Snapshot.Knowledge[0])
	}

	// 2. Dataset-level InvalidateReading("ds1") clears all ds1 state & graph while preserving ds2.
	a, s, _, _ = makePopulatedApp()
	a.InvalidateReading("ds1")
	if s.SubagentParent != nil || s.SubagentParentPage != nil || s.HomeAnchor != nil || a.searchAnchor != nil {
		t.Fatal("InvalidateReading(ds1) retained parent/anchor pointers")
	}
	if s.Items[0].Detail != nil || s.Items[0].Preview != "" || len(s.Items[0].Subagents) != 0 || s.Items[0].Body != "" {
		t.Fatalf("InvalidateReading(ds1) retained ds1 item copies: %+v", s.Items[0])
	}
	if s.Items[1].Body != "ds2 body" || !s.Items[1].BodyLoaded {
		t.Fatal("InvalidateReading(ds1) unexpectedly cleared unrelated ds2 item")
	}
	if len(s.Knowledge.Catalog) != 1 || s.Knowledge.Catalog[0].Dataset != "ds2" {
		t.Fatalf("InvalidateReading(ds1) did not strip ds1 from Knowledge.Catalog: %+v", s.Knowledge.Catalog)
	}
	if a.graphController.Host.HasFrame() || a.graphController.Host.Node("n1") != nil || a.graphController.Host.Epoch() <= 3 || a.graphController.Selection != "" || a.graphController.Loading {
		t.Fatalf("InvalidateReading(ds1) did not clear graph canvas/selection: frame=%v nodes=%v epoch=%d sel=%q", a.graphController.Host.HasFrame(), a.graphController.Host.Node("n1"), a.graphController.Host.Epoch(), a.graphController.Selection)
	}
	if a.overviewState.Snapshot.Knowledge[0].Body != "" || a.overviewState.Snapshot.Knowledge[0].BodyLoaded {
		t.Fatal("InvalidateReading(ds1) retained overview body")
	}

	// 3. Global revocation / identity change via SetReadingPolicyRevision clears EVERYTHING including userProfiles.Body/BodyKey
	//    and immediately disables the "复制正文" copy button.
	a, s, _, _ = makePopulatedApp()
	prevGen := a.userProfiles.ReadGeneration
	a.SetReadingPolicyRevision("revoked-v2")
	if a.userProfiles.Body != "" || a.userProfiles.BodyKey != "" || a.userProfiles.ReadGeneration <= prevGen {
		t.Fatalf("identity change retained user profile body/key: body=%q key=%q gen=%d", a.userProfiles.Body, a.userProfiles.BodyKey, a.userProfiles.ReadGeneration)
	}
	if a.graphController.Host.HasFrame() || a.graphController.Host.Node("n1") != nil || a.graphController.Selection != "" {
		t.Fatal("identity change retained graph canvas or selection")
	}
	if s.SubagentParent != nil || s.SubagentParentPage != nil || s.HomeAnchor != nil || len(s.Knowledge.Catalog) != 0 || a.searchAnchor != nil {
		t.Fatal("identity change retained pane/search/catalog state")
	}
	for n, row := range s.Items {
		if row.Body != "" || row.BodyLoaded || row.Detail != nil || row.Preview != "" || len(row.Subagents) != 0 {
			t.Fatalf("identity change retained item %d content: %+v", n, row)
		}
	}
	// Verify "复制正文" button on 用户画像 page is disabled after revocation.
	a.page = "用户画像"
	tt := ui.NewTester(a.View, 1200, 820)
	_ = tt.Click("复制正文")
	if tt.Clipboard() != "" {
		t.Fatalf("revoked user profile body was still copyable: %q", tt.Clipboard())
	}
}

func TestRevocationCancelsInFlightOverviewAndDropsLateCallbacks(t *testing.T) {
	bootstrapResp := v2OverviewBootstrapResponse{
		Generation: 1,
		RecentItems: []v2KnowledgeItem{{
			DocID: "doc-secret", DatasetID: "ds1", ProjectID: "p1", Title: "confidential",
			Kind: "knowledge", PreviewText: "SECRET_REVOKED_PREVIEW: confidential memory preview content",
		}},
		PipelineRuns: []activityRow{{
			ID: "run-1", Run: "run-1", Dataset: "ds1", Operation: "improve", Outcome: "completed",
			Created: "2026-11-21T10:05:00Z",
		}},
	}

	// 1. In-flight /v1/overview/bootstrap is cancelled immediately on InvalidateReading("ds1").
	t.Run("bootstrap_cancelled_in_flight", func(t *testing.T) {
		started := make(chan struct{}, 1)
		cancelled := make(chan struct{}, 1)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/capabilities" {
				_ = json.NewEncoder(w).Encode(ControlCapabilities{ReadingContract: readingContract})
				return
			}
			if strings.HasPrefix(r.URL.Path, "/v1/overview/bootstrap") {
				select {
				case started <- struct{}{}:
				default:
				}
				<-r.Context().Done()
				select {
				case cancelled <- struct{}{}:
				default:
				}
				return
			}
			w.WriteHeader(404)
		}))
		defer server.Close()

		dir := t.TempDir()
		token := filepath.Join(dir, "control.token")
		if err := os.WriteFile(token, []byte(strings.Repeat("m", 40)), 0600); err != nil {
			t.Fatal(err)
		}
		a := New(Config{
			ServiceURL:     server.URL,
			Projects:       []Project{{ID: "p1", Name: "P1", Dataset: "ds1"}},
			ProjectControl: &ProjectControlConfig{URL: server.URL, ManagementTokenFile: token},
		}, nil)
		a.access.Loaded = true
		updates := make(chan func(), 20)
		a.Update = func(fn func()) { updates <- fn }

		a.loadOverview()
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("bootstrap request never started")
		}
		genBefore := a.overviewState.Generation
		actGenBefore := a.overviewState.ActivityGeneration

		a.InvalidateReading("ds1")

		select {
		case <-cancelled:
		case <-time.After(2 * time.Second):
			t.Fatal("InvalidateReading did not cancel in-flight bootstrap HTTP context")
		}
		if a.overviewState.Generation <= genBefore || a.overviewState.ActivityGeneration <= actGenBefore {
			t.Fatalf("InvalidateReading did not bump overview generations: gen %d->%d act %d->%d",
				genBefore, a.overviewState.Generation, actGenBefore, a.overviewState.ActivityGeneration)
		}
		if a.overviewState.Loading || a.overviewState.ActivityLoading {
			t.Fatal("InvalidateReading left overview loading flags true")
		}
	})

	// 2. Already-queued /v1/overview/bootstrap callback is dropped after identity/policy revocation.
	t.Run("bootstrap_queued_callback_dropped_after_policy_revision", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/capabilities" {
				_ = json.NewEncoder(w).Encode(ControlCapabilities{ReadingContract: readingContract})
				return
			}
			if strings.HasPrefix(r.URL.Path, "/v1/overview/bootstrap") {
				_ = json.NewEncoder(w).Encode(bootstrapResp)
				return
			}
			w.WriteHeader(404)
		}))
		defer server.Close()

		dir := t.TempDir()
		token := filepath.Join(dir, "control.token")
		if err := os.WriteFile(token, []byte(strings.Repeat("m", 40)), 0600); err != nil {
			t.Fatal(err)
		}
		a := New(Config{
			ServiceURL:     server.URL,
			Projects:       []Project{{ID: "p1", Name: "P1", Dataset: "ds1"}},
			ProjectControl: &ProjectControlConfig{URL: server.URL, ManagementTokenFile: token},
		}, nil)
		a.access.Loaded = true
		updates := make(chan func(), 20)
		a.Update = func(fn func()) { updates <- fn }

		a.loadOverview()
		var queued func()
		select {
		case queued = <-updates:
		case <-time.After(2 * time.Second):
			t.Fatal("bootstrap callback not queued")
		}

		// Revocation occurs before the queued UI callback runs.
		a.SetReadingPolicyRevision("revoked-v2")
		queued()

		if a.overviewState.Loaded || len(a.overviewState.Snapshot.Knowledge) != 0 || len(a.overviewState.Events) != 0 {
			t.Fatalf("stale bootstrap callback repopulated overview after revocation: loaded=%v knowledge=%d events=%d",
				a.overviewState.Loaded, len(a.overviewState.Snapshot.Knowledge), len(a.overviewState.Events))
		}
	})

	// 3. Bootstrap and activity queued callbacks are dropped after dataset invalidation.
	t.Run("bootstrap_and_activity_callbacks_dropped_after_invalidation", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/v1/capabilities":
				json.NewEncoder(w).Encode(ControlCapabilities{ReadingContract: readingContract})
			case r.URL.Path == "/v1/overview/bootstrap":
				json.NewEncoder(w).Encode(bootstrapResp)
			case strings.Contains(r.URL.Path, "/pipeline-runs"):
				_ = json.NewEncoder(w).Encode(bootstrapResp.PipelineRuns)
			default:
				_ = json.NewEncoder(w).Encode([]any{})
			}
		}))
		defer server.Close()

		a := New(Config{
			ServiceURL: server.URL, ProjectControl: readingControlConfig(t, server.URL),
			Projects: []Project{{ID: "p1", Name: "P1", Dataset: "ds1"}},
		}, nil)
		a.access.Loaded = true
		updates := make(chan func(), 20)
		a.Update = func(fn func()) { updates <- fn }

		a.loadOverview()
		var cb1, cb2 func()
		select {
		case cb1 = <-updates:
		case <-time.After(2 * time.Second):
			t.Fatal("bootstrap callback not queued")
		}
		a.startOverviewActivity()
		select {
		case cb2 = <-updates:
		case <-time.After(2 * time.Second):
			t.Fatal("activity callback not queued")
		}

		a.InvalidateReading("ds1")
		cb1()
		cb2()

		if a.overviewState.Loaded || len(a.overviewState.Snapshot.Knowledge) != 0 || len(a.overviewState.Events) != 0 {
			t.Fatalf("stale bootstrap/activity callbacks repopulated overview after InvalidateReading: loaded=%v knowledge=%d events=%d",
				a.overviewState.Loaded, len(a.overviewState.Snapshot.Knowledge), len(a.overviewState.Events))
		}
	})

	// 4. Token rotation on disk during in-flight overview bootstrap is rejected by callback identity guard.
	t.Run("token_rotation_on_disk_drops_in_flight_overview", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/capabilities" {
				_ = json.NewEncoder(w).Encode(ControlCapabilities{ReadingContract: readingContract})
				return
			}
			if strings.HasPrefix(r.URL.Path, "/v1/overview/bootstrap") {
				_ = json.NewEncoder(w).Encode(bootstrapResp)
				return
			}
			w.WriteHeader(404)
		}))
		defer server.Close()

		dir := t.TempDir()
		controlToken := filepath.Join(dir, "control.token")
		officialToken := filepath.Join(dir, "official.key")
		if err := os.WriteFile(controlToken, []byte(strings.Repeat("m", 40)), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(officialToken, []byte("token-v1-secret"), 0600); err != nil {
			t.Fatal(err)
		}
		a := New(Config{
			ServiceURL:     server.URL,
			TokenFile:      officialToken,
			Projects:       []Project{{ID: "p1", Name: "P1", Dataset: "ds1"}},
			ProjectControl: &ProjectControlConfig{URL: server.URL, ManagementTokenFile: controlToken},
		}, nil)
		a.access.Loaded = true
		updates := make(chan func(), 20)
		a.Update = func(fn func()) { updates <- fn }

		a.loadOverview()
		var queued func()
		select {
		case queued = <-updates:
		case <-time.After(2 * time.Second):
			t.Fatal("bootstrap callback not queued")
		}

		// Rotate management credential file on disk (different size + mtime) without calling InvalidateReading manually.
		if err := os.WriteFile(controlToken, []byte(strings.Repeat("r", 48)), 0600); err != nil {
			t.Fatal(err)
		}
		future := time.Now().Add(2 * time.Second)
		_ = os.Chtimes(controlToken, future, future)

		queued()

		if a.overviewState.Loaded || len(a.overviewState.Snapshot.Knowledge) != 0 || len(a.overviewState.Events) != 0 {
			t.Fatalf("overview callback committed after on-disk token rotation: loaded=%v knowledge=%d events=%d",
				a.overviewState.Loaded, len(a.overviewState.Snapshot.Knowledge), len(a.overviewState.Events))
		}
	})

	// 5. Natural DeadlineExceeded clears Loading/ActivityLoading and reports timeout instead of locking periodic refresh.
	t.Run("deadline_exceeded_clears_loading_and_reports_error", func(t *testing.T) {
		origLoad, origAct := overviewLoadTimeout, overviewActivityTimeout
		overviewLoadTimeout = 40 * time.Millisecond
		overviewActivityTimeout = 40 * time.Millisecond
		defer func() {
			overviewLoadTimeout = origLoad
			overviewActivityTimeout = origAct
		}()

		unblock := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-unblock:
			}
		}))
		defer func() { close(unblock); server.Close() }()

		// 5a. Fast-path /v1/overview/bootstrap timeout clears both Loading and ActivityLoading.
		dir := t.TempDir()
		token := filepath.Join(dir, "control.token")
		if err := os.WriteFile(token, []byte(strings.Repeat("m", 40)), 0600); err != nil {
			t.Fatal(err)
		}
		a := New(Config{
			ServiceURL:     server.URL,
			Projects:       []Project{{ID: "p1", Name: "P1", Dataset: "ds1"}},
			ProjectControl: &ProjectControlConfig{URL: server.URL, ManagementTokenFile: token},
		}, nil)
		a.access.Loaded = true
		updates := make(chan func(), 20)
		a.Update = func(fn func()) { updates <- fn }
		a.loadOverview()
		drainReading(t, updates, func() bool { return !a.overviewState.Loading && !a.overviewState.ActivityLoading })
		if a.overviewState.Error == "" || a.overviewState.ActivityError == "" {
			t.Fatalf("bootstrap timeout cleared loading without recording error: err=%q actErr=%q",
				a.overviewState.Error, a.overviewState.ActivityError)
		}

		// 5b. Missing control plane settles both loading states with an explicit error.
		b := New(Config{
			ServiceURL: server.URL, ProjectControl: &ProjectControlConfig{},
			Projects: []Project{{ID: "p1", Name: "P1", Dataset: "ds1"}},
		}, nil)
		updatesB := make(chan func(), 20)
		b.Update = func(fn func()) { updatesB <- fn }
		b.loadOverview()
		drainReading(t, updatesB, func() bool { return !b.overviewState.Loading && !b.overviewState.ActivityLoading })
		if !strings.Contains(b.overviewState.Error, "控制面服务不可用") || b.overviewState.ActivityError != b.overviewState.Error {
			t.Fatalf("missing control plane did not settle the overview: err=%q actErr=%q",
				b.overviewState.Error, b.overviewState.ActivityError)
		}
	})

	// 6. HTTP 401 withdraws overview data while preserving scope and error so subsequent App.View frames do not loop.
	t.Run("http_401_preserves_scope_and_prevents_per_frame_storm", func(t *testing.T) {
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/capabilities" {
				json.NewEncoder(w).Encode(ControlCapabilities{ReadingContract: readingContract})
				return
			}
			calls.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer server.Close()

		a := New(Config{
			ServiceURL: server.URL, ProjectControl: readingControlConfig(t, server.URL),
			Projects: []Project{{ID: "p1", Name: "P1", Dataset: "ds1"}},
		}, nil)
		a.access.Loaded = true
		a.page = "总览"
		a.overviewState.ScopeKey = a.overviewScope()
		a.overviewState.Loaded = true
		a.overviewState.Snapshot.Knowledge = []Item{{ID: "old", Dataset: "ds1", Body: "secret", BodyLoaded: true}}
		a.overviewState.Events = []overviewEvent{{Key: "ev-old", Record: activityRow{Dataset: "ds1"}}}
		updates := make(chan func(), 20)
		a.Update = func(fn func()) { updates <- fn }

		a.loadOverview()
		drainReading(t, updates, func() bool { return !a.overviewState.Loading && !a.overviewState.ActivityLoading })

		if calls.Load() != 1 {
			t.Fatal("bootstrap did not observe the HTTP 401")
		}
		if a.overviewState.ScopeKey != a.overviewScope() {
			t.Fatalf("401 cleared overview scope: got %q want %q", a.overviewState.ScopeKey, a.overviewScope())
		}
		if a.overviewState.Error == "" && a.overviewState.ActivityError == "" {
			t.Fatal("401 did not preserve visible error state")
		}
		if (len(a.overviewState.Snapshot.Knowledge) > 0 && a.overviewState.Snapshot.Knowledge[0].Body != "") || len(a.overviewState.Events) != 0 {
			t.Fatal("401 failed to withdraw overview bodies/events")
		}
		genAfter401 := a.overviewState.Generation

		// Render multiple frames: scope matches so App.View must NOT re-trigger loadOverview().
		tt := ui.NewTester(a.View, 1200, 820)
		for i := 0; i < 4; i++ {
			tt.Frame()
		}
		if a.overviewState.Generation != genAfter401 || a.overviewState.Loading || a.overviewState.ActivityLoading {
			t.Fatalf("401 triggered per-frame request storm: gen %d -> %d loading=%v/%v calls=%d",
				genAfter401, a.overviewState.Generation, a.overviewState.Loading, a.overviewState.ActivityLoading, calls.Load())
		}
	})

	// 7. Single-dataset InvalidateReading filters revoked dataset events (record/failure/recall) and clears matching expanded detail.
	t.Run("dataset_invalidation_filters_overview_events", func(t *testing.T) {
		a := New(Config{ServiceURL: "http://127.0.0.1:60000"}, nil)
		a.overviewState.Events = []overviewEvent{
			{Key: "ev-ds1-rec", Record: activityRow{Dataset: "ds1"}},
			{Key: "ev-ds1-fail", Record: activityRow{Dataset: ""}, Failures: []activityRow{{Dataset: "ds1"}}},
			{Key: "ev-ds1-recall", Recall: &RecallEvent{ID: "r1", Hits: []RecallHit{{Dataset: "ds1", Document: "d1"}}}},
			{Key: "ev-ds2-keep", Record: activityRow{Dataset: "ds2"}},
		}
		a.overviewState.ExpandedEvent = "ev-ds1-fail"
		a.overviewState.ExpandedReport = "secret failure report"
		a.overviewState.ExpandedDetail = &failureDetailModel{}

		a.InvalidateReading("ds1")

		if len(a.overviewState.Events) != 1 || a.overviewState.Events[0].Key != "ev-ds2-keep" {
			t.Fatalf("dataset invalidation left revoked events or dropped unrelated ds2 event: %+v", a.overviewState.Events)
		}
		if a.overviewState.ExpandedEvent != "" || a.overviewState.ExpandedReport != "" || a.overviewState.ExpandedDetail != nil {
			t.Fatal("dataset invalidation retained expanded detail of revoked event")
		}
	})
}

func TestInvalidateReadingUnifiedHooks(t *testing.T) {
	wantOrder := []string{"common-editor", "search", "project-ui", "user-profiles", "graph", "reading", "overview", "project-queues"}
	t.Run("zero value", func(t *testing.T) {
		a := &App{}
		a.InvalidateReading("ds-1")
		a.InvalidateReading("")
		if a.authEpoch != 2 || len(a.readingInvalidators) != len(wantOrder) {
			t.Fatal("zero-value App did not install and run its hooks")
		}
	})

	a := New(Config{}, nil)
	var names []string
	for _, entry := range a.readingInvalidators {
		names = append(names, entry.name)
	}
	if !slices.Equal(names, wantOrder) {
		t.Fatalf("built-in hook order = %v, want %v", names, wantOrder)
	}

	first := Item{Dataset: "ds-1", ID: "one", Body: "private body", BodyLoaded: true, Preview: "preview"}
	second := Item{Dataset: "ds-2", ID: "two", Body: "other body", BodyLoaded: true}
	newPane := func(item Item) *pane {
		return &pane{
			Items: []Item{item}, Selected: &item, HomeAnchor: &item, SubagentParent: &item,
			SubagentParentPage: &SessionHistoryPage{}, SessionSubagents: true, SourcePage: &SessionHistoryPage{Dataset: item.Dataset},
			History: []Item{first, second}, RawCatalog: []Item{first, second},
			DetailLists: map[string]*ui.ListState{"ds-1/one": {}, "ds-2/two": {}},
			Knowledge: knowledgeFeedState{
				Catalog: []Item{first, second}, Measurements: map[string]knowledgeCardMeasurement{"ds-1/one": {}, "ds-2/two": {}},
				Appending: true, Prepending: true, NextCursor: "next", PrevCursor: "prev", HasPrev: true,
			},
			Loading: true, Locating: true, Reading: true, RawAppending: true, RawNextCursor: "raw",
			CommonNextCursor: "next", CommonPrevCursor: "prev", CommonHasPrev: true,
			CommonNav: []v2KnowledgePageOpts{{Cursor: "page"}}, CommonCursors: []string{"page"}, CommonPageIndex: 1,
		}
	}
	p1, p2 := newPane(first), newPane(second)
	a.panes["first"], a.panes["alias"], a.panes["second"] = p1, p1, p2
	newQueue := func() *ProjectQueueState {
		return &ProjectQueueState{
			Loading: true, UnreadState: UnreadState{UnreadPreview: []Item{first}, UnreadHasMore: true,
				ServerUnreadKnown: true, ServerUnreadCount: 4, ServerUnreadStateRev: 7},
			Activity:  []overviewEvent{{Key: "event"}},
			Documents: []Item{first}, PendingDocumentsCount: 1,
		}
	}
	q1, q2, qAlias := newQueue(), newQueue(), newQueue()
	a.access.Queues = map[string]*ProjectQueueState{
		"project/ds-1": q1, "project/ds-2": q2, "alias/ds-1": qAlias,
	}

	a.commonEdit = commonEditorState{Open: true, Existing: &Document{Dataset: first.Dataset}, Draft: CommonDraft{Body: first.Body},
		Submitted: true, Receipt: CommonWriteReceipt{DataID: "keep"}}
	a.searchUI = unifiedSearchState{Open: true, Loading: true, Rows: []Item{first, second}, Submitted: "search"}
	a.searchOrigin, a.searchAnchor, a.searchPane = &readingLocation{}, &second, p2
	a.projectUI.InfoOpen = true
	a.userProfiles = userProfilesState{Body: first.Body, BodyKey: "profile/ds-1/one", Reading: true}
	a.graphController.Host, a.graphController.Selection, a.graphController.PendingLoad, a.graphController.Loading = graphFixtureHost(t, second.Dataset), "node", &graphLoad{}, true
	a.recentScope, a.recent = "recent", []Item{second}
	for _, item := range []Item{first, second} {
		a.titles.cache[readingKey{Dataset: item.Dataset, ID: item.ID}] = readingCacheEntry{item: item}
		a.titles.bytes += len(item.Body)
		a.detailChunks.GetOrSplit(item.Dataset, item.ID, "body", detailContentKey{}, func() []string { return []string{item.Body} })
	}
	ev1 := overviewEvent{Key: "first", Record: activityRow{Dataset: first.Dataset}}
	ev2 := overviewEvent{Key: "second", Record: activityRow{Dataset: second.Dataset}}
	recall := &RecallEvent{Hits: []RecallHit{{Dataset: first.Dataset}, {Dataset: second.Dataset}}}
	mixed := overviewEvent{Key: "mixed", Failures: []activityRow{ev1.Record, ev2.Record}, Recall: recall}
	v := &a.overviewState
	*v = overviewViewState{
		ScopeKey: "scope", Loaded: true, RawLoaded: true, Loading: true, ActivityLoading: true, DayLoading: true,
		DayItems: []Item{first, second}, DayNextCursor: "next", DayHasMore: true, DayTotal: 2,
		Events: []overviewEvent{ev1, mixed, ev2}, History: []overviewEvent{ev1, ev2}, HistoryLoaded: true,
		ExpandedEvent: "mixed", ExpandedReport: "report", ExpandedDetail: &failureDetailModel{},
		GroupedEvents: []overviewEvent{mixed}, Snapshot: overviewSnapshot{Knowledge: []Item{first, second}},
	}
	cancelCount := 0
	cancel := func() { cancelCount++ }
	a.recentCancel, p1.cancel, p1.readCancel, p1.titleCancel = cancel, cancel, cancel, cancel
	v.BootstrapCancel, v.ActivityCancel, v.DayCancel, v.RecallCancel = cancel, cancel, cancel, cancel

	var customCalls []string
	a.registerReadingInvalidator("probe", readingInvalidatorFunc(func(string) { t.Fatal("replaced hook was called") }))
	a.registerReadingInvalidator("last", readingInvalidatorFunc(func(dataset string) { customCalls = append(customCalls, "last:"+dataset) }))
	a.registerReadingInvalidator("probe", readingInvalidatorFunc(func(dataset string) {
		customCalls = append(customCalls, "probe:"+dataset)
		if a.authEpoch != 1 && dataset == first.Dataset || a.authEpoch != 2 && dataset == "" ||
			a.projectUI.InfoOpen || q1.Documents != nil || p1.Selected != nil {
			t.Error("custom hook ran before the fence or a built-in hook")
		}
	}))

	a.InvalidateReading(first.Dataset)
	if !slices.Equal(customCalls, []string{"probe:ds-1", "last:ds-1"}) || cancelCount != 8 {
		t.Fatalf("scoped invalidation calls = %v, cancellations = %d", customCalls, cancelCount)
	}
	if a.commonEdit.Open || a.commonEdit.Existing != nil || a.commonEdit.Draft.Body != "" ||
		!a.commonEdit.Submitted || a.commonEdit.Receipt.DataID != "keep" ||
		a.userProfiles.Reading || a.userProfiles.Body != "" || a.userProfiles.ReadGeneration != 1 {
		t.Fatal("scoped invalidation did not withdraw editor/profile content and preserve the save receipt")
	}
	if a.searchUI.Open || a.searchUI.Loading || len(a.searchUI.Rows) != 1 ||
		a.searchUI.Rows[0].ID != second.ID || a.searchAnchor != &second ||
		a.graphController.PendingLoad != nil || a.graphController.Loading || a.graphController.Selection != "node" || a.graphController.LoadRequest != 1 || a.graphController.Host.Epoch() != 1 {
		t.Fatal("scoped invalidation changed unrelated search/graph content or left graphLoading stuck")
	}
	if len(a.titles.cache) != 1 || a.titles.cache[readingKey{Dataset: second.Dataset, ID: second.ID}].item.Body != second.Body ||
		a.detailChunks.Len() != 1 || !a.detailChunks.HasDataset(second.Dataset) ||
		a.recentScope != "" || a.recentCancel != nil || a.recentRequest != 1 || len(a.recent) != 1 {
		t.Fatal("scoped invalidation did not preserve unrelated cached reading state")
	}
	if p1.request != 1 || p1.readRequest != 1 || p1.titleRequest != 1 ||
		p1.cancel != nil || p1.readCancel != nil || p1.titleCancel != nil ||
		p1.Loading || p1.Locating || p1.Reading || p1.RawAppending || p1.Knowledge.Appending || p1.Knowledge.Prepending ||
		p1.RawNextCursor != "" || p1.Knowledge.NextCursor != "" || p1.Knowledge.PrevCursor != "" || p1.Knowledge.HasPrev ||
		p1.CommonNextCursor != "" || p1.CommonPrevCursor != "" || p1.CommonHasPrev ||
		p1.CommonNav != nil || p1.CommonCursors != nil || p1.CommonPageIndex != 0 ||
		p1.Selected != nil || p1.HomeAnchor != nil || p1.SubagentParent != nil || p1.SubagentParentPage != nil || p1.SessionSubagents ||
		p1.SourcePage != nil || p1.Error != "内容已失效或无权读取，请刷新" || p1.Items[0].ReadingState != "unavailable" ||
		len(p1.History) != 1 || p1.History[0].ID != second.ID || len(p1.DetailLists) != 1 || p1.DetailLists["ds-2/two"] == nil ||
		len(p1.Knowledge.Measurements) != 1 || len(p1.Knowledge.Catalog) != 1 || p1.Knowledge.Catalog[0].ID != second.ID ||
		len(p1.RawCatalog) != 1 || p1.RawCatalog[0].ID != second.ID {
		t.Fatal("scoped invalidation did not reset the matched pane exactly once")
	}
	if p2.request != 0 || p2.readRequest != 0 || p2.titleRequest != 1 || p2.Loading || p2.Reading || p2.Selected == nil ||
		p2.Items[0].Body != second.Body {
		t.Fatal("scoped invalidation changed unrelated pane data, or left loading stuck")
	}
	if v.SnapshotVersion != 1 || v.Generation != 1 || v.ActivityGeneration != 1 || v.DayRequest != 1 ||
		v.BootstrapCancel != nil || v.ActivityCancel != nil || v.DayCancel != nil || v.RecallCancel != nil ||
		v.Loading || v.ActivityLoading || v.DayLoading || v.GroupedEvents != nil ||
		len(v.DayItems) != 1 || v.DayItems[0].ID != second.ID || v.DayNextCursor != "" || v.DayHasMore || v.DayTotal != 1 ||
		v.ExpandedEvent != "" || v.ExpandedReport != "" || v.ExpandedDetail != nil ||
		len(v.Events) != 2 || v.Events[0].Key != mixed.Key || len(v.Events[0].Failures) != 1 ||
		v.Events[0].Failures[0].Dataset != second.Dataset || len(v.Events[0].Recall.Hits) != 1 ||
		v.Events[0].Recall.Hits[0].Dataset != second.Dataset || len(recall.Hits) != 2 ||
		v.Events[1].Key != ev2.Key || len(v.History) != 1 || v.History[0].Key != ev2.Key ||
		v.Snapshot.Knowledge[0].BodyLoaded || v.Snapshot.Knowledge[1].Body != second.Body {
		t.Fatal("scoped invalidation did not filter overview data and fence loaders")
	}
	checkQueueReset := func(q *ProjectQueueState, version uint64) {
		t.Helper()
		if q.Loading || q.Request != version || q.StateVersion != version ||
			q.UnreadPreview != nil || q.UnreadHasMore || q.ServerUnreadKnown || q.ServerUnreadCount != 0 || q.ServerUnreadStateRev != 0 ||
			q.Activity != nil || q.Documents != nil || q.PendingDocumentsCount != 0 {
			t.Fatalf("queue did not reset at generation %d", version)
		}
	}
	checkQueueReset(q1, 1)
	checkQueueReset(qAlias, 1)
	if !q2.Loading || q2.Request != 0 || q2.StateVersion != 0 || q2.ServerUnreadCount != 4 || len(q2.Documents) != 1 {
		t.Fatal("unrelated queue changed")
	}

	a.commonEdit.Open, a.commonEdit.Existing = true, &Document{Dataset: second.Dataset}
	a.userProfiles.Body, a.userProfiles.BodyKey = second.Body, "profile/ds-2/two"
	a.projectUI.InfoOpen = true
	a.InvalidateReading("")
	if !slices.Equal(customCalls, []string{"probe:ds-1", "last:ds-1", "probe:", "last:"}) {
		t.Fatalf("global invalidation hook order = %v", customCalls)
	}
	if a.commonEdit.Open || a.commonEdit.Existing != nil || a.userProfiles.Body != "" || a.userProfiles.ReadGeneration != 2 ||
		a.searchOrigin != nil || a.searchAnchor != nil || a.searchPane != nil || a.searchUI.Rows != nil ||
		a.graphController.Host.Epoch() != 2 || a.graphController.Selection != "" || a.graphController.Loading || a.graphController.LoadRequest != 2 ||
		len(a.titles.cache) != 0 || a.detailChunks.Len() != 0 || a.recent != nil || a.recentRequest != 2 {
		t.Fatal("global invalidation retained controller state")
	}
	if p1.request != 2 || p1.readRequest != 2 || p1.titleRequest != 2 ||
		p2.request != 1 || p2.readRequest != 1 || p2.titleRequest != 2 || p2.Selected != nil ||
		p2.Items[0].BodyLoaded || p2.RawCatalog != nil || p2.Knowledge.Catalog != nil ||
		len(p2.History) != 0 || len(p2.DetailLists) != 0 || len(p2.Knowledge.Measurements) != 0 {
		t.Fatal("global invalidation did not reset all unique panes")
	}
	if v.SnapshotVersion != 2 || v.Generation != 2 || v.ActivityGeneration != 2 || v.DayRequest != 2 || v.ScopeKey != "" ||
		v.Loaded || v.RawLoaded || v.HistoryLoaded || v.DayItems != nil || v.DayTotal != 0 || v.Events != nil ||
		v.History != nil || v.Snapshot.Knowledge[1].BodyLoaded {
		t.Fatal("global invalidation retained overview data")
	}
	checkQueueReset(q1, 2)
	checkQueueReset(qAlias, 2)
	checkQueueReset(q2, 1)

	t.Run("evicted expanded failure detail and unrelated graphLoading", func(t *testing.T) {
		app := New(Config{}, nil)
		evDS1 := overviewEvent{
			Key: "ev-ds1", Title: "提炼记忆", Project: "Proj1",
			Record:   activityRow{Dataset: "ds-1", Operation: "cognify", Outcome: "failed"},
			Failures: []activityRow{{ID: "f1", Dataset: "ds-1", Operation: "cognify", ErrorClass: "TimeoutError"}},
		}
		evDS2 := overviewEvent{
			Key: "ev-ds2", Title: "提炼记忆", Project: "Proj2",
			Record:   activityRow{Dataset: "ds-2", Operation: "cognify", Outcome: "failed"},
			Failures: []activityRow{{ID: "f2", Dataset: "ds-2", Operation: "cognify", ErrorClass: "TimeoutError"}},
		}
		// 1. Open ds-1 failure detail, then evict it from v.Events before revoking ds-1.
		app.openOverviewFailureDetail(evDS1, time.UTC)
		app.overviewState.CopiedEvent = evDS1.Key
		app.overviewState.Events = []overviewEvent{evDS2}
		app.graphController.Host = graphFixtureHost(t, "ds-2")
		app.graphController.Selection = "node-ds2"
		app.graphController.Loading = true

		app.InvalidateReading("ds-1")
		if app.overviewState.ExpandedEvent != "" || app.overviewState.ExpandedReport != "" ||
			app.overviewState.ExpandedDetail != nil || app.overviewState.CopiedEvent != "" {
			t.Fatal("revoking ds-1 retained evicted failure dialog or copy report")
		}
		if app.graphController.Loading || app.graphController.LoadRequest != 1 || app.graphController.Host.Dataset() != "ds-2" ||
			app.graphController.Host.Epoch() != 1 || app.graphController.Selection != "node-ds2" {
			t.Fatal("revoking ds-1 left ds-2 graphLoading stuck or cleared ds-2 graph canvas")
		}

		// 2. Open ds-2 failure detail, evict it from v.Events, then revoke ds-1: ds-2 detail stays open.
		app.openOverviewFailureDetail(evDS2, time.UTC)
		app.overviewState.Events = nil
		app.InvalidateReading("ds-1")
		if app.overviewState.ExpandedEvent != evDS2.Key || app.overviewState.ExpandedDetail == nil || app.overviewState.ExpandedReport == "" {
			t.Fatal("revoking ds-1 unexpectedly closed evicted ds-2 failure dialog")
		}
		// Revoking ds-2 clears it immediately.
		app.InvalidateReading("ds-2")
		if app.overviewState.ExpandedEvent != "" || app.overviewState.ExpandedDetail != nil || app.overviewState.ExpandedReport != "" {
			t.Fatal("revoking ds-2 did not close evicted ds-2 failure dialog")
		}
	})

	t.Run("session title excerpt cleared and empty/unrelated pane loading unfrozen", func(t *testing.T) {
		app := New(Config{}, nil)
		sessItem := Item{
			ID: "sess-1", Dataset: "ds-1", Kind: "会话",
			Title: "secret first question excerpt", ParentTitle: "secret parent question",
			Session: &Session{ID: "sess-1", Dataset: "ds-1"}, ReadingState: "ready",
		}
		pSess := app.paneFor("知识/0/会话")
		pSess.Items = []Item{sessItem}
		pEmpty := app.paneFor("知识/1/知识")
		pEmpty.Loading = true
		pEmpty.Knowledge.Appending = true
		pOther := app.paneFor("知识/2/知识")
		otherItem := Item{ID: "k-2", Dataset: "ds-2", Kind: "知识", Title: "keep-ds2", Body: "keep-body"}
		pOther.Items = []Item{otherItem}
		pOther.Selected = &otherItem
		pOther.Loading = true
		pOther.Reading = true
		otherCancelled := false
		pOther.cancel = func() { otherCancelled = true }

		app.InvalidateReading("ds-1")
		if pSess.Items[0].Title != "" || pSess.Items[0].ParentTitle != "" || pSess.Items[0].ReadingState != "unavailable" {
			t.Fatalf("revoked session retained title excerpt: %+v", pSess.Items[0])
		}
		if pEmpty.Loading || pEmpty.Knowledge.Appending {
			t.Fatal("empty pane stayed stuck in loading after dataset invalidation")
		}
		if !otherCancelled || pOther.Loading || pOther.Reading || pOther.Selected == nil || pOther.Items[0].Title != "keep-ds2" {
			t.Fatal("unrelated pane stayed stuck loading or lost its already-loaded ds-2 data")
		}
	})
}

func graphFixtureHost(t *testing.T, dataset string) *GraphHost {
	t.Helper()
	h := &GraphHost{}
	if err := h.ApplyRaw(context.Background(), shell.ProjectRef{ID: "p"}, dataset, json.RawMessage(`{"nodes":[],"links":[],"color_maps":{}}`), nil); err != nil {
		t.Fatal(err)
	}
	return h
}

// TestReviewFixInvalidateReadingFencesInFlightCallbacks verifies GO-P0-02:
// in-flight overview, day, knowledge, queue, and search callbacks arriving after
// InvalidateReading must NOT repopulate revoked content or state under -race.
func TestReviewFixInvalidateReadingFencesInFlightCallbacks(t *testing.T) {

	release := make(chan struct{})
	inFlight := make(chan string, 3)
	var handlersWG sync.WaitGroup
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/capabilities":
			_ = json.NewEncoder(w).Encode(ControlCapabilities{
				APIVersions: []string{"v1"}, ReadingContract: readingContract,
				Features: []string{
					v2FeatureOverview, v2FeatureKnowledgeCursor,
					v2FeatureMessageSummary, v2FeatureSearch,
				},
			})
			return
		case "/v1/overview/bootstrap", "/v1/projects/p1/knowledge", "/v1/projects/p1/message-summary":
			handlersWG.Add(1)
			defer handlersWG.Done()
			inFlight <- r.URL.Path
		default:
			http.NotFound(w, r)
			return
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		switch r.URL.Path {
		case "/v1/overview/bootstrap":
			_ = json.NewEncoder(w).Encode(v2OverviewBootstrapResponse{
				Generation:          1,
				TotalKnowledgeCount: 99,
				RecentItems: []v2KnowledgeItem{
					{DocID: "revoked-1", DatasetID: "ds-1", ProjectID: "p1", Title: "Secret", PreviewText: "Top Secret", Kind: "knowledge"},
				},
			})
		case "/v1/projects/p1/knowledge":
			_ = json.NewEncoder(w).Encode(v2ProjectKnowledgeResponse{
				ProjectID: "p1", DatasetID: "ds-1", TotalFiltered: 1, UnreadCount: 7,
				Items: []v2KnowledgeItem{
					{DocID: "revoked-1", DatasetID: "ds-1", ProjectID: "p1", Title: "Secret", PreviewText: "Top Secret", Kind: "knowledge"},
				},
			})
		case "/v1/projects/p1/message-summary":
			_ = json.NewEncoder(w).Encode(v2MessageSummaryResponse{
				ProjectID: "p1", DatasetID: "ds-1", UnreadCount: 7,
				UnreadPreview:         []v2UnreadPreviewItem{{DocID: "revoked-1", Title: "Secret"}},
				PendingDocumentsCount: 1,
			})
		}
	}))
	defer control.Close()

	token := p1TempToken(t)
	a, updates := p1TestApp(t, control.URL, control.URL, token)

	// Seed pre-revocation sensitive state.
	a.page, a.kind = "知识", "知识"
	s := a.state()
	anchor := Item{ID: "anchor-1", Dataset: "ds-1", Kind: "知识", Body: "secret"}
	s.HomeAnchor = &anchor
	s.SubagentParent = &Item{ID: "parent-1", Dataset: "ds-1", Kind: "会话", Detail: &SessionDetail{Count: 1}}
	a.searchAnchor = &anchor
	a.searchPane = s
	q := a.projectQueueStateFor(a.access.Directory.Projects[0])
	q.UnreadPreview = []Item{anchor}
	q.ServerUnreadKnown = true
	q.ServerUnreadCount = 5
	q.Documents = []Item{{ID: "pending-0", Dataset: "ds-1", Kind: "文档"}}

	// Launch concurrent in-flight requests.
	a.loadOverview()
	a.loadKnowledgeFeed(s)
	a.loadProjectQueue(q, a.access.Directory.Projects[0])

	seenInFlight := map[string]bool{}
	timeout := time.NewTimer(2 * time.Second)
	defer timeout.Stop()
	for len(seenInFlight) < 3 {
		select {
		case path := <-inFlight:
			seenInFlight[path] = true
		case <-timeout.C:
			close(release)
			t.Fatalf("expected all 3 data requests in flight before InvalidateReading, got %v", seenInFlight)
		}
	}

	// Revoke access while all three requests are genuinely in flight!
	a.InvalidateReading("")
	close(release)
	handlersWG.Wait()

	// Both loadKnowledgeFeed and loadProjectQueue always enqueue an update callback
	// (loadOverview skips a.Update when canceled before decoding). Wait for both
	// guaranteed callbacks, then drain any optional third callback before asserting.
	drainDeadline := time.NewTimer(2 * time.Second)
	defer drainDeadline.Stop()
	for i := 0; i < 2; i++ {
		select {
		case fn := <-updates:
			fn()
		case <-drainDeadline.C:
			t.Fatalf("timed out waiting for in-flight callbacks to enqueue after release (received %d/2)", i)
		}
	}
	for {
		select {
		case fn := <-updates:
			fn()
		default:
			goto checked
		}
	}
checked:
	if len(a.overviewState.Snapshot.Knowledge) != 0 || a.overviewState.V2TotalKnowledge != 0 {
		t.Fatalf("overview repopulated after InvalidateReading: %+v", a.overviewState.Snapshot.Knowledge)
	}
	if len(s.Items) != 0 || s.HomeAnchor != nil || s.SubagentParent != nil || a.searchAnchor != nil {
		t.Fatalf("pane leaked state after InvalidateReading: items=%d home=%v sub=%v search=%v", len(s.Items), s.HomeAnchor, s.SubagentParent, a.searchAnchor)
	}
	if q.ServerUnreadKnown || q.ServerUnreadCount != 0 || len(q.UnreadPreview) != 0 || len(q.Documents) != 0 {
		t.Fatalf("queue repopulated after InvalidateReading: known=%v cnt=%d unread=%d docs=%d", q.ServerUnreadKnown, q.ServerUnreadCount, len(q.UnreadPreview), len(q.Documents))
	}
}

// TestReviewFixR2InvalidateQueuedCallbacksAndSubagents verifies R2-GO-P0-02 & R2-GO-P2-01:
//  1. Callbacks ALREADY queued in updates channel before InvalidateReading cannot repopulate
//     overview activity, DayItems, knowledge, queue, or openSubagentSession.
//  2. Per-dataset InvalidateReading("ds-1") removes ds-1 DayItems while retaining ds-2.
//  3. project_queue.go 401 triggers InvalidateReading clearing cached UnreadKnowledge/Documents.
//  4. loadMoreSubagents clears Subagents/cursor on 401/403 and clears dead cursor on 400 invalid_cursor.
func TestReviewFixR2InvalidateQueuedCallbacksAndSubagents(t *testing.T) {

	var queueStatus atomic.Int32
	queueStatus.Store(http.StatusOK)
	var childStatus atomic.Int32
	childStatus.Store(http.StatusOK)

	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/capabilities":
			_ = json.NewEncoder(w).Encode(ControlCapabilities{
				APIVersions: []string{"v1"}, ReadingContract: readingContract,
				Features: []string{
					v2FeatureOverview, v2FeatureKnowledgeCursor,
					v2FeatureMessageSummary, v2FeatureRawRecords,
				},
			})
		case "/api/v1/search/history":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": "sh-1", "text": "secret query", "createdAt": "2026-11-21T10:00:00Z"},
			})
		case "/v1/projects/p1/message-summary":
			if st := int(queueStatus.Load()); st != http.StatusOK {
				w.WriteHeader(st)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "unauthorized"})
				return
			}
			_ = json.NewEncoder(w).Encode(v2MessageSummaryResponse{
				ProjectID: "p1", DatasetID: "ds-1", UnreadCount: 3, UnreadStateRev: 2,
				UnreadPreview: []v2UnreadPreviewItem{{DocID: "u-1", Title: "未读 1"}},
			})
		case "/v1/raw-records/session-history":
			_ = json.NewEncoder(w).Encode(SessionHistoryPage{
				Paging: true, Limit: 20,
				SessionDetail: SessionDetail{
					Session: Session{ID: "sub-1", Dataset: "ds-1", User: "u1", IsSubagent: true},
					Label:   "子代理会话",
				},
			})
		case "/v1/projects/p1/raw-records/sessions/parent-1/children":
			switch int(childStatus.Load()) {
			case http.StatusUnauthorized:
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "unauthorized"})
			case http.StatusBadRequest:
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_cursor"})
			default:
				_ = json.NewEncoder(w).Encode(v2SessionChildrenResponse{
					ProjectID: "p1", DatasetID: "ds-1", ParentSessionID: "parent-1", TotalCount: 2,
					Items:      []rawSessionEntry{{Session: Session{ID: "sub-1", Dataset: "ds-1", User: "u1", IsSubagent: true}, Label: "子 1"}},
					NextCursor: "dead-cur", HasMore: true,
				})
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer control.Close()

	token := p1TempToken(t)
	a, updates := p1TestApp(t, control.URL, control.URL, token)
	a.Config.Projects[0].CodeDataset = "code-1"

	// Seed DayItems from two datasets; InvalidateReading("ds-1") must remove only ds-1.
	a.overviewState.DayItems = []Item{
		{ID: "d1", Dataset: "ds-1", Kind: "知识", Title: "Secret ds-1"},
		{ID: "d2", Dataset: "ds-2", Kind: "知识", Title: "Keep ds-2"},
	}

	// Launch overview activity + openSubagentSession and wait until BOTH have queued
	// their a.Update(fn) callbacks in `updates` BEFORE calling InvalidateReading!
	a.page, a.kind = "知识", "原始记录"
	s := a.state()
	parent := Item{ID: "parent-1", Dataset: "ds-1", Kind: "会话", Session: &Session{ID: "parent-1", Dataset: "ds-1", User: "u1"}}
	sub := Item{ID: "sub-1", Dataset: "ds-1", Kind: "会话", Session: &Session{ID: "sub-1", Dataset: "ds-1", User: "u1", IsSubagent: true}}
	s.Selected = &parent

	a.overviewState.SearchHistory = true
	a.startOverviewActivity()
	a.openSubagentSession(s, parent, sub)

	deadline := time.Now().Add(3 * time.Second)
	for len(updates) < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if len(updates) < 2 {
		t.Fatalf("expected >=2 queued callbacks before InvalidateReading, got %d", len(updates))
	}

	// Now revoke ds-1 while those 200-OK callbacks are ALREADY sitting in `updates`!
	a.InvalidateReading("ds-1")

	// Per-dataset DayItems filtering must drop ds-1 and retain ds-2.
	if len(a.overviewState.DayItems) != 1 || a.overviewState.DayItems[0].Dataset != "ds-2" {
		t.Fatalf("InvalidateReading(ds-1) did not cleanly filter DayItems: %+v", a.overviewState.DayItems)
	}

	// Drain the already-queued callbacks: NONE may repopulate revoked state!
	for {
		select {
		case fn := <-updates:
			fn()
		default:
			goto drainedQueued
		}
	}
drainedQueued:
	if len(a.overviewState.History) != 0 || len(a.overviewState.Events) != 0 {
		t.Fatalf("queued startOverviewActivity callback repopulated activity after InvalidateReading: history=%+v events=%+v", a.overviewState.History, a.overviewState.Events)
	}
	if s.Selected != nil && s.Selected.ID == "sub-1" {
		t.Fatalf("queued openSubagentSession callback repopulated revoked subagent after InvalidateReading")
	}

	// 3. project_queue.go 401 on message-summary must trigger InvalidateReading clearing UnreadKnowledge.
	p := a.access.Directory.Projects[0]
	q := a.projectQueueStateFor(p)
	q.UnreadPreview = []Item{{ID: "old-u", Dataset: "ds-1", Kind: "知识"}}
	q.ServerUnreadKnown = true
	q.ServerUnreadCount = 4
	queueStatus.Store(http.StatusUnauthorized)
	a.loadProjectQueue(q, p)
	drainReading(t, updates, func() bool { return !q.Loading })
	if len(q.UnreadPreview) != 0 || q.ServerUnreadKnown || q.ServerUnreadCount != 0 {
		t.Fatalf("project_queue 401 failed to invalidate cached unread state: known=%v cnt=%d items=%d", q.ServerUnreadKnown, q.ServerUnreadCount, len(q.UnreadPreview))
	}

	// 4a. loadMoreSubagents 400 invalid_cursor clears dead cursor.
	parentLoaded := parent
	parentLoaded.Subagents = []Item{sub}
	parentLoaded.SubagentsHasMore = true
	parentLoaded.SubagentsNextCursor = "dead-cur"
	s.Items = []Item{parentLoaded}
	s.Selected = &parentLoaded
	childStatus.Store(http.StatusBadRequest)
	a.loadMoreSubagents(s, parentLoaded)
	drainReading(t, updates, func() bool { return s.Selected == nil || !s.Selected.SubagentsLoading })
	if s.Selected == nil || s.Selected.SubagentsNextCursor != "" || s.Error == "" {
		t.Fatalf("loadMoreSubagents 400 invalid_cursor must clear cursor and surface error: sel=%+v err=%q", s.Selected, s.Error)
	}

	// 4b. loadMoreSubagents 401 clears Selected AND scrubs cached Subagents/cursor/count on pane item.
	parentLoaded.Subagents = []Item{sub}
	parentLoaded.SubagentsHasMore = true
	parentLoaded.SubagentsNextCursor = "cur-2"
	parentLoaded.SubagentTotalCount = 5
	s.Items = []Item{parentLoaded}
	s.Selected = &parentLoaded
	childStatus.Store(http.StatusUnauthorized)
	a.loadMoreSubagents(s, parentLoaded)
	drainReading(t, updates, func() bool { return s.Selected == nil || !s.Selected.SubagentsLoading })
	if s.Selected != nil || len(s.Items) != 1 || s.Items[0].ReadingState != "unavailable" || len(s.Items[0].Subagents) != 0 || s.Items[0].SubagentsHasMore || s.Items[0].SubagentsNextCursor != "" || s.Items[0].SubagentTotalCount != 0 {
		t.Fatalf("loadMoreSubagents 401 must clear Selected and scrub item Subagents, got sel=%v item=%+v", s.Selected, s.Items[0])
	}
}
