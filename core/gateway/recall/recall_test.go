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

	t.Run("project hits + common real failure returns partial with scope_errors", func(t *testing.T) {
		eng := &stubSearchEngine{search: func(_ context.Context, req engine.SearchRequest) (engine.SearchResult, error) {
			if req.Scopes[0].DatasetID == "ds-common" {
				return engine.SearchResult{}, engine.ErrUnavailable
			}
			return engine.SearchResult{
				OK:   true,
				Hits: []engine.SearchHit{{DatasetID: "ds-a", DocumentID: "doc-a", Snippet: "rule A"}},
			}, nil
		}}
		out, err := Execute(t.Context(), SearchOptions{
			Engine: eng,
			Scopes: []AuthorizedScope{projA, common},
			Query:  "rule",
			Mode:   engine.SearchModeHybrid,
			Limit:  10,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !out.Partial || len(out.ScopeErrors) != 1 || out.ScopeErrors[0].ScopeKind != ScopeKindCommon || out.ScopeErrors[0].DatasetID != "ds-common" {
			t.Fatalf("unexpected partial/scope_errors: %+v", out)
		}
		if len(out.Hits) != 1 || out.Hits[0].DocumentID != "doc-a" {
			t.Fatalf("unexpected hits: %+v", out.Hits)
		}
	})

	t.Run("sole project real failure fails closed and never degrades to common-only", func(t *testing.T) {
		eng := &stubSearchEngine{search: func(_ context.Context, req engine.SearchRequest) (engine.SearchResult, error) {
			if req.Scopes[0].DatasetID == "ds-a" {
				return engine.SearchResult{}, engine.ErrUnavailable
			}
			return engine.SearchResult{
				OK:   true,
				Hits: []engine.SearchHit{{DatasetID: "ds-common", DocumentID: "doc-common"}},
			}, nil
		}}
		_, err := Execute(t.Context(), SearchOptions{
			Engine: eng,
			Scopes: []AuthorizedScope{projA, common},
			Query:  "rule",
			Mode:   engine.SearchModeHybrid,
			Limit:  10,
		})
		if !errors.Is(err, engine.ErrUnavailable) {
			t.Fatalf("expected fail-closed ErrUnavailable, got %v", err)
		}
	})

	t.Run("new unprovisioned project + common hits succeeds cleanly without partial", func(t *testing.T) {
		eng := &stubSearchEngine{search: func(_ context.Context, req engine.SearchRequest) (engine.SearchResult, error) {
			if req.Scopes[0].DatasetID == "ds-a" {
				return engine.SearchResult{}, errors.Join(engine.ErrDatasetNotProvisioned, engine.ErrNotFound)
			}
			return engine.SearchResult{
				OK:   true,
				Hits: []engine.SearchHit{{DatasetID: "ds-common", DocumentID: "doc-common"}},
			}, nil
		}}
		out, err := Execute(t.Context(), SearchOptions{
			Engine: eng,
			Scopes: []AuthorizedScope{projA, common},
			Query:  "pref",
			Mode:   engine.SearchModeHybrid,
			Limit:  10,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if out.Partial || len(out.ScopeErrors) != 0 {
			t.Fatalf("unprovisioned project must not set partial or scope_errors: %+v", out)
		}
		if len(out.Hits) != 1 || out.Hits[0].DocumentID != "doc-common" {
			t.Fatalf("expected common hit, got %+v", out.Hits)
		}
	})

	t.Run("multi-project partial failure returns healthy project and common with partial=true", func(t *testing.T) {
		eng := &stubSearchEngine{search: func(_ context.Context, req engine.SearchRequest) (engine.SearchResult, error) {
			switch req.Scopes[0].DatasetID {
			case "ds-a":
				return engine.SearchResult{OK: true, Hits: []engine.SearchHit{{DatasetID: "ds-a", DocumentID: "doc-a"}}}, nil
			case "ds-b":
				return engine.SearchResult{}, context.DeadlineExceeded
			default:
				return engine.SearchResult{OK: true, Hits: []engine.SearchHit{{DatasetID: "ds-common", DocumentID: "doc-common"}}}, nil
			}
		}}
		out, err := Execute(t.Context(), SearchOptions{
			Engine: eng,
			Scopes: []AuthorizedScope{projA, projB, common},
			Query:  "multi",
			Mode:   engine.SearchModeHybrid,
			Limit:  10,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !out.Partial || len(out.ScopeErrors) != 1 || out.ScopeErrors[0].DatasetID != "ds-b" || out.ScopeErrors[0].ScopeKind != ScopeKindProject {
			t.Fatalf("unexpected partial state: %+v", out)
		}
		var gotIDs []string
		for _, h := range out.Hits {
			gotIDs = append(gotIDs, h.DocumentID)
		}
		if !slices.Equal(gotIDs, []string{"doc-a", "doc-common"}) {
			t.Fatalf("hits = %v, want [doc-a doc-common]", gotIDs)
		}
	})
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
				Score:      0.01 * float64(i),
			})
		}
		return engine.SearchResult{OK: true, Hits: hits}, nil
	}}

	// limit=5: commonReserve = max(1, 5/5) = 1, primaryTake = 4, commonTake = 1.
	out, err := Execute(t.Context(), SearchOptions{
		Engine: eng,
		Scopes: []AuthorizedScope{proj, common},
		Query:  "quota",
		Mode:   engine.SearchModeHybrid,
		Limit:  5,
	})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, h := range out.Hits {
		ids = append(ids, h.DocumentID)
	}
	want := []string{"ds-p-1", "ds-p-2", "ds-p-3", "ds-p-4", "ds-c-1"}
	if !slices.Equal(ids, want) {
		t.Fatalf("limit=5 hits = %v, want %v", ids, want)
	}

	// limit=2 (<3): project strictly first.
	out2, err := Execute(t.Context(), SearchOptions{
		Engine: eng,
		Scopes: []AuthorizedScope{proj, common},
		Query:  "quota",
		Mode:   engine.SearchModeHybrid,
		Limit:  2,
	})
	if err != nil {
		t.Fatal(err)
	}
	var ids2 []string
	for _, h := range out2.Hits {
		ids2 = append(ids2, h.DocumentID)
	}
	if !slices.Equal(ids2, []string{"ds-p-1", "ds-p-2"}) {
		t.Fatalf("limit=2 hits = %v, want [ds-p-1 ds-p-2]", ids2)
	}
}

func TestExplicitProjectACLCannotBeBypassedByCommonDataset(t *testing.T) {
	store, err := domain.OpenStore(filepath.Join(t.TempDir(), "acl.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ctx := t.Context()
	proj := domain.Project{ID: "p-denied", Name: "Denied", DatasetID: "ds-denied"}
	if err := store.UpsertProject(ctx, proj); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertCommonConfig(ctx, domain.CommonConfig{ID: "common", Name: "Common", DatasetID: "ds-common"}); err != nil {
		t.Fatal(err)
	}
	ag := domain.Agent{ID: "a1", Name: "A1", DefaultAccess: domain.AccessNone}
	if err := store.UpsertAgent(ctx, ag); err != nil {
		t.Fatal(err)
	}
	read := domain.AccessRead
	if err := store.SetACLOverride(ctx, domain.ACLOverride{TargetKind: "common", TargetID: "common", AgentID: "a1", Access: &read}); err != nil {
		t.Fatal(err)
	}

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

func TestMultiProjectScoreSortAndCodeFactsLimit(t *testing.T) {
	projA := AuthorizedScope{Scope: engine.Scope{DatasetID: "ds-a"}, ProjectID: "p-a", Kind: ScopeKindProject}
	projB := AuthorizedScope{Scope: engine.Scope{DatasetID: "ds-b"}, ProjectID: "p-b", Kind: ScopeKindProject}
	eng := &stubSearchEngine{search: func(_ context.Context, req engine.SearchRequest) (engine.SearchResult, error) {
		if req.Scopes[0].DatasetID == "ds-a" {
			return engine.SearchResult{
				OK:   true,
				Hits: []engine.SearchHit{{DatasetID: "ds-a", DocumentID: "a-far", Score: 0.9}},
				GraphContext: &engine.GraphSearchContext{
					CodeFacts: []engine.CodeSearchFact{
						{DatasetID: "ds-a", Name: "F1"},
						{DatasetID: "ds-a", Name: "F2"},
					},
				},
			}, nil
		}
		return engine.SearchResult{
			OK:   true,
			Hits: []engine.SearchHit{{DatasetID: "ds-b", DocumentID: "b-near", Score: 0.1}},
			GraphContext: &engine.GraphSearchContext{
				CodeFacts: []engine.CodeSearchFact{
					{DatasetID: "ds-b", Name: "F3"},
				},
			},
		}, nil
	}}
	out, err := Execute(t.Context(), SearchOptions{
		Engine: eng,
		Scopes: []AuthorizedScope{projA, projB},
		Query:  "sort",
		Mode:   engine.SearchModeHybrid,
		Limit:  2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Hits) != 2 || out.Hits[0].DocumentID != "b-near" || out.Hits[1].DocumentID != "a-far" {
		t.Fatalf("expected ascending distance sort [b-near a-far], got %+v", out.Hits)
	}
	if out.GraphContext == nil || len(out.GraphContext.CodeFacts) != 2 {
		t.Fatalf("expected codeFacts truncated to limit=2, got %+v", out.GraphContext)
	}
}

func TestNullScoreRanksAfterExplicitZeroAndPositiveScores(t *testing.T) {
	var hits []engine.SearchHit
	raw := `[
		{"dataset_id":"ds-a","document_id":"null-score","score":null},
		{"dataset_id":"ds-a","document_id":"positive-score","score":0.4},
		{"dataset_id":"ds-a","document_id":"zero-score","score":0.0}
	]`
	if err := json.Unmarshal([]byte(raw), &hits); err != nil {
		t.Fatal(err)
	}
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
		Mode:   engine.SearchModeHybrid,
		Limit:  5,
	})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, h := range out.Hits {
		got = append(got, h.DocumentID)
	}
	want := []string{"zero-score", "positive-score", "null-score"}
	if !slices.Equal(got, want) {
		t.Fatalf("hit order = %v, want %v", got, want)
	}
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
			if err != nil {
				t.Fatal(err)
			}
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
		Engine: eng, Query: "needle", Limit: 1, Mode: engine.SearchModeHybrid,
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
		Engine: eng, Query: "primary", Queries: []string{"first", "second"}, Limit: 2, Mode: engine.SearchModeHybrid,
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
				{DatasetID: ds, DocumentID: "both", Title: "worse duplicate", Score: .9},
				{DatasetID: ds, DocumentID: "main", Score: .2},
				{DatasetID: ds, DocumentID: "both", Title: "primary title", Snippet: "primary snippet", Metadata: metadata, Score: .1},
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
	distance := func(rrf float64) float64 { return 1 / (1 + 60*rrf) }
	out, err := Execute(t.Context(), opts)
	if err != nil || len(out.Hits) != 2 || out.Hits[0].DocumentID != "expansion" ||
		math.Abs(out.Hits[0].Score-distance(.6/61)) > 1e-14 || out.Hits[1].ScoreMissing {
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
		if hit.DocumentID != want.id || hit.ScoreMissing || math.Abs(hit.Score-distance(want.rrf)) > 1e-14 {
			t.Fatalf("hit %d = %+v, want %q distance %.16g", i, hit, want.id, distance(want.rrf))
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

func TestExecuteExpandedCodeFactsFollowFusedHits(t *testing.T) {
	const ds = "code"
	eng := &stubSearchEngine{search: func(_ context.Context, req engine.SearchRequest) (engine.SearchResult, error) {
		file, name := "B.go", "FuncB"
		if req.Query == "primary" {
			file, name = "A.go", "FuncA"
		}
		facts := []engine.CodeSearchFact{{DatasetID: ds, File: " " + file + " ", Name: name}}
		switch req.Query {
		case "primary":
			facts = append(facts, engine.CodeSearchFact{DatasetID: ds, File: "unmatched.go", Name: "Unmatched"})
		case "secondary":
			facts = append(facts, engine.CodeSearchFact{DatasetID: ds, File: file, Name: "AnotherFuncB"})
		}
		return engine.SearchResult{
			OK:           true,
			Hits:         []engine.SearchHit{{DatasetID: ds, DocumentID: file, Metadata: map[string]any{"source_path": " " + file + " "}}},
			GraphContext: &engine.GraphSearchContext{CodeFacts: facts},
		}, nil
	}}
	for _, tc := range []struct {
		limit int
		files []string
		facts [][2]string
	}{
		{1, []string{"B.go"}, [][2]string{{"B.go", "FuncB"}}},
		{2, []string{"B.go", "A.go"}, [][2]string{{"B.go", "FuncB"}, {"A.go", "FuncA"}}},
		{3, []string{"B.go", "A.go"}, [][2]string{{"B.go", "FuncB"}, {"B.go", "AnotherFuncB"}, {"A.go", "FuncA"}}},
	} {
		t.Run(fmt.Sprintf("limit=%d", tc.limit), func(t *testing.T) {
			queries := []string{"first", "second"}
			if tc.limit == 3 {
				queries[1] = "secondary"
			}
			out, err := Execute(t.Context(), SearchOptions{
				Engine: eng, Scopes: []AuthorizedScope{{Scope: engine.Scope{DatasetID: ds}, Kind: ScopeKindCode}},
				Query: "primary", Queries: queries, Mode: engine.SearchModeCode, Limit: tc.limit,
			})
			if err != nil || out.GraphContext == nil {
				t.Fatalf("code recall returned %+v, %v", out, err)
			}
			var files []string
			for _, hit := range out.Hits {
				files = append(files, hit.DocumentID)
			}
			var facts [][2]string
			for _, fact := range out.GraphContext.CodeFacts {
				facts = append(facts, [2]string{strings.TrimSpace(fact.File), fact.Name})
			}
			if !slices.Equal(files, tc.files) || !slices.Equal(facts, tc.facts) {
				t.Fatalf("hits = %v, code facts = %v, want %v and %v", files, facts, tc.files, tc.facts)
			}
		})
	}
}

func TestExecuteExpandedCodeFactsRecoverWinningFileSymbols(t *testing.T) {
	const ds = "code"
	symbols := []map[string]any{
		{"name": "InvalidLine", "line": 1.5},
		{"name": "OverflowLine", "line": json.Number("9223372036854775808")},
		{"name": "FirstDeclaration", "kind": "type", "line": float64(2)},
		{"name": "OpenStream", "kind": "method", "line": int64(4)},
		{"name": "OpenHTTPServer", "kind": "function", "line": json.Number("6")},
		{"name": "TrailingDeclaration", "kind": "function", "line": 8},
	}
	for _, tc := range []struct {
		name, expanded string
		symbols        any
		graphParts     bool
		want           engine.CodeSearchFact
	}{
		{"exact", "find (open_http_server) usage", []any{"invalid", symbols[0], symbols[2], symbols[3], symbols[4]}, true,
			engine.CodeSearchFact{DatasetID: ds, File: "C.go", Name: "OpenHTTPServer", Kind: "function", Line: 6}},
		{"word", "where does the stream start", symbols, true,
			engine.CodeSearchFact{DatasetID: ds, File: "C.go", Name: "OpenStream", Kind: "method", Line: 4}},
		{"fallback", "unrelated terms", symbols, true,
			engine.CodeSearchFact{DatasetID: ds, File: "C.go", Name: "FirstDeclaration", Kind: "type", Line: 2}},
		{"without graph parts", "trailing declaration", symbols, false,
			engine.CodeSearchFact{DatasetID: ds, File: "C.go", Name: "TrailingDeclaration", Kind: "function", Line: 8}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng := &stubSearchEngine{search: func(_ context.Context, req engine.SearchRequest) (engine.SearchResult, error) {
				first := "B.go"
				if req.Query == "primary" {
					first = "A.go"
				}
				metadata := map[string]any{"source_path": " C.go ", "symbols": tc.symbols}
				if tc.graphParts {
					metadata["kind"] = "code"
				}
				res := engine.SearchResult{OK: true, Hits: []engine.SearchHit{
					{DatasetID: ds, DocumentID: first, Metadata: map[string]any{"source_path": first}, Score: 0.3},
					{DatasetID: ds, DocumentID: "C.go", Metadata: metadata, Score: 0.5},
				}}
				if tc.graphParts {
					res.GraphContext = &engine.GraphSearchContext{}
					for i := 1; i <= 20; i++ {
						res.GraphContext.CodeFacts = append(res.GraphContext.CodeFacts,
							engine.CodeSearchFact{DatasetID: ds, File: first, Name: fmt.Sprintf("Symbol%d", i), Line: i})
					}
				}
				return res, nil
			}}
			out, err := Execute(t.Context(), SearchOptions{
				Engine: eng, Scopes: []AuthorizedScope{{Scope: engine.Scope{DatasetID: ds}, Kind: ScopeKindCode}},
				Query: "primary", Queries: []string{tc.expanded}, Mode: engine.SearchModeCode, Limit: 1,
			})
			if err != nil || len(out.Hits) != 1 || out.Hits[0].DocumentID != "C.go" || out.GraphContext == nil {
				t.Fatalf("expected winning file and its synthesized graph context, got %+v, %v", out, err)
			}
			facts := out.GraphContext.CodeFacts
			if len(facts) != 1 || facts[0].DatasetID != tc.want.DatasetID || facts[0].File != tc.want.File ||
				facts[0].Name != tc.want.Name || facts[0].Kind != tc.want.Kind || facts[0].Line != tc.want.Line {
				t.Fatalf("code facts = %+v, want %+v", facts, tc.want)
			}
		})
	}
}

func TestExecuteExpandedQueryGraphAndFilters(t *testing.T) {
	const ds = "project"
	first := engine.GraphSearchEdge{Text: "depends on a"}
	second := engine.GraphSearchEdge{Text: "depends on a", Authoritative: true}
	var requestsMu sync.Mutex
	var requests []engine.SearchRequest
	eng := &stubSearchEngine{search: func(_ context.Context, req engine.SearchRequest) (engine.SearchResult, error) {
		requestsMu.Lock()
		requests = append(requests, req)
		requestsMu.Unlock()
		if req.Scopes[0].DatasetID != ds {
			return engine.SearchResult{OK: true}, nil
		}
		gc := &engine.GraphSearchContext{
			Entities: []engine.GraphSearchEntity{
				{DatasetID: ds, Name: "Pkg", Type: "tool", Edges: []engine.GraphSearchEdge{first}, Conflicts: []string{" old "}},
				{DatasetID: "private", Name: "Forbidden"},
				{DatasetID: "common", Name: "WrongScope"},
			},
			Facts:           []engine.GraphSearchFact{{DatasetID: ds, Text: " fact "}, {DatasetID: "private", Text: "hidden"}},
			Conflicts:       []engine.GraphSearchConflict{{DatasetID: ds, Text: " issue "}, {DatasetID: "private", Text: "hidden"}},
			CodeFacts:       []engine.CodeSearchFact{{DatasetID: ds, Name: "fn1"}, {DatasetID: "private", Name: "hidden"}},
			SessionGuidance: "primary",
		}
		if req.Query != "manager" {
			gc.Entities[0] = engine.GraphSearchEntity{DatasetID: ds, Name: " Pkg ", Type: "tool ", Edges: []engine.GraphSearchEdge{first, second},
				Conflicts: []string{"old", " new ", " "}}
			gc.CodeFacts = append(gc.CodeFacts, engine.CodeSearchFact{DatasetID: ds, Name: "fn2"}, engine.CodeSearchFact{DatasetID: ds, Name: "fn3"})
			gc.SessionGuidance = "expansion"
			gc.DegradedToChunks = true
		}
		return engine.SearchResult{OK: true, GraphContext: gc}, nil
	}}
	opts := SearchOptions{
		Engine: eng, Scopes: []AuthorizedScope{
			{Scope: engine.Scope{DatasetID: "common", UserID: "owner"}, Kind: ScopeKindCommon},
			{Scope: engine.Scope{DatasetID: ds, UserID: "owner"}, Kind: ScopeKindProject},
		},
		Query: "manager", Queries: []string{"pnpm", "npm"}, Limit: 2, Kind: "document", NodeSets: []string{"docs"},
		SessionID: "session", IncludeSessionContext: true,
	}
	out, err := Execute(t.Context(), opts)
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
	gc := out.GraphContext
	if err != nil || gc == nil || !out.DegradedToChunks || gc.SessionGuidance != "primary" || len(gc.Entities) != 1 ||
		!slices.Equal(gc.Facts, []engine.GraphSearchFact{{DatasetID: ds, Text: "fact"}}) ||
		!slices.Equal(gc.Conflicts, []engine.GraphSearchConflict{{DatasetID: ds, Text: "issue"}}) ||
		len(gc.CodeFacts) != 2 || gc.CodeFacts[0].Name != "fn1" || gc.CodeFacts[1].Name != "fn2" {
		t.Fatalf("merged graph = %+v, %v", gc, err)
	}
	entity := gc.Entities[0]
	if entity.Name != "Pkg" || entity.Type != "tool" || !slices.Equal(entity.Edges, []engine.GraphSearchEdge{first, second}) ||
		!slices.Equal(entity.Conflicts, []string{"old", "new"}) {
		t.Fatalf("merged entity = %+v", entity)
	}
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
