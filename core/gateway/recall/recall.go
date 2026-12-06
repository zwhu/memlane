package recall

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
)

type ScopeKind string

const (
	ScopeKindProject ScopeKind = "project"
	ScopeKindCommon  ScopeKind = "common"
)

type AuthorizedScope struct {
	engine.Scope
	ProjectID string    `json:"project_id,omitempty"`
	Kind      ScopeKind `json:"kind"`
}

type ScopeError struct {
	DatasetID string    `json:"dataset_id"`
	ScopeKind ScopeKind `json:"scope_kind"`
	Code      string    `json:"code"`
	Message   string    `json:"message"`
}

type ResolveInput struct {
	Store      *domain.Store
	Agent      domain.Agent
	UserID     string
	Projects   []domain.Project
	Explicit   bool
	DatasetIDs []string
	AllowEmpty bool
}

type ResolveOutput struct {
	Scopes          []AuthorizedScope
	CommonIncluded  bool
	CommonDatasetID string
}

// AgentUserID returns the canonical UUID for agent.PrincipalID when valid, or "" for default owner scope.
func AgentUserID(agent domain.Agent) string {
	principalID := strings.TrimSpace(agent.PrincipalID)
	if id, err := uuid.Parse(principalID); err == nil {
		return id.String()
	}
	return ""
}

// IsProtectedProject returns true if the project name, dataset name, ID, or dataset ID is protected.
func IsProtectedProject(project domain.Project) bool {
	return domain.IsProtectedProject(project.Name, project.DatasetName) ||
		domain.IsProtectedProject(project.ID, project.DatasetID)
}

func canRead(access domain.AccessLevel) bool {
	return access == domain.AccessRead || access == domain.AccessMaintain
}

func (in ResolveInput) canReadProject(ctx context.Context, project domain.Project) (bool, error) {
	if IsProtectedProject(project) {
		return false, nil
	}
	acl, err := in.Store.EvaluateProjectACL(ctx, project.ID, in.Agent.ID)
	return canRead(acl.Access), err
}

func ResolveScopes(ctx context.Context, in ResolveInput) (ResolveOutput, error) {
	projects := in.Projects
	if !in.Explicit && projects == nil {
		var err error
		projects, err = in.Store.ListProjects(ctx)
		if err != nil {
			return ResolveOutput{}, err
		}
	}
	if in.Explicit {
		if len(projects) == 0 {
			return ResolveOutput{}, domain.ErrForbidden
		}
		for _, p := range projects {
			allowed, err := in.canReadProject(ctx, p)
			if err != nil {
				return ResolveOutput{}, err
			}
			if !allowed {
				return ResolveOutput{}, domain.ErrForbidden
			}
		}
	}

	ids := in.DatasetIDs
	useProjectDatasets := len(ids) == 0
	rejectDenied := in.Explicit || !useProjectDatasets
	targets := make(map[string][]domain.Project)
	for _, p := range projects {
		if ds := strings.TrimSpace(p.DatasetID); ds != "" {
			targets[ds] = append(targets[ds], p)
			if useProjectDatasets {
				ids = append(ids, ds)
			}
		}
	}

	common, err := in.Store.GetCommonConfig(ctx)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return ResolveOutput{}, err
	}
	commonDatasetID := strings.TrimSpace(common.DatasetID)
	if commonDatasetID != "" && (domain.IsProtectedProject(common.Name, common.DatasetName) || domain.IsProtectedProject("", commonDatasetID)) {
		commonDatasetID = ""
	}

	userID := strings.TrimSpace(in.UserID)
	scopes := make([]AuthorizedScope, 0, len(ids)+1)
	seen := make(map[string]bool)
	commonRequested := false

	for _, rawID := range ids {
		id := strings.TrimSpace(rawID)
		if id == "" || seen[id] {
			continue
		}
		if id == commonDatasetID {
			commonRequested = true
			continue
		}
		if domain.IsProtectedProject("", id) {
			if rejectDenied {
				return ResolveOutput{}, domain.ErrForbidden
			}
			continue
		}
		matches := targets[id]
		if len(matches) != 1 {
			return ResolveOutput{}, domain.ErrForbidden
		}
		project := matches[0]
		allowed, err := in.canReadProject(ctx, project)
		if err != nil {
			return ResolveOutput{}, err
		}
		if !allowed {
			if rejectDenied {
				return ResolveOutput{}, domain.ErrForbidden
			}
			continue
		}
		seen[id] = true
		scopes = append(scopes, AuthorizedScope{
			Scope:     engine.Scope{DatasetID: id, UserID: userID},
			ProjectID: project.ID,
			Kind:      ScopeKindProject,
		})
	}

	if in.Explicit && len(scopes) == 0 && !commonRequested {
		return ResolveOutput{}, domain.ErrForbidden
	}

	includeCommon := false
	if commonDatasetID != "" {
		acl, err := in.Store.EvaluateCommonACL(ctx, in.Agent.ID)
		if err != nil && !errors.Is(err, domain.ErrNotFound) {
			return ResolveOutput{}, err
		}
		commonAllowed := err == nil && canRead(acl.Access)
		if commonRequested && !commonAllowed {
			return ResolveOutput{}, domain.ErrForbidden
		}
		if commonAllowed {
			scopes = append(scopes, AuthorizedScope{
				Scope: engine.Scope{DatasetID: commonDatasetID, UserID: userID},
				Kind:  ScopeKindCommon,
			})
			includeCommon = true
		}
	}

	if len(scopes) == 0 && !in.AllowEmpty {
		return ResolveOutput{}, domain.ErrForbidden
	}
	return ResolveOutput{
		Scopes:          scopes,
		CommonIncluded:  includeCommon,
		CommonDatasetID: commonDatasetID,
	}, nil
}

type SearchOptions struct {
	Engine                engine.MemoryEngine
	Scopes                []AuthorizedScope
	Query                 string
	Queries               []string
	Mode                  engine.SearchMode
	Limit                 int
	Kind                  string
	NodeSets              []string
	SessionID             string
	IncludeSessionContext bool
	StrictHookRelevance   bool
	HitFilter             func([]engine.SearchHit) []engine.SearchHit
}

type SearchOutput struct {
	Hits             []engine.SearchHit
	GraphContext     *engine.GraphSearchContext
	DegradedToChunks bool
	Partial          bool
	ScopeErrors      []ScopeError
}

type scopeOutcome struct {
	scope AuthorizedScope
	res   engine.SearchResult
	err   error
}

type scopedGraphPart struct {
	datasetID string
	gc        *engine.GraphSearchContext
}

const maxConcurrentScopeSearches = 4

const (
	MaxExpandedQueries    = 4
	MaxExpandedQueryRunes = 512
)

func ParseExpandedQueries(primary string, raw json.RawMessage) ([]string, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return nil, nil
	}
	var items []json.RawMessage
	if raw[0] != '[' || json.Unmarshal(raw, &items) != nil || len(items) > MaxExpandedQueries {
		return nil, domain.ErrInvalidArgument
	}
	queries := make([]string, len(items))
	for i, item := range items {
		if item[0] != '"' || json.Unmarshal(item, &queries[i]) != nil {
			return nil, domain.ErrInvalidArgument
		}
	}
	return NormalizeExpandedQueries(primary, queries)
}

func NormalizeExpandedQueries(primary string, queries []string) ([]string, error) {
	if len(queries) > MaxExpandedQueries {
		return nil, domain.ErrInvalidArgument
	}
	if len(queries) == 0 {
		return nil, nil
	}
	seen := make(map[string]bool, len(queries)+1)
	if key := strings.ToLower(strings.TrimSpace(primary)); key != "" {
		seen[key] = true
	}
	var expanded []string
	for _, query := range queries {
		if utf8.RuneCountInString(query) > MaxExpandedQueryRunes {
			return nil, domain.ErrInvalidArgument
		}
		query = strings.TrimSpace(query)
		key := strings.ToLower(query)
		if query != "" && !seen[key] {
			seen[key] = true
			expanded = append(expanded, query)
		}
	}
	return expanded, nil
}

func CanonicalAuditQueries(primary string, expanded []string) []string {
	if len(expanded) == 0 {
		return nil
	}
	canonical := make([]string, 1, len(expanded)+1)
	canonical[0] = strings.ToLower(strings.TrimSpace(primary))
	for _, query := range expanded {
		canonical = append(canonical, strings.ToLower(strings.TrimSpace(query)))
	}
	return canonical
}

func Execute(ctx context.Context, opts SearchOptions) (SearchOutput, error) {
	expanded, err := NormalizeExpandedQueries(opts.Query, opts.Queries)
	if err != nil {
		return SearchOutput{}, err
	}
	if len(opts.Scopes) == 0 {
		return SearchOutput{Hits: []engine.SearchHit{}}, nil
	}
	limit := opts.Limit
	if limit < 1 {
		limit = 10
	}

	primary := opts.Query
	if trimmed := strings.TrimSpace(primary); len(expanded) > 0 && trimmed != "" {
		primary = trimmed
	}
	queries := append([]string{primary}, expanded...)
	return mergeQueryOutcomes(opts, searchQueries(ctx, opts, queries, limit), limit)
}

func searchQueries(ctx context.Context, opts SearchOptions, queries []string, limit int) [][]scopeOutcome {
	// Only attach session context to the first primary scope so we don't fetch it redundantly.
	sessionCtxIdx := -1
	if opts.IncludeSessionContext && strings.TrimSpace(opts.SessionID) != "" {
		sessionCtxIdx = slices.IndexFunc(opts.Scopes, func(scope AuthorizedScope) bool { return scope.Kind != ScopeKindCommon })
	}

	filters := engine.SearchFilters{
		Kind:                opts.Kind,
		Limit:               limit,
		NodeSets:            opts.NodeSets,
		StrictHookRelevance: opts.StrictHookRelevance,
		MultiScope:          len(opts.Scopes) > 1,
	}
	outcomes := make([][]scopeOutcome, len(queries))
	sem := make(chan struct{}, maxConcurrentScopeSearches)
	var wg sync.WaitGroup
	for qIdx, query := range queries {
		row := make([]scopeOutcome, len(opts.Scopes))
		outcomes[qIdx] = row
		for scopeIdx, scope := range opts.Scopes {
			wg.Go(func() {
				out := &row[scopeIdx]
				out.scope = scope
				if out.err = ctx.Err(); out.err != nil {
					return
				}
				select {
				case <-ctx.Done():
					out.err = ctx.Err()
					return
				case sem <- struct{}{}:
				}
				defer func() { <-sem }()

				req := engine.SearchRequest{
					Scopes:  []engine.Scope{scope.Scope},
					Query:   query,
					Mode:    opts.Mode,
					Limit:   limit,
					Filters: filters,
				}
				if qIdx == 0 && scopeIdx == sessionCtxIdx {
					req.Filters.SessionID = opts.SessionID
					req.Filters.IncludeSessionContext = true
				}
				if out.err = ctx.Err(); out.err != nil {
					return
				}
				out.res, out.err = opts.Engine.Search(ctx, req)
				if out.err == nil {
					out.err = ctx.Err()
				}
				if out.err == nil && !out.res.OK {
					out.err = engine.ErrUnavailable
				}
			})
		}
	}
	wg.Wait()
	return outcomes
}

type scopeResults struct {
	total, failed int
	first         error
	hits          []engine.SearchHit
	fused         map[[2]string]fusedHit
}

func (r *scopeResults) ranked(expanded bool, weightSum float64) []engine.SearchHit {
	if expanded {
		return rankedFusedHits(r.fused, weightSum)
	}
	return sortUniqueHits(r.hits)
}

func mergeQueryOutcomes(opts SearchOptions, outcomes [][]scopeOutcome, limit int) (SearchOutput, error) {
	expanded := len(outcomes) > 1
	weightSum := 1 + expandedQueryWeight*float64(len(outcomes)-1)
	authorized := make(map[string]bool, len(opts.Scopes))
	for _, scope := range opts.Scopes {
		authorized[scope.DatasetID] = true
	}

	var output SearchOutput
	var graphParts []scopedGraphPart
	var primary, common scopeResults
	if expanded {
		primary.fused = make(map[[2]string]fusedHit)
		common.fused = make(map[[2]string]fusedHit)
	}
	seenErrors := make(map[[3]string]bool)
	for queryIndex, row := range outcomes {
		primary.hits, common.hits = primary.hits[:0], common.hits[:0]
		for _, out := range row {
			results := &primary
			if out.scope.Kind == ScopeKindCommon {
				results = &common
			}
			results.total++
			if errors.Is(out.err, engine.ErrDatasetNotProvisioned) {
				continue
			}
			if out.err != nil {
				results.failed++
				if results.first == nil {
					results.first = out.err
				}
				scopeErr := classifyScopeError(out.scope, out.err)
				key := [3]string{scopeErr.DatasetID, string(scopeErr.ScopeKind), scopeErr.Code}
				if !expanded || !seenErrors[key] {
					seenErrors[key] = true
					output.ScopeErrors = append(output.ScopeErrors, scopeErr)
				}
				continue
			}
			resultHits := out.res.Hits
			if opts.HitFilter != nil {
				resultHits = opts.HitFilter(resultHits)
			}
			for _, hit := range resultHits {
				if hit.DatasetID == out.scope.DatasetID && authorized[hit.DatasetID] && strings.TrimSpace(hit.DocumentID) != "" {
					results.hits = append(results.hits, hit)
				}
			}
			if out.res.GraphContext != nil {
				graphParts = append(graphParts, scopedGraphPart{datasetID: out.scope.DatasetID, gc: out.res.GraphContext})
			}
		}
		if expanded {
			weight := 1.0
			if queryIndex > 0 {
				weight = expandedQueryWeight
			}
			accumulateRRF(primary.fused, primary.hits, weight)
			accumulateRRF(common.fused, common.hits, weight)
		}
	}
	// A failed primary search must not silently degrade to common-only results.
	if primary.first != nil && primary.failed == primary.total {
		return SearchOutput{}, primary.first
	}
	if primary.total == 0 && common.first != nil && (!expanded || common.failed == common.total) {
		return SearchOutput{}, common.first
	}

	output.Hits = mergeHitsWithQuota(primary.ranked(expanded, weightSum), common.ranked(expanded, weightSum), limit)
	output.GraphContext, output.DegradedToChunks = mergeGraphContexts(graphParts, authorized, expanded)
	output.Partial = len(output.ScopeErrors) > 0
	return output, nil
}

func sortUniqueHits(hits []engine.SearchHit) []engine.SearchHit {
	seen := make(map[[2]string]bool, len(hits))
	unique := slices.DeleteFunc(hits, func(hit engine.SearchHit) bool {
		key := [2]string{hit.DatasetID, hit.DocumentID}
		duplicate := seen[key]
		seen[key] = true
		return duplicate
	})
	slices.SortStableFunc(unique, compareSearchHits)
	return unique
}

const (
	rrfRankConstant     = 60.0
	expandedQueryWeight = 0.6
)

type fusedHit struct {
	hit              engine.SearchHit
	rrf, bestContrib float64
}

// accumulateRRF assigns ranks by descending relevance (see compareSearchHits)
// and adds the weighted reciprocal-rank contribution of one query.
func accumulateRRF(pool map[[2]string]fusedHit, hits []engine.SearchHit, weight float64) {
	slices.SortStableFunc(hits, compareSearchHits)
	seen := make(map[[2]string]bool, len(hits))
	for _, hit := range hits {
		key := [2]string{hit.DatasetID, hit.DocumentID}
		if seen[key] {
			continue
		}
		seen[key] = true
		contribution := weight / (rrfRankConstant + float64(len(seen)))
		fused := pool[key]
		wasDirect := fused.hit.DirectMatch
		fused.rrf += contribution
		if contribution > fused.bestContrib {
			fused.bestContrib = contribution
			fused.hit = hit
			fused.hit.Metadata = maps.Clone(hit.Metadata)
		}
		fused.hit.DirectMatch = wasDirect || hit.DirectMatch
		pool[key] = fused
	}
}

// rankedFusedHits converts fused RRF mass into a relevance score normalized to
// (0,1]: 1.0 means rank 1 in every query. Higher is better, like engine scores.
func rankedFusedHits(pool map[[2]string]fusedHit, weightSum float64) []engine.SearchHit {
	hits := make([]engine.SearchHit, 0, len(pool))
	for _, fused := range pool {
		hit := fused.hit
		hit.Score = fused.rrf * (rrfRankConstant + 1) / weightSum
		hit.ScoreMissing = false
		hits = append(hits, hit)
	}
	slices.SortStableFunc(hits, func(a, b engine.SearchHit) int {
		if order := compareSearchHits(a, b); order != 0 {
			return order
		}
		if order := cmp.Compare(a.DatasetID, b.DatasetID); order != 0 {
			return order
		}
		return cmp.Compare(a.DocumentID, b.DocumentID)
	})
	return hits
}

// compareSearchHits orders by descending relevance score (engine contract:
// higher is better), then direct matches first; missing scores sort last.
func compareSearchHits(a, b engine.SearchHit) int {
	aMissing := a.ScoreMissing || math.IsNaN(a.Score)
	bMissing := b.ScoreMissing || math.IsNaN(b.Score)
	if aMissing && bMissing {
		return 0
	}
	if aMissing {
		return 1
	}
	if bMissing {
		return -1
	}
	if order := cmp.Compare(b.Score, a.Score); order != 0 {
		return order
	}
	if a.DirectMatch != b.DirectMatch {
		if a.DirectMatch {
			return -1
		}
		return 1
	}
	return 0
}

func mergeHitsWithQuota(primaryHits, commonHits []engine.SearchHit, limit int) []engine.SearchHit {
	if limit <= 0 {
		return []engine.SearchHit{}
	}
	commonReserve := 0
	if limit >= 3 {
		commonReserve = min(len(commonHits), max(1, limit/5))
	}
	primaryTake := min(len(primaryHits), limit-commonReserve)
	commonTake := min(len(commonHits), limit-primaryTake)
	out := make([]engine.SearchHit, 0, primaryTake+commonTake)
	out = append(out, primaryHits[:primaryTake]...)
	out = append(out, commonHits[:commonTake]...)
	return out
}

func mergeGraphContexts(parts []scopedGraphPart, authorized map[string]bool, mergeEntities bool) (*engine.GraphSearchContext, bool) {
	var graph engine.GraphSearchContext
	seenFacts, seenConflicts := make(map[[2]string]bool), make(map[[2]string]bool)
	var entityIndices map[[3]string]int
	if mergeEntities {
		entityIndices = make(map[[3]string]int)
	}

	for _, part := range parts {
		gc := part.gc
		if gc == nil {
			continue
		}
		graph.DegradedToChunks = graph.DegradedToChunks || gc.DegradedToChunks
		if graph.SessionGuidance == "" {
			graph.SessionGuidance = strings.TrimSpace(gc.SessionGuidance)
		}
		if !authorized[part.datasetID] {
			continue
		}
		for _, entity := range gc.Entities {
			if entity.DatasetID != part.datasetID {
				continue
			}
			if mergeEntities {
				graph.Entities = mergeGraphEntity(graph.Entities, entityIndices, entity)
				continue
			}
			entity.Edges = slices.Clone(entity.Edges)
			if len(entity.Conflicts) > 0 {
				entity.Conflicts = appendGraphConflicts(make([]string, 0, len(entity.Conflicts)), entity.Conflicts)
			}
			graph.Entities = append(graph.Entities, entity)
		}
		for _, fact := range gc.Facts {
			fact.Text = strings.TrimSpace(fact.Text)
			if fact.DatasetID == part.datasetID && newGraphStatement(seenFacts, fact.DatasetID, fact.Text) {
				graph.Facts = append(graph.Facts, fact)
			}
		}
		for _, conflict := range gc.Conflicts {
			conflict.Text = strings.TrimSpace(conflict.Text)
			if conflict.DatasetID == part.datasetID && newGraphStatement(seenConflicts, conflict.DatasetID, conflict.Text) {
				graph.Conflicts = append(graph.Conflicts, conflict)
			}
		}
	}

	if len(graph.Entities) == 0 && len(graph.Facts) == 0 && len(graph.Conflicts) == 0 && graph.SessionGuidance == "" {
		return nil, graph.DegradedToChunks
	}
	return &graph, graph.DegradedToChunks
}

func newGraphStatement(seen map[[2]string]bool, dataset, text string) bool {
	key := [2]string{dataset, text}
	if text == "" || seen[key] {
		return false
	}
	seen[key] = true
	return true
}

func mergeGraphEntity(entities []engine.GraphSearchEntity, indices map[[3]string]int, entity engine.GraphSearchEntity) []engine.GraphSearchEntity {
	key := [3]string{entity.DatasetID, strings.TrimSpace(entity.Name), strings.TrimSpace(entity.Type)}
	idx, seen := indices[key]
	if !seen {
		idx = len(entities)
		indices[key] = idx
		entities = append(entities, engine.GraphSearchEntity{DatasetID: entity.DatasetID, Name: entity.Name, Type: entity.Type})
	}
	merged := &entities[idx]
	for _, edge := range entity.Edges {
		if !slices.Contains(merged.Edges, edge) {
			merged.Edges = append(merged.Edges, edge)
		}
	}
	merged.Conflicts = appendGraphConflicts(merged.Conflicts, entity.Conflicts)
	return entities
}

func appendGraphConflicts(dst, conflicts []string) []string {
	if len(conflicts) == 0 {
		return dst
	}
	seen := make(map[string]bool, len(dst)+len(conflicts))
	for _, conflict := range dst {
		seen[conflict] = true
	}
	for _, conflict := range conflicts {
		if conflict = strings.TrimSpace(conflict); conflict != "" && !seen[conflict] {
			seen[conflict] = true
			dst = append(dst, conflict)
		}
	}
	return dst
}

func classifyScopeError(scope AuthorizedScope, err error) ScopeError {
	code := "engine_error"
	message := "scope search failed"
	var ee *engine.EngineError
	hasEngineCode := errors.As(err, &ee) && ee.Code != "" && ee.Code != "engine_error"
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		code, message = "engine_timeout", "scope search timed out"
	case errors.Is(err, engine.ErrUnauthorized), errors.Is(err, engine.ErrForbidden):
		code, message = "forbidden", "scope access denied"
	case errors.Is(err, engine.ErrUnavailable):
		code, message = "engine_unavailable", "engine unavailable for scope"
	case errors.Is(err, engine.ErrNotFound):
		code, message = "not_found", "scope dataset not found"
	}
	if hasEngineCode {
		code = ee.Code
	}
	return ScopeError{
		DatasetID: scope.DatasetID,
		ScopeKind: scope.Kind,
		Code:      code,
		Message:   message,
	}
}
