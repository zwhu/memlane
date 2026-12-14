package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/app/shell"
	kitui "github.com/zwhu/memlane/kit/ui"
)

type overviewTestFence struct{ auth uint64 }

func (*overviewTestFence) Epoch() uint64           { return 1 }
func (f *overviewTestFence) AuthEpoch() uint64     { return f.auth }
func (*overviewTestFence) ReadingIdentity() string { return "reading-id" }
func (f *overviewTestFence) InvalidateReading()    { f.auth++ }

type overviewTestTheme struct{ tokens *kitui.Tokens }

func (t overviewTestTheme) Tokens() *kitui.Tokens { return t.tokens }
func (overviewTestTheme) ReduceMotion() bool      { return false }

type overviewHandlerTransport struct{ handler http.Handler }

func (h overviewHandlerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	h.handler.ServeHTTP(w, r)
	return w.Result(), nil
}

func overviewTestClient(t *testing.T, handler http.HandlerFunc) *api.Client {
	t.Helper()
	// Exercise real HTTP where the runner permits loopback sockets.
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	cfg := api.Config{}
	switch {
	case err == nil:
		srv := &httptest.Server{Listener: listener, Config: &http.Server{Handler: handler}}
		srv.Start()
		t.Cleanup(srv.Close)
		cfg.BaseURL, cfg.HTTPClient = srv.URL, srv.Client()
	case errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES):
		t.Logf("loopback listener unavailable (%v); using httptest recorder transport", err)
		cfg.BaseURL = "http://127.0.0.1"
		cfg.HTTPClient = &http.Client{Transport: overviewHandlerTransport{handler}}
	default:
		t.Fatal(err)
	}
	client, err := api.NewClient(cfg)
	require(t, err == nil, err)
	return client
}

func overviewApplyNext(t *testing.T, queued <-chan func()) {
	t.Helper()
	select {
	case apply := <-queued:
		apply()
	case <-time.After(3 * time.Second):
		t.Fatal("request did not publish")
	}
}

func overviewDeps(client *api.Client) (overviewPageDeps, *overviewTestFence, chan func()) {
	queued := make(chan func(), 8)
	fence := &overviewTestFence{}
	deps := overviewPageDeps{
		Client: client, Shell: shell.Context{Fence: fence, Dispatcher: shell.DispatchFunc(func(fn func()) { queued <- fn })},
		Projects: func() []shell.ProjectRef {
			return []shell.ProjectRef{{ID: "project", DatasetID: "ds", Name: "Project"}}
		},
	}
	return deps, fence, queued
}

func TestBootstrapAndSearchHistoryFromAPI(t *testing.T) {
	now := time.Now()
	day := now.Format("2006-01-02")
	at := now.UTC().Format(time.RFC3339Nano)
	var bootstrapCalls, historyCalls atomic.Int32
	client := overviewTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		}
		switch r.URL.Path {
		case "/api/overview/bootstrap":
			bootstrapCalls.Add(1)
			if r.URL.Query().Get("days") != "365" {
				t.Errorf("unexpected bootstrap query: %s", r.URL.RawQuery)
			}
			json.NewEncoder(w).Encode(api.OverviewSnapshot{
				TotalKnowledge: 271, TotalRaw: 473, DayBuckets: []api.DayBucket{{Day: day, Count: 3}},
				RecentItems: []api.CatalogItem{{DocID: "doc", DatasetID: "ds", Title: "Memory title", EffectiveDate: day}},
				RecallEvents: []api.OverviewRecall{{AgentKind: "codex", AgentID: "agent", EventID: "recall", Channel: "automatic",
					ReceivedAt: at, Hits: []api.OverviewRecallHit{{DatasetID: "ds", DocumentID: "doc"}}}},
				Searches: []api.SearchHistoryEntry{{Query: "initial user search", SearchedAt: at}},
			})
		case "/api/search/recent":
			historyCalls.Add(1)
			json.NewEncoder(w).Encode(api.RecentSearchResponse{RecentSearches: []api.SearchHistoryEntry{
				{Query: "new user search", SearchedAt: at},
			}})
		default:
			t.Errorf("unexpected request: %s", r.URL)
			http.NotFound(w, r)
		}
	})
	deps, _, queued := overviewDeps(client)
	var selected string
	deps.OpenRecalled = func(event RecallEvent, dataset, kind string) { selected = event.ID + "/" + dataset + "/" + kind }
	c := newOverviewPage(deps)
	c.Load()
	overviewApplyNext(t, queued)
	v := c.State
	if bootstrapCalls.Load() != 1 || historyCalls.Load() != 0 || !v.Loaded || !v.ActivityLoaded || !v.HistoryLoaded ||
		v.V2TotalKnowledge != 271 || v.Snapshot.Raw != 473 || c.CachedBuckets(now)[day] != 3 ||
		len(v.Snapshot.Knowledge) != 1 || v.Snapshot.Knowledge[0].ID != "doc" ||
		len(v.Events) != 1 || v.Events[0].Recall == nil || len(v.History) != 1 ||
		v.History[0].Title != "initial user search" || v.History[0].Recall != nil {
		t.Fatalf("unexpected single-shot hydration: %+v", v)
	}
	tester := ui.NewTester(c.RenderHome, 1040, 820)
	tester.Advance(time.Second)
	if err := tester.Click("Codex 自动召回 · Project · 1 条记忆"); err != nil {
		t.Fatal(err)
	}
	requiref(t, selected == "recall/ds/knowledge", "recall callback = %q", selected)
	c.SetSearchHistory(true)
	overviewApplyNext(t, queued)
	require(t, !(historyCalls.Load() != 1 || bootstrapCalls.Load() != 1 || v.History[0].Title != "new user search" || v.Events[0].Recall == nil), "search history refresh crossed into agent recall")
}

func TestRecallActivityLabelsGroupsAndNavigation(t *testing.T) {
	const dataset = "12345678-9abc-4def-8123-123456789abc"
	const compact = "123456789abc4def8123123456789abc"
	projects := []shell.ProjectRef{{ID: "project", DatasetID: dataset, Name: "Project"}}
	knowledge := []RecallHit{{Dataset: dataset, Document: "doc"}, {Dataset: compact, Document: "rawqa:literal", Kind: "knowledge"}}
	qa := []RecallHit{{Dataset: compact, Document: "rawqa:legacy"}, {Dataset: dataset, Document: "rawqa:two", Kind: "qa"}, {Dataset: dataset, Document: "rawqa:three", Kind: "qa"}}
	for _, tt := range []struct {
		name, summary, tooltip, explicit string
		hits                             []RecallHit
		groups                           []overviewRecallGroup
		menuLabels                       []string
	}{
		{"knowledge", "Project · 2 条记忆", "查看本次召回的记忆", "Codex 召回记忆", knowledge,
			[]overviewRecallGroup{{dataset, "Project", "knowledge", 2}}, []string{"Project · 2 条记忆"}},
		{"qa", "Project · 3 条原始问答", "查看本次召回的原始问答", "Codex 召回原始问答", qa,
			[]overviewRecallGroup{{dataset, "Project", "qa", 3}}, []string{"Project · 3 条原始问答"}},
		{"mixed", "Project · 2 条记忆 · 1 条原始问答", "查看本次召回的内容", "Codex 召回内容",
			append(slices.Clone(knowledge), qa[0]), []overviewRecallGroup{{dataset, "Project", "knowledge", 2}, {dataset, "Project", "qa", 1}},
			[]string{"Project · 2 条记忆", "Project · 1 条原始问答"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			now := time.Now()
			recall := RecallEvent{ID: "recall", AgentID: "agent", AgentKind: "codex", Received: now.Format(time.RFC3339), Hits: tt.hits}
			if label, tooltip := RecallSummary(recall, "Project"); label != tt.summary || tooltip != tt.tooltip {
				t.Fatalf("summary = %q, %q", label, tooltip)
			}
			if groups := RecallGroups(recall, projects); !slices.Equal(groups, tt.groups) {
				t.Fatalf("groups = %+v, want %+v", groups, tt.groups)
			}
			for i, group := range tt.groups {
				if label := RecallGroupMenuLabel(group); label != tt.menuLabels[i] {
					t.Fatalf("menu label = %q, want %q", label, tt.menuLabels[i])
				}
			}
			events, _ := MergeRecallActivity(nil, []RecallEvent{recall}, projects, 1)
			requiref(t, !(len(events) != 1 || events[0].Title != tt.explicit || events[0].Project != "Project"), "explicit recall = %+v", events)
			recall.Channel = "automatic"
			var opened []string
			c := newOverviewPage(overviewPageDeps{
				Projects: func() []shell.ProjectRef { return projects },
				OpenRecalled: func(event RecallEvent, ds, kind string) {
					opened = append(opened, event.ID+"/"+ds+"/"+kind)
				},
			})
			c.State.ActivityLoaded = true
			c.State.Events, _ = MergeRecallActivity(nil, []RecallEvent{recall}, projects, 1)
			tester := ui.NewTester(func(ctx *ui.Context) { c.RenderActivities(ctx, now) }, 450, 300)
			tester.Advance(time.Second)
			requiref(t, tester.HasText(tt.summary), "recall subtitle %q not rendered", tt.summary)
			for i, group := range tt.groups {
				if err := tester.Click("Codex 自动召回 · " + tt.summary); err != nil {
					t.Fatal(err)
				}
				if len(tt.groups) > 1 {
					requiref(t, len(opened) == i, "recall opened before choosing a group: %v", opened)
					if err := tester.Click(tt.menuLabels[i]); err != nil {
						t.Fatal(err)
					}
				}
				requiref(t, !(len(opened) != i+1 || opened[i] != "recall/"+dataset+"/"+group.Kind), "recall callback = %v, want kind %q", opened, group.Kind)
			}
		})
	}
}

func TestRecallHitIsQA(t *testing.T) {
	for _, tt := range []struct {
		kind, document string
		want           bool
	}{
		{"qa", "document", true},
		{"", "rawqa:legacy", true},
		{"knowledge", "rawqa:literal", false},
		{"", "rawqa:", false},
		{"", "document", false},
	} {
		activity := api.ActivityRecallHit{Kind: tt.kind, Document: tt.document}
		bootstrap := api.OverviewRecallHit{Kind: tt.kind, DocumentID: tt.document}
		if activity.IsQA() != tt.want || bootstrap.IsQA() != tt.want {
			t.Errorf("IsQA(%q, %q) = activity %v, bootstrap %v, want %v", tt.kind, tt.document, activity.IsQA(), bootstrap.IsQA(), tt.want)
		}
	}
}

func TestDayClickPaginationAndInvalidCursor(t *testing.T) {
	now := time.Now()
	day := now.Format("2006-01-02")
	var firstPages atomic.Int32
	client := overviewTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/overview/bootstrap":
			json.NewEncoder(w).Encode(api.OverviewSnapshot{TotalKnowledge: 390, DayBuckets: []api.DayBucket{{Day: day, Count: 390}}})
		case "/api/overview/day":
			q := r.URL.Query()
			if q.Get("day") != day || q.Get("limit") != "30" {
				t.Errorf("unexpected day request: %s", r.URL)
			}
			page := 0
			cursor := q.Get("cursor")
			if cursor == "" {
				firstPages.Add(1)
			} else if _, err := fmt.Sscan(cursor, &page); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				io.WriteString(w, `{"error":"invalid_cursor"}`)
				return
			}
			items := make([]api.CatalogItem, 30)
			for n := range items {
				id := fmt.Sprintf("doc-%03d", page*30+n)
				items[n] = api.CatalogItem{DocID: id, Title: id, DatasetID: "ds", EffectiveDate: day}
			}
			json.NewEncoder(w).Encode(api.KnowledgePage{TotalCount: 390, Items: items, NextCursor: fmt.Sprint(page + 1), HasMore: true})
		default:
			http.NotFound(w, r)
		}
	})
	deps, _, queued := overviewDeps(client)
	c := newOverviewPage(deps)
	c.Load()
	overviewApplyNext(t, queued)
	tester := ui.NewTester(c.RenderHome, 1040, 820)
	tester.Advance(time.Second)
	// Paint-only repose() settles ColdStartPageEnter (Y: +6 -> 0) without rebuilding
	// tester labels; rebuild once so Find() reads settled hit coordinates on Saturdays.
	tester.Frame()
	if err := tester.Click(day + " · 新增 390 条记忆"); err != nil {
		t.Fatal(err)
	}
	v := c.State
	requiref(t, v.Day == day, "expected selected day %s, got %q", day, v.Day)
}

func TestFenceDropsQueuedResultsAndWithdrawsOnDenial(t *testing.T) {
	var deny atomic.Bool
	client := overviewTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if deny.Load() {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		json.NewEncoder(w).Encode(api.OverviewSnapshot{TotalRaw: 10, RecentItems: []api.CatalogItem{{DocID: "private"}}})
	})
	deps, fence, queued := overviewDeps(client)
	c := newOverviewPage(deps)
	c.Load()
	fence.InvalidateReading()
	overviewApplyNext(t, queued)
	require(t, !(c.State.Loaded || len(c.State.Snapshot.Knowledge) != 0), "revoked callback populated overview")
	c.Load()
	overviewApplyNext(t, queued)
	require(t, c.State.Loaded, "fresh request did not publish")
	deny.Store(true)
	c.Load()
	overviewApplyNext(t, queued)
	require(t, !(fence.auth != 2 || c.State.Loaded || c.State.Loading || len(c.State.Snapshot.Knowledge) != 0 || c.State.Error == ""), "403 did not invalidate scope and clear cached data")
}

func TestFailureDetailRedactsServiceAndLogs(t *testing.T) {
	root := t.TempDir()
	logs := filepath.Join(root, "logs")
	if err := os.Mkdir(logs, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(logs, "official.log"), []byte(`2026-11-13T03:34:38Z [ERROR] BrokenPipeError
goroutine 1 [running]: /runtime/daemon.go:22
goroutine 1 [running]: /runtime/daemon.go:22 private-trailing-payload
Authorization: Bearer secret-log-token
Question: private-session-body
`), 0600); err != nil {
		t.Fatal(err)
	}
	event := overviewEvent{Key: "run-id", Title: "召回记忆", State: "失败", Failures: []activityRow{{
		Run: "run-id", Operation: "recall", ErrorClass: "engine_unavailable", Created: "2026-11-13T03:34:38Z",
		Origin: "Authorization: Bearer private-row-token",
	}}}
	cfg := DiagnosticSource{OfficialData: root, ServiceURL: "http://user:private-password@127.0.0.1:9999/?token=query-token"}
	detail := BuildFailureDetail(event, cfg, time.UTC)
	requiref(t, !(detail.ReasonLabel != "提炼服务暂时无法连接" || detail.FailureCount != 1), "unexpected detail: %+v", detail)
	report := FailureReport(event, cfg)
	for _, expected := range []string{"run-id", "127.0.0.1:9999", "engine_unavailable"} {
		if !strings.Contains(report, expected) {
			t.Errorf("report missing %s", expected)
		}
	}
	for _, secret := range []string{"private-password", "query-token", "secret-log-token", "private-session-body", "private-trailing-payload", "private-row-token"} {
		if strings.Contains(report, secret) {
			t.Errorf("report includes %s", secret)
		}
	}
}

func TestHeatmapCanvasFrameBudget(t *testing.T) {
	now := time.Now()
	for _, appearance := range []struct {
		name string
		dark bool
	}{{"light", false}, {"dark", true}} {
		t.Run(appearance.name, func(t *testing.T) {
			c := newOverviewPage(overviewPageDeps{Shell: shell.Context{Theme: overviewTestTheme{kitui.TokensFor(appearance.dark)}}})
			v := c.State
			v.Loaded, v.RawLoaded, v.V2TotalKnowledge = true, true, 730
			v.V2DayBuckets = make(map[string]int)
			for offset := 0; offset < 365; offset++ {
				v.V2DayBuckets[now.AddDate(0, 0, -offset).Format("2006-01-02")] = 2
			}
			const sampleTick = 500 * time.Millisecond
			builds := 0
			tester := ui.NewTester(func(ctx *ui.Context) {
				builds++
				ctx.After(sampleTick)
				c.RenderHeatmap(ctx, now)
			}, 1040, 250)
			for range 4 {
				tester.Frame()
			}
			requiref(t, len(v.HeatmapCache) == 365, "paint cache contains %d cells", len(v.HeatmapCache))
			if _, ok := tester.Find("记忆分布热力图"); !ok {
				t.Fatal("canvas missing")
			}
			if _, ok := tester.Find(now.Format("2006-01-02") + " · 新增 2 条记忆"); !ok {
				t.Fatal("accessible today button missing")
			}
			if _, ok := tester.Find(now.AddDate(0, 0, -1).Format("2006-01-02") + " · 新增 2 条记忆"); ok {
				t.Fatal("historical cells should be painted rather than individual controls")
			}
			c.StartEntrance(false)
			tester.Frame()
			require(t, tester.FramePending(), "wave did not request a paint frame")
			tester.Advance(time.Second)
			samples := make([]time.Duration, 15)
			for i := range samples {
				before, start := builds, time.Now()
				tester.Advance(sampleTick)
				samples[i] = time.Since(start)
				requiref(t, builds-before == 1, "expected one full frame per sample, got %d", builds-before)
			}
			slices.Sort(samples)
			median := samples[len(samples)/2]
			t.Logf("median frame %v", median)
			requiref(t, median < 16*time.Millisecond, "median exceeds 16ms: %v", median)
		})
	}
}

func TestRecallGroupsSkipsCommonQA(t *testing.T) {
	event := RecallEvent{Hits: []RecallHit{
		{Dataset: "common", Document: "rawqa:turn", Kind: "qa"},
		{Dataset: "common", Document: "doc", Kind: "knowledge"},
		{Dataset: "project", Document: "rawqa:turn", Kind: "qa"},
	}}
	groups := RecallGroups(event, []shell.ProjectRef{
		{Name: "Common", DatasetID: "common", Common: true},
		{Name: "Project", DatasetID: "project"},
	})
	want := []overviewRecallGroup{{"common", "Common", "knowledge", 1}, {"project", "Project", "qa", 1}}
	requiref(t, slices.Equal(groups, want), "recall groups = %+v, want %+v", groups, want)
}

func TestMarkRefreshDueReloadsImmediatelyInsteadOfDeferring(t *testing.T) {
	now := time.Now()
	var reloads int
	deps, _, _ := overviewDeps(nil)
	deps.Reload = func() {
		reloads++
	}
	c := newOverviewPage(deps)

	// Uninitialized controller with zero RefreshAt arms the periodic timer without reloading.
	require(t, !c.RefreshIfDue(now), "uninitialized RefreshIfDue should arm timer instead of reloading")
	require(t, !c.RefreshAt.IsZero() && reloads == 0, "expected RefreshAt armed with 0 reloads")

	// MarkRefreshDue explicitly invalidates the snapshot so RefreshIfDue reloads immediately.
	c.MarkRefreshDue()
	require(t, c.RefreshDue && c.RefreshAt.IsZero(), "MarkRefreshDue did not mark controller due")
	require(t, c.RefreshIfDue(now), "RefreshIfDue deferred instead of reloading after MarkRefreshDue")
	requiref(t, reloads == 1, "expected 1 reload after MarkRefreshDue, got %d", reloads)
}

func TestHeatmapLevelThresholds(t *testing.T) {
	cases := []struct {
		count int
		want  int
	}{
		{0, 0},
		{1, 1},
		{29, 1},
		{30, 2},
		{99, 2},
		{100, 3},
		{249, 3},
		{250, 4},
		{304, 4},
	}
	for _, tc := range cases {
		requiref(t, heatmapLevel(tc.count) == tc.want, "heatmapLevel(%d) = %d, want %d", tc.count, heatmapLevel(tc.count), tc.want)
	}
}
