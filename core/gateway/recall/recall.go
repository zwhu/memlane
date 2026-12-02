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
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
)

type ScopeKind string

const (
	ScopeKindProject ScopeKind = "project"
	ScopeKindCode    ScopeKind = "code"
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
	Store       *domain.Store
	Agent       domain.Agent
	UserID      string
	Projects    []domain.Project
	Explicit    bool
	DatasetIDs  []string
	CodeOnly    bool
	IncludeCode bool
	AllowEmpty  bool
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
			if IsProtectedProject(p) {
				return ResolveOutput{}, domain.ErrForbidden
			}
			acl, err := in.Store.EvaluateProjectACL(ctx, p.ID, in.Agent.ID)
			if err != nil {
				return ResolveOutput{}, err
			}
			if acl.Access != domain.AccessRead && acl.Access != domain.AccessMaintain {
				return ResolveOutput{}, domain.ErrForbidden
			}
		}
	}

	type target struct {
		project   domain.Project
		code      bool
		protected bool
	}
	targets := make(map[string][]target)
	for _, p := range projects {
		prot := IsProtectedProject(p)
		if ds := strings.TrimSpace(p.DatasetID); ds != "" {
			targets[ds] = append(targets[ds], target{project: p, code: false, protected: prot || domain.IsProtectedProject("", ds)})
		}
		if p.CodeEnabled {
			if cds := strings.TrimSpace(p.CodeDatasetID); cds != "" {
				targets[cds] = append(targets[cds], target{project: p, code: true, protected: prot || domain.IsProtectedProject("", cds)})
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

	ids := in.DatasetIDs
	if len(ids) == 0 {
		for _, p := range projects {
			if in.CodeOnly {
				if p.CodeEnabled && strings.TrimSpace(p.CodeDatasetID) != "" {
					ids = append(ids, strings.TrimSpace(p.CodeDatasetID))
				}
				continue
			}
			if strings.TrimSpace(p.DatasetID) != "" {
				ids = append(ids, strings.TrimSpace(p.DatasetID))
			}
			if in.IncludeCode && p.CodeEnabled && strings.TrimSpace(p.CodeDatasetID) != "" {
				ids = append(ids, strings.TrimSpace(p.CodeDatasetID))
			}
		}
	}

	userID := strings.TrimSpace(in.UserID)
	scopes := make([]AuthorizedScope, 0, len(ids)+1)
	seen := make(map[string]bool)
	allCode := true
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
			if in.Explicit || len(in.DatasetIDs) > 0 {
				return ResolveOutput{}, domain.ErrForbidden
			}
			continue
		}
		matchedTargets := targets[id]
		if len(matchedTargets) != 1 {
			return ResolveOutput{}, domain.ErrForbidden
		}
		t := matchedTargets[0]
		if t.protected {
			if in.Explicit || len(in.DatasetIDs) > 0 {
				return ResolveOutput{}, domain.ErrForbidden
			}
			continue
		}
		acl, err := in.Store.EvaluateProjectACL(ctx, t.project.ID, in.Agent.ID)
		if err != nil {
			return ResolveOutput{}, err
		}
		if acl.Access != domain.AccessRead && acl.Access != domain.AccessMaintain {
			if in.Explicit || len(in.DatasetIDs) > 0 {
				return ResolveOutput{}, domain.ErrForbidden
			}
			continue
		}
		seen[id] = true
		kind := ScopeKindProject
		if t.code {
			kind = ScopeKindCode
		}
		allCode = allCode && t.code
		scopes = append(scopes, AuthorizedScope{
			Scope:     engine.Scope{DatasetID: id, UserID: userID},
			ProjectID: t.project.ID,
			Kind:      kind,
		})
	}

	if in.Explicit && len(scopes) == 0 && !commonRequested {
		return ResolveOutput{}, domain.ErrForbidden
	}

	includeCommon := false
	commonEligible := !in.CodeOnly && !(len(scopes) > 0 && allCode)
	if commonDatasetID != "" && (commonRequested || commonEligible) {
		acl, err := in.Store.EvaluateCommonACL(ctx, in.Agent.ID)
		if err != nil && !errors.Is(err, domain.ErrNotFound) {
			return ResolveOutput{}, err
		}
		commonAllowed := err == nil && (acl.Access == domain.AccessRead || acl.Access == domain.AccessMaintain)
		if commonRequested && !commonAllowed {
			return ResolveOutput{}, domain.ErrForbidden
		}
		if commonEligible && commonAllowed && !seen[commonDatasetID] {
			seen[commonDatasetID] = true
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

	if len(expanded) == 0 {
		outcomes := searchQueries(ctx, opts, []string{opts.Query}, limit)
		return mergeSingleQuery(opts, outcomes[0], limit)
	}
	primary := strings.TrimSpace(opts.Query)
	if primary == "" {
		primary = opts.Query
	}
	queries := append([]string{primary}, expanded...)
	return mergeExpandedQueries(opts, queries, searchQueries(ctx, opts, queries, limit), limit)
}

func searchQueries(ctx context.Context, opts SearchOptions, queries []string, limit int) [][]scopeOutcome {
	// Only attach session context to the first primary scope so we don't fetch it redundantly.
	sessionCtxIdx := -1
	if opts.IncludeSessionContext && strings.TrimSpace(opts.SessionID) != "" {
		for i, sc := range opts.Scopes {
			if sc.Kind != ScopeKindCommon {
				sessionCtxIdx = i
				break
			}
		}
	}

	filters := engine.SearchFilters{
		Kind:       opts.Kind,
		Limit:      limit,
		NodeSets:   opts.NodeSets,
		MultiScope: len(opts.Scopes) > 1,
	}
	outcomes := make([][]scopeOutcome, len(queries))
	sem := make(chan struct{}, maxConcurrentScopeSearches)
	var wg sync.WaitGroup
	for qIdx, query := range queries {
		row := make([]scopeOutcome, len(opts.Scopes))
		outcomes[qIdx] = row
		for scopeIdx, scope := range opts.Scopes {
			wg.Go(func() {
				if err := ctx.Err(); err != nil {
					row[scopeIdx] = scopeOutcome{scope: scope, err: err}
					return
				}
				select {
				case <-ctx.Done():
					row[scopeIdx] = scopeOutcome{scope: scope, err: ctx.Err()}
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
				if err := ctx.Err(); err != nil {
					row[scopeIdx] = scopeOutcome{scope: scope, err: err}
					return
				}
				res, err := opts.Engine.Search(ctx, req)
				if err == nil && ctx.Err() != nil {
					err = ctx.Err()
				}
				if err == nil && !res.OK {
					err = engine.ErrUnavailable
				}
				row[scopeIdx] = scopeOutcome{scope: scope, res: res, err: err}
			})
		}
	}
	wg.Wait()
	return outcomes
}

func mergeSingleQuery(opts SearchOptions, outcomes []scopeOutcome, limit int) (SearchOutput, error) {
	var (
		primaryTotal   int
		primaryFailed  int
		commonFailed   int
		firstPrimaryEr error
		firstCommonEr  error
		scopeErrors    []ScopeError
		authorizedSet  = make(map[string]bool, len(opts.Scopes))
		primaryHits    []engine.SearchHit
		commonHits     []engine.SearchHit
		seenPrimary    = make(map[[2]string]bool)
		seenCommon     = make(map[[2]string]bool)
		graphParts     []scopedGraphPart
	)

	for _, sc := range opts.Scopes {
		authorizedSet[sc.DatasetID] = true
	}

	for _, out := range outcomes {
		isPrimary := out.scope.Kind != ScopeKindCommon
		if isPrimary {
			primaryTotal++
		}
		if out.err != nil {
			if errors.Is(out.err, engine.ErrDatasetNotProvisioned) {
				// New project dataset has not been provisioned yet: treat as healthy 0-hit result.
				continue
			}
			if isPrimary {
				primaryFailed++
				if firstPrimaryEr == nil {
					firstPrimaryEr = out.err
				}
			} else {
				commonFailed++
				if firstCommonEr == nil {
					firstCommonEr = out.err
				}
			}
			scopeErrors = append(scopeErrors, classifyScopeError(out.scope, out.err))
			continue
		}

		hits := out.res.Hits
		if opts.HitFilter != nil {
			hits = opts.HitFilter(hits)
		}
		for _, hit := range hits {
			if hit.DatasetID != out.scope.DatasetID || !authorizedSet[hit.DatasetID] || strings.TrimSpace(hit.DocumentID) == "" {
				continue
			}
			key := [2]string{hit.DatasetID, hit.DocumentID}
			if isPrimary {
				if !seenPrimary[key] {
					seenPrimary[key] = true
					primaryHits = append(primaryHits, hit)
				}
			} else {
				if !seenCommon[key] {
					seenCommon[key] = true
					commonHits = append(commonHits, hit)
				}
			}
		}
		if out.res.GraphContext != nil {
			graphParts = append(graphParts, scopedGraphPart{datasetID: out.scope.DatasetID, gc: out.res.GraphContext})
		}
	}

	// Fail closed when all requested primary scopes failed (never silently degrade to common-only),
	// or when only common was requested and it failed.
	if primaryTotal > 0 && primaryFailed == primaryTotal {
		return SearchOutput{}, firstPrimaryEr
	}
	if primaryTotal == 0 && commonFailed > 0 {
		return SearchOutput{}, firstCommonEr
	}

	slices.SortStableFunc(primaryHits, compareSearchHits)
	slices.SortStableFunc(commonHits, compareSearchHits)

	mergedHits := mergeHitsWithQuota(primaryHits, commonHits, limit)
	mergedGC, degraded := mergeGraphContexts(graphParts, authorizedSet, limit, false, nil, nil)

	return SearchOutput{
		Hits:             mergedHits,
		GraphContext:     mergedGC,
		DegradedToChunks: degraded,
		Partial:          len(scopeErrors) > 0,
		ScopeErrors:      scopeErrors,
	}, nil
}

func mergeExpandedQueries(opts SearchOptions, queries []string, outcomes [][]scopeOutcome, limit int) (SearchOutput, error) {
	var (
		primaryTotal, primaryFailed, commonTotal, commonFailed int
		firstPrimaryEr, firstCommonEr                          error
		output                                                 SearchOutput
		graphParts                                             []scopedGraphPart
	)
	authorized := make(map[string]bool, len(opts.Scopes))
	for _, scope := range opts.Scopes {
		authorized[scope.DatasetID] = true
	}
	seenErrors := make(map[[3]string]bool)
	primary := make(map[[2]string]fusedHit)
	common := make(map[[2]string]fusedHit)
	for qIdx, row := range outcomes {
		var primaryHits, commonHits []engine.SearchHit
		for _, out := range row {
			isPrimary := out.scope.Kind != ScopeKindCommon
			if isPrimary {
				primaryTotal++
			} else {
				commonTotal++
			}
			if errors.Is(out.err, engine.ErrDatasetNotProvisioned) {
				continue
			}
			if out.err != nil {
				if isPrimary {
					primaryFailed++
					if firstPrimaryEr == nil {
						firstPrimaryEr = out.err
					}
				} else {
					commonFailed++
					if firstCommonEr == nil {
						firstCommonEr = out.err
					}
				}
				scopeErr := classifyScopeError(out.scope, out.err)
				key := [3]string{scopeErr.DatasetID, string(scopeErr.ScopeKind), scopeErr.Code}
				if !seenErrors[key] {
					seenErrors[key] = true
					output.ScopeErrors = append(output.ScopeErrors, scopeErr)
				}
				continue
			}
			hits := out.res.Hits
			if opts.HitFilter != nil {
				hits = opts.HitFilter(hits)
			}
			for _, hit := range hits {
				if hit.DatasetID != out.scope.DatasetID || !authorized[hit.DatasetID] || strings.TrimSpace(hit.DocumentID) == "" {
					continue
				}
				if isPrimary {
					primaryHits = append(primaryHits, hit)
				} else {
					commonHits = append(commonHits, hit)
				}
			}
			if out.res.GraphContext != nil {
				graphParts = append(graphParts, scopedGraphPart{datasetID: out.scope.DatasetID, gc: out.res.GraphContext})
			}
		}
		weight := 1.0
		if qIdx > 0 {
			weight = 0.6
		}
		accumulateRRF(primary, primaryHits, weight)
		accumulateRRF(common, commonHits, weight)
	}
	if primaryTotal > 0 && primaryFailed == primaryTotal {
		return SearchOutput{}, firstPrimaryEr
	}
	if primaryTotal == 0 && commonTotal > 0 && commonFailed == commonTotal {
		return SearchOutput{}, firstCommonEr
	}
	output.Hits = mergeHitsWithQuota(rankedFusedHits(primary), rankedFusedHits(common), limit)
	var codeHits []engine.SearchHit
	if opts.Mode == engine.SearchModeCode {
		codeHits = output.Hits
	}
	output.GraphContext, output.DegradedToChunks = mergeGraphContexts(graphParts, authorized, limit, true, codeHits, queries)
	output.Partial = len(output.ScopeErrors) > 0
	return output, nil
}

const rrfRankConstant = 60.0

type fusedHit struct {
	hit              engine.SearchHit
	rrf, bestContrib float64
}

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

func rankedFusedHits(pool map[[2]string]fusedHit) []engine.SearchHit {
	hits := make([]engine.SearchHit, 0, len(pool))
	for _, fused := range pool {
		hit := fused.hit
		hit.Score = 1 / (1 + rrfRankConstant*fused.rrf)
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
	if order := cmp.Compare(a.Score, b.Score); order != 0 {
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
	if len(primaryHits) == 0 {
		n := min(len(commonHits), limit)
		out := make([]engine.SearchHit, n)
		copy(out, commonHits[:n])
		return out
	}
	if len(commonHits) == 0 {
		n := min(len(primaryHits), limit)
		out := make([]engine.SearchHit, n)
		copy(out, primaryHits[:n])
		return out
	}

	var primaryTake, commonTake int
	if limit < 3 {
		primaryTake = min(len(primaryHits), limit)
		commonTake = min(len(commonHits), limit-primaryTake)
	} else {
		commonReserve := min(len(commonHits), max(1, limit/5))
		primaryTake = min(len(primaryHits), limit-commonReserve)
		commonTake = min(len(commonHits), limit-primaryTake)
		if primaryTake+commonTake < limit && primaryTake < len(primaryHits) {
			primaryTake = min(len(primaryHits), limit-commonTake)
		}
	}

	out := make([]engine.SearchHit, 0, primaryTake+commonTake)
	out = append(out, primaryHits[:primaryTake]...)
	out = append(out, commonHits[:commonTake]...)
	return out
}

func mergeGraphContexts(parts []scopedGraphPart, authorized map[string]bool, limit int, mergeEntities bool, codeHits []engine.SearchHit, queries []string) (*engine.GraphSearchContext, bool) {
	if len(parts) == 0 && len(codeHits) == 0 {
		return nil, false
	}
	type codeFactKey struct {
		dataset, file, name string
		line                int
	}
	var (
		entities      []engine.GraphSearchEntity
		facts         []engine.GraphSearchFact
		conflicts     []engine.GraphSearchConflict
		codeFacts     []engine.CodeSearchFact
		guidance      string
		degraded      bool
		seenFacts     = make(map[[2]string]bool)
		seenConflicts = make(map[[2]string]bool)
		seenCodeFacts = make(map[codeFactKey]bool)
	)
	var codeFileRanks map[[2]string]int
	if codeHits != nil {
		codeFileRanks = make(map[[2]string]int, len(codeHits))
		for i, hit := range codeHits {
			key := codeHitFile(hit)
			if _, ranked := codeFileRanks[key]; !ranked && key[1] != "" {
				codeFileRanks[key] = i
			}
		}
	}
	filesWithFacts := make(map[[2]string]bool)
	addCodeFact := func(cf engine.CodeSearchFact) {
		file := [2]string{cf.DatasetID, strings.TrimSpace(cf.File)}
		key := codeFactKey{cf.DatasetID, cf.File, strings.TrimSpace(cf.Name), cf.Line}
		if codeFileRanks != nil {
			key.file = file[1]
			filesWithFacts[file] = true
		}
		if seenCodeFacts[key] {
			return
		}
		seenCodeFacts[key] = true
		cf.Relations = slices.Clone(cf.Relations)
		codeFacts = append(codeFacts, cf)
	}
	var entityIndices map[[3]string]int
	if mergeEntities {
		entityIndices = make(map[[3]string]int)
	}

	for _, part := range parts {
		gc := part.gc
		if gc == nil {
			continue
		}
		if gc.DegradedToChunks {
			degraded = true
		}
		for _, entity := range gc.Entities {
			if entity.DatasetID != part.datasetID || !authorized[entity.DatasetID] {
				continue
			}
			if mergeEntities {
				entities = mergeGraphEntity(entities, entityIndices, entity)
				continue
			}
			cloned := entity
			if len(entity.Edges) > 0 {
				cloned.Edges = append([]engine.GraphSearchEdge(nil), entity.Edges...)
			}
			if len(entity.Conflicts) > 0 {
				seen := make(map[string]bool, len(entity.Conflicts))
				cleaned := make([]string, 0, len(entity.Conflicts))
				for _, c := range entity.Conflicts {
					if trimmed := strings.TrimSpace(c); trimmed != "" && !seen[trimmed] {
						seen[trimmed] = true
						cleaned = append(cleaned, trimmed)
					}
				}
				cloned.Conflicts = cleaned
			}
			entities = append(entities, cloned)
		}
		for _, fact := range gc.Facts {
			text := strings.TrimSpace(fact.Text)
			if fact.DatasetID != part.datasetID || !authorized[fact.DatasetID] || text == "" {
				continue
			}
			key := [2]string{fact.DatasetID, text}
			if !seenFacts[key] {
				seenFacts[key] = true
				facts = append(facts, engine.GraphSearchFact{DatasetID: fact.DatasetID, Text: text})
			}
		}
		for _, raw := range gc.Conflicts {
			text := strings.TrimSpace(raw.Text)
			if raw.DatasetID != part.datasetID || !authorized[raw.DatasetID] || text == "" {
				continue
			}
			key := [2]string{raw.DatasetID, text}
			if !seenConflicts[key] {
				seenConflicts[key] = true
				conflicts = append(conflicts, engine.GraphSearchConflict{DatasetID: raw.DatasetID, Text: text})
			}
		}
		for _, cf := range gc.CodeFacts {
			name := strings.TrimSpace(cf.Name)
			if cf.DatasetID != part.datasetID || !authorized[cf.DatasetID] || name == "" {
				continue
			}
			if codeFileRanks != nil {
				if _, ranked := codeFileRanks[[2]string{cf.DatasetID, strings.TrimSpace(cf.File)}]; !ranked {
					continue
				}
			}
			addCodeFact(cf)
		}
		if guidance == "" {
			if trimmed := strings.TrimSpace(gc.SessionGuidance); trimmed != "" {
				guidance = trimmed
			}
		}
	}

	if codeFileRanks != nil {
		exact, words := codeQueryTerms(queries)
		for _, hit := range codeHits {
			file := codeHitFile(hit)
			if file[1] == "" || filesWithFacts[file] {
				continue
			}
			for _, fact := range codeFactsFromHit(hit, file[1], exact, words) {
				addCodeFact(fact)
			}
		}
		slices.SortStableFunc(codeFacts, func(a, b engine.CodeSearchFact) int {
			return cmp.Compare(codeFileRanks[[2]string{a.DatasetID, strings.TrimSpace(a.File)}],
				codeFileRanks[[2]string{b.DatasetID, strings.TrimSpace(b.File)}])
		})
	}
	if limit > 0 && len(codeFacts) > limit {
		codeFacts = codeFacts[:limit]
	}
	if len(entities) == 0 && len(facts) == 0 && len(conflicts) == 0 && guidance == "" && len(codeFacts) == 0 {
		return nil, degraded
	}
	return &engine.GraphSearchContext{
		Entities:         entities,
		Facts:            facts,
		Conflicts:        conflicts,
		SessionGuidance:  guidance,
		CodeFacts:        codeFacts,
		DegradedToChunks: degraded,
	}, degraded
}

func codeHitFile(hit engine.SearchHit) [2]string {
	path, _ := hit.Metadata["source_path"].(string)
	return [2]string{hit.DatasetID, strings.TrimSpace(path)}
}

func codeIdentifierSeparator(r rune) bool {
	return !unicode.IsLetter(r) && !unicode.IsNumber(r) && r != '_'
}

func codeWords(text string) []string {
	var words []string
	for _, part := range strings.FieldsFunc(text, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) }) {
		runes := []rune(part)
		start := 0
		for i := 1; i < len(runes); i++ {
			// Split camelCase and the last capital in an initialism, as in HTTPServer.
			if unicode.IsUpper(runes[i]) && (!unicode.IsUpper(runes[i-1]) ||
				(i+1 < len(runes) && unicode.IsLower(runes[i+1]))) {
				words = append(words, strings.ToLower(string(runes[start:i])))
				start = i
			}
		}
		words = append(words, strings.ToLower(string(runes[start:])))
	}
	return words
}

func codeQueryTerms(queries []string) (exact, words map[string]bool) {
	exact, words = make(map[string]bool), make(map[string]bool)
	for _, query := range queries {
		tokens := codeWords(query)
		exact[strings.Join(tokens, " ")] = true
		for _, token := range tokens {
			words[token] = true
		}
		for _, identifier := range strings.FieldsFunc(query, codeIdentifierSeparator) {
			exact[strings.Join(codeWords(identifier), " ")] = true
			exact[strings.ToLower(identifier)] = true
		}
	}
	return exact, words
}

func codeFactsFromHit(hit engine.SearchHit, path string, exactTerms, words map[string]bool) []engine.CodeSearchFact {
	if raw := hit.Metadata["kind"]; raw != nil {
		kind, ok := raw.(string)
		if !ok || (kind != "" && kind != "code") {
			return nil
		}
	}
	var exact, matched, fallback []engine.CodeSearchFact
	addSymbol := func(symbol map[string]any) {
		name, _ := symbol["name"].(string)
		name = strings.TrimSpace(name)
		line := codeSymbolLine(symbol["line"])
		if name == "" || line == 0 {
			return
		}
		kind, _ := symbol["kind"].(string)
		fact := engine.CodeSearchFact{DatasetID: hit.DatasetID, Name: name, Kind: kind, File: path, Line: line}
		tokens := codeWords(name)
		switch {
		case exactTerms[strings.ToLower(name)] || (len(tokens) > 0 && exactTerms[strings.Join(tokens, " ")]):
			exact = append(exact, fact)
		case slices.ContainsFunc(tokens, func(token string) bool { return words[token] }):
			matched = append(matched, fact)
		default:
			fallback = append(fallback, fact)
		}
	}
	switch symbols := hit.Metadata["symbols"].(type) {
	case []any:
		for _, raw := range symbols {
			if symbol, ok := raw.(map[string]any); ok {
				addSymbol(symbol)
			}
		}
	case []map[string]any:
		for _, symbol := range symbols {
			addSymbol(symbol)
		}
	}
	if len(exact)+len(matched) > 0 {
		return append(exact, matched...)
	}
	return fallback
}

func codeSymbolLine(value any) int {
	var line int64
	switch number := value.(type) {
	case int:
		return max(0, number)
	case int64:
		line = number
	case float64:
		if number > 0 && number < 1<<63 && number == math.Trunc(number) {
			line = int64(number)
		}
	case json.Number:
		var err error
		line, err = number.Int64()
		if err != nil {
			return 0
		}
	}
	if line <= 0 || int64(int(line)) != line {
		return 0
	}
	return int(line)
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
	for _, conflict := range entity.Conflicts {
		if conflict = strings.TrimSpace(conflict); conflict != "" && !slices.Contains(merged.Conflicts, conflict) {
			merged.Conflicts = append(merged.Conflicts, conflict)
		}
	}
	return entities
}

func classifyScopeError(scope AuthorizedScope, err error) ScopeError {
	code := "engine_error"
	message := "scope search failed"
	var ee *engine.EngineError
	if errors.As(err, &ee) && ee.Code != "" {
		code = ee.Code
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		if code == "engine_error" {
			code = "engine_timeout"
		}
		message = "scope search timed out"
	case errors.Is(err, engine.ErrUnauthorized), errors.Is(err, engine.ErrForbidden):
		if code == "engine_error" {
			code = "forbidden"
		}
		message = "scope access denied"
	case errors.Is(err, engine.ErrUnavailable):
		if code == "engine_error" {
			code = "engine_unavailable"
		}
		message = "engine unavailable for scope"
	case errors.Is(err, engine.ErrNotFound):
		if code == "engine_error" {
			code = "not_found"
		}
		message = "scope dataset not found"
	}
	return ScopeError{
		DatasetID: scope.DatasetID,
		ScopeKind: scope.Kind,
		Code:      code,
		Message:   message,
	}
}
