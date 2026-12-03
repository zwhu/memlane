package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
)

func TestOpenRecalledQAAnchorsSessionAndHighlightsMessage(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		listed, listArrivesFirst bool
	}{
		{name: "off-page after history"},
		{name: "off-page before history", listArrivesFirst: true},
		{name: "listed before history", listed: true, listArrivesFirst: true},
		{name: "listed after history", listed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const base = "http://127.0.0.1:61255"
			const dataset = "12345678-9abc-4def-8123-123456789abc"
			const compact = "123456789abc4def8123123456789abc"
			a, updates := p1TestApp(t, base, base, p1TestTokenFile(t))
			a.Config.Projects[0].Dataset = compact
			listReady, historyReady := make(chan struct{}), make(chan struct{})
			var historyCalls atomic.Int32
			wait := func(r *http.Request, ready <-chan struct{}) bool {
				select {
				case <-ready:
					return true
				case <-r.Context().Done():
					return false
				}
			}
			session := Session{ID: "recalled-session", Dataset: dataset, User: "recalled-user", Agent: "codex", ArchiveBacked: true}
			a.Client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/raw-records":
					if r.URL.Query().Get("project_id") != "p1" {
						t.Errorf("unexpected raw records project: %s", r.URL)
					}
					if !wait(r, listReady) {
						return
					}
					items := []api.RawItem{{Kind: "session", SessionID: "first-page-session", DatasetID: dataset, UserID: "recalled-user", Title: "另一条会话"}}
					if tc.listed {
						for i := 1; i < 15; i++ {
							items = append(items, api.RawItem{Kind: "session", SessionID: fmt.Sprintf("other-%d", i), DatasetID: dataset})
						}
						items = append(items, api.RawItem{Kind: "session", DatasetID: dataset, SessionID: session.ID,
							UserID: session.User, AgentID: session.Agent, ArchiveBacked: true, Title: "召回的会话"})
					}
					_ = json.NewEncoder(w).Encode(api.RawRecordsPage{Items: items})
				case "/v1/raw-records/session-history":
					historyCalls.Add(1)
					q := r.URL.Query()
					if q.Get("dataset_id") != compact || q.Get("session_id") != session.ID || q.Get("user_id") != session.User || q.Get("agent_id") != session.Agent {
						t.Errorf("unexpected history identity: %s", r.URL)
					}
					if !wait(r, historyReady) {
						return
					}
					qas := make([]QA, 9)
					for i := range qas {
						qas[i] = QA{ID: "repeated-message", ArchiveID: strconv.Itoa(100 + i), Question: "阅读这条原始问题", Answer: "这里是会话里保存的回答。"}
					}
					_ = json.NewEncoder(w).Encode(SessionHistoryPage{SessionDetail: SessionDetail{
						Session: session, Label: "召回的会话", QAs: qas, Count: len(qas),
					}, Paging: true, Limit: 20})
				default:
					http.NotFound(w, r)
				}
			})}
			a.openRecalledCards(RecallEvent{Hits: []RecallHit{
				{Dataset: compact, Document: "rawqa:entry", Kind: "qa", SessionID: session.ID, UserID: session.User, AgentID: session.Agent, MessageID: "repeated-message", ArchiveID: "108"},
			}}, compact, "qa")
			s := a.state()
			if a.page != "知识" || a.kind != "原始记录" || len(s.Knowledge.RecallFilter) != 0 || s.Selected == nil || s.Selected.ID != session.ID {
				t.Fatalf("wrong recall destination: %s/%s, selection=%+v, filter=%v", a.page, a.kind, s.Selected, s.Knowledge.RecallFilter)
			}
			request := s.readRequest
			if tc.listArrivesFirst {
				close(listReady)
				drainReading(t, updates, func() bool { return !s.Loading })
				if s.Selected == nil || s.Selected.ID != session.ID || !s.Reading || s.readRequest != request || s.Error != "" {
					t.Fatalf("list update interrupted in-flight history: selected=%+v reading=%v error=%q", s.Selected, s.Reading, s.Error)
				}
				close(historyReady)
			} else {
				close(historyReady)
				drainReading(t, updates, func() bool { return !s.Reading })
				if tc.listed {
					tester := ui.NewTester(a.projectReading, 1200, 820)
					tester.Advance(time.Second)
					if !s.Loading || s.RevealItem != s.Selected.Key() {
						t.Fatal("intermediate frame consumed the list reveal before the list settled")
					}
				}
				close(listReady)
			}
			drainReading(t, updates, func() bool { return !s.Loading && !s.Reading })
			if s.Selected == nil || s.Selected.Detail == nil || s.Selected.ID != session.ID || s.Error != "" || s.readRequest != request || historyCalls.Load() != 1 {
				t.Fatalf("recall history was lost or loaded again: selected=%+v error=%q calls=%d", s.Selected, s.Error, historyCalls.Load())
			}
			matching := 0
			for _, row := range s.Items {
				if matchesSessionItem(*s.Selected, row) {
					matching++
					if row.Key() != s.Selected.Key() {
						t.Fatalf("list kept a stale session key: %q vs %q", row.Key(), s.Selected.Key())
					}
				}
			}
			if matching != 1 || s.RevealItem != s.Selected.Key() || (!tc.listed && s.Items[0].ID != session.ID) {
				t.Fatalf("session anchor = %q, matching rows = %d, list = %+v", s.RevealItem, matching, s.Items)
			}
			rows := buildSessionDetailRows(a, s, *s.Selected, true)
			for _, row := range rows {
				if want := row.kind == detailRowQAPrompt && row.messageID == "108"; row.recalled != want {
					t.Fatalf("unexpected highlight for row %q", row.key)
				}
			}
			tester := ui.NewTester(a.projectReading, 1200, 820)
			tester.Advance(time.Second)
			if _, ok := tester.Find("本次召回"); !ok || s.RawRecall.RevealMessage ||
				!tester.HasText("本次召回 · 1 条原始问答") || tester.HasText("暂不可用") {
				t.Fatalf("recall banner or highlighted prompt missing: %v", tester.Texts())
			}
			if tc.listed {
				first, last := s.WidgetList.Visible()
				if s.ListSelection != 15 || first > 15 || last < 15 || s.RevealItem != "" {
					t.Fatalf("settled list did not scroll to recalled row 15, selection=%d visible=%d..%d reveal=%q", s.ListSelection, first, last, s.RevealItem)
				}
			}
			if tc.listed && !tc.listArrivesFirst {
				key := s.Selected.Key()
				if s.Selected.Dataset != dataset || s.SourcePage.Dataset != dataset || len(s.DetailLists) == 0 {
					t.Fatal("history did not populate the hyphenated detail state")
				}
				a.detailChunks.GetOrSplitMarkdown(dataset, s.Selected.ID, "prompt", s.Selected.Body)
				s.Items[15].Detail, s.Items[15].Body = s.Selected.Detail, s.Selected.Body
				a.readingRevisions = map[string]uint64{key: 1}
				a.InvalidateReading(compact)
				if s.Selected != nil || s.SourcePage != nil || len(s.DetailLists) != 0 || a.detailChunks.Len() != 0 ||
					s.Items[15].Detail != nil || s.Items[15].Body != "" || s.Items[15].ReadingState != "unavailable" ||
					s.RawRecall != nil || len(a.readingRevisions) != 0 {
					t.Fatalf("compact UUID invalidation retained hyphenated session state: %+v", s.Items[15])
				}
			}
		})
	}
}

func TestOpenRecalledQAUnavailableAndCleanup(t *testing.T) {
	a := projectUIFixture()
	a.Update = nil
	event := RecallEvent{Hits: []RecallHit{{Dataset: "ds", Document: "rawqa:purged", Kind: "qa", SessionID: "  "}}}
	open := func() *pane {
		t.Helper()
		a.openRecalledCards(event, "ds", "qa")
		s := a.state()
		if a.page != "知识" || a.kind != "原始记录" || s.Selected != nil || s.RawRecall == nil ||
			!s.RawRecall.UnavailableOnly || s.RawRecall.UnavailableCount != 1 || len(s.Knowledge.RecallFilter) != 0 {
			t.Fatalf("unavailable recall did not stay on raw records: %s/%s, recall=%+v", a.page, a.kind, s.RawRecall)
		}
		return s
	}
	s := open()
	tester := ui.NewTester(a.projectReading, 1200, 820)
	if !tester.HasText("本次召回的原始问答已清除或暂不可用") {
		t.Fatalf("unavailable banner missing: %v", tester.Texts())
	}
	clickProjectUI(t, tester, "关闭")
	if s.RawRecall != nil {
		t.Fatal("close retained recall context")
	}
	open()
	tester.Frame()
	clickProjectUI(t, tester, "返回动态")
	if a.page != "总览" || s.RawRecall != nil {
		t.Fatal("return to activity retained recall context")
	}
	open()
	a.switchProjectKind("知识")
	if a.kind != "知识" || s.RawRecall != nil || a.state().RawRecall != nil {
		t.Fatal("switching tabs retained recall context")
	}
	open()
	a.navigateKind("知识", 1, "原始记录")
	if s.RawRecall != nil || a.state().RawRecall != nil {
		t.Fatal("switching projects retained recall context")
	}
	open()
	invalidateReadingPane(s, "ds")
	if s.RawRecall != nil {
		t.Fatal("invalidating an empty pane retained recall context")
	}
}

func TestOpenMixedRecallKnowledgeGroupFiltersOnlyKnowledge(t *testing.T) {
	const base = "http://127.0.0.1:61255"
	a, updates := p1TestApp(t, base, base, p1TestTokenFile(t))
	a.Client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/knowledge" {
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		if q.Get("recall_event_id") == "mixed" && q.Get("recall_agent_id") == "agent" {
			_ = json.NewEncoder(w).Encode(v2ProjectKnowledgeResponse{
				ProjectID: "p1", DatasetID: "ds-1", TotalFiltered: 1,
				Items: []v2KnowledgeItem{{DocID: "memory", DatasetID: "ds-1", Kind: "knowledge", Title: "召回的记忆"}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(v2ProjectKnowledgeResponse{ProjectID: "p1", DatasetID: "ds-1"})
	})}
	a.openRecalledCards(RecallEvent{ID: "mixed", AgentID: "agent", Hits: []RecallHit{
		{Dataset: "ds-1", Document: "memory", Kind: "knowledge"},
		{Dataset: "ds-1", Document: "rawqa:entry", Kind: "qa"},
		{Dataset: "ds-1", Document: "rawqa:legacy"},
		{Dataset: "elsewhere", Document: "other-memory", Kind: "knowledge"},
	}}, "ds-1", "knowledge")
	s := a.state()
	drainReading(t, updates, func() bool { return s.Loaded && !s.Loading })
	if a.page != "知识" || a.kind != "知识" || s.RawRecall != nil || len(s.Knowledge.RecallFilter) != 1 ||
		!s.Knowledge.RecallFilter["memory"] || s.Knowledge.TotalFiltered != 1 {
		t.Fatalf("knowledge recall used the wrong filter: %+v", s.Knowledge)
	}
	tester := ui.NewTester(func(c *ui.Context) { a.knowledgeFilterBar(c, s) }, 700, 180)
	if !tester.HasText("本次召回 · 1 条") || tester.HasText("条暂不可用") {
		t.Fatalf("mixed recall showed a false unavailable count: %v", tester.Texts())
	}
}

func TestRawRecallCyclesDistinctSessions(t *testing.T) {
	a := projectUIFixture()
	a.Update = nil
	a.openRecalledCards(RecallEvent{Hits: []RecallHit{
		{Dataset: "ds", Document: "rawqa:a", SessionID: "first", UserID: "user", MessageID: "a"},
		{Dataset: "ds", Document: "rawqa:b", SessionID: "first", MessageID: "b"},
		{Dataset: "ds", Document: "rawqa:c", SessionID: "second", MessageID: "c"},
		{Dataset: "ds", Document: "rawqa:missing"},
	}}, "ds", "qa")
	s := a.state()
	if s.RawRecall == nil || len(s.RawRecall.Sessions) != 2 || s.RawRecall.Sessions[0].HitCount != 2 ||
		s.RawRecall.TotalHits != 4 || s.RawRecall.UnavailableCount != 1 || s.Selected.ID != "first" ||
		s.RawRecall.UserID != "user" || !s.RawRecall.MessageIDs["a"] || !s.RawRecall.MessageIDs["b"] {
		t.Fatalf("incorrect session grouping: %+v", s.RawRecall)
	}
	tester := ui.NewTester(a.projectReading, 1200, 820)
	if !tester.HasText("1 条暂不可用") {
		t.Fatal("partial unavailability missing from banner")
	}
	clickProjectUI(t, tester, "切换会话 (1/2)")
	if s.Selected.ID != "second" || !s.RawRecall.MessageIDs["c"] || s.RawRecall.MessageIDs["a"] {
		t.Fatalf("session switch retained previous targets: %+v", s.RawRecall)
	}
	clickProjectUI(t, tester, "切换会话 (2/2)")
	if s.Selected.ID != "first" || len(s.Items) != 2 {
		t.Fatalf("cycling sessions did not reuse existing rows: selected=%+v items=%+v", s.Selected, s.Items)
	}
}

func TestRawRecallRefreshWithdrawsErasedSession(t *testing.T) {
	for _, tc := range []struct {
		name          string
		historyStatus int
		listFails     bool
		directHistory bool
		unavailable   bool
	}{
		{name: "history unavailable", historyStatus: http.StatusOK, unavailable: true},
		{name: "history 404", historyStatus: http.StatusNotFound, unavailable: true},
		{name: "history 503 then off-page retry", historyStatus: http.StatusServiceUnavailable},
		{name: "direct history refresh 503 then retry", historyStatus: http.StatusServiceUnavailable, directHistory: true},
		{name: "list 503 then listed retry", listFails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const base = "http://127.0.0.1:61255"
			a, updates := p1TestApp(t, base, base, p1TestTokenFile(t))
			session := Session{ID: "erased", Dataset: "ds-1", User: "user", Agent: "agent", ArchiveBacked: true}
			var phase atomic.Int32
			var historyCalls atomic.Int32
			a.Client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/raw-records":
					if phase.Load() == 1 && tc.listFails {
						http.Error(w, "list temporarily unavailable", http.StatusServiceUnavailable)
						return
					}
					page := api.RawRecordsPage{}
					if phase.Load() == 0 || tc.listFails {
						page.Items = []api.RawItem{{Kind: "session", DatasetID: session.Dataset, SessionID: session.ID,
							UserID: session.User, AgentID: session.Agent, ArchiveBacked: true}}
					}
					_ = json.NewEncoder(w).Encode(page)
				case "/v1/raw-records/session-history":
					historyCalls.Add(1)
					q := r.URL.Query()
					if q.Get("dataset_id") != session.Dataset || q.Get("session_id") != session.ID ||
						q.Get("user_id") != session.User || q.Get("agent_id") != session.Agent {
						t.Errorf("history request lost recalled identity: %s", r.URL)
					}
					page := SessionHistoryPage{SessionDetail: SessionDetail{Session: session, Label: "归档会话"}, Paging: true, Limit: 20}
					if phase.Load() != 1 {
						page.Count = 1
						page.QAs = []QA{{ID: "turn", ArchiveID: "42", Question: "原本可读的旧问题", Answer: "原本可读的旧回答"}}
					} else if tc.historyStatus == http.StatusOK {
						page.HistoryAvailable = boolPtr(false)
					} else {
						http.Error(w, "history read failed", tc.historyStatus)
						return
					}
					_ = json.NewEncoder(w).Encode(page)
				default:
					http.NotFound(w, r)
				}
			})}
			a.openRecalledQA(RecallEvent{Hits: []RecallHit{{Dataset: session.Dataset, Kind: "qa",
				SessionID: session.ID, UserID: session.User, AgentID: session.Agent, ArchiveID: "42"}}}, session.Dataset)
			s := a.state()
			drainReading(t, updates, func() bool { return !s.Loading && !s.Reading })
			if s.Selected == nil || sessionCopyBody(s, *s.Selected) == "" {
				t.Fatal("setup did not load a copyable recall")
			}
			tester := ui.NewTester(a.projectReading, 1200, 820)
			tester.Advance(time.Second)
			if !tester.HasText("原本可读的旧问题") {
				t.Fatal("setup did not render recalled QA")
			}
			s.RawRecall.RevealMessage = true
			phase.Store(1)
			if tc.directHistory {
				a.loadSessionPage(s, 0, 0)
			} else {
				a.load(s)
			}
			drainReading(t, updates, func() bool { return !s.Loading && !s.Reading })
			tester.Frame()
			wantCalls := int32(2)
			if tc.listFails {
				wantCalls = 1
			}
			if historyCalls.Load() != wantCalls || s.Selected != nil || s.SourcePage != nil ||
				s.RawRecall == nil || s.RawRecall.RevealMessage || s.RawRecall.UnavailableOnly != tc.unavailable ||
				tester.HasText("原本可读的旧问题") || tester.HasText("原本可读的旧回答") || tester.HasText("复制正文") {
				t.Fatalf("refresh retained erased history: calls=%d selected=%+v items=%+v texts=%v",
					historyCalls.Load(), s.Selected, s.Items, tester.Texts())
			}
			phase.Store(2)
			if tc.unavailable {
				if len(s.Items) != 0 || s.RevealItem != "" || tester.HasText("重试读取") ||
					!tester.HasText("本次召回的原始问答已清除或暂不可用") {
					t.Fatalf("confirmed removal did not withdraw the recalled row: %v", tester.Texts())
				}
				a.load(s)
				drainReading(t, updates, func() bool { return !s.Loading && !s.Reading })
				if historyCalls.Load() != wantCalls || s.Selected != nil || !s.RawRecall.UnavailableOnly {
					t.Fatal("refresh reopened a confirmed unavailable recall")
				}
				return
			}
			recall := s.RawRecall
			if s.Error == "" || !tester.HasText("重试读取") || recall.SessionID != session.ID || recall.UserID != session.User ||
				recall.AgentID != session.Agent || !recall.ArchiveBacked || !recall.ArchiveIDs["42"] || len(recall.Sessions) != 1 {
				t.Fatalf("transient failure lost the retry or recall target: error=%q recall=%+v", s.Error, recall)
			}
			clickProjectUI(t, tester, "重试读取")
			drainReading(t, updates, func() bool { return !s.Loading && !s.Reading })
			tester.Frame()
			if historyCalls.Load() != wantCalls+1 || s.Selected == nil || s.SourcePage == nil ||
				s.Error != "" || recall.UnavailableOnly || recall.RevealMessage ||
				!strings.Contains(sessionCopyBody(s, *s.Selected), "原本可读的旧回答") {
				t.Fatalf("retry did not recover recalled history: calls=%d selected=%+v error=%q",
					historyCalls.Load(), s.Selected, s.Error)
			}
		})
	}
}

func TestRawRecallKeepsDistinctSubjectsAndParentBinding(t *testing.T) {
	a := projectUIFixture()
	a.Update = nil
	a.openRecalledQA(RecallEvent{Hits: []RecallHit{
		{Dataset: "ds", Kind: "qa", SessionID: "child", UserID: "one", AgentID: "alpha", ArchiveID: "1"},
		{Dataset: "ds", Kind: "qa", SessionID: "child", UserID: "one", AgentID: "beta", ArchiveID: "2"},
		{Dataset: "ds", Kind: "qa", SessionID: "child", UserID: "two", AgentID: "alpha", ArchiveID: "3"},
		{Dataset: "ds", Kind: "qa", SessionID: "child", UserID: "one", AgentID: "alpha", ArchiveID: "5"},
		{Dataset: "ds", Kind: "qa", SessionID: "child", UserID: "one", ArchiveID: "4"},
	}}, "ds")
	s := a.state()
	if len(s.RawRecall.Sessions) != 4 {
		t.Fatalf("ambiguous and distinct subjects were merged: %+v", s.RawRecall.Sessions)
	}
	wantSubjects := [][3]string{{"one", "alpha", "1"}, {"one", "beta", "2"}, {"two", "alpha", "3"}, {"one", "", "4"}}
	for i, want := range wantSubjects {
		a.openRawRecallSession(s, i)
		if s.Selected.Session.User != want[0] || s.Selected.Session.Agent != want[1] ||
			!s.Selected.Session.ArchiveBacked || !s.RawRecall.ArchiveIDs[want[2]] {
			t.Fatalf("target %d used wrong subject: %+v", i, s.Selected.Session)
		}
	}
	a.openRawRecallSession(s, 0)
	if !s.RawRecall.ArchiveIDs["5"] || len(s.RawRecall.ArchiveIDs) != 2 {
		t.Fatalf("compatible hits did not merge: %+v", s.RawRecall)
	}
	child := *s.Selected
	childSession := *child.Session
	childSession.IsSubagent, childSession.ParentSessionID = true, "parent"
	child.Session = &childSession
	parent := func(user, agent, title string) Item {
		return Item{ID: "parent", Dataset: "ds", Kind: "会话", Title: title,
			Session: &Session{ID: "parent", Dataset: "ds", User: user, Agent: agent, ArchiveBacked: true}}
	}
	s.RawCatalog = nil
	s.Items = []Item{parent("other", "alpha", "wrong user"), parent("one", "beta", "wrong agent")}
	assertParent := func() {
		t.Helper()
		if s.Selected.ID != "parent" || s.Selected.Session.User != "one" ||
			s.Selected.Session.Agent != "alpha" || !s.Selected.Session.ArchiveBacked {
			t.Fatalf("parent lost the child's subject: %+v", s.Selected.Session)
		}
	}
	s.Selected = &child
	a.returnToParentSession(s)
	assertParent()
	s.Items = append(s.Items, parent("one", "alpha", "listed parent"))
	s.Selected = &child
	a.returnToParentSession(s)
	assertParent()
	if s.Selected.Title != "listed parent" {
		t.Fatal("V2 return did not use the matching listed parent")
	}
}

func TestNonArchivedSubagentReturnsToParent(t *testing.T) {
	for _, tc := range []struct {
		name      string
		listed    bool
		archived  bool
		preferred bool
	}{
		{name: "listed cross-user parent", listed: true},
		{name: "listed cross-user archive", listed: true, archived: true},
		{name: "prefer child's user when listed", listed: true, preferred: true},
		{name: "off-page cross-user parent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const base = "http://127.0.0.1:61255"
			a, updates := p1TestApp(t, base, base, p1TestTokenFile(t))
			a.page, a.kind = "知识", "原始记录"
			s := a.state()
			child := Session{ID: "child", Dataset: "ds-1", User: "child-user", Agent: "child-agent",
				IsSubagent: true, ParentSessionID: "parent"}
			s.Selected = &Item{ID: child.ID, Dataset: child.Dataset, Kind: "会话", Session: &child}
			parent := Session{ID: "parent", Dataset: child.Dataset, User: "parent-user", Agent: "parent-agent", ArchiveBacked: tc.archived}
			listItem := func(sess Session) Item {
				return Item{ID: sess.ID, Dataset: sess.Dataset, Kind: "会话", Session: &sess}
			}
			if tc.listed {
				s.Items = []Item{listItem(parent)}
			}
			if tc.preferred {
				parent.User = child.User
				s.Items = append(s.Items, listItem(parent))
			}
			wantUser, wantAgent := "", ""
			if tc.listed {
				wantUser = parent.User
			}
			if tc.archived {
				wantAgent = parent.Agent
			}
			a.Client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				if r.URL.Path != "/v1/raw-records/session-history" || q.Get("session_id") != parent.ID ||
					q.Get("user_id") != wantUser || q.Get("agent_id") != wantAgent {
					t.Errorf("wrong parent history request: %s", r.URL)
				}
				_ = json.NewEncoder(w).Encode(SessionHistoryPage{SessionDetail: SessionDetail{Session: parent}, Paging: true, Limit: 20})
			})}
			a.returnToParentSession(s)
			if s.Selected == nil || s.Selected.Session == nil || s.Selected.Session.ArchiveBacked != tc.archived ||
				(tc.listed && s.Selected.Session.Agent != parent.Agent) || (!tc.listed && s.Selected.Session.Agent != "") {
				t.Fatalf("parent selection lost or inherited the wrong subject: %+v", s.Selected)
			}
			drainReading(t, updates, func() bool { return !s.Reading })
			if s.Error != "" || s.SourcePage == nil || s.SourcePage.Session != parent {
				t.Fatalf("parent history did not resolve: page=%+v error=%q", s.SourcePage, s.Error)
			}
		})
	}
}

func TestRawRecallDoesNotHighlightArchivedRowByLegacyMessageID(t *testing.T) {
	recall := &rawRecallContext{ArchiveIDs: map[string]bool{}, MessageIDs: map[string]bool{"m1": true}}
	legacy := QA{ID: "m1"}
	archived := QA{ID: "m1", ArchiveID: "42"}
	if qaMatchesRawRecall(recall, archived) || !qaMatchesRawRecall(recall, legacy) {
		t.Fatal("cached legacy recall matched the wrong history row")
	}
	recall.ArchiveIDs["42"] = true
	if !qaMatchesRawRecall(recall, archived) {
		t.Fatal("archive identity did not match its history row")
	}
}

func TestRawRecallAutoAdvancesContiguousHistory(t *testing.T) {
	for _, tc := range []struct {
		name          string
		target, total int
		wantPages     int
		wantMatch     bool
		failAutoPage  bool
	}{
		{name: "turn 25", target: 25, total: 245, wantPages: 1, wantMatch: true},
		{name: "turn beyond cap", target: 225, total: 245, wantPages: maxRawRecallAutoAdvancePages},
		{name: "exhausted history", target: 25, total: 24, wantPages: 1},
		{name: "history error", target: 25, total: 245, wantPages: 1, failAutoPage: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const base = "http://127.0.0.1:61255"
			a, updates := p1TestApp(t, base, base, p1TestTokenFile(t))
			session := Session{ID: "paged", Dataset: "ds-1", User: "user", Agent: "agent", ArchiveBacked: true}
			total := tc.total
			var historyCalls atomic.Int32
			a.Client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/raw-records":
					_ = json.NewEncoder(w).Encode(api.RawRecordsPage{})
				case "/v1/raw-records/session-history":
					call := int(historyCalls.Add(1))
					q := r.URL.Query()
					offset, _ := strconv.Atoi(q.Get("qa_offset"))
					if offset != (call-1)*20 || q.Get("trace_offset") != "0" ||
						(offset > 0 && q.Get("history_cursor") != "stable-history") {
						t.Errorf("history skipped or lost its snapshot: %s", r.URL)
					}
					if tc.failAutoPage && offset > 0 {
						http.Error(w, "history unavailable", http.StatusServiceUnavailable)
						return
					}
					var qas []QA
					for turn := offset + 1; turn <= min(offset+20, total); turn++ {
						qas = append(qas, QA{ID: "duplicate", ArchiveID: strconv.Itoa(turn),
							Question: fmt.Sprintf("问答位置 %03d", turn), Answer: "本轮回答"})
					}
					_ = json.NewEncoder(w).Encode(SessionHistoryPage{SessionDetail: SessionDetail{Session: session, Count: total, QAs: qas},
						Paging: true, Limit: 20, QAOffset: offset, QAMore: offset+len(qas) < total, HistoryCursor: "stable-history"})
				default:
					http.NotFound(w, r)
				}
			})}
			a.openRecalledQA(RecallEvent{Hits: []RecallHit{{Dataset: session.Dataset, Kind: "qa", SessionID: session.ID,
				UserID: session.User, AgentID: session.Agent, MessageID: "duplicate", ArchiveID: strconv.Itoa(tc.target)}}}, session.Dataset)
			s := a.state()
			drainReading(t, updates, func() bool { return !s.Loading && !s.Reading })
			wantTurns := min((1+tc.wantPages)*20, total)
			if tc.failAutoPage {
				wantTurns = 20
			}
			if int(historyCalls.Load()) != 1+tc.wantPages || s.RawRecall.AutoAdvancePages != tc.wantPages ||
				s.RawRecall.RevealMessage != tc.wantMatch || s.Selected == nil || s.SourcePage == nil || len(s.SourcePage.QAs) != wantTurns {
				t.Fatalf("wrong auto-advance: calls=%d recall=%+v", historyCalls.Load(), s.RawRecall)
			}
			for i, qa := range s.SourcePage.QAs {
				if qa.ArchiveID != strconv.Itoa(i+1) {
					t.Fatalf("noncontiguous history at %d: %+v", i, qa)
				}
			}
			rows := buildSessionDetailRows(a, s, *s.Selected, true)
			match := -1
			for i, row := range rows {
				if row.recalled {
					if match >= 0 || row.messageID != strconv.Itoa(tc.target) {
						t.Fatalf("duplicate host message highlighted the wrong turn: %+v", row)
					}
					match = i
				}
			}
			if (match >= 0) != tc.wantMatch {
				t.Fatalf("target visibility = %d, want match=%v", match, tc.wantMatch)
			}
			tester := ui.NewTester(a.projectReading, 1200, 820)
			tester.Advance(time.Second)
			if s.RawRecall.RevealMessage {
				t.Fatal("reveal flag survived completion")
			}
			if tc.wantMatch {
				first, last := s.DetailLists[s.Selected.Key()].Visible()
				if first > match || last < match {
					t.Fatalf("recalled row %d not scrolled into visible range %d..%d", match, first, last)
				}
			}
			if tc.target > wantTurns && s.SourcePage.QAMore && !tc.failAutoPage {
				a.readSessionBatch(s, len(s.SourcePage.QAs), 0, true)
				drainReading(t, updates, func() bool { return !s.Reading })
				if s.RawRecall.RevealMessage || !sessionHasRecalledQA(s.RawRecall, s.Selected.Detail.QAs) ||
					!strings.Contains(sessionCopyBody(s, *s.Selected), "问答位置 225") {
					t.Fatal("manual paging failed to show the target without rearming its scroll")
				}
			}
		})
	}
}

func TestManualSessionSwitchStopsRawRecallAutoAdvance(t *testing.T) {
	const base = "http://127.0.0.1:61255"
	a, updates := p1TestApp(t, base, base, p1TestTokenFile(t))
	session := Session{ID: "paged", Dataset: "ds-1", User: "user", Agent: "agent", ArchiveBacked: true}
	other := Session{ID: "other", Dataset: session.Dataset}
	var firstPageCalls, laterPageCalls atomic.Int32
	a.Client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/raw-records":
			_ = json.NewEncoder(w).Encode(api.RawRecordsPage{})
		case "/v1/raw-records/session-history":
			q := r.URL.Query()
			page := SessionHistoryPage{Paging: true, Limit: 20}
			if q.Get("session_id") == other.ID {
				page.Session = other
			} else if q.Get("qa_offset") != "0" {
				if laterPageCalls.Add(1) > 1 {
					t.Error("manual return started another auto-advance")
					http.Error(w, "unexpected page", http.StatusInternalServerError)
					return
				}
				<-r.Context().Done()
				return
			} else {
				firstPageCalls.Add(1)
				page.Session, page.Count, page.QAMore = session, 25, true
				for turn := 1; turn <= 20; turn++ {
					page.QAs = append(page.QAs, QA{ArchiveID: strconv.Itoa(turn), Question: fmt.Sprintf("问答 %d", turn), Answer: "本轮回答"})
				}
			}
			_ = json.NewEncoder(w).Encode(page)
		default:
			http.NotFound(w, r)
		}
	})}
	a.openRecalledQA(RecallEvent{Hits: []RecallHit{{Dataset: session.Dataset, Kind: "qa", SessionID: session.ID,
		UserID: session.User, AgentID: session.Agent, ArchiveID: "25"}}}, session.Dataset)
	s := a.state()
	drainReading(t, updates, func() bool { return !s.Loading && s.RawRecall.AutoAdvancePages == 1 })
	if !s.Reading || !s.RawRecall.RevealMessage || s.Selected == nil {
		t.Fatal("setup did not auto-advance toward turn 25")
	}
	original := *s.Selected
	a.selectItem(s, Item{ID: other.ID, Dataset: other.Dataset, Kind: "会话", Session: &other})
	drainReading(t, updates, func() bool { return !s.Reading })
	if s.Selected == nil || s.Selected.ID != other.ID || s.RawRecall.RevealMessage || s.RawRecall.AutoAdvancePages != 0 {
		t.Fatalf("manual switch retained the recall scroll: %+v", s.RawRecall)
	}
	a.selectItem(s, original)
	drainReading(t, updates, func() bool { return !s.Reading || s.RawRecall.AutoAdvancePages != 0 })
	if s.Reading || s.Error != "" || s.Selected == nil || s.Selected.ID != session.ID ||
		s.SourcePage == nil || len(s.SourcePage.QAs) != 20 || !s.SourcePage.QAMore ||
		firstPageCalls.Load() != 2 || laterPageCalls.Load() > 1 || s.RawRecall.RevealMessage || s.RawRecall.AutoAdvancePages != 0 {
		t.Fatalf("manual return did not stop at page one: first=%d later=%d recall=%+v",
			firstPageCalls.Load(), laterPageCalls.Load(), s.RawRecall)
	}
}
