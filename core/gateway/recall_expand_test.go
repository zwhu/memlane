package gateway

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/gateway/recall"
)

type expandedRecallEngine struct {
	engine.MemoryEngine
	mu      sync.Mutex
	queries []string
}

func (e *expandedRecallEngine) Search(_ context.Context, req engine.SearchRequest) (engine.SearchResult, error) {
	e.mu.Lock()
	e.queries = append(e.queries, req.Query)
	e.mu.Unlock()
	const ds = "ds"
	out := engine.SearchResult{OK: true}
	switch strings.ToLower(req.Query) {
	case "manager":
		out.Hits = []engine.SearchHit{{DatasetID: ds, DocumentID: "both", Title: "primary", Score: .21},
			{DatasetID: ds, DocumentID: "main", Title: "primary only", Score: .35}}
		out.GraphContext = &engine.GraphSearchContext{
			Entities: []engine.GraphSearchEntity{{DatasetID: ds, Name: "Packages", Edges: []engine.GraphSearchEdge{{Text: "primary edge"}}}},
			Facts:    []engine.GraphSearchFact{{DatasetID: ds, Text: "primary fact"}},
		}
	case "pnpm", "yarn":
		out.Hits = []engine.SearchHit{{DatasetID: ds, DocumentID: "extra", Title: "extra only", Score: .01},
			{DatasetID: ds, DocumentID: "both", Title: "extension", Score: .07}}
		out.GraphContext = &engine.GraphSearchContext{
			Entities: []engine.GraphSearchEntity{
				{DatasetID: ds, Name: " Packages ", Edges: []engine.GraphSearchEdge{{Text: "extra edge"}}},
				{DatasetID: "private", Name: "private entity"},
			},
			Facts: []engine.GraphSearchFact{{DatasetID: ds, Text: "primary fact"}, {DatasetID: ds, Text: "extra fact"}},
		}
	}
	return out, nil
}

func newExpandedRecallServer(t *testing.T) (*Server, *domain.Store, *expandedRecallEngine) {
	t.Helper()
	eng := &expandedRecallEngine{}
	s, store, _ := testServer(t, func(cfg *Config) { cfg.Engine = eng })
	read, none := domain.AccessRead, domain.AccessNone
	must(t, store.SetACLOverride(t.Context(), domain.ACLOverride{TargetKind: "project", TargetID: "p", AgentID: "agent", Access: &read}))
	must(t, store.SetACLOverride(t.Context(), domain.ACLOverride{TargetKind: "common", TargetID: "general", AgentID: "agent", Access: &none}))
	return s, store, eng
}

func TestHTTPRecallExpandedQueriesFuseAndAuditOnce(t *testing.T) {
	s, store, eng := newExpandedRecallServer(t)
	headers := map[string]string{"X-Api-Key": testAgent}
	docTotals := map[string]int{}
	var hashes []string
	var totalHits int
	for i, tc := range []struct {
		args    string
		queries []string
	}{
		{`"q":" manager "`, []string{"manager"}},
		{`"query":" Manager ","queries":[" pnpm ", "PNPM", "manager", " "]`, []string{"Manager", "pnpm"}},
		{`"query":"manager","queries":[" PNPM "]`, []string{"manager", "PNPM"}},
		{`"query":"manager","queries":["yarn"]`, []string{"manager", "yarn"}},
	} {
		before := len(eng.queries)
		w := request(t, s, http.MethodPost, "/recall", `{"project_id":"p",`+tc.args+`}`, headers, http.StatusOK)
		gotQueries := slices.Clone(eng.queries[before:])
		slices.Sort(gotQueries)
		slices.Sort(tc.queries)
		if !slices.Equal(gotQueries, tc.queries) {
			t.Fatalf("%s: queries = %v", tc.args, gotQueries)
		}
		out := decodeResponse[struct {
			EventID      string `json:"event_id"`
			Hits         []engine.SearchHit
			GraphContext *engine.GraphSearchContext `json:"graph_context"`
		}](t, w)
		if out.EventID == "" || out.GraphContext == nil || strings.Contains(w.Body.String(), "private") {
			t.Fatalf("recall response = %s", w.Body)
		}
		if i == 0 {
			wantKeys := []string{"channel", "common_included", "context", "degraded_to_chunks", "event_id", "graph_context", "hits", "mode", "ok", "partial", "scopes"}
			got := decodeResponse[map[string]any](t, w)
			if !slices.Equal(slices.Sorted(maps.Keys(got)), wantKeys) || got["channel"] != "automatic" || got["mode"] != "hybrid" ||
				len(out.Hits) != 2 || out.Hits[0].Score != .21 || out.Hits[1].Score != .35 {
				t.Fatalf("legacy recall response = %s", w.Body)
			}
		} else {
			gc := out.GraphContext
			if len(out.Hits) != 3 || out.Hits[0].DocumentID != "both" || out.Hits[0].Title != "primary" ||
				out.Hits[1].DocumentID != "main" || out.Hits[2].DocumentID != "extra" ||
				out.Hits[0].Score >= out.Hits[1].Score || out.Hits[1].Score >= out.Hits[2].Score ||
				len(gc.Entities) != 1 || len(gc.Entities[0].Edges) != 2 || len(gc.Facts) != 2 {
				t.Fatalf("expected fused hits and graph: %s", w.Body)
			}
		}
		for _, hit := range out.Hits {
			docTotals[hit.DocumentID]++
			count, err := store.GetRecallDocCount(t.Context(), "ds", hit.DocumentID)
			must(t, err)
			if count.TotalHits != docTotals[hit.DocumentID] || count.AutoHits != docTotals[hit.DocumentID] {
				t.Fatalf("after %s, count = %+v", tc.args, count)
			}
		}
		totalHits += len(out.Hits)
		stats, err := store.GetRecallQueryStats(t.Context())
		must(t, err)
		if countTestOperations(t, store, "recall_event") != i+1 || len(stats) != 1 || stats[0].TotalQueries != i+1 || stats[0].TotalHits != totalHits {
			t.Fatalf("after %s, stats = %+v", tc.args, stats)
		}
		var payloadHash string
		must(t, store.DB().QueryRow("SELECT json_extract(payload_json,'$.request_hash') FROM ops_records WHERE kind='recall_event' AND ref_id=?", out.EventID).Scan(&payloadHash))
		hashes = append(hashes, payloadHash)
	}
	legacy := digest([]byte(`["automatic", [["ds", "both"], ["ds", "main"]]]`))
	if hashes[0] != legacy || hashes[1] != hashes[2] || hashes[1] == hashes[3] {
		t.Fatalf("legacy or normalized query fingerprints = %v", hashes)
	}
}

func TestHTTPRecallRejectsInvalidExpandedQueries(t *testing.T) {
	s, store, eng := newExpandedRecallServer(t)
	for _, raw := range []string{`"pnpm"`, `1`, `null`, `{}`, `true`, `[1]`, `[null]`, `[{}]`, `[[]]`, `[false]`, `["","","","",""]`} {
		body := fmt.Sprintf(`{"project_id":"unknown","query":"manager","queries":%s}`, raw)
		w := request(t, s, http.MethodPost, "/recall", body, map[string]string{"X-Api-Key": testAgent}, http.StatusBadRequest)
		requireCode(t, w, "invalid_recall")
		if got := decodeResponse[map[string]any](t, w)["message"]; got != "queries must be an array of up to 4 strings (max 512 runes each)" {
			t.Fatalf("queries %s: message = %v", raw, got)
		}
	}
	if len(eng.queries) != 0 || countTestOperations(t, store, "recall_event") != 0 {
		t.Fatalf("invalid queries reached search or audit: %v", eng.queries)
	}
}

func TestHTTPRecallRejectsOversizedExpandedQueries(t *testing.T) {
	s, store, eng := newExpandedRecallServer(t)
	for _, tc := range []struct{ name, query string }{
		{"513 CJK runes", strings.Repeat("包", recall.MaxExpandedQueryRunes+1)},
		{"512 KiB ASCII", strings.Repeat("a", 512<<10)},
		{"512 KiB whitespace", strings.Repeat(" ", 512<<10)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, project := range []string{"p", "unknown"} {
				body := fmt.Sprintf(`{"project_id":%q,"query":"manager","queries":[%q]}`, project, tc.query)
				w := request(t, s, http.MethodPost, "/recall", body, map[string]string{"X-Api-Key": testAgent}, http.StatusBadRequest)
				requireCode(t, w, "invalid_recall")
				if got := decodeResponse[map[string]any](t, w)["message"]; got != "queries must be an array of up to 4 strings (max 512 runes each)" {
					t.Fatalf("project %s: message = %v", project, got)
				}
			}
		})
	}
	if len(eng.queries) != 0 || countTestOperations(t, store, "recall_event") != 0 {
		t.Fatalf("oversized queries reached search or audit: %d searches", len(eng.queries))
	}
}

func TestHTTPRecallCompactNormalizesAgainstRecoveredPrimary(t *testing.T) {
	s, store, eng := newExpandedRecallServer(t)
	agentRequest(t, s, "/recall", `{"project_id":"p","session_id":"session","query":"manager"}`, http.StatusOK)
	out := agentRequest(t, s, "/recall", `{"project_id":"p","session_id":"session","purpose":"compact_restore","queries":[" MANAGER ","pnpm"]}`, http.StatusOK)
	got := slices.Clone(eng.queries[1:])
	slices.Sort(got)
	if !slices.Equal(got, []string{"manager", "pnpm"}) || len(out["hits"].([]any)) != 3 || countTestOperations(t, store, "recall_event") != 2 {
		t.Fatalf("compact recall queries=%v response=%+v", got, out)
	}
	out = agentRequest(t, s, "/recall", `{"project_id":"p","session_id":"missing","purpose":"compact_restore","queries":["pnpm"]}`, http.StatusOK)
	if out["event_id"] != "" || len(out["hits"].([]any)) != 0 || len(eng.queries) != 3 || countTestOperations(t, store, "recall_event") != 2 {
		t.Fatalf("compact without a primary query used expansion: %+v, queries: %v", out, eng.queries)
	}
}
