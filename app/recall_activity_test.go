package app

import (
	"encoding/json"
	"fmt"
	"net/http"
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			const base = "http://127.0.0.1:61255"
			const dataset = "12345678-9abc-4def-8123-123456789abc"
			const compact = "123456789abc4def8123123456789abc"
			a, updates := p1TestApp(t, base, base, p1TestTokenFile(t))
			a.Config.Projects[0].Dataset = dataset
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
						items = append(items, api.RawItem{Kind: "session", DatasetID: dataset, SessionID: session.ID,
							UserID: session.User, AgentID: session.Agent, ArchiveBacked: true, Title: "召回的会话"})
					}
					_ = json.NewEncoder(w).Encode(api.RawRecordsPage{Items: items})
				case "/v1/raw-records/session-history":
					historyCalls.Add(1)
					q := r.URL.Query()
					if q.Get("dataset_id") != dataset || q.Get("session_id") != session.ID || q.Get("user_id") != session.User {
						t.Errorf("unexpected history identity: %s", r.URL)
					}
					if !wait(r, historyReady) {
						return
					}
					qas := make([]QA, 9)
					for i := range qas {
						qas[i] = QA{ID: fmt.Sprintf("message-%d", i), Question: "阅读这条原始问题", Answer: "这里是会话里保存的回答。"}
					}
					_ = json.NewEncoder(w).Encode(SessionHistoryPage{SessionDetail: SessionDetail{
						Session: session, Label: "召回的会话", QAs: qas, Count: len(qas),
					}, Paging: true, Limit: 20})
				default:
					http.NotFound(w, r)
				}
			})}
			a.openRecalledCards(RecallEvent{Hits: []RecallHit{
				{Dataset: compact, Document: "rawqa:entry", Kind: "qa", SessionID: session.ID, UserID: session.User, MessageID: "message-8"},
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
				if want := row.kind == detailRowQAPrompt && row.key == "q:message-8:0"; row.recalled != want {
					t.Fatalf("unexpected highlight for row %q", row.key)
				}
			}
			tester := ui.NewTester(a.projectReading, 1200, 820)
			tester.Advance(time.Second)
			if _, ok := tester.Find("本次召回"); !ok || s.RawRecall.RevealMessage ||
				!tester.HasText("本次召回 · 1 条原始问答") || tester.HasText("暂不可用") {
				t.Fatalf("recall banner or highlighted prompt missing: %v", tester.Texts())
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
