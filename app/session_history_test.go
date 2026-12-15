package app

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/zwhu/memlane/app/api"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
)

func TestArchivedSessionActionsWithEquivalentDatasetUUIDs(t *testing.T) {
	const base = "http://127.0.0.1:61255"
	const compact = "123456789abc4def8123123456789abc"
	const canonical = "12345678-9abc-4def-8123-123456789abc"
	const sessionPath = "/api/projects/p1/raw-records/sessions/archived"
	a, updates := p1TestApp(t, base, base, p1TestTokenFile(t))
	a.Config.Projects[0].Dataset = compact
	a.page, a.kind = "知识", "原始记录"
	s := a.state()
	session := Session{ID: "archived", Dataset: canonical, User: "owner", Agent: "agent", ArchiveBacked: true}
	var extractCalls, deleteCalls atomic.Int32
	a.Client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/raw-records/session-history":
			_ = json.NewEncoder(w).Encode(SessionHistoryPage{Paging: true, Limit: 20, SessionDetail: SessionDetail{
				Session: session, Count: 1, QAs: []QA{{ArchiveID: "42", ID: "turn", Question: "已归档的问题",
					Answer: "已归档的回答", ManualExtractState: "available"}},
			}})
		case r.Method == http.MethodPost && r.URL.Path == sessionPath+"/extract-qa":
			extractCalls.Add(1)
			var target map[string]string
			if err := json.NewDecoder(r.Body).Decode(&target); err != nil ||
				target["archive_id"] != "42" || target["user_id"] != session.User || target["agent_id"] != session.Agent {
				t.Errorf("wrong extraction target: %v, error=%v", target, err)
			}
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodDelete && r.URL.Path == sessionPath:
			deleteCalls.Add(1)
			q := r.URL.Query()
			checkf(t, !(q.Get("dataset_id") != canonical || q.Get("user_id") != session.User || q.Get("agent_id") != session.Agent), "wrong deletion target: %s", r.URL)
			fmt.Fprint(w, `{"archive_deleted":true,"cache_cleanup":"pending"}`)
		default:
			http.NotFound(w, r)
		}
	})}
	listSession := session
	listSession.Dataset = compact
	item := Item{ID: session.ID, Dataset: compact, Kind: "会话", Session: &listSession}
	s.Items, s.Loaded = []Item{item}, true
	a.selectItem(s, item)
	drainReading(t, updates, func() bool { return !s.Reading })
	requiref(t, !(s.Selected == nil || s.Selected.Dataset != canonical || s.SourcePage == nil), "history did not return the canonical dataset: selected=%+v error=%q", s.Selected, s.Error)

	tester := ui.NewTester(a.projectReading, 1200, 820)
	tester.Advance(time.Second)
	clickProjectUI(t, tester, "提炼这条问答")
	drainReading(t, updates, func() bool { return !s.Reading })
	requiref(t, !(extractCalls.Load() != 1 || s.SourcePage.QAs[0].ManualExtractState != "queued"), "extraction did not submit: calls=%d error=%q", extractCalls.Load(), s.Error)
	tester.Frame()
	clickProjectUI(t, tester, "清除原文")
	tester.Frame()
	clickProjectUI(t, tester, "确认清除会话原文")
	drainReading(t, updates, func() bool { return !a.projectUI.DeleteBusy })
	requiref(t, !(deleteCalls.Load() != 1 || a.projectUI.ArchiveCleanup != "pending"), "clear did not submit: calls=%d error=%q", deleteCalls.Load(), a.projectUI.DeleteError)
}

func TestSourceHistoryStartsAtFirstPageAndReturnsToKnowledge(t *testing.T) {
	// A retained scroll offset requires the same, genuinely scrollable source body.
	originalBody := strings.Repeat("Original knowledge body with enough saved content to scroll.\n\n", 40)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/knowledge/ds/k/body":
			writeJSON(w, map[string]any{"dataset_id": "ds", "document_id": "k", "content": originalBody, "mime_type": "text/markdown"})
		case "/api/datasets/ds/sessions/session":
			fmt.Fprint(w, `{"session_id":"session","dataset_id":"ds","user_id":"owner"}`)
		case "/api/raw-records/session-history":
			offset := 0
			fmt.Sscan(r.URL.Query().Get("qa_offset"), &offset)
			traceOffset := 0
			fmt.Sscan(r.URL.Query().Get("trace_offset"), &traceOffset)
			qas, traces := []map[string]any{}, []map[string]any{}
			for n := offset; n < min(offset+20, 43); n++ {
				qas = append(qas, map[string]any{"qa_id": fmt.Sprint(n), "question": fmt.Sprintf("source question %d", n), "answer": "saved answer"})
			}
			for n := traceOffset; n < min(traceOffset+20, 997); n++ {
				traces = append(traces, map[string]any{"trace_id": fmt.Sprint(n), "origin_function": "read"})
			}
			json.NewEncoder(w).Encode(map[string]any{"session_id": "session", "dataset_id": "ds", "user_id": "owner", "history_paging": true,
				"msg_count": 43, "tool_calls": 997, "qa_offset": offset, "trace_offset": traceOffset, "page_limit": 20, "qa_more": offset < 40, "trace_more": true,
				"qas": qas, "traces": traces})
		default:
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	a := projectUIFixture()
	a.Config.ProjectControl = readingControlConfig(t, server.URL)
	a.Client = Client{Config: a.Config}
	a.readingIdentity, _ = readingIdentity(a.Client)
	updates := make(chan func(), 8)
	a.Update = func(fn func()) { updates <- fn }
	s := a.state()
	knowledgePane := s
	s.Selected.Body = originalBody
	s.Selected.Source = "session"
	key := s.Selected.Key()
	s.DetailScroll[key] = &ui.ScrollState{Y: 90}
	a.source(s)
	drainReading(t, updates, func() bool { return !s.Reading })
	s = a.state()
	require(t, !(a.kind != "知识" || s != knowledgePane || !sourceSession(s)), "source did not stay in place under the knowledge tab")
	require(t, s.Selected.Detail.QAs[0].Question == "source question 0", "source still opens an arbitrary recent tail")
	tt := ui.NewTester(a.View, 1200, 820)
	require(t, !(!tt.HasText("来源记忆") || !tt.HasText("在原始记录中打开") || !tt.HasText("项目视图")), "opening source in place missing context bar or project tabs")
	require(t, !(s.ListSelection != 0 || !tt.HasText("返回来源记忆")), "source lost the originating knowledge highlight or return action")
	fixtureImage(t, tt, "source-history-first-page")
	scroll := s.DetailScroll[s.Selected.Key()]
	scroll.Y = scroll.MaxY
	tt.Frame()
	drainReading(t, updates, func() bool { return !s.Reading })
	require(t, !(len(s.Selected.Detail.QAs) != 40 || s.Selected.Detail.QAs[20].Question != "source question 20"), "next source page did not load")
	scroll.Y = 0
	tt.Frame()
	clickProjectUI(t, tt, "工具轨迹")
	require(t, !(!s.SessionTools || !tt.HasText("继续加载工具轨迹")), "source tool pages are not reachable through the UI")
	fixtureImage(t, tt, "source-history-tools")
	toolScroll := s.DetailScroll[s.Selected.Key()+"/tools"]
	toolScroll.Y = toolScroll.MaxY
	tt.Frame()
	drainReading(t, updates, func() bool { return !s.Reading })
	require(t, !(len(s.Selected.Detail.Traces) != 40 || len(s.Selected.Detail.QAs) != 40 || s.Selected.Detail.Traces[20].ID != "20"), "tool append replaced previous records or QA reading")
	toolScroll.Y = 0
	tt.Frame()
	clickProjectUI(t, tt, "返回来源记忆")
	drainReading(t, updates, func() bool { return !s.Reading })
	s = a.state()
	require(t, !(a.kind != "知识" || s != knowledgePane || s.Selected == nil || s.Selected.Key() != key || s.DetailScroll[key].Y != 90 || len(s.History) != 0), "source navigation lost original knowledge state")
}

func TestHistoryPageRejectsDifferentIdentity(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"session_id":"session","dataset_id":"another","user_id":"owner","history_paging":true}`)
	}))
	defer s.Close()
	c := Client{Config: Config{ProjectControl: readingControlConfig(t, s.URL)}}
	_, err := c.sessionHistory(context.Background(), Item{ID: "session", Dataset: "ds", Session: &Session{User: "owner"}}, 0, 0)
	require(t, err != nil, "history accepted another dataset")
}

func TestHistoryRevocationClearsPagedContent(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(403) }))
	defer server.Close()
	a := New(Config{ProjectControl: readingControlConfig(t, server.URL)}, nil)
	a.readingIdentity, _ = readingIdentity(a.Client)
	updates := make(chan func(), 4)
	a.Update = func(fn func()) { updates <- fn }
	item := Item{ID: "session", Dataset: "ds", Session: &Session{User: "owner"}}
	s := &pane{Selected: &item, SourcePage: &SessionHistoryPage{SessionDetail: SessionDetail{Session: Session{ID: "session", Dataset: "ds"}}}}
	a.panes["source"] = s
	a.loadSessionPage(s, 20, 0)
	drainReading(t, updates, func() bool { return !s.Reading })
	require(t, !(s.Selected != nil || s.SourcePage != nil), "revoked session retained its page or copyable content")
}

func TestSessionCopyMatchesSelectedRecordType(t *testing.T) {
	item := Item{ID: "session", Dataset: "ds", Body: "loaded question and answer", Detail: &SessionDetail{Traces: []Trace{{ID: "trace", Name: "read"}}}}
	s := &pane{SessionTools: true, SourcePage: &SessionHistoryPage{SessionDetail: SessionDetail{Session: Session{ID: "session", Dataset: "ds"}}}}
	if got := sessionCopyBody(s, item); got == item.Body || !strings.Contains(got, "trace") {
		t.Fatal("tool tab copied unrelated QAs", got)
	}
	s.SessionTools = false
	require(t, sessionCopyBody(s, item) == item.Body, "QA tab lost its visible page")
}

func TestHistoryReadIgnoredAfterReturningToKnowledge(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		fmt.Fprint(w, `{"session_id":"session","dataset_id":"ds","user_id":"owner","history_paging":true}`)
	}))
	defer server.Close()
	a := New(Config{ProjectControl: readingControlConfig(t, server.URL)}, nil)
	a.readingIdentity, _ = readingIdentity(a.Client)
	updates := make(chan func(), 4)
	a.Update = func(fn func()) { updates <- fn }
	s := &pane{Selected: &Item{ID: "session", Dataset: "ds", Session: &Session{User: "owner"}}}
	a.loadSessionPage(s, 20, 0)
	<-started
	s.Selected = &Item{ID: "knowledge", Dataset: "ds"}
	close(release)
	select {
	case fn := <-updates:
		fn()
	case <-time.After(time.Second):
		t.Fatal("history completion missing")
	}
	require(t, s.Selected.ID == "knowledge", "late history replaced the current knowledge")
}

func TestSourceReturnsToKnowledgeFeedForAnotherSelection(t *testing.T) {
	a := projectUIFixture()
	s := a.state()
	s.Knowledge.Initialized = true
	origin := *s.Selected
	other := origin
	other.ID, other.Body = "other", "Another knowledge entry"
	s.Items = append(s.Items, other)
	s.History = []Item{origin}
	s.Knowledge.Detail = true
	s.Selected = &Item{ID: "session", Dataset: "ds", Session: &Session{ID: "session", Dataset: "ds"}, Detail: &SessionDetail{Session: Session{ID: "session", Dataset: "ds"}}}
	tt := ui.NewTester(a.View, 1200, 820)
	clickProjectUI(t, tt, "Another knowledge entry")
	require(t, !(s.Selected == nil || s.Selected.Key() != other.Key() || len(s.History) != 0), "cannot read another knowledge after source return")
}

func TestSessionListAndSourceUseSameHistoryReader(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/datasets/ds/sessions/session":
			fmt.Fprint(w, `{"session_id":"session","dataset_id":"ds","user_id":"owner"}`)
		case "/api/raw-records/session-history":
			fmt.Fprint(w, `{"session_id":"session","dataset_id":"ds","user_id":"owner","msg_count":1,"tool_calls":0,"history_paging":true,"page_limit":20,"qas":[{"qa_id":"q","question":"same first question"}]}`)
		default:
			t.Errorf("legacy detail endpoint still used: %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	a := projectUIFixture()
	a.Config.ProjectControl = readingControlConfig(t, server.URL)
	a.Client = Client{Config: a.Config}
	a.readingIdentity, _ = readingIdentity(a.Client)
	updates := make(chan func(), 8)
	a.Update = func(fn func()) { updates <- fn }
	s := a.state()
	item := Item{ID: "session", Dataset: "ds", Kind: "会话", Session: &Session{ID: "session", Dataset: "ds", User: "owner"}}
	a.selectItem(s, item)
	drainReading(t, updates, func() bool { return !s.Reading })
	require(t, !(s.SourcePage == nil || s.Selected.Detail.QAs[0].Question != "same first question"), "list did not use shared history reader")
	fromSource, page, err := a.Client.sourceWithHistory(context.Background(), Item{Dataset: "ds", Source: "session"})
	require(t, !(err != nil || page == nil || fromSource.Detail.QAs[0].Question != s.Selected.Detail.QAs[0].Question), "source and direct session differ", err)
}

func TestSessionDetailStationaryPanelTabSwitchAndVirtualization(t *testing.T) {
	for _, appearance := range []string{"light", "dark"} {
		t.Run(appearance, func(t *testing.T) {
			a := projectUIFixture()
			setTestAppearance(t, a, appearance)
			a.kind = "原始记录"
			s := a.state()

			now := time.Now().UTC().Format(time.RFC3339)
			sess1 := Session{ID: "codex_large-session", Dataset: "ds", User: "owner", Updated: now}
			page1 := SessionHistoryPage{
				Paging:        true,
				Limit:         20,
				SessionDetail: SessionDetail{Session: sess1},
			}
			var longAnswer strings.Builder
			for n := 0; n < 60; n++ {
				fmt.Fprintf(&longAnswer, "Detailed session answer paragraph %03d explaining layout and virtualization.\n\n", n)
			}
			longAnswer.WriteString("END_OF_LONG_ANSWER_000")
			for n := 0; n < 160; n++ {
				ans := "Saved concise answer."
				if n == 0 {
					ans = longAnswer.String()
				}
				page1.QAs = append(page1.QAs, QA{
					ID:       fmt.Sprintf("qa-%03d", n),
					Question: fmt.Sprintf("history question %03d", n),
					Answer:   ans,
				})
			}
			var longJSON strings.Builder
			longJSON.WriteString("{\n")
			for n := 0; n < 150; n++ {
				comma := ","
				if n == 149 {
					comma = ""
				}
				fmt.Fprintf(&longJSON, "  \"k%03d\": \"step %03d\"%s\n", n, n, comma)
			}
			longJSON.WriteString("}")
			for n := 0; n < 200; n++ {
				params := json.RawMessage(`{"path":"a.go"}`)
				result := json.RawMessage(`{"ok":true}`)
				if n == 0 {
					params = json.RawMessage(longJSON.String())
					result = json.RawMessage(longJSON.String())
				}
				page1.Traces = append(page1.Traces, Trace{
					ID:     fmt.Sprintf("tr-%03d", n),
					Name:   fmt.Sprintf("history tool %03d", n),
					Status: "success",
					Params: params,
					Result: result,
				})
			}
			page1.Count, page1.ToolCount = len(page1.QAs), len(page1.Traces)

			item1, history1 := sessionItemFromHistoryPage(Item{Title: "Large history session", Kind: "会话"}, page1)
			for n := 0; n < 3; n++ {
				subSess := Session{
					ID:              fmt.Sprintf("codex_sub-%d", n),
					Dataset:         "ds",
					User:            "owner",
					Updated:         now,
					IsSubagent:      true,
					ParentSessionID: sess1.ID,
					SubagentRole:    "research",
				}
				item1.Subagents = append(item1.Subagents, Item{
					ID:             subSess.ID,
					Dataset:        "ds",
					Kind:           "会话",
					Title:          fmt.Sprintf("subagent topic %d", n),
					SessionSummary: "已保存 2 轮问答 · 5 条工具轨迹",
					Date:           now,
					Session:        &subSess,
				})
			}

			sess2 := Session{ID: "codex_second-session", Dataset: "ds", User: "owner", Updated: now}
			page2 := SessionHistoryPage{
				Paging: true,
				Limit:  20,
				SessionDetail: SessionDetail{
					Session:   sess2,
					Label:     "Second session title",
					Count:     1,
					ToolCount: 0,
					QAs:       []QA{{ID: "s2-q0", Question: "second session question", Answer: "second session answer"}},
				},
			}
			item2, history2 := sessionItemFromHistoryPage(Item{Title: "Second session title", Kind: "会话"}, page2)

			s.Items = []Item{item1, item2}
			s.RawCatalog = s.Items
			s.Loaded = true
			s.Selected = &item1
			s.SourcePage = history1

			tt := ui.NewTester(a.View, 1200, 820)
			tt.Advance(350 * time.Millisecond)
			tt.Frame()
			fixtureImage(t, tt, "raw-session-qa-"+appearance)

			toolbarBefore, okBar := tt.Find("项目内容工具栏")
			tabsBefore, okTabs := tt.Find("会话内容类型")
			requiref(t, !(!okBar || !okTabs || !tt.HasText("history question 000")), "[%s] missing stationary header or initial QA row: bar=%v tabs=%v", appearance, okBar, okTabs)
			requiref(t, !(tt.HasText("history question 159")), "[%s] QA history should be virtualized without building row 159", appearance)
			assertHeaderStationary := func(stage string) {
				t.Helper()
				toolbarNow, ok1 := tt.Find("项目内容工具栏")
				tabsNow, ok2 := tt.Find("会话内容类型")
				if !ok1 || !ok2 || toolbarNow != toolbarBefore ||
					tabsNow.X != tabsBefore.X || tabsNow.Y != tabsBefore.Y || tabsNow.H != tabsBefore.H ||
					math.Abs(float64(tabsNow.W-tabsBefore.W)) > 2 {
					t.Fatalf("[%s] %s moved header or segmented bar: bar %+v->%+v tabs %+v->%+v",
						appearance, stage, toolbarBefore, toolbarNow, tabsBefore, tabsNow)
				}
			}
			docEnter0 := a.motionRuns.docEnter
			fade0 := a.motionRuns.docBodyFade

			// 1. Switch 问答 -> 工具轨迹: header/tabs stationary, no docEnter replay, body fades cleanly, virtualized.
			clickProjectUI(t, tt, "工具轨迹")
			tt.Advance(350 * time.Millisecond)
			tt.Frame()
			assertHeaderStationary("switching to tools")
			if a.motionRuns.docEnter != docEnter0 || a.motionRuns.docBodyFade <= fade0 {
				t.Fatalf("[%s] expected no docEnter replay (%d->%d) and incremented docBodyFade (%d->%d)",
					appearance, docEnter0, a.motionRuns.docEnter, fade0, a.motionRuns.docBodyFade)
			}
			requiref(t, !(!tt.HasText("history tool 000") || tt.HasText("history tool 199")), "[%s] tool history should virtualize rows", appearance)
			toolFrames := make([]time.Duration, 0, 15)
			for n := 0; n < 15; n++ {
				t0 := time.Now()
				tt.Frame()
				toolFrames = append(toolFrames, time.Since(t0))
			}
			sort.Slice(toolFrames, func(i, j int) bool { return toolFrames[i] < toolFrames[j] })
			if med := toolFrames[len(toolFrames)/2]; med > 12*time.Millisecond {
				t.Errorf("[%s] tools view median frame %v exceeds 12ms budget", appearance, med)
			}

			// Expanding a trace with long JSON keeps header stationary and does not trigger content fade.
			fadeBeforeExpand := a.motionRuns.docBodyFade
			clickProjectUI(t, tt, "history tool 000 · success")
			tt.Frame()
			fixtureImage(t, tt, "raw-session-tools-expanded-"+appearance)
			requiref(t, !(!s.Tools[item1.Key()+"/"+item1.Detail.Traces[0].ID] || !tt.HasText("step 000")), "[%s] expanding trace 0 did not reveal JSON body: %v", appearance, tt.Texts())
			requiref(t, a.motionRuns.docBodyFade == fadeBeforeExpand, "[%s] expanding trace must not trigger docBodyFade (%d->%d)", appearance, fadeBeforeExpand, a.motionRuns.docBodyFade)
			assertHeaderStationary("expanding trace")

			// 2. Switch 工具轨迹 -> 子会话 (3) -> 问答.
			fadeBeforeSub := a.motionRuns.docBodyFade
			clickProjectUI(t, tt, "子会话 (3)")
			tt.Advance(350 * time.Millisecond)
			tt.Frame()
			requiref(t, !(!s.SessionSubagents || !tt.HasText("subagent topic 0") || a.motionRuns.docEnter != docEnter0 || a.motionRuns.docBodyFade <= fadeBeforeSub), "[%s] subagents switch failed stationary/fade invariants", appearance)
			assertHeaderStationary("subagents switch")

			fadeBeforeQA := a.motionRuns.docBodyFade
			clickProjectUI(t, tt, "问答")
			tt.Advance(350 * time.Millisecond)
			tt.Frame()
			requiref(t, !(s.SessionTools || s.SessionSubagents || !tt.HasText("history question 000") || tt.HasText("history question 159")), "[%s] switching back to 问答 failed virtualization or state", appearance)
			requiref(t, !(a.motionRuns.docEnter != docEnter0 || a.motionRuns.docBodyFade <= fadeBeforeQA), "[%s] switching back to 问答 replayed docEnter or missed docBodyFade", appearance)
			assertHeaderStationary("switching back to QA")
			qaFrames := make([]time.Duration, 0, 15)
			for n := 0; n < 15; n++ {
				t0 := time.Now()
				tt.Frame()
				qaFrames = append(qaFrames, time.Since(t0))
			}
			sort.Slice(qaFrames, func(i, j int) bool { return qaFrames[i] < qaFrames[j] })
			if med := qaFrames[len(qaFrames)/2]; med > 12*time.Millisecond {
				t.Errorf("[%s] QA view median frame %v exceeds 12ms budget", appearance, med)
			}

			// 3. Switch to another record: panel/header toolbar Y stays stationary, text & fade update.
			fadeBeforeItem2 := a.motionRuns.docBodyFade
			s.Selected = &item2
			s.SourcePage = history2
			s.SessionTools = false
			s.SessionSubagents = false
			tt.Advance(350 * time.Millisecond)
			tt.Frame()
			toolbarItem2, _ := tt.Find("项目内容工具栏")
			requiref(t, toolbarItem2.Y == toolbarBefore.Y, "[%s] switching item shifted header toolbar Y: %v -> %v", appearance, toolbarBefore.Y, toolbarItem2.Y)
			requiref(t, !(!tt.HasText("Second session title") || !tt.HasText("second session question")), "[%s] second record content missing: %v", appearance, tt.Texts())
			requiref(t, !(a.motionRuns.docEnter <= docEnter0 || a.motionRuns.docBodyFade <= fadeBeforeItem2), "[%s] switching item did not arm docBodyFade/docEnter", appearance)

			tt.SetPreferences(ui.Preferences{ReduceMotion: true})
			tt.Frame()
		})
	}
}

func TestSessionPaginationHandlesExpiredHistoryWithoutLegacyFallback(t *testing.T) {
	legacyHit := false
	legacyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		legacyHit = true
		w.WriteHeader(500)
	}))
	defer legacyServer.Close()

	controlServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/raw-records/session-history" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"session_id":             "codex_expiring-session",
				"dataset_id":             "ds",
				"user_id":                "owner",
				"agent_id":               "codex-1",
				"history_paging":         true,
				"history_available":      false,
				"history_missing_reason": "expired_or_missing",
				"msg_count":              0,
				"tool_calls":             0,
				"qa_offset":              20,
				"trace_offset":           0,
				"page_limit":             20,
				"qa_more":                false,
				"trace_more":             false,
				"qas":                    []any{},
				"traces":                 []any{},
			})
			return
		}
		w.WriteHeader(404)
	}))
	defer controlServer.Close()

	tokenFile := filepath.Join(t.TempDir(), "mgmt.token")
	requireNoErr(t, os.WriteFile(tokenFile, []byte("test-pagination-management-token\n"), 0o600))
	a := New(Config{
		ServiceURL:     legacyServer.URL,
		ProjectControl: &ProjectControlConfig{URL: controlServer.URL, ManagementTokenFile: tokenFile},
	}, nil)
	a.readingIdentity, _ = readingIdentity(a.Client)
	updates := make(chan func(), 8)
	a.Update = func(fn func()) { updates <- fn }

	avail := true
	prevPage := &SessionHistoryPage{
		Paging: true,
		Limit:  20,
		QAMore: true,
		SessionDetail: SessionDetail{
			Session:          Session{ID: "codex_expiring-session", Dataset: "ds", User: "owner"},
			Count:            40,
			QAs:              []QA{{ID: "q0", Question: "stale question", Answer: "stale answer"}},
			HistoryAvailable: &avail,
		},
	}
	item := Item{
		ID:      "codex_expiring-session",
		Dataset: "ds",
		Kind:    "会话",
		Session: &Session{ID: "codex_expiring-session", Dataset: "ds", User: "owner"},
		Detail:  &prevPage.SessionDetail,
	}
	s := &pane{Selected: &item, SourcePage: prevPage}
	a.readSessionBatch(s, 20, 0, true)
	drainReading(t, updates, func() bool { return !s.Reading })

	require(t, !(legacyHit), "pagination on expired session must not fall back to legacy /api/v1/sessions route")
	requiref(t, !(s.Error != "" || s.Selected == nil || !sessionHistoryMissing(*s.Selected)), "expected clean missing-history transition, got err=%q selected=%+v", s.Error, s.Selected)
	requiref(t, !(len(s.Selected.Detail.QAs) != 0 || s.Selected.SessionSummary != "原始会话原文已过期或未留存"), "stale QAs or summary not cleared: qas=%d summary=%q", len(s.Selected.Detail.QAs), s.Selected.SessionSummary)
}

// TestReviewFixBodyValidationSessionUserIDAndPendingDocs verifies GO-P1-01, GO-P1-05, GO-P1-06.
func TestReviewFixBodyValidationSessionUserIDAndPendingDocs(t *testing.T) {

	var sawChildrenUserID atomic.Value
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/capabilities":
			_ = json.NewEncoder(w).Encode(ControlCapabilities{
				APIVersions: []string{"v1"}, ReadingContract: readingContract,
				Features: []string{"local_body_fastpath_v2", "raw_records_v2"},
			})
		case "/api/knowledge/ds-1/doc-null/body":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not_found"}`))
		case "/api/knowledge/ds-1/doc-mismatch/body":
			_ = json.NewEncoder(w).Encode(api.DocumentBody{
				DocumentID: "other-id", DatasetID: "ds-1", Content: "wrong doc",
			})
		case "/api/knowledge/ds-1/doc-trunc/body":
			_ = json.NewEncoder(w).Encode(api.DocumentBody{
				DocumentID: "doc-trunc", DatasetID: "ds-1", Content: "truncated content",
			})
		case "/api/projects/p1/raw-records/sessions/shared-sid/children":
			sawChildrenUserID.Store(r.URL.Query().Get("user_id"))
			_ = json.NewEncoder(w).Encode(api.RawRecordsPage{
				Items: []api.RawItem{{Kind: "session", SessionID: "child-1", DatasetID: "ds-1", UserID: "user-B", IsSubagent: true, Label: "子任务"}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer control.Close()

	token := p1TempToken(t)
	a, updates := p1TestApp(t, control.URL, control.URL, token)
	ctx := context.Background()

	// 1. Body null & mismatched ID must fail and NEVER set BodyLoaded=true.
	dNull := Document{ID: "doc-null", Dataset: "ds-1"}
	resNull, errNull := a.Client.read(ctx, Item{ID: "doc-null", Dataset: "ds-1", Kind: "知识", Document: &dNull})
	requiref(t, !(errNull == nil || resNull.BodyLoaded), "body=null must fail without BodyLoaded=true: err=%v loaded=%v", errNull, resNull.BodyLoaded)
	dMis := Document{ID: "doc-mismatch", Dataset: "ds-1"}
	resMis, errMis := a.Client.read(ctx, Item{ID: "doc-mismatch", Dataset: "ds-1", Kind: "知识", Document: &dMis})
	requiref(t, !(errMis == nil || resMis.BodyLoaded), "mismatched id must fail without BodyLoaded=true: err=%v loaded=%v", errMis, resMis.BodyLoaded)

	// 2. Direct document read preserves BodyTruncated=true.
	dTrunc := Document{ID: "doc-trunc", Dataset: "ds-1", ContentHash: "h-trunc"}
	itemTrunc := Item{ID: "doc-trunc", Dataset: "ds-1", Kind: "知识", Document: &dTrunc}
	firstRead, err := readDocumentItem(ctx, a.Client, itemTrunc)
	requiref(t, !(err != nil || !firstRead.BodyLoaded || firstRead.Body != "truncated content"), "first read expected loaded body, got err=%v loaded=%v body=%q", err, firstRead.BodyLoaded, firstRead.Body)

	// 3. Session Item.Key() distinguishes same session_id across different user_id owners, and loadMoreSubagents sends user_id.
	sA := Item{ID: "shared-sid", Dataset: "ds-1", Kind: "会话", Session: &Session{ID: "shared-sid", Dataset: "ds-1", User: "user-A"}}
	sB := Item{ID: "shared-sid", Dataset: "ds-1", Kind: "会话", Session: &Session{ID: "shared-sid", Dataset: "ds-1", User: "user-B"}}
	requiref(t, sA.Key() != sB.Key(), "sessions with distinct user_id collided on key %q", sA.Key())
	a.page, a.kind = "知识", "原始记录"
	pane := a.state()
	pane.Items = []Item{sA, sB}
	pane.Selected = &sB
	a.loadMoreSubagents(pane, sB)
	drainReading(t, updates, func() bool { return !pane.Selected.SubagentsLoading && len(pane.Selected.Subagents) == 1 })
	if got, _ := sawChildrenUserID.Load().(string); got != "user-B" {
		t.Fatalf("expected loadMoreSubagents to pass user_id=user-B, got %q", got)
	}

	// Summary counts drive tray progress even when document rows are absent.
	p := a.access.Directory.Projects[0]
	q := a.projectQueueStateFor(p)
	q.Loaded, q.PendingDocumentsCount = true, 42
	progress := a.settingsController.TrayQueueSummary().Progress
	requiref(t, !(len(progress) != 1 || progress[0].Count != 42), "pending document count was not preserved: %+v", progress)
}

func TestSubagentUILinkingQAsToolsAndReturnLightDark(t *testing.T) {
	now := time.Now().UTC()
	parentID := "codex_parent-main"
	childQAID := "antigravity-child-qa"
	childToolsID := "antigravity-child-tools"
	childNestedID := "codex_child-nested"
	orphanID := "antigravity-orphan-1"

	rawResp := struct{ Sessions []rawSessionEntry }{
		Sessions: []rawSessionEntry{
			{
				Session:   Session{ID: parentID, Dataset: "ds-sub", User: "u1", Updated: now.Add(-1 * time.Minute).Format(time.RFC3339)},
				Label:     "多 Agent 主会话规划与验证",
				MsgCount:  1,
				ToolCalls: 2,
			},
			{
				Session: Session{
					ID:              childQAID,
					Dataset:         "ds-sub",
					User:            "u1",
					Updated:         now.Add(-2 * time.Minute).Format(time.RFC3339),
					IsSubagent:      true,
					ParentSessionID: parentID,
					SubagentRole:    "research",
					NestingDepth:    1,
				},
				Label:     "排查子会话并发",
				MsgCount:  1,
				ToolCalls: 2,
			},
			{
				Session: Session{
					ID:              childToolsID,
					Dataset:         "ds-sub",
					User:            "u1",
					Updated:         now.Add(-3 * time.Minute).Format(time.RFC3339),
					IsSubagent:      true,
					ParentSessionID: parentID,
					SubagentRole:    "image-generator",
					NestingDepth:    1,
				},
				MsgCount:  0,
				ToolCalls: 1,
			},
			{
				Session: Session{
					ID:              childNestedID,
					Dataset:         "ds-sub",
					User:            "u1",
					Updated:         now.Add(-4 * time.Minute).Format(time.RFC3339),
					IsSubagent:      true,
					ParentSessionID: childQAID,
					SubagentRole:    "worker",
					NestingDepth:    2,
				},
				Label:     "执行嵌套核查",
				MsgCount:  1,
				ToolCalls: 1,
			},
			{
				Session: Session{
					ID:           orphanID,
					Dataset:      "ds-sub",
					User:         "u1",
					Updated:      now.Add(-5 * time.Minute).Format(time.RFC3339),
					IsSubagent:   true,
					SubagentRole: "explorer",
					NestingDepth: 1,
				},
				MsgCount:  0,
				ToolCalls: 1,
			},
		},
	}

	btwChild := rawResp.Sessions[1]
	btwChild.ID, btwChild.SubagentRole, btwChild.Label = "child-btw", "btw", "汇报进度"
	childrenPreview := append([]rawSessionEntry{btwChild}, rawResp.Sessions[1:4]...)
	extra := rawResp.Sessions[1]
	extra.ID, extra.Label = "child-extra-2", "child-extra-2"
	childrenPreview = append(childrenPreview, extra)
	feed := api.RawRecordsPage{}
	for _, index := range []int{0, 4} {
		row := rawResp.Sessions[index]
		entry := api.RawItem{
			Kind: "session", SessionID: row.ID, DatasetID: row.Dataset, UserID: row.User, AgentID: row.Agent,
			AgentKind: row.AgentKind, StartedAt: row.Started, LastActivityAt: row.Updated,
			IsSubagent: row.IsSubagent, ParentSessionID: row.ParentSessionID, SubagentRole: row.SubagentRole,
			NestingDepth: row.NestingDepth, Label: row.Label, MsgCount: row.MsgCount, ToolCalls: row.ToolCalls,
		}
		if index == 0 {
			entry.ChildCount, entry.ChildrenHasMore = 13, true
			for _, ch := range childrenPreview {
				entry.ChildrenPreview = append(entry.ChildrenPreview, api.RawItem{
					Kind: "session", SessionID: ch.ID, DatasetID: ch.Dataset, UserID: ch.User, AgentID: ch.Agent,
					AgentKind: ch.AgentKind, StartedAt: ch.Started, LastActivityAt: ch.Updated,
					IsSubagent: ch.IsSubagent, ParentSessionID: ch.ParentSessionID, SubagentRole: ch.SubagentRole,
					NestingDepth: ch.NestingDepth, Label: ch.Label, MsgCount: ch.MsgCount, ToolCalls: ch.ToolCalls,
				})
			}
		}
		feed.Items = append(feed.Items, entry)
	}
	histories := map[string]SessionHistoryPage{
		parentID: {
			Paging:    true,
			Limit:     20,
			Subagents: childrenPreview,
			SessionDetail: SessionDetail{
				Session:   rawResp.Sessions[0].Session,
				Label:     "多 Agent 主会话规划与验证",
				Count:     1,
				ToolCount: 1,
				QAs:       []QA{{ID: "p-q1", Question: "多 Agent 主会话规划与验证", Answer: "主会话协调回答"}},
				Traces:    []Trace{{ID: "p-t1", Name: "Read", Status: "success"}},
			},
		},
		childQAID: {
			Paging:      true,
			Limit:       20,
			ParentLabel: "多 Agent 主会话规划与验证",
			SessionDetail: SessionDetail{
				Session:   rawResp.Sessions[1].Session,
				Label:     "排查子会话并发",
				Count:     1,
				ToolCount: 1,
				QAs:       []QA{{ID: "cq-1", Question: "Research prompt from coordinator", Answer: "Agent-to-agent finding details"}},
				Traces:    []Trace{{ID: "ct-1", Name: "Grep", Status: "success"}},
			},
		},
		childToolsID: {
			Paging:      true,
			Limit:       20,
			ParentLabel: "多 Agent 主会话规划与验证",
			SessionDetail: SessionDetail{
				Session:   rawResp.Sessions[2].Session,
				Count:     0,
				ToolCount: 1,
				QAs:       []QA{},
				Traces:    []Trace{{ID: "ig-1", Name: "generate_image", Status: "success"}},
			},
		},
		orphanID: {
			Paging: true,
			Limit:  20,
			SessionDetail: SessionDetail{
				Session:   rawResp.Sessions[4].Session,
				Count:     0,
				ToolCount: 1,
				QAs:       []QA{},
				Traces:    []Trace{{ID: "or-1", Name: "Glob", Status: "success"}},
			},
		},
	}

	btw := histories[childQAID]
	btw.Session, btw.Label = btwChild.Session, btwChild.Label
	btw.QAs = []QA{{ID: "btw-qa", Question: "汇报进度", Answer: "已完成第一轮检查。"}}
	histories[btw.ID] = btw

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/capabilities":
			http.NotFound(w, r)
		case "/api/raw-records":
			_ = writeJSON(w, feed)
		case "/api/raw-records/session-history":
			sid := r.URL.Query().Get("session_id")
			page, ok := histories[sid]
			if !ok {
				http.Error(w, "not found", 404)
				return
			}
			_ = writeJSON(w, page)
		default:
			http.Error(w, "unexpected path: "+r.URL.Path, 500)
		}
	}))
	defer server.Close()

	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "manager.token")
	requireNoErr(t, os.WriteFile(tokenFile, []byte(strings.Repeat("m", 40)), 0600))

	for _, appearance := range []string{"light", "dark"} {
		t.Run(appearance, func(t *testing.T) {
			cfg := Config{
				ServiceURL:     server.URL,
				ProjectControl: &ProjectControlConfig{URL: server.URL, ManagementTokenFile: tokenFile},
				Projects:       []Project{{ID: "p-sub", Name: "memlane", Path: "/synthetic/memlane", Dataset: "ds-sub"}},
			}
			a := New(cfg, nil)
			setTestAppearance(t, a, appearance)
			a.access.Loaded = true
			a.access.Next = time.Now().Add(time.Hour)
			a.monitor.EngineStatus = "已连接"
			updates := make(chan func(), 64)
			a.Update = func(fn func()) { updates <- fn }
			t.Cleanup(func() { a.cancelAndResetPanes() })

			a.navigateKind("知识", 0, "原始记录")
			s := a.state()
			drainReading(t, updates, func() bool { return s.Loaded && !s.Loading && !s.Reading })
			tt := ui.NewTester(a.View, 1200, 820)
			tt.SetScale(2)
			tt.SetDark(appearance == "dark")
			tt.SetPreferences(ui.Preferences{ReduceMotion: true})
			tt.Frame()

			// 1. Left list collapses linked children under parent badge and keeps orphan flagged cleanly.
			requiref(t, len(s.Items) == 2, "[%s] expected 2 items in list (parent + orphan), got %d", appearance, len(s.Items))
			requiref(t, len(s.Items[0].Subagents) == 5, "[%s] expected five preview children: %+v", appearance, s.Items[0].Subagents)
			requiref(t, !(!tt.HasText("含 13 子会话") || tt.HasText("含 5 子会话") || !tt.HasText("子会话 · explorer")), "[%s] missing subagent badges in left list: %v", appearance, tt.Texts())
			requiref(t, tt.HasText("子会话 (13)"), "[%s] expected 3-way tab with 子会话 (13) on parent session: %v", appearance, tt.Texts())

			tt.Advance(time.Second)
			tt.Frame()
			tt.Advance(time.Second)
			tt.Frame()
			fixtureImage(t, tt, "raw-child-total-"+appearance)

			// 2. Switch to 子会话 (13) tab -> see BOTH QA+tool subagent and 0-QA tool-only subagent.
			clickProjectUI(t, tt, "子会话 (13)")
			requiref(t, !(!s.SessionSubagents || !tt.HasText("共 13 个关联子会话") || !tt.HasText("排查子会话并发") || !tt.HasText("已保存 1 轮问答 · 2 条工具轨迹") || !tt.HasText("已保存 0 轮问答 · 1 条工具轨迹")), "[%s] subagents list view missing QA/tool subagent cards: %v", appearance, tt.Texts())
			clickProjectUI(t, tt, "btw：汇报进度")
			drainReading(t, updates, func() bool {
				return !s.Reading && s.Selected != nil && s.Selected.ID == btwChild.ID && s.SourcePage != nil
			})
			tt.Frame()
			requiref(t, !(!tt.HasText("btw") || !tt.HasText("用户") || tt.HasText("上游消息")), "btw reader lost its label or question author: %v", tt.Texts())
			fixtureImage(t, tt, "btw-reader-"+appearance)
			clickProjectUI(t, tt, "返回主会话")
			tt.Frame()

			// 3. Click research subagent (has QA + tools) -> opens full reader defaulting to 问答 with 上游消息 label.
			clickProjectUI(t, tt, "子会话 · research：排查子会话并发")
			drainReading(t, updates, func() bool {
				return !s.Reading && s.Selected != nil && s.Selected.ID == childQAID && s.SourcePage != nil
			})
			tt.Frame()
			requiref(t, !(s.SessionTools), "[%s] QA-containing subagent should default to 问答 tab, not 工具轨迹", appearance)
			requiref(t, !(!tt.HasText("返回主会话") || !tt.HasText("上游消息") || !tt.HasText("Research prompt from coordinator") || !tt.HasText("Agent-to-agent finding details")), "[%s] QA subagent reader missing expected dialogue or parent bar: %v", appearance, tt.Texts())
			// Can also switch to 工具轨迹 on the same subagent!
			clickProjectUI(t, tt, "工具轨迹")
			requiref(t, !(!s.SessionTools || !tt.HasText("Grep")), "[%s] failed switching to 工具轨迹 on QA+tools subagent: %v", appearance, tt.Texts())

			// 4. Click 返回主会话 -> instantaneously returns to parent's 子会话 (13) tab.
			clickProjectUI(t, tt, "返回主会话")
			tt.Frame()
			requiref(t, !(s.Selected == nil || s.Selected.ID != parentID || !s.SessionSubagents), "[%s] expected immediate return to parent subagents tab, got selected=%v subagentsTab=%v", appearance, s.Selected, s.SessionSubagents)

			// 5. Click 0-QA tool-only subagent -> opens full reader defaulting to 工具轨迹 tab, with 问答 still reachable.
			clickProjectUI(t, tt, fmt.Sprintf("子会话 · image-generator：子会话 · image-generator"))
			drainReading(t, updates, func() bool {
				return !s.Reading && s.Selected != nil && s.Selected.ID == childToolsID && s.SourcePage != nil
			})
			tt.Frame()
			requiref(t, !(!s.SessionTools || !tt.HasText("generate_image")), "[%s] 0-QA subagent should default to 工具轨迹 and show traces: %v", appearance, tt.Texts())
			clickProjectUI(t, tt, "问答")
			requiref(t, !(s.SessionTools || !tt.HasText("此会话尚无已保存的问答")), "[%s] 问答 tab should still be inspectable on tool-only subagent: %v", appearance, tt.Texts())

			// 6. Direct jump to child subagent (no cached SubagentParent) -> 返回主会话 loads parent cleanly.
			a.selectItem(s, s.Items[0].Subagents[0])
			drainReading(t, updates, func() bool {
				return !s.Reading && s.Selected != nil && s.Selected.ID == childQAID && s.SourcePage != nil
			})
			tt.Frame()
			require(t, s.SubagentParent == nil, "selectItem must clear SubagentParent")
			clickProjectUI(t, tt, "返回主会话")
			drainReading(t, updates, func() bool {
				return !s.Reading && s.Selected != nil && s.Selected.ID == parentID && s.SourcePage != nil
			})
			tt.Frame()
			requiref(t, tt.HasText("多 Agent 主会话规划与验证"), "[%s] direct-jump return to parent failed: %v", appearance, tt.Texts())
		})
	}
}

func TestSessionTabsGlobalScrollAlignmentAndFlickerFreeSwitch(t *testing.T) {
	now := time.Now().UTC().Format(time.RFC3339)
	a := projectUIFixture()
	a.kind = "原始记录"
	s := a.state()

	sess := Session{ID: "codex_tabs-align", Dataset: "ds", User: "owner", Updated: now, ArchiveBacked: true}
	page := SessionHistoryPage{
		Paging: true,
		Limit:  20,
		SessionDetail: SessionDetail{
			Session:                sess,
			Label:                  "统一会话标签与全局滚动对齐验证",
			Count:                  12,
			ToolCount:              1,
			SessionRecallsRecorded: true,
			SessionRecalls: []api.SessionRecallHit{
				{DatasetID: "ds", DocumentID: "m1", Title: "核心边界记忆", AdoptionStatus: "edit"},
				{DatasetID: "ds", DocumentID: "m2", Title: "旧版规范记忆", LifecycleState: "superseded", AdoptionStatus: "none"},
			},
		},
	}
	for idx := range 12 {
		q := QA{
			ID:       fmt.Sprintf("q-%d", idx),
			Question: fmt.Sprintf("用户提问第 %d 轮", idx+1),
			Answer:   fmt.Sprintf("Agent 详细回答第 %d 轮，包含多段文字以验证全局滚动。", idx+1),
		}
		if idx == 0 {
			q.ReadPaths = []string{"AGENTS.md", "core/AGENTS.md"}
			q.SubagentReadPaths = []string{"docs/architecture/boundaries.md"}
		}
		page.QAs = append(page.QAs, q)
	}
	page.Traces = []Trace{{ID: "t-1", Name: "read_file", Status: "success"}}
	item, pagePtr := sessionItemFromHistoryPage(Item{Kind: "会话"}, page)

	// 1. Item 1: Frame-1 session selection renders header + tab bar stably with 0 skeleton flash and 0 second fade blink on ready.
	stubSess := sess
	stubItem := Item{
		ID: sess.ID, Dataset: "ds", Kind: "会话", Title: item.Title,
		SessionSummary: "已保存 12 轮问答 · 1 条工具轨迹", Date: now,
		Session: &stubSess, SubagentTotalCount: 2,
	}
	s.Loaded = true
	s.Items = []Item{stubItem}
	s.Selected = &stubItem
	s.SourcePage = nil
	s.Reading = true
	s.SessionReadStartedAt = time.Now()

	tt := ui.NewTester(a.View, 1200, 820)
	tt.Frame()
	if _, ok := tt.Find("会话内容类型"); !ok || !tt.HasText("子会话 (2)") || !tt.HasText("召回记忆") || !tt.HasText("读取文档") {
		t.Fatalf("frame-1 loading session missing stable tab bar: %v", tt.Texts())
	}
	fadeDuringLoad := a.motionRuns.docBodyFade

	// Transition loading -> ready (simulate <15ms local gateway response): zero second docBodyFade blink.
	s.Reading = false
	s.SessionReadStartedAt = time.Time{}
	s.Selected = &item
	s.SourcePage = pagePtr
	tt.Frame()
	if a.motionRuns.docBodyFade != fadeDuringLoad {
		t.Fatalf("loading -> ready caused extra docBodyFade blink (%d -> %d)", fadeDuringLoad, a.motionRuns.docBodyFade)
	}

	// 2. Item 9 + Item 2 + Item 3 + Item 7: Verify merged tabs, removal of 被用到, ⓘ tooltip, and spacious file rows.
	if !tt.HasText("召回 2 条记忆") || !tt.HasText("读取 3 个文件") {
		t.Fatalf("merged session tabs missing counts: %v", tt.Texts())
	}
	// Expand per-QA read paths and verify Item 7 MinHeight(30) & 4px gap.
	const turnRPSummary = "读取 3 个文件 · AGENTS.md、core/AGENTS.md、boundaries.md"
	clickProjectUI(t, tt, turnRPSummary)
	tt.Frame()
	rFile1, okF1 := tt.Find("AGENTS.md")
	rFile2, okF2 := tt.Find("core/AGENTS.md")
	if !okF1 || !okF2 || rFile1.H < 30 || rFile2.H < 30 || (rFile2.Y-(rFile1.Y+rFile1.H)) < 3.5 {
		t.Fatalf("per-QA file rows cramped or zero-gap: f1=%+v (ok=%v) f2=%+v (ok=%v)", rFile1, okF1, rFile2, okF2)
	}

	// Switch to 召回 2 条记忆 tab.
	clickProjectUI(t, tt, "召回 2 条记忆")
	tt.Frame()
	if !tt.HasText("核心边界记忆") || !tt.HasText("旧版规范记忆") || !tt.HasText("已入遗忘盒子") || !tt.HasText("共 2 条召回记忆") {
		t.Fatalf("recall tab missing recall hits: %v", tt.Texts())
	}
	if _, ok := tt.Find("召回记忆说明"); !ok {
		t.Fatalf("recall tab missing ⓘ 召回记忆说明 icon")
	}
	for _, retired := range []string{"被用到", "未用到", "改过它提到的文件", "读过它提到的文件"} {
		if tt.HasText(retired) {
			t.Fatalf("recall tab rendered retired adoption label %q", retired)
		}
	}
	if gotCopy := sessionCopyBody(s, item); !strings.Contains(gotCopy, "核心边界记忆") || !strings.Contains(gotCopy, "旧版规范记忆（已入遗忘盒子）") {
		t.Fatalf("recall tab copy body mismatch: %q", gotCopy)
	}

	// Switch to 读取 3 个文件 tab.
	clickProjectUI(t, tt, "读取 3 个文件")
	tt.Frame()
	if !tt.HasText("共 3 个项目文档 · 含子会话 1 个") || !tt.HasText("子会话读取") || !tt.HasText("docs/architecture/boundaries.md") {
		t.Fatalf("doc-reads tab missing summary or subagent group: %v", tt.Texts())
	}
	dFile1, okD1 := tt.Find("AGENTS.md")
	dFile2, okD2 := tt.Find("core/AGENTS.md")
	if !okD1 || !okD2 || dFile1.H < 30 || (dFile2.Y-(dFile1.Y+dFile1.H)) < 3.5 {
		t.Fatalf("doc-reads tab file rows cramped: d1=%+v d2=%+v", dFile1, dFile2)
	}
	if gotCopy := sessionCopyBody(s, item); !strings.Contains(gotCopy, "AGENTS.md") || !strings.Contains(gotCopy, "## 子会话读取") {
		t.Fatalf("doc-reads tab copy body mismatch: %q", gotCopy)
	}

	// 3. Item 4 (Global Scroll): scrolling QA view moves the header inside VirtualizedList rather than pinning half the window.
	clickProjectUI(t, tt, "问答")
	tt.Frame()
	barAtTop, okTop := tt.Find("项目内容工具栏")
	require(t, okTop, "missing 项目内容工具栏 at top")
	tt.Scroll(900, 400, 0, 260)
	tt.Frame()
	if barAfterScroll, okAfter := tt.Find("项目内容工具栏"); okAfter && barAfterScroll.Y >= barAtTop.Y-10 {
		t.Fatalf("header remained pinned outside global scroll: before=%+v after=%+v", barAtTop, barAfterScroll)
	}

	// 4. Item 5 (Strict 680px Left/Right Alignment) & Item 6 (Symmetric sp4=16px subagentContext margins) via renderGlobalSessionDetail at 980px L3 width.
	subSess := Session{
		ID: "codex_sub-align", Dataset: "ds", User: "owner", Updated: now,
		IsSubagent: true, ParentSessionID: "codex_parent", SubagentRole: "worker", ArchiveBacked: true,
	}
	subPage := page
	subPage.Session = subSess
	subPage.ParentLabel = "上游主会话标题"
	subItem, subPagePtr := sessionItemFromHistoryPage(Item{Kind: "会话"}, subPage)
	l3Pane := &pane{Selected: &subItem, SourcePage: subPagePtr, HighlightReadPath: "core/AGENTS.md", Tools: map[string]bool{}}

	ttL3 := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Background(tok.Bg).Children(func() {
			a.renderGlobalSessionDetail(c, l3Pane, "Memlane", subItem, nil)
		})
	}, 980, 820)
	ttL3.Frame()

	subBackRect, okBack := ttL3.Find("返回主会话")
	metaBarRect, okMeta := ttL3.Find("会话内容工具栏")
	segRect, okSeg := ttL3.Find("会话内容类型")
	refreshRect, okRef := ttL3.Find("重新读取会话")
	rpToggleRect, okRP := ttL3.Find(turnRPSummary)
	if !okBack || !okMeta || !okSeg || !okRef || !okRP {
		t.Fatalf("L3 alignment elements missing: back=%v meta=%v seg=%v ref=%v rp=%v", okBack, okMeta, okSeg, okRef, okRP)
	}
	// Centered 680px column inside 980px viewport -> X = 150, W = 680, Right = 830.
	if math.Abs(float64(metaBarRect.W-680)) > 1 || math.Abs(float64(metaBarRect.X-150)) > 1 {
		t.Fatalf("expected 680px centered column at X=150, got metaBar=%+v", metaBarRect)
	}
	if math.Abs(float64(segRect.X-metaBarRect.X)) > 1 ||
		math.Abs(float64((refreshRect.X+refreshRect.W)-(metaBarRect.X+metaBarRect.W))) > 1 ||
		math.Abs(float64(rpToggleRect.X-metaBarRect.X)) > 1 ||
		math.Abs(float64((rpToggleRect.X+rpToggleRect.W)-(metaBarRect.X+metaBarRect.W))) > 1 {
		t.Fatalf("horizontal left/right alignment mismatch: meta=%+v seg=%+v refresh=%+v rpToggle=%+v",
			metaBarRect, segRect, refreshRect, rpToggleRect)
	}
	// Item 6: subagentContext banner outer padding is sp3 (12px) + 1px border = 13px above/below back button (height 24 -> banner height 50).
	// Banner top = 16px (Sp3=12 + sp1=4), so back button Y ≈ 16 + 13 = 29; banner bottom = 16 + 50 = 66, metaBar.Y ≈ 66 + 16 = 82 (symmetric 16px top & bottom!).
	bannerTop := subBackRect.Y - 13
	bannerBottom := subBackRect.Y + subBackRect.H + 13
	bottomGap := metaBarRect.Y - bannerBottom
	if math.Abs(float64(bannerTop-16)) > 2 || math.Abs(float64(bottomGap-16)) > 2 {
		t.Fatalf("subagentContext top/bottom margin asymmetric: bannerTop=%.1f bottomGap=%.1f (back=%+v meta=%+v)",
			bannerTop, bottomGap, subBackRect, metaBarRect)
	}
}

func TestSessionDelayedSkeletonWakeupDocReadHighlightAndHeaderCopyGuard(t *testing.T) {
	now := time.Now().UTC().Format(time.RFC3339)
	a := projectUIFixture()
	a.kind = "原始记录"
	s := a.state()

	// 1. P1-1 (R1-A2 + R1-B1): <120ms skeleton suppression schedules single c.After wakeup and settles to 0% CPU at >=120ms.
	slowSess := Session{ID: "codex_slow-read", Dataset: "ds", User: "owner", Updated: now}
	slowStub := Item{
		ID: slowSess.ID, Dataset: "ds", Kind: "会话", Title: "慢速读取测试",
		SessionSummary: "已保存 3 轮问答", Date: now, Session: &slowSess,
	}
	s.Loaded = true
	s.Items = []Item{slowStub}
	s.Selected = &slowStub
	s.SourcePage = nil
	s.Reading = true
	s.SessionReadDelayArmed = true
	s.SessionReadStartedAt = time.Time{}

	var capturedRows []detailRow
	renders := 0
	ttSlow := ui.NewTester(func(c *ui.Context) {
		c.DisableAnimations()
		renders++
		capturedRows = buildSessionDetailRowsAt(c, a, s, slowStub, false)
		a.renderGlobalSessionDetail(c, s, "Memlane", slowStub, nil)
	}, 980, 600)
	if len(capturedRows) != 0 {
		t.Fatalf("frame 1 (<120ms) must suppress loading skeleton, got rows=%+v", capturedRows)
	}
	rendersAfterInit := renders
	// Advance 60ms (<120ms) WITHOUT calling Frame(): c.After(120ms) must not have fired yet.
	ttSlow.Advance(60 * time.Millisecond)
	if len(capturedRows) != 0 || renders != rendersAfterInit {
		t.Fatalf("at 60ms (<120ms) expected 0 rows and no premature wakeup, got rows=%d renders=%d->%d", len(capturedRows), rendersAfterInit, renders)
	}
	// Advance another 70ms (130ms >= 120ms) WITHOUT calling Frame(): c.After(120ms) fires automatically!
	ttSlow.Advance(70 * time.Millisecond)
	if len(capturedRows) != 1 || capturedRows[0].kind != detailRowLoadingSkeleton {
		t.Fatalf("at 130ms (>=120ms) expected c.After wakeup to render loading skeleton row, got %+v", capturedRows)
	}
	// Advance 5 full seconds WITHOUT calling Frame(): 0 additional view rebuilds proves c.After stopped scheduling.
	rendersAtSkeleton := renders
	ttSlow.Advance(5 * time.Second)
	if renders != rendersAtSkeleton {
		t.Fatalf("after 120ms skeleton threshold, c.After must stop scheduling rebuilds: renders=%d->%d",
			rendersAtSkeleton, renders)
	}
	// Under ReduceMotion (and once reading completes), zero paint/animation frames remain pending (0% idle CPU).
	ttSlow.SetPreferences(ui.Preferences{ReduceMotion: true})
	ttSlow.Frame()
	if ttSlow.FramePending() {
		t.Fatalf("expected 0 pending frames under ReduceMotion, got FramePending=true")
	}

	// 2. P1-2 (R1-A3): detailRowDocReadFile sets highlightRead, scrolls to off-screen target on Doc Reads tab,
	//    and clears RevealItem on miss or manual tab switch so switching tabs never hijacks scroll.
	var manyDocs []string
	for idx := range 35 {
		manyDocs = append(manyDocs, fmt.Sprintf("docs/module-%02d/README.md", idx))
	}
	targetDoc := "docs/module-32/README.md"
	docPage := SessionHistoryPage{
		Paging: true,
		Limit:  20,
		SessionDetail: SessionDetail{
			Session: slowSess,
			Label:   "长文件列表定位验证",
			Count:   1,
			QAs: []QA{{
				ID:                "q-many",
				Question:          "扫描所有模块说明",
				Answer:            "已完成扫描",
				SubagentReadPaths: manyDocs,
			}},
		},
	}
	docItem, docPagePtr := sessionItemFromHistoryPage(Item{Kind: "会话"}, docPage)
	s.Reading, s.SessionReadDelayArmed, s.SessionReadStartedAt = false, false, time.Time{}
	s.Selected, s.SourcePage = &docItem, docPagePtr
	s.HighlightReadPath = "./" + strings.ToUpper(targetDoc)
	setSessionExtraTab(s, docItem, sessionTabDocReads)
	s.RevealItem = "__highlight_read__"

	docRows := buildSessionDetailRows(a, s, docItem, true)
	matchedDocRow := false
	for _, r := range docRows {
		if r.kind == detailRowDocReadFile && r.filePath == targetDoc && r.highlightRead {
			matchedDocRow = true
		}
	}
	if !matchedDocRow {
		t.Fatalf("expected detailRowDocReadFile for %q to set highlightRead=true", targetDoc)
	}

	ttDoc := ui.NewTester(a.View, 1200, 520)
	ttDoc.Frame()
	ttDoc.Frame()
	if s.RevealItem != "" {
		t.Fatalf("RevealItem should be cleared after revealing highlighted doc-read row, got %q", s.RevealItem)
	}
	docScroll := s.DetailScroll[sessionDetailScrollKey(s, docItem)]
	if docScroll == nil || docScroll.Y <= 0 {
		t.Fatalf("expected VirtualizedList to scroll down to off-screen highlighted file row, got scroll=%+v", docScroll)
	}

	// Unmatched __highlight_read__ must clear RevealItem immediately instead of lingering for later tab switches.
	s.HighlightReadPath = "docs/not-in-page.md"
	s.RevealItem = "__highlight_read__"
	ttDoc.Frame()
	if s.RevealItem != "" {
		t.Fatalf("unmatched __highlight_read__ lingered in RevealItem=%q", s.RevealItem)
	}

	// Manual tab switch in sessionHistoryControls also clears any pending reveal sentinel.
	docScroll.Y = 0
	ttDoc.Frame()
	s.RevealItem = "__highlight_read__"
	clickProjectUI(t, ttDoc, "问答")
	if s.RevealItem != "" {
		t.Fatalf("manual tab switch did not clear RevealItem=%q", s.RevealItem)
	}

	// 3. P1-3 (R1-A4): Header "复制内容" button must stay disabled when sessionHistoryMissing or Document preview-only.
	unavail := false
	missingPage := SessionHistoryPage{
		Paging: true,
		Limit:  20,
		SessionDetail: SessionDetail{
			Session:          slowSess,
			HistoryAvailable: &unavail,
		},
	}
	missingItem, missingPagePtr := sessionItemFromHistoryPage(Item{Kind: "会话"}, missingPage)
	s.Selected, s.SourcePage = &missingItem, missingPagePtr
	if canCopyProjectDetailItem(missingItem) {
		t.Fatalf("canCopyProjectDetailItem must be false when sessionHistoryMissing is true")
	}
	previewOnlyDoc := Item{
		ID: "doc-preview", Dataset: "ds", Kind: "知识", Preview: "only summary preview",
		BodyLoaded: false, Document: &Document{ID: "doc-preview", Dataset: "ds", Name: "预览记忆"},
	}
	if canCopyProjectDetailItem(previewOnlyDoc) {
		t.Fatalf("canCopyProjectDetailItem must be false for unloaded Document with only Preview")
	}

	// 4. P2: captureSessionRecallOrigin + restoreReadingLocation preserves SessionTab across same-pane raw_qa jump.
	s.Selected, s.SourcePage = &docItem, docPagePtr
	setSessionExtraTab(s, docItem, sessionTabRecalls)
	origin := a.captureSessionRecallOrigin(s)
	resetSessionTabs(s)
	a.searchOrigin = origin
	a.returnFromSessionRecall()
	if activeSessionTab(a.state(), docItem) != sessionTabRecalls {
		t.Fatalf("returnFromSessionRecall did not restore Recall tab: got %q", activeSessionTab(a.state(), docItem))
	}
}
