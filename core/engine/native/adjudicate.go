package native

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/engine/native/internal/sqliteutil"
)

const (
	adjudicationCandidateLimit    = 5
	adjudicationCandidateMaxRunes = 160
	adjudicationDraftMaxRunes     = 220
)

type adjudicationCandidate struct {
	ID            string `json:"id"`
	LessonType    string `json:"lesson_type"`
	StateKey      string `json:"state_key"`
	EffectiveDate string `json:"effective_date"`
	Title         string `json:"title"`
	Statement     string `json:"statement"`
}

type adjudicationDraftInput struct {
	DraftIndex   int      `json:"draft_index"`
	LessonType   string   `json:"lesson_type"`
	StateKey     string   `json:"state_key"`
	Title        string   `json:"title"`
	Statement    string   `json:"statement"`
	CandidateIDs []string `json:"candidate_ids"`
}

type adjudicationInput struct {
	WindowDate    string                   `json:"window_date"`
	CandidatePool []adjudicationCandidate  `json:"candidate_pool"`
	Drafts        []adjudicationDraftInput `json:"drafts"`
}

type adjudicationDecision struct {
	DraftIndex    int      `json:"draft_index"`
	Action        string   `json:"action"`
	ReuseStateKey string   `json:"reuse_state_key"`
	SupersedeIDs  []string `json:"supersede_ids"`
}

type adjudicationOutput struct {
	Decisions []adjudicationDecision `json:"decisions"`
}

// retrieveAdjudicationCandidates runs per-draft S3t Top-5 retrieval against
// same-dataset active/stale session memories (kind='memory' only, never 'direct'
// or 'common') with zero-hit fallback to Title + Statement.
func (e *Engine) retrieveAdjudicationCandidates(ctx context.Context, ds string, lessons []lessonOutput) ([][]adjudicationCandidate, int, error) {
	if len(lessons) == 0 {
		return nil, 0, nil
	}
	draftHitIDs := make([][]string, len(lessons))
	var allIDs []string
	seenAll := map[string]bool{}
	searchMem := func(query string) ([]engine.SearchHit, error) {
		res, err := e.Search(ctx, engine.SearchRequest{
			Scopes: []engine.Scope{{DatasetID: ds}},
			Query:  query,
			Mode:   engine.SearchModeChunks,
			Limit:  adjudicationCandidateLimit,
			Filters: engine.SearchFilters{
				Kind:                "memory",
				StrictHookRelevance: false,
			},
		})
		if err != nil {
			return nil, err
		}
		return res.Hits, nil
	}
	for i, lesson := range lessons {
		primary := strings.TrimSpace(lesson.Title + " " + strings.Join(lesson.SearchTerms, " "))
		var hits []engine.SearchHit
		var err error
		if primary != "" {
			hits, err = searchMem(primary)
			if err != nil {
				return nil, 0, err
			}
		}
		if len(hits) == 0 {
			fallback := strings.TrimSpace(lesson.Title + " " + lesson.Statement)
			if fallback != "" && fallback != primary {
				hits, err = searchMem(fallback)
				if err != nil {
					return nil, 0, err
				}
			}
		}
		ids := make([]string, 0, len(hits))
		for _, hit := range hits {
			id := strings.TrimSpace(hit.DocumentID)
			if id == "" || slices.Contains(ids, id) {
				continue
			}
			ids = append(ids, id)
			if !seenAll[id] {
				seenAll[id] = true
				allIDs = append(allIDs, id)
			}
		}
		draftHitIDs[i] = ids
	}
	if len(allIDs) == 0 {
		return nil, 0, nil
	}
	rows, err := sqliteutil.Query(ctx, e.store.Reader(), func(row *sql.Rows) (adjudicationCandidate, error) {
		var c adjudicationCandidate
		err := row.Scan(&c.ID, &c.LessonType, &c.StateKey, &c.EffectiveDate, &c.Title, &c.Statement)
		return c, err
	}, `SELECT id,lesson_type,state_key,effective_date,title,content FROM memories
 WHERE dataset_id=? AND kind='memory' AND lifecycle_state IN ('active','stale')
 AND id IN (SELECT value FROM json_each(?))`, ds, jsonList(allIDs))
	if err != nil {
		return nil, 0, err
	}
	byID := make(map[string]adjudicationCandidate, len(rows))
	for _, row := range rows {
		row.Statement = truncateUTF8Runes(row.Statement, adjudicationCandidateMaxRunes)
		byID[row.ID] = row
	}
	perDraft := make([][]adjudicationCandidate, len(lessons))
	total := 0
	for i, ids := range draftHitIDs {
		candidates := make([]adjudicationCandidate, 0, len(ids))
		for _, id := range ids {
			if cand, ok := byID[id]; ok {
				candidates = append(candidates, cand)
			}
		}
		perDraft[i] = candidates
		total += len(candidates)
	}
	return perDraft, total, nil
}

// adjudicateLessons runs post-draft S3t candidate retrieval and lightweight LLM
// adjudication. When no existing candidates match, it returns immediately with
// zero extra model calls. When any draft is dropped, remap maps surviving
// original draft indices to their new positions.
func (e *Engine) adjudicateLessons(ctx context.Context, run structuredRun, ds, windowDate string, lessons []lessonOutput, diagnostics *[]engine.ExtractionDiagnostic) ([]lessonOutput, map[int]int, error) {
	if len(lessons) == 0 {
		return lessons, nil, nil
	}
	perDraft, totalCandidates, err := e.retrieveAdjudicationCandidates(ctx, ds, lessons)
	if err != nil {
		return nil, nil, err
	}
	if totalCandidates == 0 {
		return lessons, nil, nil
	}
	effectiveDate := normalizeISODate(windowDate)
	var pool []adjudicationCandidate
	seenPool := map[string]bool{}
	payload := adjudicationInput{
		WindowDate: effectiveDate,
		Drafts:     make([]adjudicationDraftInput, len(lessons)),
	}
	for i, lesson := range lessons {
		ids := make([]string, 0, len(perDraft[i]))
		for _, cand := range perDraft[i] {
			ids = append(ids, cand.ID)
			if !seenPool[cand.ID] {
				seenPool[cand.ID] = true
				pool = append(pool, cand)
			}
		}
		payload.Drafts[i] = adjudicationDraftInput{
			DraftIndex:   i,
			LessonType:   lesson.Type,
			StateKey:     lesson.StateKey,
			Title:        lesson.Title,
			Statement:    truncateUTF8Runes(lesson.Statement, adjudicationDraftMaxRunes),
			CandidateIDs: ids,
		}
	}
	if pool == nil {
		pool = []adjudicationCandidate{}
	}
	payload.CandidatePool = pool
	rawInput, err := json.Marshal(payload)
	if err != nil {
		return nil, nil, err
	}
	var output adjudicationOutput
	if err := run.call(ctx, getPrompt("lesson_adjudicate"), string(rawInput), "LessonAdjudication", LessonAdjudicationSchema, &output); err != nil {
		if shouldRetrySchemaInvalid(err) {
			recordExtractionDiagnostic(diagnostics, engine.ExtractionDiagnostic{
				Code:  "adjudication_fallback_keep",
				Field: "decisions",
			})
			return lessons, nil, nil
		}
		return nil, nil, err
	}
	type indexedDecision struct {
		dec adjudicationDecision
		pos int
	}
	byDraft := make(map[int]indexedDecision, len(lessons))
	for pos, dec := range output.Decisions {
		if dec.DraftIndex < 0 || dec.DraftIndex >= len(lessons) {
			recordExtractionDiagnostic(diagnostics, engine.ExtractionDiagnostic{
				Code:  "adjudication_index_invalid",
				Field: fmt.Sprintf("decisions[%d].draft_index", pos),
			})
			continue
		}
		if _, exists := byDraft[dec.DraftIndex]; exists {
			recordExtractionDiagnostic(diagnostics, engine.ExtractionDiagnostic{
				Code:  "adjudication_index_invalid",
				Field: fmt.Sprintf("decisions[%d].draft_index", pos),
			})
			continue
		}
		byDraft[dec.DraftIndex] = indexedDecision{dec: dec, pos: pos}
	}
	kept := make([]lessonOutput, 0, len(lessons))
	remap := make(map[int]int, len(lessons))
	for i, lesson := range lessons {
		entry, ok := byDraft[i]
		if !ok {
			remap[i] = len(kept)
			kept = append(kept, lesson)
			continue
		}
		switch entry.dec.Action {
		case "drop_duplicate":
			continue
		case "supersede":
			candByID := make(map[string]adjudicationCandidate, len(perDraft[i]))
			for _, cand := range perDraft[i] {
				candByID[cand.ID] = cand
			}
			var validTargets []string
			allowedKeys := map[string]bool{}
			for j, rawID := range entry.dec.SupersedeIDs {
				targetID := strings.TrimSpace(rawID)
				cand, exists := candByID[targetID]
				if !exists {
					recordExtractionDiagnostic(diagnostics, engine.ExtractionDiagnostic{
						Code:  "adjudication_target_invalid",
						Field: fmt.Sprintf("decisions[%d].supersede_ids[%d]", entry.pos, j),
					})
					continue
				}
				candDate := normalizeISODate(cand.EffectiveDate)
				if effectiveDate != "" && candDate != "" && effectiveDate < candDate {
					recordExtractionDiagnostic(diagnostics, engine.ExtractionDiagnostic{
						Code:  "adjudication_date_inversion",
						Field: fmt.Sprintf("decisions[%d].supersede_ids[%d]", entry.pos, j),
					})
					continue
				}
				if !slices.Contains(validTargets, targetID) {
					validTargets = append(validTargets, targetID)
				}
				if cand.LessonType == lesson.Type {
					if key := strings.ToLower(strings.TrimSpace(cand.StateKey)); key != "" {
						allowedKeys[key] = true
					}
				}
			}
			lesson.SupersedeIDs = validTargets
			if reuseKey := strings.ToLower(strings.TrimSpace(entry.dec.ReuseStateKey)); reuseKey != "" {
				if (lesson.Type == "state" || lesson.Type == "pitfall") && allowedKeys[reuseKey] {
					lesson.StateKey = reuseKey
				} else {
					recordExtractionDiagnostic(diagnostics, engine.ExtractionDiagnostic{
						Code:  "adjudication_state_key_invalid",
						Field: fmt.Sprintf("decisions[%d].reuse_state_key", entry.pos),
					})
				}
			}
			remap[i] = len(kept)
			kept = append(kept, lesson)
		default:
			remap[i] = len(kept)
			kept = append(kept, lesson)
		}
	}
	if len(kept) == len(lessons) {
		return kept, nil, nil
	}
	return kept, remap, nil
}

// remapGraphAfterAdjudication updates edge LessonIndex values and prunes edges
// and orphaned entities belonging to drafts dropped by adjudication without
// emitting spurious graph_edge_invalid diagnostics.
func remapGraphAfterAdjudication(graph *graphOutput, remap map[int]int, lessonCount int) {
	if lessonCount == 0 {
		graph.Entities, graph.Edges = nil, nil
		return
	}
	edges := make([]edgeOutput, 0, len(graph.Edges))
	referenced := make(map[[2]string]bool, len(graph.Edges)*2)
	for _, edge := range graph.Edges {
		newIdx, ok := remap[edge.LessonIndex]
		if !ok {
			continue
		}
		edge.LessonIndex = newIdx
		edges = append(edges, edge)
		referenced[entityKey(edge.SrcName, edge.SrcType)] = true
		referenced[entityKey(edge.DstName, edge.DstType)] = true
	}
	entities := make([]entityOutput, 0, len(graph.Entities))
	for _, entity := range graph.Entities {
		if referenced[entityKey(entity.Name, entity.Type)] {
			entities = append(entities, entity)
		}
	}
	graph.Entities, graph.Edges = entities, edges
}

func applyExplicitSupersedesTx(ctx context.Context, tx *sql.Tx, ds, winnerID, date, stamp string, targets []string) error {
	if len(targets) == 0 {
		return nil
	}
	effectiveDate := normalizeISODate(date)
	for _, targetID := range uniqueStrings(targets) {
		targetID = strings.TrimSpace(targetID)
		if targetID == "" || targetID == winnerID {
			continue
		}
		found, err := sqliteutil.Value[string](ctx, tx, `SELECT id FROM memories
 WHERE dataset_id=? AND id=? AND kind='memory' AND lifecycle_state IN ('active','stale')
 AND (effective_date='' OR (?<>'' AND effective_date<=?))`,
			ds, targetID, effectiveDate, effectiveDate)
		if isMissing(err) {
			continue
		}
		if err != nil {
			return err
		}
		if err := forgetMemoryIndexes(ctx, tx, ds, []string{found}); err != nil {
			return err
		}
		if err := sqliteutil.Exec(ctx, tx,
			"UPDATE memories SET lifecycle_state='superseded',superseded_by_id=?,updated_at=?,sort_ts_desc_key=? WHERE dataset_id=? AND id=?",
			winnerID, stamp, v30SortTSDescKey(stamp), ds, found); err != nil {
			return err
		}
	}
	return nil
}

func truncateUTF8Runes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i]
		}
		count++
	}
	return s
}

func normalizeISODate(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if _, err := time.Parse(time.DateOnly, raw); err != nil {
		return ""
	}
	return raw
}
