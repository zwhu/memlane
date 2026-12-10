package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
)

func TestNativeMemoryPresentationAndDirectDocumentDeduplicatesH1(t *testing.T) {
	// Native distilled memory: plain body with no legacy Cognee wrapper must not
	// report Unrecognized or fabricate missing basis fields.
	lessonItem := catalogItemToItem(api.CatalogItem{
		DatasetID:      "ds",
		DocID:          "mem-1",
		Kind:           "knowledge",
		MemoryKind:     "memory",
		Title:          "Memlane 桌面端限定纯 Go 与 MyGo 技术栈",
		DocLabel:       "Memlane 桌面端限定纯 Go 与 MyGo 技术栈",
		LessonType:     "constraint",
		SessionID:      "antigravity-sess-1",
		SourceEntryIDs: []string{"entry-42"},
		EffectiveDate:  "2026-12-06",
	}, "")
	lessonItem.Body = "Memlane 桌面端采用纯 Go + MyGo 原生界面，且全仓严禁新增 Python。"
	lessonItem.BodyLoaded = true
	p := itemPresentation(lessonItem)
	requiref(t, !p.Unrecognized && p.VisibleBody == lessonItem.Body, "native lesson marked unrecognized: %+v", p)
	requiref(t, len(lessonItem.SourceEntryIDs) == 1 && lessonItem.SourceEntryIDs[0] == "entry-42", "source_entry_ids not preserved: %+v", lessonItem.SourceEntryIDs)
	fields := BasisFields(false, lessonItem.Document.Metadata)
	requiref(t, len(fields) == 1 && fields[0].Value == "约束条件", "unexpected fabricated basis fields: %+v", fields)

	// Direct memory via remember(kind="document"): no session_id, duplicate H1 stripped,
	// no provenance footer or "未记录可定位的会话出处".
	directItem := catalogItemToItem(api.CatalogItem{
		DatasetID:     "ds",
		DocID:         "direct-1",
		Kind:          "knowledge",
		MemoryKind:    "direct",
		Title:         "CUA E2E 验证测试记录",
		DocLabel:      "CUA E2E 验证测试记录",
		EffectiveDate: "2026-12-06",
	}, "")
	directItem.Body = "# CUA E2E 验证测试记录\n\n这是直接保存的正文内容。"
	directItem.BodyLoaded = true
	dp := itemPresentation(directItem)
	requiref(t, !dp.Unrecognized, "direct memory marked unrecognized: %+v", dp)
	requiref(t, dp.VisibleBody == "这是直接保存的正文内容。", "duplicate H1 not stripped: %q", dp.VisibleBody)
	requiref(t, !lessonWithoutSource(directItem) && !hasDetailTail(directItem), "direct memory should not show session provenance tail")
}

func TestSwitchProjectTabClearsInlineSourceProvenance(t *testing.T) {
	a := projectUIFixture()
	a.page, a.kind, a.project = "知识", "知识", 0
	s := a.state()
	origin := *s.Selected
	sess := Session{ID: "antigravity-src-1", Dataset: origin.Dataset, Agent: "antigravity"}
	s.History = []Item{origin}
	s.Selected = &Item{ID: sess.ID, Dataset: origin.Dataset, Kind: "会话", Session: &sess}
	s.SourcePage = &SessionHistoryPage{SessionDetail: SessionDetail{Session: sess}}

	a.switchProjectKind("原始记录")
	kPane := a.paneFor(appRoute{Page: "知识", Project: 0, Kind: "知识"}.Key())
	requiref(t, len(kPane.History) == 0, "inline source history leaked across tab switch: %+v", kPane.History)
	requiref(t, kPane.Selected != nil && kPane.Selected.ID == origin.ID, "original memory not restored on tab switch: %+v", kPane.Selected)
	requiref(t, kPane.SourcePage == nil, "stale source session page remained attached")
}

func TestSourceContextAnchorsExactQAEntry(t *testing.T) {
	a := projectUIFixture()
	a.page, a.kind, a.project = "知识", "知识", 0
	s := a.state()
	origin := *s.Selected
	origin.SourceEntryIDs = []string{"entry-uuid-2"}
	sess := Session{ID: "antigravity-src-2", Dataset: origin.Dataset, Agent: "antigravity"}
	srcItem := Item{
		ID: sess.ID, Dataset: origin.Dataset, Kind: "会话", Session: &sess, BodyLoaded: true,
		Detail: &SessionDetail{
			Session: sess, Count: 2,
			QAs: []QA{
				{ID: "msg-1", ArchiveID: "41", EntryID: "entry-uuid-1", Question: "第一问", Answer: "第一答"},
				{ID: "msg-2", ArchiveID: "42", EntryID: "entry-uuid-2", Question: "目标出处问题", Answer: "目标出处回答"},
			},
		},
	}
	s.History = []Item{origin}
	s.Selected = &srcItem
	s.SourcePage = &SessionHistoryPage{SessionDetail: *srcItem.Detail}

	rows := buildSessionDetailRows(a, s, srcItem, true)
	var anchored int
	for _, r := range rows {
		if r.kind == detailRowQAPrompt && r.sourceAnchor {
			anchored++
			requiref(t, r.messageID == "42", "wrong QA anchored: %+v", r)
		}
	}
	requiref(t, anchored == 1, "expected 1 anchored QA row via EntryID, got %d", anchored)

	tt := ui.NewTester(a.View, 1200, 820)
	assertHasText(t, tt, "已定位到提炼所依据的来源问答。", "来源问答")
	require(t, !tt.HasText("会话级出处 · 未提供具体问答或工具轨迹的位置。"), "should not show generic session-level fallback when source_entry_ids matched")

	// When all QAs are already loaded (!QAMore) and none match, do not tell the user to load more.
	origin.SourceEntryIDs = []string{"entry-uuid-missing"}
	s.History = []Item{origin}
	s.SourcePage.QAMore = false
	ttAllLoaded := ui.NewTester(a.View, 1200, 820)
	assertHasText(t, ttAllLoaded, "已记录来源问答位置，当前会话中未找到对应问答。")
	require(t, !ttAllLoaded.HasText("可加载更多问答查看"), "must not prompt to load more when QAMore is false")
}

func TestClearInlineSourceAcrossOpenSourceRecordSidebarAndInFlightRead(t *testing.T) {
	// 1. Clicking 在原始记录中打开 (openSourceRecord) must clear inline provenance on origin 记忆 pane.
	a := projectUIFixture()
	a.page, a.kind, a.project = "知识", "知识", 0
	originPane := a.state()
	originMem := *originPane.Selected
	sess := Session{ID: "antigravity-src-open", Dataset: originMem.Dataset, Agent: "antigravity"}
	sessItem := Item{ID: sess.ID, Dataset: originMem.Dataset, Kind: "会话", Session: &sess}
	originPane.History = []Item{originMem}
	originPane.Selected = &sessItem
	originPane.SourcePage = &SessionHistoryPage{SessionDetail: SessionDetail{Session: sess}}

	a.openSourceRecord(originPane, originMem, sessItem, originPane.SourcePage)
	requiref(t, len(originPane.History) == 0 && originPane.SourcePage == nil && originPane.Selected != nil && originPane.Selected.ID == originMem.ID,
		"openSourceRecord left stale inline source on origin pane: selected=%+v history=%+v", originPane.Selected, originPane.History)

	// Returning from 原始记录 restores 记忆 pane with originMem cleanly selected (not stale session).
	a.returnFromSource(a.state())
	requiref(t, a.page == "知识" && a.kind == "知识", "returnFromSource did not return to 记忆: %s/%s", a.page, a.kind)
	requiref(t, len(originPane.History) == 0 && originPane.Selected != nil && originPane.Selected.ID == originMem.ID,
		"returnFromSource left stale inline source: selected=%+v history=%+v", originPane.Selected, originPane.History)

	// 2. Sidebar navigation (navigateKind) must clear inline provenance on project 记忆 pane.
	originPane.History = []Item{originMem}
	originPane.Selected = &sessItem
	originPane.SourcePage = &SessionHistoryPage{SessionDetail: SessionDetail{Session: sess}}
	a.navigate("总览", 0)
	requiref(t, len(originPane.History) == 0 && originPane.SourcePage == nil && originPane.Selected != nil && originPane.Selected.ID == originMem.ID,
		"navigateKind to sidebar item leaked inline source: selected=%+v history=%+v", originPane.Selected, originPane.History)

	// 3. Navigating away while a.source(s) is still in flight (ReadingSource==true, len(History)==0)
	// must reset ReadingSource and advance readRequest to fence out the in-flight callback.
	a.navigateKind("知识", 0, "知识")
	originPane = a.state()
	reqBefore := originPane.readRequest
	originPane.Reading, originPane.ReadingSource = true, true
	a.switchProjectKind("原始记录")
	requiref(t, !originPane.Reading && !originPane.ReadingSource && originPane.readRequest > reqBefore,
		"in-flight ReadingSource was not cleared/fenced on tab switch: reading=%v readingSource=%v req=%d->%d",
		originPane.Reading, originPane.ReadingSource, reqBefore, originPane.readRequest)

	// Same check on navigateKind while ReadingSource==true and len(History)==0.
	a.switchProjectKind("知识")
	reqBefore = originPane.readRequest
	originPane.Reading, originPane.ReadingSource = true, true
	a.navigate("通用知识", 0)
	requiref(t, !originPane.Reading && !originPane.ReadingSource && originPane.readRequest > reqBefore,
		"in-flight ReadingSource was not cleared/fenced on navigateKind: reading=%v readingSource=%v req=%d->%d",
		originPane.Reading, originPane.ReadingSource, reqBefore, originPane.readRequest)
}

func TestKnowledgeFilterBarHasRefreshAndLeftAlignedSort(t *testing.T) {
	a := projectUIFixture()
	a.page, a.kind, a.project = "知识", "知识", 0
	s := a.state()
	s.Loaded = true
	s.Knowledge.Initialized = true
	tt := ui.NewTester(a.View, 1200, 820)

	sortBox, okSort := tt.Find("按时间")
	catBox, okCat := tt.Find("全部")
	refreshBox, okRefresh := tt.Find("刷新记忆列表")
	requiref(t, okSort && okCat && okRefresh, "expected sort, category, and refresh controls; got sort=%v cat=%v refresh=%v texts=%v", okSort, okCat, okRefresh, tt.Texts())
	requiref(t, sortBox.X < catBox.X && catBox.X < refreshBox.X, "sort button must sit left of category and refresh so menu does not spill over splitter: sort=%+v cat=%+v refresh=%+v", sortBox, catBox, refreshBox)
}

func TestSilentSSEMarksStaleAndRefreshesOnActivation(t *testing.T) {
	tokenFile := p1TestTokenFile(t)
	var knowledgeCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/knowledge":
			knowledgeCalls.Add(1)
			fmt.Fprint(w, `{"dataset_id":"ds","catalog_version":"v2","items":[],"total_filtered":0}`)
		case "/api/projects":
			fmt.Fprint(w, `{"revision":1,"projects":[{"id":"p","name":"Memlane","dataset_id":"ds","status":"verified"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	a := New(Config{
		Projects:       []Project{{ID: "p", Name: "Memlane", Dataset: "ds"}},
		ProjectControl: &ProjectControlConfig{URL: srv.URL, ManagementTokenFile: tokenFile},
	}, nil)
	a.Client.PolicyRevision = "1"
	a.access.Loaded = true
	a.access.Directory.Revision = 1
	a.syncReadingIdentity()
	a.page, a.kind, a.project = "知识", "知识", 0
	s := a.state()
	s.Loaded = true
	s.Knowledge.Initialized = true
	updates := make(chan func(), 32)
	a.Update = func(fn func()) { updates <- fn }

	// Background window receives queue_updated / memory_updated -> marked stale.
	a.SetWindowActive(false)
	a.silentEventStale.Store(true)
	a.SetWindowActive(true)
	deadline := time.After(2 * time.Second)
	for knowledgeCalls.Load() == 0 {
		select {
		case fn := <-updates:
			fn()
		case <-deadline:
			cur, ok := a.current()
			t.Fatalf("reactivating window after silent SSE did not refresh knowledge pane: stale=%v samePane=%v loading=%v loaded=%v err=%q cur=(%v,%+v) projects=%+v",
				a.silentEventStale.Load(), a.state() == s, a.state().Loading, a.state().Loaded, a.state().Error, ok, cur, a.Config.Projects)
		}
	}
	require(t, !a.silentEventStale.Load(), "silentEventStale should be cleared after refresh")
}

func TestTraceFormatPrettyJSONLabelsAndUnescapesHTML(t *testing.T) {
	params := json.RawMessage(`{"CommandLine":"git status -s \u0026\u0026 echo a \u003e b"}`)
	result := json.RawMessage(`null`)
	encoded := encodeTraceChunks(params, result, "")
	requiref(t, len(encoded) == 2, "expected 2 trace sections (input + empty output), got %d: %#v", len(encoded), encoded)
	requiref(t, strings.HasPrefix(encoded[0], traceInputLabel+"\x00"), "missing input label: %q", encoded[0])
	requiref(t, strings.Contains(encoded[0], "&&") && strings.Contains(encoded[0], ">") && !strings.Contains(encoded[0], `\u0026`) && !strings.Contains(encoded[0], `\u003e`), "HTML entities not unescaped: %q", encoded[0])
	requiref(t, strings.Contains(encoded[0], "\n  \"CommandLine\": "), "JSON not pretty-indented: %q", encoded[0])
	requiref(t, traceNoOutput == "未记录返回内容", "unexpected traceNoOutput copy: %q", traceNoOutput)
	requiref(t, encoded[1] == "empty\x00"+traceOutputLabel+"\x00"+traceNoOutput, "null result should render clean empty output notice, got %q", encoded[1])

	a := projectUIFixture()
	opts := a.v4MarkdownOptions(fsReading)
	requiref(t, opts.Theme.TableMaxColumn > 0 && opts.Theme.TableMaxColumn <= 16, "wide table max column should wrap comfortably inside 680px reader, got %v", opts.Theme.TableMaxColumn)
}

func TestTraceFormatDeduplicatesIdenticalErrorOutput(t *testing.T) {
	params := json.RawMessage(`{"Path":"/tmp/missing.go"}`)

	// Identical plain-text result and error_message: omit duplicate output section.
	same := encodeTraceChunks(params, json.RawMessage(`"file does not exist"`), "file does not exist")
	requiref(t, len(same) == 2, "expected 2 sections (input + error), got %d: %#v", len(same), same)
	requiref(t, strings.HasPrefix(same[0], traceInputLabel+"\x00"), "missing input label: %q", same[0])
	requiref(t, same[1] == traceErrorLabel+"\x00file does not exist", "expected single error section, got %q", same[1])

	// Empty/null result with error_message: omit redundant empty-output placeholder.
	nullRes := encodeTraceChunks(params, json.RawMessage(`null`), "request timed out")
	requiref(t, len(nullRes) == 2, "expected 2 sections (input + error), got %d: %#v", len(nullRes), nullRes)
	requiref(t, nullRes[1] == traceErrorLabel+"\x00request timed out", "expected error section without empty output placeholder, got %q", nullRes[1])

	// Structured JSON result with error_message: keep all 3 sections.
	jsonRes := encodeTraceChunks(params, json.RawMessage(`{"exit_code":1,"stderr":"boom"}`), "boom")
	requiref(t, len(jsonRes) == 3, "expected 3 sections for structured result + error, got %d: %#v", len(jsonRes), jsonRes)
	requiref(t, strings.HasPrefix(jsonRes[1], traceOutputLabel+"\x00"), "missing output label: %q", jsonRes[1])
	requiref(t, jsonRes[2] == traceErrorLabel+"\x00boom", "missing error label: %q", jsonRes[2])

	// Distinct plain-text result with error_message: keep all 3 sections.
	diffRes := encodeTraceChunks(params, json.RawMessage(`"partial stdout\nboom"`), "boom")
	requiref(t, len(diffRes) == 3, "expected 3 sections for distinct text result + error, got %d: %#v", len(diffRes), diffRes)
	requiref(t, strings.HasPrefix(diffRes[1], traceOutputLabel+"\x00"), "missing output label: %q", diffRes[1])
	requiref(t, diffRes[2] == traceErrorLabel+"\x00boom", "missing error label: %q", diffRes[2])
}

func TestRawRecordsSortingCompactSummaryAndChipTooltips(t *testing.T) {
	page := api.RawRecordsPage{
		Items: []api.RawItem{
			{Kind: "session", SessionID: "s-older", DatasetID: "ds", Title: "继续", LastActivityAt: "2026-12-06T09:03:42Z", MsgCount: 4, ToolCalls: 153},
			{Kind: "session", SessionID: "s-newer", DatasetID: "ds", Title: "最新", LastActivityAt: "2026-12-06T09:15:00Z", MsgCount: 0, ToolCalls: 79},
		},
	}
	items, err := rawRecordsToItems("ds", page)
	requireNoErr(t, err)
	requiref(t, len(items) == 2 && items[0].ID == "s-newer" && items[1].ID == "s-older", "raw records not sorted by latest activity descending: %+v", items)

	requiref(t, compactSessionCoverage("已保存 2 轮问答 · 0 条工具轨迹") == "2 轮问答", "got %q", compactSessionCoverage("已保存 2 轮问答 · 0 条工具轨迹"))
	requiref(t, compactSessionCoverage("已保存 0 轮问答 · 139 条工具轨迹") == "139 条轨迹", "got %q", compactSessionCoverage("已保存 0 轮问答 · 139 条工具轨迹"))
	requiref(t, compactSessionCoverage("已保存 4 轮问答 · 153 条工具轨迹") == "4 轮 · 153 轨迹", "got %q", compactSessionCoverage("已保存 4 轮问答 · 153 条工具轨迹"))

	require(t, isKnowledgeCategoryLabel("约束条件"), "known category should match")
	require(t, !isKnowledgeCategoryLabel("尚未导入") && !isKnowledgeCategoryLabel("会话"), "non-category chips must not get 记忆点分类 prefix")
}

func TestOverviewActivityFetcherKeepsPipelineRuns(t *testing.T) {
	tokenFile := p1TestTokenFile(t)
	now := time.Now().UTC().Format(time.RFC3339)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/knowledge/recall-events" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"items":[],"more":false,"pipeline_runs":[{"id":"run-1","pipeline_run_id":"run-1","dataset_id":"ds","kind":"capture","pipeline_name":"add","operation_name":"add","status":"captured","outcome":"succeeded","origin":"antigravity","created_at":%q,"started_at":%q,"ended_at":%q}],"pipeline_runs_more":false}`, now, now, now)
	}))
	defer srv.Close()

	a := New(Config{
		Projects:       []Project{{ID: "p", Name: "Memlane", Dataset: "ds"}},
		ProjectControl: &ProjectControlConfig{URL: srv.URL, ManagementTokenFile: tokenFile},
	}, nil)
	page, err := a.overviewActivityFetcher()(context.Background())
	requireNoErr(t, err)
	requiref(t, len(page.Events) == 1 && page.Events[0].Record.Dataset == "ds", "overviewActivityFetcher dropped pipeline_runs: %+v", page.Events)
}
