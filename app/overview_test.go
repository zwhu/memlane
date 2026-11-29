package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
)

func readingControlConfig(t *testing.T, url string) *ProjectControlConfig {
	t.Helper()
	token := filepath.Join(t.TempDir(), "manager.token")
	if err := os.WriteFile(token, []byte("synthetic-management-test-token-"+token), 0600); err != nil {
		t.Fatal(err)
	}
	return &ProjectControlConfig{URL: url, ManagementTokenFile: token}
}

func TestOverviewBootstrapUsesScopedTotalsAndSourceDayBuckets(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Error("read-only request expected")
		}
		switch r.URL.Path {
		case "/v1/capabilities":
			json.NewEncoder(w).Encode(ControlCapabilities{ReadingContract: readingContract})
		case "/v1/overview/bootstrap":
			calls++
			if r.URL.Query().Get("recent_limit") != "20" {
				t.Error("overview did not request a bounded recent list")
			}
			totalRaw := 110
			json.NewEncoder(w).Encode(v2OverviewBootstrapResponse{
				TotalKnowledgeCount: 103, TotalRawCount: &totalRaw,
				Projects:   []v2OverviewProjectSummary{{DatasetID: "p", SessionCount: 102, RawDocCount: 1}, {DatasetID: "code", RawDocCount: 7}},
				DayBuckets: []v2OverviewDayBucket{{Day: "2026-11-13", Count: 103}},
				RecentItems: []v2KnowledgeItem{
					{DocID: "lesson", DatasetID: "p", EffectiveDate: "2026-11-13", CreatedAt: "2026-11-16T23:00:00"},
					{DocID: "unrelated", DatasetID: "code"},
				},
			})
		default:
			t.Errorf("out of scope request %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	cfg := Config{ServiceURL: server.URL, ProjectControl: readingControlConfig(t, server.URL),
		Projects: []Project{{Dataset: "p", CodeDataset: "code"}, {Dataset: "p"}}, Common: []Project{{Dataset: "p"}}}
	a := New(cfg, nil)
	a.access.Loaded = true
	updates := make(chan func(), 16)
	a.Update = func(fn func()) { updates <- fn }
	a.loadOverview()
	drainReading(t, updates, func() bool { return !a.overviewState.Loading && !a.overviewState.ActivityLoading })
	v := a.overviewState
	if calls != 1 || v.Error != "" || v.V2TotalKnowledge != 103 || v.Snapshot.Raw != 103 ||
		len(v.Snapshot.Knowledge) != 1 || v.Snapshot.Knowledge[0].ID != "lesson" ||
		v.V2DayBuckets["2026-11-13"] != 103 || v.V2DayBuckets["2026-11-16"] != 0 {
		t.Fatalf("unexpected overview bootstrap: calls=%d state=%+v", calls, v)
	}
}

func TestOverviewBootstrapFirstUseAndProtectedDirectory(t *testing.T) {
	transport := queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/capabilities":
			json.NewEncoder(w).Encode(ControlCapabilities{ReadingContract: readingContract})
		case "/v1/overview/bootstrap":
			fmt.Fprint(w, `{"generation":1,"first_use_days":42,"day_buckets":[{"day":"2026-03-08","count":1}]}`)
		default:
			http.NotFound(w, r)
		}
	})
	a := New(Config{ServiceURL: coldStartTestURL, ProjectControl: readingControlConfig(t, coldStartTestURL),
		ClientStateFile: filepath.Join(t.TempDir(), "client-state.json")}, nil)
	a.Client.HTTP = &http.Client{Transport: transport}
	updates := make(chan func(), 32)
	a.Update = func(fn func()) { updates <- fn }
	directory := AccessDirectory{Projects: []AccessProject{
		{ID: "visible", Name: "Visible", Dataset: "project"},
		{ID: "profiles-by-name", Name: "ml-user-profiles", Dataset: "profiles"},
		{ID: "profiles-by-dataset-name", Name: "Profiles", DatasetName: "ml-user-profiles"},
		{ID: "protected-by-server", Name: "Protected", Protected: true},
	}}
	a.applyAccessDirectory(directory)
	if got := a.access.Directory.Projects; len(got) != 1 || got[0].ID != "visible" {
		t.Fatalf("access directory projects = %+v", got)
	}
	if got := a.Config.Projects; len(got) != 1 || got[0].ID != "visible" {
		t.Fatalf("sidebar projects = %+v", got)
	}
	if directory.Projects[1].ID != "profiles-by-name" {
		t.Fatal("filter mutated the caller's directory")
	}
	a.loadOverview()
	drainReading(t, updates, func() bool { return !a.overviewState.Loading })
	if !a.overviewState.Loaded {
		t.Fatalf("bootstrap failed: %s", a.overviewState.Error)
	}
	now := time.Now()
	if days, err, ready := a.overviewFirstUseDays(now); days != 42 || err != nil || !ready {
		t.Fatalf("bootstrap fallback = %d, %v, %v", days, err, ready)
	}
	drainReading(t, updates, func() bool { return a.overviewFirstUse.Err != nil })
	if days, err, ready := a.overviewFirstUseDays(now); days != 42 || err != nil || !ready {
		t.Fatalf("bootstrap fallback after client-state error = %d, %v, %v", days, err, ready)
	}
	view := ui.NewTester(a.overviewHome, 1200, 820)
	view.Frame()
	if !view.HasText("42") || view.HasText("使用时间暂不可用。") {
		t.Fatalf("overview did not render the bootstrap fallback: %v", view.Texts())
	}
	a.overviewFirstUse.FallbackDays = 0
	a.overviewState.V2DayBuckets = map[string]int{now.AddDate(0, 0, -2).Format(time.DateOnly): 1, "invalid": 1}
	if days, err, ready := a.overviewFirstUseDays(now); days != 3 || err != nil || !ready {
		t.Fatalf("day bucket fallback = %d, %v, %v", days, err, ready)
	}
}

func TestOverviewFirstUseCalendarAndMissingState(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "client-state.json")
	c := Config{ConfigFile: filepath.Join(root, "runtime.json")}
	if _, err := firstUseDays(c, time.Now()); err == nil {
		t.Fatal("missing state must not invent day")
	}
	state := firstUseState{Version: 1, Completed: "2026-03-08T07:00:00Z", Date: "2026-03-08", Zone: "America/New_York"}
	b, _ := json.Marshal(state)
	os.WriteFile(path, b, 0600)
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	for _, check := range []struct {
		date string
		want int
	}{{"2026-03-08", 1}, {"2026-03-09", 2}, {"2026-03-07", 1}} {
		now, _ := time.ParseInLocation("2006-01-02", check.date, loc)
		got, err := firstUseDays(c, now)
		if err != nil || got != check.want {
			t.Fatalf("%s got %d %v", check.date, got, err)
		}
	}
	state.Date = "bad"
	b, _ = json.Marshal(state)
	os.WriteFile(path, b, 0600)
	if _, err := firstUseDays(c, time.Now()); err == nil {
		t.Fatal("invalid date accepted")
	}
}

func TestOverviewActivityGroupsRunsAndNeverAssumesBackgroundCompletion(t *testing.T) {
	projects := []Project{{Dataset: "p", Name: "Project"}}
	rows := []activityRow{
		{ID: "start", Run: "run", Dataset: "p", Pipeline: "memify_pipeline", Status: "DATASET_PROCESSING_STARTED", Created: "2026-11-13T01:00:00Z"},
		{ID: "done", Run: "run", Dataset: "p", Pipeline: "memify_pipeline", Status: "DATASET_PROCESSING_COMPLETED", Outcome: "succeeded", Created: "2026-11-13T01:01:00Z"},
		{ID: "bg", Run: "background", Dataset: "p", Operation: "remember", Background: true, Outcome: "succeeded", Created: "2026-11-13T02:00:00Z"},
		{ID: "child", Run: "child-run", Parent: "background", Dataset: "p", Pipeline: "add_pipeline", Status: "DATASET_PROCESSING_COMPLETED", Created: "2026-11-13T02:01:00Z"},
		{ID: "fail", Run: "recall", Operation: "recall", Outcome: "failed", Created: "2026-11-13T03:00:00Z"},
		{ID: "other", Run: "other", Dataset: "unrelated", Operation: "recall", Outcome: "succeeded", Created: "2026-11-13T04:00:00Z"},
	}
	events := aggregateActivity(rows, projects)
	if len(events) != 3 {
		t.Fatalf("events=%+v", events)
	}
	if events[0].Title != "召回记忆" || events[0].State != "失败" || events[0].Project != "全局" {
		t.Fatalf("failed recall lost: %+v", events[0])
	}
	if events[1].State != "已启动" {
		t.Fatalf("background accepted became completion: %+v", events[1])
	}
	if events[2].State != "已完成" {
		t.Fatalf("terminal run missing: %+v", events[2])
	}
}

func TestOverviewActivityReadsBeyondOnePageAndFiltersScope(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		rows := []activityRow{}
		for i := offset; i < min(offset+100, 125); i++ {
			dataset := "other"
			if i >= 100 {
				dataset = "p"
			}
			rows = append(rows, activityRow{ID: fmt.Sprint(i), Run: fmt.Sprint("run", i), Dataset: dataset, Operation: "remember", Outcome: "succeeded", Created: time.Date(2026, 11, 13, 0, 0, 0, 0, time.UTC).Add(-time.Duration(i) * time.Minute).Format(time.RFC3339)})
		}
		json.NewEncoder(w).Encode(rows)
	}))
	defer server.Close()
	events, more, err := (Client{Config: Config{ProjectControl: readingControlConfig(t, server.URL), Projects: []Project{{Dataset: "p", Name: "P"}}}}).overviewActivity(context.Background(), 20)
	if err != nil || calls != 2 || len(events) != 20 || !more {
		t.Fatalf("events=%d calls=%d more=%v err=%v", len(events), calls, more, err)
	}
}

func TestCompletedBackgroundOperationUsesOfficialEndTime(t *testing.T) {
	row := activityRow{ID: "dcim-improve", Operation: "improve", Background: true, Outcome: "succeeded"}
	if activityState(row) != "已启动" {
		t.Fatal("submission alone was treated as completed")
	}
	row.Ended = "unknown"
	if activityState(row) != "已启动" {
		t.Fatal("invalid timestamp was treated as completion")
	}
	row.Ended = "2026-11-15T01:51:05.610946"
	if activityState(row) != "已完成" {
		t.Fatal("completed background operation still shows started")
	}
	row.Outcome = "failed"
	if activityState(row) != "失败" {
		t.Fatal("end time hid failure")
	}
}

func TestOverviewActivityUsesSingleLargePageAndLinearAggregation(t *testing.T) {
	calls := 0
	var gotLimit string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		gotLimit = r.URL.Query().Get("limit")
		limit, _ := strconv.Atoi(gotLimit)
		if limit <= 0 {
			limit = 100
		}
		rows := make([]activityRow, 0, limit)
		base := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
		for i := 0; i < limit; i++ {
			runID := fmt.Sprintf("run-%d", i/3)
			rows = append(rows, activityRow{
				ID:        fmt.Sprintf("id-%d", i),
				Run:       runID,
				Dataset:   "p",
				Operation: "improve",
				Outcome:   "succeeded",
				Created:   base.Add(-time.Duration(i) * time.Second).Format(time.RFC3339),
			})
		}
		json.NewEncoder(w).Encode(rows)
	}))
	defer server.Close()
	events, more, err := (Client{Config: Config{ProjectControl: readingControlConfig(t, server.URL), Projects: []Project{{Dataset: "p", Name: "P"}}}}).overviewActivity(context.Background(), 50)
	if err != nil || calls != 1 || gotLimit != "250" || len(events) != 50 || !more {
		t.Fatalf("expected 1 single page with limit=250: calls=%d limit=%q events=%d more=%v err=%v", calls, gotLimit, len(events), more, err)
	}

	// Verify O(N) aggregateActivity handles 2000 parent/child rows quickly.
	projects := []Project{{Dataset: "p", Name: "P"}}
	many := make([]activityRow, 0, 2000)
	base := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 1000; i++ {
		rootID := fmt.Sprintf("root-%d", i)
		many = append(many,
			activityRow{ID: rootID, Run: rootID, Dataset: "p", Operation: "improve", Background: true, Outcome: "succeeded", Created: base.Add(-time.Duration(i) * time.Minute).Format(time.RFC3339)},
			activityRow{ID: fmt.Sprintf("child-%d", i), Run: fmt.Sprintf("child-%d", i), Parent: rootID, Dataset: "p", Pipeline: "memify_pipeline", Outcome: "failed", Created: base.Add(-time.Duration(i)*time.Minute + time.Second).Format(time.RFC3339)},
		)
	}
	t0 := time.Now()
	agg := aggregateActivity(many, projects)
	elapsed := time.Since(t0)
	if len(agg) != 1000 || agg[0].State != "失败" || len(agg[0].Failures) != 1 {
		t.Fatalf("unexpected aggregation: len=%d first=%+v", len(agg), agg[0])
	}
	if elapsed > 200*time.Millisecond {
		t.Fatalf("aggregateActivity too slow for 2000 rows: %v", elapsed)
	}
}

func TestOverviewStatsBatchByDatasetAndCancelOnLeave(t *testing.T) {
	for _, cancelled := range []bool{false, true} {
		calls := atomic.Int32{}
		started := make(chan struct{}, 4)
		ended := make(chan struct{}, 4)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			if r.URL.Path != "/v1/knowledge/recall-counts" {
				t.Error("overview used per-document endpoint", r.URL.Path)
			}
			started <- struct{}{}
			if cancelled {
				<-r.Context().Done()
				ended <- struct{}{}
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"started_at": "2026-11-14T02:00:00Z", "items": []any{}})
		}))
		token := filepath.Join(t.TempDir(), "token")
		os.WriteFile(token, []byte("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"), 0600)
		a := New(Config{Projects: []Project{{ID: "p", Dataset: "ds"}}, ProjectControl: &ProjectControlConfig{URL: server.URL, ManagementTokenFile: token}}, nil)
		a.page = "总览"
		updates := make(chan func(), 10)
		a.Update = func(fn func()) { updates <- fn }
		a.overviewState.Generation = 1
		for i := 0; i < 80; i++ {
			a.overviewState.Snapshot.Knowledge = append(a.overviewState.Snapshot.Knowledge, Item{ID: fmt.Sprint(i), Dataset: "ds", Kind: "知识"})
		}
		a.loadOverviewRecallStats(1)
		if cancelled {
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("batch never started")
			}
			a.navigate("图谱", 0)
			select {
			case <-ended:
			case <-time.After(time.Second):
				t.Fatal("leaving overview did not cancel request")
			}
		} else {
			drainReading(t, updates, func() bool { return a.overviewState.Snapshot.Knowledge[79].RecallStats != nil })
		}
		if calls.Load() != 1 {
			t.Fatal("overview expanded requests with row count", calls.Load())
		}
		if a.overviewState.RecallCancel != nil {
			a.overviewState.RecallCancel()
		}
		server.Close()
	}
}

func TestLeavingOverviewBeforeDirectoryCallbackCannotStartStats(t *testing.T) {
	stats := atomic.Int32{}
	releaseActivity := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/activity/pipeline-runs" {
			<-releaseActivity
			json.NewEncoder(w).Encode([]any{})
			return
		}
		if r.URL.Path == "/v1/knowledge/recall-events" {
			json.NewEncoder(w).Encode(map[string]any{"items": []any{}, "more": false})
			return
		}
		if r.URL.Path == "/v1/knowledge/recall-counts" {
			stats.Add(1)
			json.NewEncoder(w).Encode(map[string]any{"started_at": "2026-11-14T02:00:00Z", "items": []any{}})
			return
		}
		if r.URL.Path == "/api/v1/datasets/ds/data" {
			json.NewEncoder(w).Encode([]Document{{ID: "a", Dataset: "ds", Created: "2026-11-16T23:00:00", Metadata: map[string]any{"node_set": []any{"session_learnings"}}}})
			return
		}
		if r.URL.Path == "/api/v1/sessions" {
			json.NewEncoder(w).Encode(map[string]any{"sessions": []any{}, "has_more": false})
			return
		}
		json.NewEncoder(w).Encode([]any{})
	}))
	defer func() { close(releaseActivity); server.Close() }()
	token := filepath.Join(t.TempDir(), "token")
	os.WriteFile(token, []byte("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"), 0600)
	a := New(Config{ServiceURL: server.URL, Projects: []Project{{ID: "p", Dataset: "ds"}}, ProjectControl: &ProjectControlConfig{URL: server.URL, ManagementTokenFile: token}}, nil)
	a.page = "总览"
	a.access.Loaded = true
	updates := make(chan func(), 10)
	a.Update = func(fn func()) { updates <- fn }
	a.loadOverview()
	var late func()
	select {
	case late = <-updates:
	case <-time.After(3 * time.Second):
		t.Fatal("directory callback not queued")
	}
	a.navigate("图谱", 0)
	late()
	time.Sleep(30 * time.Millisecond)
	if stats.Load() != 0 {
		t.Fatal("late overview callback started stats after leaving", stats.Load())
	}
}

func TestOverviewOpenLocatesSecondPageAndScrollsToTarget(t *testing.T) {
	var pages atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/datasets/ds/documents/58/body" {
			body := "Target knowledge body."
			json.NewEncoder(w).Encode(v2DocumentBodyResponse{ID: "58", DatasetID: "ds", Body: &body})
			return
		}
		switch r.URL.Path {
		case "/v1/capabilities":
			json.NewEncoder(w).Encode(ControlCapabilities{ReadingContract: readingContract})
		case "/v1/projects/p/knowledge":
			if r.URL.Query().Get("anchor_doc_id") == "" {
				json.NewEncoder(w).Encode(v2ProjectKnowledgeResponse{})
				return
			}
			pages.Add(1)
			if r.URL.Query().Get("anchor_doc_id") != "58" || r.URL.Query().Get("limit") != "30" {
				t.Error("locator did not request the target's bounded page", r.URL)
			}
			resp := v2ProjectKnowledgeResponse{DatasetID: "ds", HasPrev: true, PrevCursor: "page-1", TotalFiltered: 60}
			for n := 30; n < 60; n++ {
				resp.Items = append(resp.Items, v2KnowledgeItem{DocID: fmt.Sprint(n), DatasetID: "ds", Title: fmt.Sprintf("Knowledge %d", n), PreviewText: fmt.Sprintf("Knowledge %d", n)})
			}
			json.NewEncoder(w).Encode(resp)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	a := New(Config{ServiceURL: server.URL, ProjectControl: readingControlConfig(t, server.URL), Projects: []Project{{ID: "p", Name: "project", Dataset: "ds"}}}, nil)
	a.access.Loaded = true
	updates := make(chan func(), 20)
	a.Update = func(fn func()) { updates <- fn }
	a.access.Next = time.Now().Add(time.Hour)
	d := Document{ID: "58", Dataset: "ds", Name: "Knowledge 58", Metadata: map[string]any{"node_set": []string{"session_learnings"}}}
	a.openOverviewItem(Item{ID: d.ID, Dataset: d.Dataset, Kind: "知识", Title: d.Name, Document: &d})
	s := a.state()
	drainReading(t, updates, func() bool { return !s.Loading && !s.Reading })
	if !s.Knowledge.HasPrev || s.Knowledge.PrevCursor != "page-1" || s.Selected == nil || s.Selected.ID != "58" || s.Error != "" || !containsReadingItem(s.Items, s.Selected.Key()) {
		t.Fatalf("overview did not locate the target page: offset=%d selected=%v error=%s", s.Offset, s.Selected, s.Error)
	}
	if pages.Load() != 1 || s.Selected.Body != "Target knowledge body." {
		t.Fatal("target page was never read")
	}
	tt := ui.NewTester(a.View, 1200, 820)
	tt.Advance(time.Second)
	tt.Frame()
	r, ok := tt.Find("Knowledge 58")
	if !ok || r.H <= 0 || r.Y < 96 || r.Y+r.H > 800 || s.ListSelection != 28 {
		t.Fatalf("target is not visible and selected: rect=%+v listSelection=%d texts=%v", r, s.ListSelection, tt.Texts())
	}
	a.load(s)
	drainReading(t, updates, func() bool { return !s.Loading && !s.Reading })
	if s.Selected == nil || s.Selected.ID != "58" || s.Error != "" {
		t.Fatal("refresh lost a located target", s.Error)
	}
}

func TestOverviewTitlesCoverAllTwentyDisplayedRows(t *testing.T) {
	var reads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reads.Add(1)
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/knowledge/"), "/")
		docID := ""
		if len(parts) >= 2 {
			docID = parts[1]
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"dataset_id":  "ds",
			"document_id": docID,
			"content":     "A real readable knowledge title.",
			"mime_type":   "text/plain",
		})
	}))
	defer server.Close()
	a := New(Config{ProjectControl: readingControlConfig(t, server.URL)}, nil)
	updates := make(chan func(), 25)
	a.Update = func(fn func()) { updates <- fn }
	for n := 0; n < 20; n++ {
		d := Document{ID: fmt.Sprint(n), Dataset: "ds", Name: "text_0123456789abcdef0123456789abcdef"}
		a.overviewState.Snapshot.Knowledge = append(a.overviewState.Snapshot.Knowledge, Item{ID: d.ID, Dataset: d.Dataset, Kind: "知识", Document: &d})
	}
	a.startRecentTitles(a.overviewState.Snapshot.Knowledge)
	drainReading(t, updates, func() bool {
		for _, row := range a.overviewState.Snapshot.Knowledge {
			if row.ReadingState != "ready" {
				return false
			}
		}
		return true
	})
	if reads.Load() != 20 || a.overviewState.Snapshot.Knowledge[19].Title != "A real readable knowledge title." {
		t.Fatal("displayed titles beyond the eighth row were skipped", reads.Load())
	}
}

func TestDetailTitleBackfillsOnlyMatchingOverviewVersion(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"dataset_id":  "ds",
			"document_id": "k",
			"content":     "Resolved title from the body.",
			"mime_type":   "text/plain",
		})
	}))
	defer server.Close()
	a := New(Config{ProjectControl: readingControlConfig(t, server.URL)}, nil)
	updates := make(chan func(), 4)
	a.Update = func(fn func()) { updates <- fn }
	d := Document{ID: "k", Dataset: "ds", Name: "text_0123456789abcdef0123456789abcdef", ContentHash: "version-a"}
	i := Item{ID: "k", Dataset: "ds", Kind: "知识", Title: "知识", Document: &d}
	a.overviewState.Snapshot.Knowledge = []Item{i}
	s := a.state()
	a.selectItem(s, i)
	drainReading(t, updates, func() bool { return !s.Reading })
	if a.overviewState.Snapshot.Knowledge[0].Title != "Resolved title from the body." {
		t.Fatal("detail title was not published to overview")
	}
	changed := d
	changed.ContentHash = "version-b"
	stale := i
	stale.Document, stale.Body, stale.BodyLoaded = &changed, "Different content.", true
	a.publishOverviewTitle(stale)
	if a.overviewState.Snapshot.Knowledge[0].Title != "Resolved title from the body." {
		t.Fatal("different-version title overwrote overview")
	}
}

func TestOverviewLocateReplyCannotOverrideANewSelection(t *testing.T) {
	started, release := make(chan struct{}, 1), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/capabilities" {
			json.NewEncoder(w).Encode(ControlCapabilities{ReadingContract: readingContract})
			return
		}
		if r.URL.Path == "/v1/datasets/ds/documents/new/body" {
			body := "New selected content."
			json.NewEncoder(w).Encode(v2DocumentBodyResponse{ID: "new", DatasetID: "ds", Body: &body})
			return
		}
		if r.URL.Path != "/v1/projects/p/knowledge" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("anchor_doc_id") != "old" {
			json.NewEncoder(w).Encode(v2ProjectKnowledgeResponse{})
			return
		}
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		json.NewEncoder(w).Encode(v2ProjectKnowledgeResponse{Items: []v2KnowledgeItem{{DocID: "old", DatasetID: "ds", Title: "old"}}})
	}))
	defer server.Close()
	a := New(Config{ServiceURL: server.URL, ProjectControl: readingControlConfig(t, server.URL), Projects: []Project{{ID: "p", Dataset: "ds"}}}, nil)
	a.access.Loaded = true
	updates := make(chan func(), 8)
	a.Update = func(fn func()) { updates <- fn }
	d := Document{ID: "old", Dataset: "ds", Name: "old"}
	a.openOverviewItem(Item{ID: "old", Dataset: "ds", Kind: "知识", Document: &d})
	s := a.state()
	<-started
	newDoc := Document{ID: "new", Dataset: "ds", Name: "new"}
	a.selectItem(s, Item{ID: "new", Dataset: "ds", Kind: "知识", Document: &newDoc})
	close(release)
	drainReading(t, updates, func() bool { return !s.Reading })
	deadline := time.NewTimer(30 * time.Millisecond)
	defer deadline.Stop()
	for {
		select {
		case fn := <-updates:
			fn()
		case <-deadline.C:
			if s.Selected == nil || s.Selected.ID != "new" || s.Selected.Body != "New selected content." || s.HomeAnchor != nil {
				t.Fatal("late locator replaced explicit new selection")
			}
			return
		}
	}
}

func TestOverviewLocateIgnoresCancelledDetailReply(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var rawCount atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/capabilities" {
			json.NewEncoder(w).Encode(ControlCapabilities{ReadingContract: readingContract})
			return
		}
		if r.URL.Path == "/v1/datasets/ds/documents/target/body" {
			if rawCount.Add(1) == 1 {
				close(started)
				<-r.Context().Done()
				return
			}
			body := "Located content."
			json.NewEncoder(w).Encode(v2DocumentBodyResponse{ID: "target", DatasetID: "ds", Body: &body})
			return
		}
		if r.URL.Path != "/v1/projects/p/knowledge" {
			http.NotFound(w, r)
			return
		}
		<-release
		json.NewEncoder(w).Encode(v2ProjectKnowledgeResponse{Items: []v2KnowledgeItem{{DocID: "target", DatasetID: "ds", Title: "target"}}})
	}))
	defer server.Close()
	a := New(Config{ServiceURL: server.URL, ProjectControl: readingControlConfig(t, server.URL), Projects: []Project{{ID: "p", Dataset: "ds"}}}, nil)
	a.page, a.kind = "知识", "知识"
	a.access.Loaded = true
	updates := make(chan func(), 8)
	a.Update = func(fn func()) { updates <- fn }
	d := Document{ID: "target", Dataset: "ds", Name: "Target"}
	i := Item{ID: d.ID, Dataset: d.Dataset, Kind: "知识", Document: &d}
	s := a.state()
	a.selectItem(s, i)
	<-started
	a.locateOverviewItem(s, i)
	select {
	case fn := <-updates:
		fn()
	case <-time.After(time.Second):
		close(release)
		t.Fatal("cancelled detail did not settle")
	}
	oldError := s.Error
	close(release)
	if oldError != "" {
		t.Fatal("cancelled detail polluted the locator", oldError)
	}
	drainReading(t, updates, func() bool { return !s.Loading && !s.Reading })
	if s.Error != "" || s.Selected == nil || s.Selected.ID != "target" {
		t.Fatal("location failed after cancelling detail", s.Error)
	}
}

func TestOverviewOpenAnchoredAtIndexZeroDoesNotAutoPrependAvalanche(t *testing.T) {
	var prevCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/capabilities":
			json.NewEncoder(w).Encode(ControlCapabilities{ReadingContract: readingContract})
		case strings.HasPrefix(r.URL.Path, "/v1/datasets/ds/documents/") && strings.HasSuffix(r.URL.Path, "/body"):
			docID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/datasets/ds/documents/"), "/body")
			body := "Body for " + docID
			json.NewEncoder(w).Encode(v2DocumentBodyResponse{ID: docID, DatasetID: "ds", Body: &body})
		case r.URL.Path == "/v1/projects/p/knowledge":
			q := r.URL.Query()
			if q.Get("direction") == "prev" {
				prevCalls.Add(1)
				resp := v2ProjectKnowledgeResponse{DatasetID: "ds", HasPrev: false, TotalFiltered: 126}
				for n := 66; n < 96; n++ {
					id := fmt.Sprintf("k-%03d", n)
					resp.Items = append(resp.Items, v2KnowledgeItem{DocID: id, DatasetID: "ds", Title: "Knowledge " + id, PreviewText: "Knowledge " + id})
				}
				json.NewEncoder(w).Encode(resp)
				return
			}
			if q.Get("anchor_doc_id") == "k-096" {
				// Match real gateway behavior: anchor_doc_id starts at index 0 with HasPrev=true.
				resp := v2ProjectKnowledgeResponse{DatasetID: "ds", HasPrev: true, PrevCursor: "prev-96", HasMore: true, NextCursor: "next-126", TotalFiltered: 126}
				for n := 96; n < 126; n++ {
					id := fmt.Sprintf("k-%03d", n)
					resp.Items = append(resp.Items, v2KnowledgeItem{DocID: id, DatasetID: "ds", Title: "Knowledge " + id, PreviewText: "Knowledge " + id})
				}
				json.NewEncoder(w).Encode(resp)
				return
			}
			json.NewEncoder(w).Encode(v2ProjectKnowledgeResponse{DatasetID: "ds"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	a := New(Config{ServiceURL: server.URL, ProjectControl: readingControlConfig(t, server.URL), Projects: []Project{{ID: "p", Name: "memlane", Dataset: "ds"}}}, nil)
	a.access.Loaded = true
	a.access.Next = time.Now().Add(time.Hour)
	updates := make(chan func(), 64)
	a.Update = func(fn func()) { updates <- fn }

	// Seed a stale catalog banner before jumping from Overview.
	a.navigate("知识", 0)
	s := a.state()
	drainReading(t, updates, func() bool { return !s.Loading })
	s.Knowledge.NewCatalogAvailable = true

	d := Document{ID: "k-096", Dataset: "ds", Name: "Knowledge k-096"}
	a.openOverviewItem(Item{ID: d.ID, Dataset: d.Dataset, Kind: "知识", Title: d.Name, Document: &d})
	s = a.state()
	drainReading(t, updates, func() bool { return !s.Loading && !s.Reading })

	if s.Knowledge.NewCatalogAvailable {
		t.Fatal("locateOverviewItem left stale NewCatalogAvailable banner visible")
	}
	if !s.Knowledge.HasPrev || len(s.Items) != 30 || s.Items[0].ID != "k-096" {
		t.Fatalf("unexpected anchored window: len=%d hasPrev=%v head=%v", len(s.Items), s.Knowledge.HasPrev, s.Items)
	}

	tt := ui.NewTester(a.View, 1200, 820)
	for range 8 {
		tt.Advance(100 * time.Millisecond)
		tt.Frame()
		for len(updates) > 0 {
			(<-updates)()
		}
	}
	if prevCalls.Load() != 0 {
		t.Fatalf("anchored view at index 0 auto-prepended %d times without user scroll", prevCalls.Load())
	}
	if s.ListSelection != 0 || s.Selected == nil || s.Selected.ID != "k-096" {
		t.Fatalf("anchored target lost selection: listSelection=%d selected=%v", s.ListSelection, s.Selected)
	}
	r, ok := tt.Find("Knowledge k-096")
	if !ok || r.H <= 0 || r.Y < 96 || r.Y+r.H > 800 {
		t.Fatalf("anchored target k-096 not visible in list: rect=%+v", r)
	}

	// Explicitly clicking "加载上一批" fetches one previous batch and keeps target selected & centered.
	a.prependKnowledgeBatchWithReveal(s, true)
	drainReading(t, updates, func() bool { return !s.Knowledge.Prepending })
	tt.Advance(100 * time.Millisecond)
	tt.Frame()
	if prevCalls.Load() != 1 || len(s.Items) != 60 || s.ListSelection != 30 {
		t.Fatalf("manual prepend mismatch: prevCalls=%d len=%d listSel=%d", prevCalls.Load(), len(s.Items), s.ListSelection)
	}
	r2, ok2 := tt.Find("Body for k-096")
	if !ok2 || r2.H <= 0 || r2.Y < 96 || r2.Y+r2.H > 800 {
		t.Fatalf("target k-096 drifted out of viewport after manual prepend: rect=%+v", r2)
	}
}

func TestScalingP1OverviewV2BootstrapAndDayDrilldown(t *testing.T) {
	token := p1TestTokenFile(t)
	today := time.Now().Format("2006-01-02")
	var dayCalls atomic.Int32
	var rebuildFail atomic.Bool

	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/capabilities":
			_ = json.NewEncoder(w).Encode(ControlCapabilities{
				APIVersions: []string{"v1"}, ReadingContract: readingContract,
				Features: []string{v2FeatureOverview},
			})
		case "/v1/overview/bootstrap":
			if rebuildFail.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "catalog_index_rebuilding"})
				return
			}
			if r.Header.Get(v2HeaderReadingIdentity) == "" {
				t.Errorf("missing reading identity header on /v1/overview/bootstrap")
			}
			if al := r.URL.Query().Get("activity_limit"); al != "50" {
				t.Errorf("expected activity_limit=50 (<=50), got %q", al)
			}
			_ = json.NewEncoder(w).Encode(v2OverviewBootstrapResponse{
				Generation:          42,
				LocalTZName:         "Asia/Shanghai",
				TotalKnowledgeCount: 50000,
				DayBuckets: []v2OverviewDayBucket{
					{Day: today, Count: 17},
					{Day: "2026-11-20", Count: 35},
				},
				Projects: []v2OverviewProjectSummary{
					{ProjectID: "p1", DatasetID: "ds-1", KnowledgeCount: 50000, RawDocCount: 1200, UnreadCount: 14, CatalogVersion: "cv-9"},
				},
				RecentItems: []v2KnowledgeItem{
					{DocID: "r1", DatasetID: "ds-1", ProjectID: "p1", Title: "最近记忆一", EffectiveDate: today, CreatedAt: today + "T08:00:00Z", Kind: "knowledge", PreviewText: "摘要一", IsUnread: true, RecallCount: 2},
				},
				RecallStartedAt: "2026-10-01T00:00:00Z",
			})
		case "/v1/overview/day":
			dayCalls.Add(1)
			cursor := r.URL.Query().Get("cursor")
			if cursor == "" {
				_ = json.NewEncoder(w).Encode(v2OverviewDayResponse{
					Day:        r.URL.Query().Get("day"),
					Generation: 42,
					TotalCount: 35,
					Items: []v2KnowledgeItem{
						{DocID: "d-p1", DatasetID: "ds-1", ProjectID: "p1", Title: "某日第1条", EffectiveDate: "2026-11-20", Kind: "knowledge", PreviewText: "页1摘要"},
					},
					NextCursor: "day-c2",
					HasMore:    true,
				})
				return
			}
			_ = json.NewEncoder(w).Encode(v2OverviewDayResponse{
				Day:        r.URL.Query().Get("day"),
				Generation: 42,
				TotalCount: 35,
				Items: []v2KnowledgeItem{
					{DocID: "d-p2", DatasetID: "ds-1", ProjectID: "p1", Title: "某日第2条", EffectiveDate: "2026-11-20", Kind: "knowledge", PreviewText: "页2摘要"},
				},
				NextCursor: "",
				HasMore:    false,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer control.Close()

	a, updates := p1TestApp(t, control.URL, control.URL, token)
	a.loadOverview()
	drainReading(t, updates, func() bool { return a.overviewState.Loaded && !a.overviewState.Loading })

	if !a.overviewState.V2Mode || a.overviewState.V2TotalKnowledge != 50000 || a.overviewState.Snapshot.Raw != 1200 {
		t.Fatalf("unexpected overview v2 state: v2=%v total=%d raw=%d", a.overviewState.V2Mode, a.overviewState.V2TotalKnowledge, a.overviewState.Snapshot.Raw)
	}
	if got := a.trayTodayMemoryCount(time.Now()); got != 17 {
		t.Fatalf("expected trayTodayMemoryCount=17 from V2DayBuckets, got %d", got)
	}
	if got := a.projectUnread(a.Config.Projects[0]); got != 14 {
		t.Fatalf("expected sidebar unread=14 from overview v2 project summary, got %d", got)
	}

	// Day drilldown page 1 + cursor page 2.
	a.selectOverviewDay("2026-11-20")
	drainReading(t, updates, func() bool { return !a.overviewState.DayLoading && len(a.overviewState.DayItems) == 1 })
	if a.overviewState.DayTotal != 35 || !a.overviewState.DayHasMore || a.overviewState.DayNextCursor != "day-c2" {
		t.Fatalf("unexpected day page 1 state: total=%d more=%v cursor=%q", a.overviewState.DayTotal, a.overviewState.DayHasMore, a.overviewState.DayNextCursor)
	}
	a.loadOverviewDayV2("2026-11-20", true)
	drainReading(t, updates, func() bool { return !a.overviewState.DayLoading && len(a.overviewState.DayItems) == 2 })
	if a.overviewState.DayHasMore || dayCalls.Load() != 2 {
		t.Fatalf("expected 2 day cursor calls and DayHasMore=false, got calls=%d more=%v", dayCalls.Load(), a.overviewState.DayHasMore)
	}

	// 503 catalog_index_rebuilding must Fail-Closed and NEVER fall back to /v1/overview/bootstrap.
	rebuildFail.Store(true)
	a.loadOverview()
	drainReading(t, updates, func() bool { return !a.overviewState.Loading })
	if !strings.Contains(a.overviewState.Error, "索引正在构建中") {
		t.Fatalf("expected rebuilding user error, got %q", a.overviewState.Error)
	}

}

// TestReviewFixOverviewRawCountKPIAndV2DayVirtualization verifies CC-P0-02 and GO-P1-04:
// 1. Overview Raw KPI includes session_count, common.raw_doc_count, and total_raw_count.
// 2. Overview V2 Day view renders via virtualized ui.List in Light & Dark modes with 0 body reads.
func TestReviewFixOverviewRawCountKPIAndV2DayVirtualization(t *testing.T) {
	// ui.NewTester shares MyGo's global scene.Atlas; keep UI raster tests sequential.
	projects := []Project{
		{ID: "p1", Name: "memlane", Dataset: "ds-1"},
		{ID: "common", Name: "通用记忆", Dataset: "ds-common"},
	}

	// Case A: explicit total_raw_count preferred when all server datasets allowed.
	snap1, _, _, _ := buildOverviewFromV2Bootstrap(projects, v2OverviewBootstrapResponse{
		TotalRawCount: intPtr(42),
		Projects:      []v2OverviewProjectSummary{{ProjectID: "p1", DatasetID: "ds-1", RawDocCount: 5, SessionCount: 38}},
		Common:        &v2OverviewCommonSummary{DatasetID: "ds-common", RawDocCount: 3},
	}, 50)
	if snap1.Raw != 42 {
		t.Fatalf("expected deduped total_raw_count=42, got %d", snap1.Raw)
	}

	// Case B: fallback sum when total_raw_count omitted includes RawDocCount + SessionCount + Common.RawDocCount.
	snap2, _, _, _ := buildOverviewFromV2Bootstrap(projects, v2OverviewBootstrapResponse{
		Projects: []v2OverviewProjectSummary{{ProjectID: "p1", DatasetID: "ds-1", RawDocCount: 5, SessionCount: 30}},
		Common:   &v2OverviewCommonSummary{DatasetID: "ds-common", RawDocCount: 3},
	}, 50)
	if snap2.Raw != 38 {
		t.Fatalf("expected summed raw count 38, got %d", snap2.Raw)
	}

	// Case C: V2 Day virtualization + zero secondary /raw reads in Light & Dark modes.
	var bodyHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyHits.Add(1)
		http.NotFound(w, r)
	}))
	defer srv.Close()

	a := New(Config{ServiceURL: srv.URL, Projects: projects[:1]}, nil)
	a.overviewState.ScopeKey = a.overviewScope()
	a.overview.RefreshAt = time.Now().Add(time.Hour)
	a.overviewState.Loaded = true
	a.overviewState.V2Mode = true
	a.overviewState.Day = "2026-11-21"
	a.overviewState.V2DayBuckets = map[string]int{"2026-11-21": 250}
	dayItems := make([]Item, 120)
	for i := range dayItems {
		doc := Document{ID: fmt.Sprintf("day-%03d", i), Dataset: "ds-1", FirstSourceDate: "2026-11-21"}
		dayItems[i] = Item{
			ID: doc.ID, Dataset: "ds-1", Kind: "知识",
			Title: fmt.Sprintf("当日记忆 %03d", i), Preview: "已有摘要",
			ReadingState: "ready", Document: &doc,
		}
	}
	a.overviewState.DayItems = dayItems
	a.overviewState.DayHasMore = true
	for _, pref := range []string{appearanceLight, appearanceDark} {
		a.setAppearancePreference(pref)
		tt := ui.NewTester(a.View, 1200, 820)
		tt.Frame()
		if !tt.HasText("当日记忆 000") || !tt.HasText("加载更多") {
			t.Fatalf("[%s] virtualized v2 day list did not render expected rows/load-more", pref)
		}
	}
	if bodyHits.Load() != 0 {
		t.Fatalf("expected 0 secondary body HTTP calls for v2 overview rows, got %d", bodyHits.Load())
	}
}

// TestReviewFixAnchorPositioningAndBidirectionalWindow300 verifies CC-P0-04 / GO-P1-03 / CC-P1-06:
// 1. locateOverviewItem passes anchor_doc_id and rejects 404 without prepending stale item.
// 2. Bidirectional <=300 sliding window supports downward append AND upward prepend.
// 3. 400 invalid_cursor resets to page 1 under the SAME filter without switching to legacy mode.
func TestReviewFixAnchorPositioningAndBidirectionalWindow300(t *testing.T) {

	var sawAnchor atomic.Value
	var sawPrevDir atomic.Bool
	var sawFrontTrimAnchor atomic.Value
	var invalidCursorOnce atomic.Bool
	invalidCursorOnce.Store(true)
	var resetFilterCategory atomic.Value
	var commonCallsMu sync.Mutex
	var commonCallLog []string

	makeV2Item := func(idx int) v2KnowledgeItem {
		return v2KnowledgeItem{
			DocID: fmt.Sprintf("k-%04d", idx), DatasetID: "ds-1", ProjectID: "p1",
			Title: fmt.Sprintf("记忆 %04d", idx), EffectiveDate: "2026-11-21",
			Kind: "knowledge", Category: "踩坑经验", LessonType: "pitfall",
			PreviewText: fmt.Sprintf("摘要 %04d", idx),
		}
	}
	makeCommonV2Item := func(idx int) v2KnowledgeItem {
		return v2KnowledgeItem{
			DocID: fmt.Sprintf("c-%04d", idx), DatasetID: "ds-common", ProjectID: "common-1",
			Title: fmt.Sprintf("通用记忆 %04d", idx), EffectiveDate: "2026-11-21",
			Kind: "knowledge", CommonCategory: "通用约定", Category: "通用约定",
			PreviewText: fmt.Sprintf("通用摘要 %04d", idx),
		}
	}

	enforceContract1 := func(w http.ResponseWriter, anchor, dir, cursor string) bool {
		if anchor != "" && cursor != "" {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_cursor"})
			return false
		}
		if dir == "prev" && cursor == "" && anchor == "" {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_cursor"})
			return false
		}
		return true
	}

	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/capabilities":
			_ = json.NewEncoder(w).Encode(ControlCapabilities{
				APIVersions: []string{"v1"}, ReadingContract: readingContract,
				Features: []string{v2FeatureKnowledgeCursor, v2FeatureCommonKnowledgeCursor, v2FeatureLocalBodyFastpath},
			})
		case "/v1/projects/p1/knowledge":
			q := r.URL.Query()
			anchor := q.Get("anchor_doc_id")
			dir := q.Get("direction")
			cursor := q.Get("cursor")
			if !enforceContract1(w, anchor, dir, cursor) {
				return
			}
			if anchor == "missing-doc" {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "document_not_found"})
				return
			}
			if cursor == "expired-cursor" && invalidCursorOnce.Swap(false) {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_cursor"})
				return
			}
			if cursor == "" && q.Get("category") != "" {
				resetFilterCategory.Store(q.Get("category"))
			}
			if anchor != "" && dir == "" {
				sawAnchor.Store(anchor)
				items := make([]v2KnowledgeItem, 0, 30)
				for i := 50; i < 80; i++ {
					items = append(items, makeV2Item(i))
				}
				_ = json.NewEncoder(w).Encode(v2ProjectKnowledgeResponse{
					ProjectID: "p1", DatasetID: "ds-1", TotalFiltered: 450,
					Items: items, PrevCursor: "prev-50", HasPrev: true, NextCursor: "next-80", HasMore: true,
				})
				return
			}
			if dir == "prev" {
				sawPrevDir.Store(true)
				if anchor != "" {
					sawFrontTrimAnchor.Store(anchor)
				}
				items := make([]v2KnowledgeItem, 0, 30)
				for i := 20; i < 50; i++ {
					items = append(items, makeV2Item(i))
				}
				_ = json.NewEncoder(w).Encode(v2ProjectKnowledgeResponse{
					ProjectID: "p1", DatasetID: "ds-1", TotalFiltered: 450,
					Items: items, PrevCursor: "prev-20", HasPrev: true, NextCursor: "next-50", HasMore: true,
				})
				return
			}
			items := make([]v2KnowledgeItem, 0, 30)
			for i := 0; i < 30; i++ {
				items = append(items, makeV2Item(i))
			}
			_ = json.NewEncoder(w).Encode(v2ProjectKnowledgeResponse{
				ProjectID: "p1", DatasetID: "ds-1", TotalFiltered: 450,
				Items: items, NextCursor: "next-30", HasMore: true,
			})
		case "/v1/common/knowledge":
			q := r.URL.Query()
			anchor := q.Get("anchor_doc_id")
			dir := q.Get("direction")
			cursor := q.Get("cursor")
			if !enforceContract1(w, anchor, dir, cursor) {
				return
			}
			commonCallsMu.Lock()
			commonCallLog = append(commonCallLog, fmt.Sprintf("dir=%s|cursor=%s|anchor=%s", dir, cursor, anchor))
			commonCallsMu.Unlock()
			switch {
			case anchor == "c-0065" && dir == "":
				items := make([]v2KnowledgeItem, 0, 30)
				for i := 50; i < 80; i++ {
					items = append(items, makeCommonV2Item(i))
				}
				_ = json.NewEncoder(w).Encode(v2CommonKnowledgeResponse{
					DatasetID: "ds-common", TotalFiltered: 200,
					Items: items, PrevCursor: "c-prev-50", HasPrev: true, NextCursor: "c-next-80", HasMore: true,
				})
			case cursor == "c-next-80":
				items := make([]v2KnowledgeItem, 0, 30)
				for i := 80; i < 110; i++ {
					items = append(items, makeCommonV2Item(i))
				}
				_ = json.NewEncoder(w).Encode(v2CommonKnowledgeResponse{
					DatasetID: "ds-common", TotalFiltered: 200,
					Items: items, PrevCursor: "c-prev-80", HasPrev: true, NextCursor: "c-next-110", HasMore: true,
				})
			case dir == "prev" && cursor == "c-prev-50":
				items := make([]v2KnowledgeItem, 0, 30)
				for i := 20; i < 50; i++ {
					items = append(items, makeCommonV2Item(i))
				}
				_ = json.NewEncoder(w).Encode(v2CommonKnowledgeResponse{
					DatasetID: "ds-common", TotalFiltered: 200,
					Items: items, PrevCursor: "c-prev-20", HasPrev: true, NextCursor: "c-next-50", HasMore: true,
				})
			default:
				items := make([]v2KnowledgeItem, 0, 30)
				for i := 0; i < 30; i++ {
					items = append(items, makeCommonV2Item(i))
				}
				_ = json.NewEncoder(w).Encode(v2CommonKnowledgeResponse{
					DatasetID: "ds-common", TotalFiltered: 200,
					Items: items, NextCursor: "c-next-30", HasMore: true,
				})
			}
		case "/v1/datasets/ds-1/documents/k-0065/body":
			_ = json.NewEncoder(w).Encode(v2DocumentBodyResponse{
				ID: "k-0065", DatasetID: "ds-1", Body: strPtr("锚点记忆全文 65"), Source: "local_fastpath",
			})
		case "/v1/datasets/ds-common/documents/c-0065/body":
			_ = json.NewEncoder(w).Encode(v2DocumentBodyResponse{
				ID: "c-0065", DatasetID: "ds-common", Body: strPtr("通用锚点记忆全文 65"), Source: "local_fastpath",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer control.Close()

	token := p1TempToken(t)
	a, updates := p1TestApp(t, control.URL, control.URL, token)
	a.page, a.kind = "知识", "知识"
	s := a.state()

	// 1. Anchor positioning fetches exact neighborhood containing k-0065 with PrevCursor/HasPrev.
	targetDoc := Document{ID: "k-0065", Dataset: "ds-1"}
	a.locateOverviewItem(s, Item{ID: "k-0065", Dataset: "ds-1", Kind: "知识", Document: &targetDoc})
	drainReading(t, updates, func() bool { return !s.Loading && !s.Locating && s.Loaded && !s.Reading })
	if got, _ := sawAnchor.Load().(string); got != "k-0065" {
		t.Fatalf("expected anchor_doc_id=k-0065, got %q", got)
	}
	if !s.Knowledge.HasPrev || s.Knowledge.PrevCursor != "prev-50" || s.Selected == nil || s.Selected.ID != "k-0065" {
		t.Fatalf("unexpected anchored pane state: hasPrev=%v prev=%q sel=%v", s.Knowledge.HasPrev, s.Knowledge.PrevCursor, s.Selected)
	}

	// 2. Anchor 404 surfaces explicit error without fabricating a row.
	missingDoc := Document{ID: "missing-doc", Dataset: "ds-1"}
	a.locateOverviewItem(s, Item{ID: "missing-doc", Dataset: "ds-1", Kind: "知识", Document: &missingDoc})
	drainReading(t, updates, func() bool { return !s.Loading && !s.Locating })
	if s.Error == "" {
		t.Fatalf("expected explicit error when anchor_doc_id returns 404")
	}

	// 3. Bidirectional sliding window: prependKnowledgeBatch after front-trim (PrevCursor=="")
	// MUST pass direction=prev&anchor_doc_id=<head.ID> (without cursor) per Contract #1.
	s.Error = ""
	s.Items = make([]Item, 300)
	for i := 0; i < 300; i++ {
		s.Items[i] = makeV2Item(50 + i).toItem("")
	}
	s.ListSelection = 10
	s.Knowledge.V2Mode = true
	s.Knowledge.HasPrev = true
	s.Knowledge.PrevCursor = "" // Simulates front-trimmed window!
	a.prependKnowledgeBatch(s)
	drainReading(t, updates, func() bool { return !s.Knowledge.Prepending })
	if !sawPrevDir.Load() || sawFrontTrimAnchor.Load() != "k-0050" || len(s.Items) != maxActiveListItems || s.Items[0].ID != "k-0020" || !s.More || s.ListSelection != 40 {
		t.Fatalf("front-trim bidirectional prepend failed: prevDir=%v anchor=%v len=%d head=%s more=%v sel=%d", sawPrevDir.Load(), sawFrontTrimAnchor.Load(), len(s.Items), s.Items[0].ID, s.More, s.ListSelection)
	}

	// 4. R2-GO-P1-04: V2 item with non-empty Title and EMPTY Preview must NOT block knowledgePage rendering.
	s.Items[0].Preview = ""
	s.Knowledge.Detail = false
	a.setAppearancePreference(appearanceLight)
	ttV2 := ui.NewTester(a.View, 1200, 820)
	ttV2.Frame()
	if !ttV2.HasText("记忆 0020") {
		t.Fatalf("V2 knowledge item with empty Preview failed to render in knowledgePage")
	}

	// 5. 400 invalid_cursor resets to page 1 under the SAME category filter without leaving V2Mode.
	s.Knowledge.CategoryFilter = "踩坑经验"
	s.Knowledge.NextCursor = "expired-cursor"
	s.More = true
	a.appendKnowledgeBatch(s)
	drainReading(t, updates, func() bool { return !s.Knowledge.Appending && !s.Loading && resetFilterCategory.Load() != nil })
	if !s.Knowledge.V2Mode || resetFilterCategory.Load() != "踩坑经验" {
		t.Fatalf("invalid_cursor must stay in V2Mode and reload same filter, v2=%v cat=%v", s.Knowledge.V2Mode, resetFilterCategory.Load())
	}

	// 6. CC2-P0-03: Common Knowledge deep-page anchor supports bidirectional paging:
	// locate(c-0065) -> next (80..109) -> prev (back to anchor 50..79, NOT page 1!) -> prev (20..49 via PrevCursor).
	a.page, a.kind, a.project = "通用知识", "知识", 0
	cs := a.state()
	commonTargetDoc := Document{ID: "c-0065", Dataset: "ds-common"}
	a.locateOverviewItem(cs, Item{ID: "c-0065", Dataset: "ds-common", Kind: "知识", CommonCategory: "通用约定", Document: &commonTargetDoc})
	drainReading(t, updates, func() bool { return !cs.Loading && !cs.Locating && cs.Loaded && !cs.Reading })
	if !cs.CommonV2Mode || !cs.CommonHasPrev || cs.CommonPrevCursor != "c-prev-50" || cs.Selected == nil || cs.Selected.ID != "c-0065" {
		t.Fatalf("unexpected common anchor state: v2=%v hasPrev=%v prev=%q sel=%v", cs.CommonV2Mode, cs.CommonHasPrev, cs.CommonPrevCursor, cs.Selected)
	}
	for _, pref := range []string{appearanceLight, appearanceDark} {
		a.setAppearancePreference(pref)
		tt := ui.NewTester(a.View, 1200, 820)
		tt.Frame()
		if !tt.HasText("通用摘要 0065") || !tt.HasText("通用锚点记忆全文 65") || !tt.HasText("上一页") || !tt.HasText("下一页") {
			t.Fatalf("[%s] common anchor view missing expected controls/item", pref)
		}
	}
	// Step next -> 80..109.
	a.stepCommonKnowledgeV2(cs, 1)
	drainReading(t, updates, func() bool { return !cs.Loading })
	if len(cs.Items) == 0 || cs.Items[0].ID != "c-0080" {
		t.Fatalf("common next page expected c-0080, got %+v", cs.Items)
	}
	// Step prev -> MUST return to anchor window 50..79 (NOT page 1!).
	a.stepCommonKnowledgeV2(cs, -1)
	drainReading(t, updates, func() bool { return !cs.Loading })
	if len(cs.Items) == 0 || cs.Items[0].ID != "c-0050" || !cs.CommonHasPrev || cs.CommonPrevCursor != "c-prev-50" {
		t.Fatalf("common prev from next expected anchor window c-0050, got head=%v hasPrev=%v prev=%q", cs.Items[0].ID, cs.CommonHasPrev, cs.CommonPrevCursor)
	}
	// Step prev AGAIN from CommonPageIndex==0 with CommonHasPrev==true -> MUST send direction=prev&cursor=c-prev-50 (20..49)!
	a.stepCommonKnowledgeV2(cs, -1)
	drainReading(t, updates, func() bool { return !cs.Loading })
	if len(cs.Items) == 0 || cs.Items[0].ID != "c-0020" {
		t.Fatalf("common prev past anchor expected c-0020, got %+v", cs.Items)
	}
	commonCallsMu.Lock()
	gotLog := append([]string(nil), commonCallLog...)
	commonCallsMu.Unlock()
	wantLog := []string{
		"dir=|cursor=|anchor=c-0065",
		"dir=next|cursor=c-next-80|anchor=",
		"dir=|cursor=|anchor=c-0065",
		"dir=prev|cursor=c-prev-50|anchor=",
	}
	if strings.Join(gotLog, ",") != strings.Join(wantLog, ",") {
		t.Fatalf("unexpected common bidirectional call sequence:\n got: %v\nwant: %v", gotLog, wantLog)
	}
}
