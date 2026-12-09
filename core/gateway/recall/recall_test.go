package recall

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
)

type stubSearchEngine struct {
	engine.MemoryEngine
	search func(context.Context, engine.SearchRequest) (engine.SearchResult, error)
}

func (s *stubSearchEngine) Search(ctx context.Context, req engine.SearchRequest) (engine.SearchResult, error) {
	return s.search(ctx, req)
}

func TestExecuteFaultToleranceMatrix(t *testing.T) {
	projA := AuthorizedScope{Scope: engine.Scope{DatasetID: "ds-a"}, ProjectID: "p-a", Kind: ScopeKindProject}
	projB := AuthorizedScope{Scope: engine.Scope{DatasetID: "ds-b"}, ProjectID: "p-b", Kind: ScopeKindProject}
	common := AuthorizedScope{Scope: engine.Scope{DatasetID: "ds-common"}, Kind: ScopeKindCommon}

	for _, tc := range []struct {
		name, query            string
		scopes                 []AuthorizedScope
		failed                 AuthorizedScope
		searchError, wantError error
		partial                bool
		documents              []string
	}{
		{"common failure returns partial project hits", "rule", []AuthorizedScope{projA, common}, common, engine.ErrUnavailable, nil, true, []string{"doc-a"}},
		{"sole project failure rejects common-only fallback", "rule", []AuthorizedScope{projA, common}, projA, engine.ErrUnavailable, engine.ErrUnavailable, false, nil},
		{"unprovisioned project permits common hits without partial", "pref", []AuthorizedScope{projA, common}, projA,
			errors.Join(engine.ErrDatasetNotProvisioned, engine.ErrNotFound), nil, false, []string{"doc-common"}},
		{"multi-project timeout keeps other project and common hits", "multi", []AuthorizedScope{projA, projB, common}, projB,
			context.DeadlineExceeded, nil, true, []string{"doc-a", "doc-common"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng := &stubSearchEngine{search: func(_ context.Context, req engine.SearchRequest) (engine.SearchResult, error) {
				ds := req.Scopes[0].DatasetID
				if ds == tc.failed.DatasetID {
					return engine.SearchResult{}, tc.searchError
				}
				id := "doc-" + strings.TrimPrefix(ds, "ds-")
				return engine.SearchResult{OK: true, Hits: []engine.SearchHit{{DatasetID: ds, DocumentID: id, Snippet: "rule A"}}}, nil
			}}
			out, err := Execute(t.Context(), SearchOptions{
				Engine: eng, Scopes: tc.scopes, Query: tc.query, Mode: engine.SearchModeChunks, Limit: 10,
			})
			if !errors.Is(err, tc.wantError) {
				t.Fatalf("error = %v, want %v", err, tc.wantError)
			}
			if tc.wantError != nil {
				return
			}
			if out.Partial != tc.partial {
				t.Fatalf("unexpected partial state: %+v", out)
			}
			if tc.partial {
				if len(out.ScopeErrors) != 1 || out.ScopeErrors[0].DatasetID != tc.failed.DatasetID || out.ScopeErrors[0].ScopeKind != tc.failed.Kind {
					t.Fatalf("unexpected scope errors: %+v", out.ScopeErrors)
				}
			} else if len(out.ScopeErrors) != 0 {
				t.Fatalf("unprovisioned project reported scope errors: %+v", out.ScopeErrors)
			}
			requireHitIDs(t, out.Hits, tc.documents)
		})
	}
}

func TestProjectPriorityQuotaPreventsCommonCrowding(t *testing.T) {
	proj := AuthorizedScope{Scope: engine.Scope{DatasetID: "ds-p"}, ProjectID: "p", Kind: ScopeKindProject}
	common := AuthorizedScope{Scope: engine.Scope{DatasetID: "ds-c"}, Kind: ScopeKindCommon}

	eng := &stubSearchEngine{search: func(_ context.Context, req engine.SearchRequest) (engine.SearchResult, error) {
		ds := req.Scopes[0].DatasetID
		hits := make([]engine.SearchHit, 0, 10)
		for i := 1; i <= 10; i++ {
			hits = append(hits, engine.SearchHit{
				DatasetID:  ds,
				DocumentID: fmt.Sprintf("%s-%d", ds, i),
				Score:      0.01 * float64(11-i),
			})
		}
		return engine.SearchResult{OK: true, Hits: hits}, nil
	}}

	for _, tc := range []struct {
		name      string
		limit     int
		documents []string
	}{
		{"reserved common slot", 5, []string{"ds-p-1", "ds-p-2", "ds-p-3", "ds-p-4", "ds-c-1"}},
		{"project first below three", 2, []string{"ds-p-1", "ds-p-2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := Execute(t.Context(), SearchOptions{Engine: eng, Scopes: []AuthorizedScope{proj, common},
				Query: "quota", Mode: engine.SearchModeChunks, Limit: tc.limit})
			requireTestOK(t, err)
			requireHitIDs(t, out.Hits, tc.documents)
		})
	}
}

func TestExplicitProjectACLCannotBeBypassedByCommonDataset(t *testing.T) {
	store, err := domain.OpenStore(filepath.Join(t.TempDir(), "acl.sqlite3"))
	requireTestOK(t, err)
	t.Cleanup(func() { _ = store.Close() })
	ctx := t.Context()
	proj := domain.Project{ID: "p-denied", Name: "Denied", DatasetID: "ds-denied"}
	requireTestOK(t, store.UpsertProject(ctx, proj))
	requireTestOK(t, store.UpsertCommonConfig(ctx, domain.CommonConfig{ID: "common", Name: "Common", DatasetID: "ds-common"}))
	ag := domain.Agent{ID: "a1", Name: "A1", DefaultAccess: domain.AccessNone}
	requireTestOK(t, store.UpsertAgent(ctx, ag))
	read := domain.AccessRead
	requireTestOK(t, store.SetACLOverride(ctx, domain.ACLOverride{TargetKind: "common", TargetID: "common", AgentID: "a1", Access: &read}))

	_, err = ResolveScopes(ctx, ResolveInput{
		Store:      store,
		Agent:      ag,
		Projects:   []domain.Project{proj},
		Explicit:   true,
		DatasetIDs: []string{"ds-common"},
	})
	if !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("expected ErrForbidden when explicit project is unauthorized even if common is requested, got %v", err)
	}
}

func TestMultiProjectScoreSort(t *testing.T) {
	projA := AuthorizedScope{Scope: engine.Scope{DatasetID: "ds-a"}, ProjectID: "p-a", Kind: ScopeKindProject}
	projB := AuthorizedScope{Scope: engine.Scope{DatasetID: "ds-b"}, ProjectID: "p-b", Kind: ScopeKindProject}
	eng := &stubSearchEngine{search: func(_ context.Context, req engine.SearchRequest) (engine.SearchResult, error) {
		if req.Scopes[0].DatasetID == "ds-a" {
			return engine.SearchResult{
				OK:   true,
				Hits: []engine.SearchHit{{DatasetID: "ds-a", DocumentID: "a-weak", Score: 0.1}},
			}, nil
		}
		return engine.SearchResult{
			OK:   true,
			Hits: []engine.SearchHit{{DatasetID: "ds-b", DocumentID: "b-strong", Score: 0.9}},
		}, nil
	}}
	out, err := Execute(t.Context(), SearchOptions{
		Engine: eng,
		Scopes: []AuthorizedScope{projA, projB},
		Query:  "sort",
		Mode:   engine.SearchModeChunks,
		Limit:  2,
	})
	requireTestOK(t, err)
	if len(out.Hits) != 2 || out.Hits[0].DocumentID != "b-strong" || out.Hits[1].DocumentID != "a-weak" {
		t.Fatalf("expected descending relevance sort [b-strong a-weak], got %+v", out.Hits)
	}
}

func TestNullScoreRanksAfterExplicitZeroAndPositiveScores(t *testing.T) {
	var hits []engine.SearchHit
	raw := `[
		{"dataset_id":"ds-a","document_id":"null-score","score":null},
		{"dataset_id":"ds-a","document_id":"positive-score","score":0.4},
		{"dataset_id":"ds-a","document_id":"zero-score","score":0.0}
	]`
	requireTestOK(t, json.Unmarshal([]byte(raw), &hits))
	if !hits[0].ScoreMissing || hits[1].ScoreMissing || hits[2].ScoreMissing {
		t.Fatalf("unexpected ScoreMissing flags: %+v", hits)
	}
	proj := AuthorizedScope{Scope: engine.Scope{DatasetID: "ds-a"}, ProjectID: "p-a", Kind: ScopeKindProject}
	eng := &stubSearchEngine{search: func(_ context.Context, _ engine.SearchRequest) (engine.SearchResult, error) {
		return engine.SearchResult{OK: true, Hits: hits}, nil
	}}
	out, err := Execute(t.Context(), SearchOptions{
		Engine: eng,
		Scopes: []AuthorizedScope{proj},
		Query:  "score",
		Mode:   engine.SearchModeChunks,
		Limit:  5,
	})
	requireTestOK(t, err)
	requireHitIDs(t, out.Hits, []string{"positive-score", "zero-score", "null-score"})
}

func TestParseExpandedQueries(t *testing.T) {
	for _, raw := range []string{
		`"other"`, `1`, `{}`, `true`, `null`, `[`, `[] true`,
		`[1]`, `[null]`, `[true]`, `[{}]`, `[[]]`, `["","","","",""]`,
	} {
		t.Run(raw, func(t *testing.T) {
			if got, err := ParseExpandedQueries("query", json.RawMessage(raw)); got != nil || !errors.Is(err, domain.ErrInvalidArgument) {
				t.Fatalf("got %v, %v", got, err)
			}
		})
	}
	for _, raw := range []string{"", "  ", "[]", `[" ", " QUERY "]`} {
		if got, err := ParseExpandedQueries("query", json.RawMessage(raw)); got != nil || err != nil {
			t.Fatalf("empty expansion %q got %v, %v", raw, got, err)
		}
	}
	got, err := ParseExpandedQueries(" Query ", json.RawMessage(`[" PNPM ", "pnpm", " 依赖管理 ", "QUERY"]`))
	if err != nil || !slices.Equal(got, []string{"PNPM", "依赖管理"}) {
		t.Fatalf("normalized expansion = %v, %v", got, err)
	}
	if canonical := CanonicalAuditQueries(" Query ", got); !slices.Equal(canonical, []string{"query", "pnpm", "依赖管理"}) {
		t.Fatalf("canonical queries = %v", canonical)
	}
	if got := CanonicalAuditQueries("query", nil); got != nil {
		t.Fatalf("single query audit = %v", got)
	}
	if _, err := Execute(t.Context(), SearchOptions{Queries: make([]string, 5)}); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Fatalf("oversized direct request: %v", err)
	}
}

func TestExpandedQueryRuneLimit(t *testing.T) {
	for _, tc := range []struct {
		name, query string
		wantErr     error
	}{
		{"512 ASCII runes", strings.Repeat("a", 512), nil},
		{"512 CJK runes", strings.Repeat("包", 512), nil},
		{"513 CJK runes", strings.Repeat("包", 513), domain.ErrInvalidArgument},
		{"512 KiB ASCII", strings.Repeat("a", 512<<10), domain.ErrInvalidArgument},
		{"512 KiB whitespace", strings.Repeat(" ", 512<<10), domain.ErrInvalidArgument},
	} {
		t.Run(tc.name, func(t *testing.T) {
			queries := []string{tc.query}
			raw, err := json.Marshal(queries)
			requireTestOK(t, err)
			got, err := ParseExpandedQueries("primary", raw)
			if !errors.Is(err, tc.wantErr) || (tc.wantErr == nil && !slices.Equal(got, queries)) || (tc.wantErr != nil && got != nil) {
				t.Fatalf("parse returned %d queries, error = %v, want %v", len(got), err, tc.wantErr)
			}

			var calls atomic.Int32
			eng := &stubSearchEngine{search: func(_ context.Context, req engine.SearchRequest) (engine.SearchResult, error) {
				calls.Add(1)
				if req.Query != "primary" && req.Query != tc.query {
					t.Error("engine received an unexpected query")
				}
				return engine.SearchResult{OK: true}, nil
			}}
			_, err = Execute(t.Context(), SearchOptions{
				Engine: eng, Scopes: []AuthorizedScope{{Scope: engine.Scope{DatasetID: "ds"}, Kind: ScopeKindProject}},
				Query: "primary", Queries: queries,
			})
			var wantCalls int32
			if tc.wantErr == nil {
				wantCalls = 2
			}
			if !errors.Is(err, tc.wantErr) || calls.Load() != wantCalls {
				t.Fatalf("execute called engine %d times, error = %v, want %d calls and %v", calls.Load(), err, wantCalls, tc.wantErr)
			}
		})
	}
}

// B3 regression (CUA run): engine scores are relevance (higher = better). The
// gateway used to sort ascending (legacy distance) and assign RRF ranks on that
// inverted order, so the weakest hit (an unrelated rawqa chunk) got rank 1 in
// every query and was listed above exact-match distilled memories.
func TestExecuteRanksByDescendingRelevanceAndKeepsProvenance(t *testing.T) {
	const ds = "project"
	exact := engine.SearchHit{DatasetID: ds, DocumentID: "mem-exact", Score: 1.4068, DirectMatch: true, SessionID: "s1",
		SourceEntryIDs: []string{"e1", "e2"}, NativeKind: "memory", SourceType: engine.SearchSourceMemory, Metadata: map[string]any{"native_kind": "memory"}}
	near := engine.SearchHit{DatasetID: ds, DocumentID: "mem-near", Score: 1.2806, DirectMatch: true, SessionID: "s2",
		SourceEntryIDs: []string{"e3"}, NativeKind: "direct", SourceType: engine.SearchSourceMemory}
	raw := engine.SearchHit{DatasetID: ds, DocumentID: "rawqa:e9", Score: 0.8 * 1.0001, DirectMatch: true, SessionID: "s9",
		SourceEntryIDs: []string{"e9"}, NativeKind: "qa", SourceType: engine.SearchSourceRawQA}
	eng := &stubSearchEngine{search: func(_ context.Context, req engine.SearchRequest) (engine.SearchResult, error) {
		return engine.SearchResult{OK: true, Hits: []engine.SearchHit{exact, near, raw}}, nil
	}}
	scopes := []AuthorizedScope{{Scope: engine.Scope{DatasetID: ds}, Kind: ScopeKindProject}}
	for _, queries := range [][]string{nil, {"cua recall", "召回"}} {
		out, err := Execute(t.Context(), SearchOptions{Engine: eng, Scopes: scopes, Query: "recall ordering", Queries: queries, Mode: engine.SearchModeChunks, Limit: 10})
		requireTestOK(t, err)
		requireHitIDs(t, out.Hits, []string{"mem-exact", "mem-near", "rawqa:e9"})
		for i := 1; i < len(out.Hits); i++ {
			if out.Hits[i-1].Score <= out.Hits[i].Score {
				t.Fatalf("queries %v: scores not descending: %+v", queries, out.Hits)
			}
		}
		if len(queries) > 0 && math.Abs(out.Hits[0].Score-1) > 1e-12 {
			t.Fatalf("top fused hit should normalize to 1.0, got %v", out.Hits[0].Score)
		}
		got := out.Hits[0]
		if got.SessionID != "s1" || !slices.Equal(got.SourceEntryIDs, []string{"e1", "e2"}) || got.NativeKind != "memory" || got.SourceType != "memory" {
			t.Fatalf("queries %v: provenance lost: %+v", queries, got)
		}
		if last := out.Hits[2]; last.SourceType != engine.SearchSourceRawQA || !slices.Equal(last.SourceEntryIDs, []string{"e9"}) {
			t.Fatalf("queries %v: raw provenance lost: %+v", queries, last)
		}
		wire, err := json.Marshal(out.Hits)
		requireTestOK(t, err)
		for _, field := range []string{`"session_id":"s1"`, `"source_entry_ids":["e1","e2"]`, `"native_kind":"qa"`, `"source_type":"raw_qa"`} {
			if !strings.Contains(string(wire), field) {
				t.Fatalf("wire %s missing %s", wire, field)
			}
		}
	}
}

func TestExecuteSingleQueryPreservesRawScore(t *testing.T) {
	for _, queries := range [][]string{nil, {" ", " QUERY "}} {
		calls := 0
		eng := &stubSearchEngine{search: func(_ context.Context, req engine.SearchRequest) (engine.SearchResult, error) {
			calls++
			if req.Query != " query " {
				t.Errorf("engine query = %q", req.Query)
			}
			return engine.SearchResult{OK: true, Hits: []engine.SearchHit{{DatasetID: "ds", DocumentID: "doc", Score: .17}}}, nil
		}}
		out, err := Execute(t.Context(), SearchOptions{
			Engine: eng, Scopes: []AuthorizedScope{{Scope: engine.Scope{DatasetID: "ds"}, Kind: ScopeKindProject}},
			Query: " query ", Queries: queries,
		})
		if err != nil || calls != 1 || len(out.Hits) != 1 || out.Hits[0].Score != .17 {
			t.Fatalf("single query %v: calls=%d, output=%+v, err=%v", queries, calls, out, err)
		}
	}
}

func TestExecuteScopeTiePrefersDirectHit(t *testing.T) {
	eng := &stubSearchEngine{search: func(_ context.Context, req engine.SearchRequest) (engine.SearchResult, error) {
		ds := req.Scopes[0].DatasetID
		return engine.SearchResult{OK: true, Hits: []engine.SearchHit{{DatasetID: ds, DocumentID: ds + "-doc", Score: 0.5, DirectMatch: ds == "direct"}}}, nil
	}}
	out, err := Execute(t.Context(), SearchOptions{
		Engine: eng, Query: "needle", Limit: 1, Mode: engine.SearchModeChunks,
		Scopes: []AuthorizedScope{
			{Scope: engine.Scope{DatasetID: "graph"}, Kind: ScopeKindProject},
			{Scope: engine.Scope{DatasetID: "direct"}, Kind: ScopeKindProject},
		},
	})
	if err != nil || len(out.Hits) != 1 || out.Hits[0].DatasetID != "direct" || !out.Hits[0].DirectMatch {
		t.Fatalf("expected direct hit from second scope, got %+v, %v", out.Hits, err)
	}
	wire, err := json.Marshal(out.Hits)
	if err != nil || strings.Contains(string(wire), "direct_match") || strings.Contains(string(wire), "DirectMatch") {
		t.Fatalf("ranking flag was serialized: %s, %v", wire, err)
	}
}

func TestExecuteExpandedTiePreservesDirectMatch(t *testing.T) {
	const ds = "project"
	eng := &stubSearchEngine{search: func(_ context.Context, req engine.SearchRequest) (engine.SearchResult, error) {
		a := engine.SearchHit{DatasetID: ds, DocumentID: "a-indirect", Score: 0.6}
		z := engine.SearchHit{DatasetID: ds, DocumentID: "z-direct", Score: 0.5}
		switch req.Query {
		case "first":
			return engine.SearchResult{OK: true, Hits: []engine.SearchHit{z, a}}, nil
		case "second":
			a.Score, z.Score, z.DirectMatch = 0.5, 0.6, true
			return engine.SearchResult{OK: true, Hits: []engine.SearchHit{a, z}}, nil
		default:
			return engine.SearchResult{OK: true}, nil
		}
	}}
	out, err := Execute(t.Context(), SearchOptions{
		Engine: eng, Query: "primary", Queries: []string{"first", "second"}, Limit: 2, Mode: engine.SearchModeChunks,
		Scopes: []AuthorizedScope{{Scope: engine.Scope{DatasetID: ds}, Kind: ScopeKindProject}},
	})
	if err != nil || len(out.Hits) != 2 || out.Hits[0].DocumentID != "z-direct" ||
		!out.Hits[0].DirectMatch || out.Hits[1].DirectMatch || out.Hits[0].Score != out.Hits[1].Score {
		t.Fatalf("expected equal fused scores ordered by direct match, got %+v, %v", out.Hits, err)
	}
}

func TestExecuteExpandedQueryRRF(t *testing.T) {
	const ds = "ds"
	metadata := map[string]any{"origin": "primary"}
	eng := &stubSearchEngine{search: func(_ context.Context, req engine.SearchRequest) (engine.SearchResult, error) {
		var hits []engine.SearchHit
		switch req.Query {
		case "manager":
			hits = []engine.SearchHit{
				{DatasetID: ds, DocumentID: "both", Title: "worse duplicate", Score: .1},
				{DatasetID: ds, DocumentID: "main", Score: .2},
				{DatasetID: ds, DocumentID: "both", Title: "primary title", Snippet: "primary snippet", Metadata: metadata, Score: .9},
			}
		case "pnpm":
			hits = []engine.SearchHit{
				{DatasetID: ds, DocumentID: "expansion", Score: .1},
				{DatasetID: ds, DocumentID: "both", Title: "extension title", ScoreMissing: true},
				{DatasetID: "private", DocumentID: "leak", Score: .001},
				{DatasetID: ds, DocumentID: " ", Score: .001},
				{DatasetID: ds, DocumentID: "filtered", Score: .001},
			}
		}
		return engine.SearchResult{OK: true, Hits: hits}, nil
	}}
	opts := SearchOptions{
		Engine: eng, Scopes: []AuthorizedScope{{Scope: engine.Scope{DatasetID: ds}, Kind: ScopeKindProject}},
		Query: " 包管理器 ", Queries: []string{" pnpm "},
		HitFilter: func(hits []engine.SearchHit) []engine.SearchHit {
			return slices.DeleteFunc(slices.Clone(hits), func(hit engine.SearchHit) bool { return hit.DocumentID == "filtered" })
		},
	}
	// Fused relevance is normalized by total query weight (1 + 0.6): rank 1 everywhere == 1.0.
	relevance := func(rrf float64) float64 { return rrf * 61 / 1.6 }
	out, err := Execute(t.Context(), opts)
	if err != nil || len(out.Hits) != 2 || out.Hits[0].DocumentID != "expansion" ||
		math.Abs(out.Hits[0].Score-relevance(.6/61)) > 1e-14 || out.Hits[1].ScoreMissing {
		t.Fatalf("expansion after primary miss: %+v, %v", out, err)
	}
	opts.Query = " manager "
	out, err = Execute(t.Context(), opts)
	if err != nil || len(out.Hits) != 3 {
		t.Fatalf("fused hits: %+v, %v", out, err)
	}
	for i, want := range []struct {
		id  string
		rrf float64
	}{{"both", 1.0/61 + .6/62}, {"main", 1.0 / 62}, {"expansion", .6 / 61}} {
		hit := out.Hits[i]
		if hit.DocumentID != want.id || hit.ScoreMissing || math.Abs(hit.Score-relevance(want.rrf)) > 1e-14 {
			t.Fatalf("hit %d = %+v, want %q relevance %.16g", i, hit, want.id, relevance(want.rrf))
		}
	}
	hit := out.Hits[0]
	if hit.Title != "primary title" || hit.Snippet != "primary snippet" || hit.Metadata["origin"] != "primary" {
		t.Fatalf("representative hit = %+v", hit)
	}
	hit.Metadata["origin"] = "changed"
	if metadata["origin"] != "primary" {
		t.Fatal("fused metadata shares the engine map")
	}
}

func TestExecuteExpandedQueryTiesAndLimit(t *testing.T) {
	eng := &stubSearchEngine{search: func(_ context.Context, req engine.SearchRequest) (engine.SearchResult, error) {
		var hits []engine.SearchHit
		switch {
		case req.Query == "pnpm" && req.Scopes[0].DatasetID == "z":
			hits = []engine.SearchHit{{DatasetID: "z", DocumentID: "first"}}
		case req.Query == "npm" && req.Scopes[0].DatasetID == "a":
			hits = []engine.SearchHit{{DatasetID: "a", DocumentID: "z-first"}}
		case req.Query == "yarn" && req.Scopes[0].DatasetID == "a":
			hits = []engine.SearchHit{{DatasetID: "a", DocumentID: "a-first"}}
		}
		return engine.SearchResult{OK: true, Hits: hits}, nil
	}}
	out, err := Execute(t.Context(), SearchOptions{
		Engine: eng, Scopes: []AuthorizedScope{
			{Scope: engine.Scope{DatasetID: "z"}, Kind: ScopeKindProject},
			{Scope: engine.Scope{DatasetID: "a"}, Kind: ScopeKindProject},
		}, Query: "manager", Queries: []string{"pnpm", "npm", "yarn"}, Limit: 2,
	})
	if err != nil || len(out.Hits) != 2 || out.Hits[0].DatasetID != "a" || out.Hits[1].DatasetID != "a" ||
		out.Hits[0].DocumentID != "a-first" || out.Hits[1].DocumentID != "z-first" || out.Hits[0].Score != out.Hits[1].Score {
		t.Fatalf("tied hits with limit: %+v, %v", out, err)
	}
}

func TestExecuteExpandedQueryFilters(t *testing.T) {
	const ds = "project"
	var requestsMu sync.Mutex
	var requests []engine.SearchRequest
	eng := &stubSearchEngine{search: func(_ context.Context, req engine.SearchRequest) (engine.SearchResult, error) {
		requestsMu.Lock()
		requests = append(requests, req)
		requestsMu.Unlock()
		return engine.SearchResult{OK: true}, nil
	}}
	opts := SearchOptions{
		Engine: eng, Scopes: []AuthorizedScope{
			{Scope: engine.Scope{DatasetID: "common", UserID: "owner"}, Kind: ScopeKindCommon},
			{Scope: engine.Scope{DatasetID: ds, UserID: "owner"}, Kind: ScopeKindProject},
		},
		Query: "manager", Queries: []string{"pnpm", "npm"}, Limit: 2, Kind: "document", NodeSets: []string{"docs"},
		SessionID: "session", IncludeSessionContext: true,
	}
	_, err := Execute(t.Context(), opts)
	requireTestOK(t, err)
	if len(requests) != 6 {
		t.Fatalf("got %d search requests", len(requests))
	}
	seen := map[[2]string]bool{}
	for _, req := range requests {
		if len(req.Scopes) != 1 {
			t.Fatalf("scope fanout = %+v", req)
		}
		sc := req.Scopes[0]
		key := [2]string{req.Query, sc.DatasetID}
		attachSession := key == [2]string{"manager", ds}
		wantSession := ""
		if attachSession {
			wantSession = "session"
		}
		f := req.Filters
		if seen[key] || sc.UserID != "owner" || !f.MultiScope || req.Limit != 2 || f.Limit != 2 || f.Kind != "document" ||
			!slices.Equal(f.NodeSets, []string{"docs"}) || f.IncludeSessionContext != attachSession || f.SessionID != wantSession {
			t.Fatalf("incorrect search request %+v", req)
		}
		seen[key] = true
	}
}

func TestFormatContextProvenanceAndSupersededNote(t *testing.T) {
	hits := []engine.SearchHit{
		{
			DatasetID: "ds-p", DocumentID: "doc-1", SessionID: "sess-1",
			Title: "Schema v31", Snippet: "Drop graph tables",
			Metadata: map[string]any{"effective_date": "2026-12-08"},
		},
		{
			DatasetID: "ds-p", DocumentID: "doc-2",
			Title: "No session or date", Snippet: "Clean tag",
		},
		{
			DatasetID: "ds-p", DocumentID: "rawqa:e42", SessionID: "sess-9",
			Title: "Raw turn", Snippet: "Original wording",
			Metadata: map[string]any{"kind": "raw_qa", "superseded_memory_exists": true},
		},
		{
			DatasetID: "ds-c", DocumentID: "common-1",
			Title: "Global pref", Snippet: "Use Go stdlib",
			Metadata: map[string]any{"effective_date": "2026-11-01"},
		},
	}
	rendered := FormatContext(hits, FormatOptions{CommonDatasetID: "ds-c", Channel: "explicit"})
	if strings.Contains(rendered, OrdinaryHookFollowupNote) {
		t.Fatalf("explicit channel must not emit ordinary hook followup note:\n%s", rendered)
	}
	for _, want := range []string{
		"- [mem:doc-1 | session:sess-1 | date:2026-12-08] **Schema v31**: Drop graph tables",
		"- [mem:doc-2] **No session or date**: Clean tag",
		"- [rawqa:e42 | session:sess-9] (note: an older memory from this Q&A was later superseded) **Raw turn**: Original wording",
		"- [mem:common-1 | date:2026-11-01] **Global pref**: Use Go stdlib",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("rendered context missing %q:\n%s", want, rendered)
		}
	}

	hookRendered := FormatContext(hits, FormatOptions{CommonDatasetID: "ds-c", Channel: "automatic"})
	wantHookPrefix := "## Project Memories\n" + OrdinaryHookFollowupNote + "\n- [mem:doc-1 | session:sess-1 | date:2026-12-08]"
	if !strings.HasPrefix(hookRendered, wantHookPrefix) {
		t.Fatalf("ordinary hook context missing followup note prefix:\n%s", hookRendered)
	}
	if strings.Contains(hookRendered, "## Project Transcripts") {
		t.Fatalf("ordinary hook context must omit raw project transcripts:\n%s", hookRendered)
	}
	if emptyHook := FormatContext(nil, FormatOptions{Channel: "automatic"}); emptyHook != "" {
		t.Fatalf("zero-hit ordinary hook must stay 0-token silent, got %q", emptyHook)
	}
	for _, purpose := range []string{"precompact", "compact_restore"} {
		compactRendered := FormatContext(hits, FormatOptions{CommonDatasetID: "ds-c", Channel: "automatic", Purpose: purpose})
		if strings.Contains(compactRendered, OrdinaryHookFollowupNote) {
			t.Fatalf("purpose %q must not emit ordinary hook followup note:\n%s", purpose, compactRendered)
		}
	}
}

func TestNativeSearchHitSessionFilterAndRawTranscriptClassification(t *testing.T) {
	currRaw := engine.SearchHit{
		DatasetID:  "ds-p",
		DocumentID: "rawqa:e1",
		SessionID:  "s-curr",
		SourceType: engine.SearchSourceRawQA,
		NativeKind: "qa",
		Title:      "Current Q&A",
		Snippet:    "## Question\n\nWhy did build fail?\n\n## Answer\n\nMissing flag",
		Metadata:   map[string]any{"native_kind": "qa"},
	}
	priorRaw := engine.SearchHit{
		DatasetID:  "ds-p",
		DocumentID: "rawqa:e2",
		SessionID:  "s-prior",
		SourceType: engine.SearchSourceRawQA,
		NativeKind: "qa",
		Title:      "Prior Q&A",
		Snippet:    "## Question\n\nWhich DB engine?\n\n## Answer\n\nSQLite FTS5",
		Metadata:   map[string]any{"native_kind": "qa"},
	}
	currMem := engine.SearchHit{
		DatasetID:  "ds-p",
		DocumentID: "mem-curr",
		SessionID:  "s-curr",
		SourceType: engine.SearchSourceMemory,
		NativeKind: "memory",
		Title:      "Current Memory",
		Snippet:    "In-session memory without Session ID line",
		Metadata:   map[string]any{"native_kind": "memory"},
	}
	priorMem := engine.SearchHit{
		DatasetID:  "ds-p",
		DocumentID: "mem-prior",
		SessionID:  "s-prior",
		SourceType: engine.SearchSourceMemory,
		NativeKind: "memory",
		Title:      "Prior Memory",
		Snippet:    "FTS5 single binary decision",
		Metadata:   map[string]any{"native_kind": "memory"},
	}

	// 1. Ordinary FilterCurrentSessionHits filters native hits by hit.SessionID without needing "Session ID:" in Snippet.
	filtered := FilterCurrentSessionHits([]engine.SearchHit{currRaw, priorRaw, currMem, priorMem}, "s-curr", "")
	requireHitIDs(t, filtered, []string{"rawqa:e2", "mem-prior"})

	// 2. FormatContext places native rawqa hits under "## Project Transcripts", not "## Project Memories".
	rendered := FormatContext([]engine.SearchHit{priorMem, priorRaw}, FormatOptions{
		SessionID: "s-curr",
		Channel:   "explicit",
	})
	memIdx := strings.Index(rendered, "## Project Memories")
	trIdx := strings.Index(rendered, "## Project Transcripts")
	rawIdx := strings.Index(rendered, "[rawqa:e2 | session:s-prior]")
	priorMemIdx := strings.Index(rendered, "[mem:mem-prior | session:s-prior]")
	if memIdx < 0 || trIdx < 0 || priorMemIdx < memIdx || priorMemIdx > trIdx || rawIdx < trIdx {
		t.Fatalf("expected native rawqa under Project Transcripts and memory under Project Memories:\n%s", rendered)
	}

	// 3. Compaction restore suppresses current-session native rawqa while keeping current-session memory and prior rawqa.
	compactFiltered := FilterHitsForSession(
		[]engine.SearchHit{currRaw, priorRaw, currMem, priorMem},
		"s-curr",
		"compact_restore",
		true,
		nil,
	)
	requireHitIDs(t, compactFiltered, []string{"rawqa:e2", "mem-curr", "mem-prior"})
}

func TestRawQACrowdingOutQuotaReservation(t *testing.T) {
	const ds = "ds-p"
	var observedFetchLimit int
	eng := &stubSearchEngine{search: func(_ context.Context, req engine.SearchRequest) (engine.SearchResult, error) {
		observedFetchLimit = req.Limit
		hits := make([]engine.SearchHit, 0, 14)
		for i := 1; i <= 10; i++ {
			hits = append(hits, engine.SearchHit{
				DatasetID:  ds,
				DocumentID: fmt.Sprintf("mem-%d", i),
				SourceType: engine.SearchSourceMemory,
				Score:      float64(20 - i),
			})
		}
		for i := 1; i <= 4; i++ {
			hits = append(hits, engine.SearchHit{
				DatasetID:  ds,
				DocumentID: fmt.Sprintf("rawqa:e%d", i),
				SourceType: engine.SearchSourceRawQA,
				Score:      float64(5 - i),
			})
		}
		return engine.SearchResult{OK: true, Hits: hits}, nil
	}}
	out, err := Execute(t.Context(), SearchOptions{
		Engine: eng,
		Scopes: []AuthorizedScope{{Scope: engine.Scope{DatasetID: ds}, Kind: ScopeKindProject}},
		Query:  "exact raw evidence",
		Mode:   engine.SearchModeChunks,
		Limit:  10,
	})
	requireTestOK(t, err)
	if observedFetchLimit != 20 {
		t.Fatalf("fetchLimit = %d, want 20", observedFetchLimit)
	}
	want := []string{"mem-1", "mem-2", "mem-3", "mem-4", "mem-5", "mem-6", "mem-7", "rawqa:e1", "rawqa:e2", "rawqa:e3"}
	requireHitIDs(t, out.Hits, want)
}

func TestExecuteExpandedQueriesLimitConcurrentSearches(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		starts := make(chan struct{}, 6)
		release := make(chan struct{})
		eng := &stubSearchEngine{search: func(_ context.Context, _ engine.SearchRequest) (engine.SearchResult, error) {
			starts <- struct{}{}
			<-release
			return engine.SearchResult{OK: true}, nil
		}}
		done := make(chan error, 1)
		go func() {
			_, err := Execute(t.Context(), SearchOptions{
				Engine: eng, Scopes: []AuthorizedScope{
					{Scope: engine.Scope{DatasetID: "a"}, Kind: ScopeKindProject},
					{Scope: engine.Scope{DatasetID: "b"}, Kind: ScopeKindProject},
				}, Query: "primary", Queries: []string{"second", "third"},
			})
			done <- err
		}()
		synctest.Wait()
		concurrent := len(starts)
		close(release)
		if err := <-done; err != nil || concurrent != 4 || len(starts) != 6 {
			t.Fatalf("searches: concurrent=%d total=%d err=%v", concurrent, len(starts), err)
		}
	})
}

type recallDeadlineContext struct {
	context.Context
	pauseNextActiveCheck atomic.Bool
	canceledChecks       atomic.Int32
}

func (ctx *recallDeadlineContext) Err() error {
	err := ctx.Context.Err()
	if err != nil {
		ctx.canceledChecks.Add(1)
	} else if ctx.pauseNextActiveCheck.Swap(false) {
		// Let the deadline expire after the successful search observes a live context,
		// while it still holds its permit and the fifth search is queued.
		<-ctx.Done()
	}
	return err
}

func TestExecuteExpandedQueriesSkipQueuedSearchOnCancellation(t *testing.T) {
	for _, tc := range []struct {
		name        string
		wantErr     error
		wantPartial bool
	}{
		{"canceled", context.Canceled, false},
		{"deadline", context.DeadlineExceeded, false},
		{"one success before deadline", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var base context.Context
				var cancel context.CancelFunc
				if tc.wantErr == context.Canceled {
					base, cancel = context.WithCancel(t.Context())
				} else {
					base, cancel = context.WithTimeout(t.Context(), time.Second)
				}
				defer cancel()
				ctx := &recallDeadlineContext{Context: base}
				var calls atomic.Int32
				succeed, release := make(chan struct{}), make(chan struct{})
				eng := &stubSearchEngine{search: func(searchCtx context.Context, _ engine.SearchRequest) (engine.SearchResult, error) {
					if calls.Add(1) == 1 && tc.wantPartial {
						<-succeed
						ctx.pauseNextActiveCheck.Store(true)
						return engine.SearchResult{OK: true, Hits: []engine.SearchHit{{DatasetID: "ds", DocumentID: "doc"}}}, nil
					}
					<-release
					return engine.SearchResult{}, searchCtx.Err()
				}}
				var out SearchOutput
				var err error
				done := make(chan struct{})
				go func() {
					out, err = Execute(ctx, SearchOptions{
						Engine: eng, Scopes: []AuthorizedScope{{Scope: engine.Scope{DatasetID: "ds"}, Kind: ScopeKindProject}},
						Query: "primary", Queries: []string{"first", "second", "third", "fourth"},
					})
					close(done)
				}()
				synctest.Wait()
				if started := calls.Load(); started != 4 {
					t.Errorf("in-flight searches before cancellation = %d, want 4", started)
				}
				close(succeed)
				if tc.wantErr == context.Canceled {
					cancel()
				}
				<-base.Done()
				if !tc.wantPartial {
					synctest.Wait()
					if ctx.canceledChecks.Load() != 1 {
						t.Error("queued search did not record cancellation while all permits were held")
					}
				}
				close(release)
				<-done
				if calls.Load() != 4 || !errors.Is(err, tc.wantErr) || out.Partial != tc.wantPartial {
					t.Fatalf("search calls = %d, output = %+v, error = %v", calls.Load(), out, err)
				}
				if tc.wantPartial {
					want := []ScopeError{{"ds", ScopeKindProject, "engine_timeout", "scope search timed out"}}
					if len(out.Hits) != 1 || out.Hits[0].DocumentID != "doc" || !slices.Equal(out.ScopeErrors, want) {
						t.Fatalf("deadline partial output = %+v, want the successful hit and %v", out, want)
					}
				}
			})
		})
	}
}

func TestExecuteExpandedQueryFaultTolerance(t *testing.T) {
	project := AuthorizedScope{Scope: engine.Scope{DatasetID: "p"}, Kind: ScopeKindProject}
	common := AuthorizedScope{Scope: engine.Scope{DatasetID: "common"}, Kind: ScopeKindCommon}
	for _, tc := range []struct {
		name            string
		scopes          []AuthorizedScope
		fail            func(engine.SearchRequest) error
		wantErr         error
		wantScopeErrors []ScopeError
	}{
		{"healthy primary expansion", []AuthorizedScope{project, common}, func(req engine.SearchRequest) error {
			if req.Scopes[0].DatasetID == "p" && req.Query != "third" {
				return engine.ErrUnavailable
			}
			return nil
		}, nil, []ScopeError{{"p", ScopeKindProject, "engine_unavailable", "engine unavailable for scope"}}},
		{"all primary fail", []AuthorizedScope{project, common}, func(req engine.SearchRequest) error {
			if req.Scopes[0].DatasetID == "p" {
				if req.Query == "main" {
					return context.DeadlineExceeded
				}
				return engine.ErrUnavailable
			}
			return nil
		}, context.DeadlineExceeded, nil},
		{"common only partial", []AuthorizedScope{common}, func(req engine.SearchRequest) error {
			switch req.Query {
			case "main":
				return engine.ErrUnavailable
			case "second":
				return engine.ErrDatasetNotProvisioned
			default:
				return context.DeadlineExceeded
			}
		}, nil, []ScopeError{
			{"common", ScopeKindCommon, "engine_unavailable", "engine unavailable for scope"},
			{"common", ScopeKindCommon, "engine_timeout", "scope search timed out"},
		}},
		{"all common fail", []AuthorizedScope{common}, func(engine.SearchRequest) error {
			return engine.ErrUnavailable
		}, engine.ErrUnavailable, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng := &stubSearchEngine{search: func(_ context.Context, req engine.SearchRequest) (engine.SearchResult, error) {
				if err := tc.fail(req); err != nil {
					return engine.SearchResult{}, err
				}
				return engine.SearchResult{OK: true, Hits: []engine.SearchHit{{DatasetID: req.Scopes[0].DatasetID, DocumentID: "doc"}}}, nil
			}}
			out, err := Execute(t.Context(), SearchOptions{Engine: eng, Scopes: tc.scopes, Query: "main", Queries: []string{"second", "third"}})
			if !errors.Is(err, tc.wantErr) || !slices.Equal(out.ScopeErrors, tc.wantScopeErrors) || out.Partial != (len(tc.wantScopeErrors) > 0) {
				t.Fatalf("got %+v, %v", out, err)
			}
			if tc.name == "healthy primary expansion" && (len(out.Hits) != 2 || out.Hits[0].DatasetID != "p") {
				t.Fatalf("healthy primary and common did not survive as a project-first result: %+v", out)
			}
		})
	}
}
