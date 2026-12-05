// SPDX-License-Identifier: Apache-2.0
// Adapted from Cognee ec6f40859e5f2df9e7862dde27d580ac3268ed43,
// review_conflicts.py. See prompts/NOTICE.

package native

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/zwhu/memlane/core/engine"
)

var _ ConflictReviewer = (*Engine)(nil)

type conflictFact struct {
	id, src, dst, rel, text, date string
	seq                           int64
}
type conflictSubject struct {
	id, name, kind string
	facts          []conflictFact
	retried        bool
}
type conflictReview struct {
	Reviewed      []string           `json:"reviewed_entity_ids"`
	Supersessions []edgeSupersession `json:"supersessions"`
}
type edgeSupersession struct {
	Old        string  `json:"old_edge_id"`
	New        string  `json:"new_edge_id"`
	Evidence   string  `json:"evidence"`
	Confidence float64 `json:"confidence"`
}
type reviewSnapshot struct {
	start, last int64
	dirty       bool
	updated     string
	subjects    []conflictSubject
}

func (e *Engine) ReviewDatasetConflicts(ctx context.Context, ds string) error {
	return e.reviewDatasetConflicts(ctx, ds, false)
}

func (e *Engine) reviewDatasetConflicts(ctx context.Context, ds string, background bool) error {
	if strings.TrimSpace(ds) == "" {
		return engine.ErrInvalidArgument
	}
	ctx, model, done, err := e.admitExtraction(ctx, "")
	if err != nil {
		return err
	}
	defer done()
	unlock, err := e.datasetLocks.acquire(ctx, ds)
	if err != nil {
		return err
	}
	defer unlock()
	if background {
		due, err := e.conflictReviewAutoDue(ctx, ds)
		if err != nil || !due {
			return err
		}
	}
	calls := 0
	plan, err := e.planConflictReview(ctx, ds, structuredRun{engine: e, model: model, calls: &calls})
	if err != nil {
		return err
	}
	var nextRetries int
	var exhausted bool
	if err := e.store.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var err error
		nextRetries, exhausted, err = applyConflictReviewTx(ctx, tx, ds, plan)
		return err
	}); err != nil {
		return err
	}
	if plan.write {
		e.setConflictRetryCount(ds, nextRetries)
	}
	if plan.err != nil && !background && !exhausted {
		e.wakeConflictRecovery()
	}
	return plan.err
}

func (e *Engine) conflictReviewAutoDue(ctx context.Context, ds string) (bool, error) {
	var due bool
	err := e.store.Reader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM datasets
 WHERE id=? AND `+pendingAutoConflictReview+` AND conflict_next_retry_at<=?)`, ds, nowText()).Scan(&due)
	return due, err
}

func (e *Engine) conflictSnapshot(ctx context.Context, ds string) (s reviewSnapshot, err error) {
	err = e.store.WithReadTx(ctx, func(tx *sql.Tx) error {
		if err := requireDataset(ctx, tx, ds); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, "SELECT coalesce(max(seq),0) FROM edges WHERE dataset_id=?", ds).Scan(&s.start); err != nil {
			return err
		}
		var failed string
		err := tx.QueryRowContext(ctx, `SELECT conflict_last_reviewed_seq,conflict_dirty,conflict_failed_entity_ids_json,conflict_updated_at FROM datasets WHERE id=?`, ds).Scan(&s.last, &s.dirty, &failed, &s.updated)
		if err != nil {
			return err
		}
		if failed == "" {
			failed = "[]"
		}
		// Failed IDs can outlive their entities or be present with dirty cleared.
		s.dirty = s.dirty || failed != "[]"
		var ids []string
		if err := json.Unmarshal([]byte(failed), &ids); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `WITH changed AS (
   SELECT src_id,dst_id FROM edges WHERE dataset_id=? AND seq>? AND seq<=? AND superseded_by IS NULL
  ) SELECT id,name,entity_type FROM entities WHERE dataset_id=? AND id IN (
   SELECT src_id FROM changed UNION SELECT dst_id FROM changed UNION SELECT value FROM json_each(?)
  ) ORDER BY id`, ds, s.last, s.start, ds, failed)
		if err != nil {
			return err
		}
		s.subjects, err = collectRows(rows, func(rows *sql.Rows) (s conflictSubject, err error) { err = rows.Scan(&s.id, &s.name, &s.kind); return })
		if err != nil {
			return err
		}
		for i := range s.subjects {
			subject := &s.subjects[i]
			subject.retried = slices.Contains(ids, subject.id)
			rows, err := tx.QueryContext(ctx, `SELECT g.id,s.name,d.name,g.rel,g.fact_text,g.source_date,g.seq
   FROM edges g JOIN entities s ON s.dataset_id=g.dataset_id AND s.id=g.src_id
   JOIN entities d ON d.dataset_id=g.dataset_id AND d.id=g.dst_id
   WHERE g.dataset_id=? AND g.seq<=? AND g.superseded_by IS NULL AND (g.src_id=? OR g.dst_id=?) ORDER BY g.seq DESC`, ds, s.start, subject.id, subject.id)
			if err != nil {
				return err
			}
			subject.facts, err = collectRows(rows, func(rows *sql.Rows) (f conflictFact, err error) {
				err = rows.Scan(&f.id, &f.src, &f.dst, &f.rel, &f.text, &f.date, &f.seq)
				return
			})
			if err != nil {
				return err
			}
		}
		return nil
	})
	return s, err
}

const (
	maxReviewSubjects = 10
	maxReviewEdges    = 60
	maxFailedSubjects = 500
)

func conflictWindows(facts []conflictFact, last int64) [][]conflictFact {
	if len(facts) <= maxReviewEdges {
		return [][]conflictFact{facts}
	}
	// The snapshot orders facts newest first.
	split := slices.IndexFunc(facts, func(f conflictFact) bool { return f.seq <= last })
	if split < 0 {
		split = len(facts)
	}
	newEdges, oldEdges := facts[:split], facts[split:]
	var windows [][]conflictFact
	pair := func(a, b []conflictFact) {
		windows = append(windows, append(slices.Clone(a), b...))
	}
	chunks := slices.Collect(slices.Chunk(newEdges, maxReviewEdges/2))
	if len(chunks) == 0 {
		chunks = slices.Collect(slices.Chunk(oldEdges, maxReviewEdges/2))
		oldEdges = nil
	}
	for i, chunk := range chunks {
		for page := range slices.Chunk(oldEdges, maxReviewEdges-len(chunk)) {
			pair(chunk, page)
		}
		for _, other := range chunks[i+1:] {
			pair(chunk, other)
		}
	}
	return windows
}

func conflictBatches(subjects []conflictSubject, last int64) [][]conflictSubject {
	var batches [][]conflictSubject
	var batch []conflictSubject
	count := 0
	for _, subject := range subjects {
		if len(subject.facts) < 2 {
			continue
		}
		anchor := last
		if subject.retried {
			anchor = 0
		}
		for _, facts := range conflictWindows(subject.facts, anchor) {
			repeatedSubject := len(batch) > 0 && batch[len(batch)-1].id == subject.id
			if repeatedSubject || len(batch) == maxReviewSubjects || count+len(facts) > maxReviewEdges {
				batches = append(batches, batch)
				batch, count = nil, 0
			}
			piece := subject
			piece.facts = facts
			batch = append(batch, piece)
			count += len(facts)
		}
	}
	if len(batch) > 0 {
		batches = append(batches, batch)
	}
	return batches
}

type conflictReviewPlan struct {
	priorFailures int
	write         bool
	anchor        int64
	updated       string
	failed        []string
	proposals     []edgeSupersession
	err           error
}

func (e *Engine) planConflictReview(ctx context.Context, ds string, run structuredRun) (conflictReviewPlan, error) {
	snapshot, err := e.conflictSnapshot(ctx, ds)
	if err != nil {
		return conflictReviewPlan{}, err
	}
	if len(snapshot.subjects) == 0 && !snapshot.dirty {
		return conflictReviewPlan{}, nil
	}
	failed := map[string]bool{}
	var proposals []edgeSupersession
	var callErr error

	for _, batch := range conflictBatches(snapshot.subjects, snapshot.last) {
		var input strings.Builder
		for _, subject := range batch {
			fmt.Fprintf(&input, "Subject [%s] %s (%s)\n", subject.id, subject.name, subject.kind)
			for _, fact := range subject.facts {
				fmt.Fprintf(&input, "[%s] (%s) %s --%s--> %s | %s\n", fact.id, fact.date, fact.src, fact.rel, fact.dst, clipped(fact.text, 600))
			}
		}
		var response conflictReview
		err := run.call(ctx, getPrompt("conflict_review"), input.String(), "ConflictReview", ConflictReviewSchema, &response)
		if err != nil {
			if ctx.Err() != nil {
				return conflictReviewPlan{}, ctx.Err()
			}
			if callErr == nil {
				callErr = err
			}
		} else {
			response = normalizeConflictReview(response)
			proposals = append(proposals, groundedSupersessions(batch, response)...)
		}
		for _, subject := range batch {
			if err != nil || !slices.Contains(response.Reviewed, subject.id) {
				failed[subject.id] = true
			}
		}
	}
	next := []string{}
	for _, subject := range snapshot.subjects {
		if failed[subject.id] {
			next = append(next, subject.id)
		}
	}
	anchor := snapshot.start
	if len(next) > maxFailedSubjects {
		// Keep the anchor and all failed IDs so retries with old-only subjects
		// remain discoverable even when the failed set exceeds the threshold.
		anchor = snapshot.last
	}
	if len(next) > 0 && callErr == nil {
		callErr = &schemaError{"conflict_review_incomplete"}
	}
	return conflictReviewPlan{priorFailures: e.conflictRetryCount(ds), write: true, anchor: anchor, updated: snapshot.updated, failed: next, proposals: proposals, err: callErr}, nil
}

func normalizeConflictReview(r conflictReview) conflictReview {
	normalize := func(id string) string {
		return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(id), "e:"))
	}
	reviewed := r.Reviewed[:0]
	seen := make(map[string]bool, len(r.Reviewed))
	for _, id := range r.Reviewed {
		id = normalize(id)
		if id != "" && !seen[id] {
			reviewed = append(reviewed, id)
			seen[id] = true
		}
	}
	r.Reviewed = reviewed
	for i := range r.Supersessions {
		p := &r.Supersessions[i]
		p.Old, p.New = normalize(p.Old), normalize(p.New)
	}
	return r
}

const (
	conflictRetryBaseDelay   = time.Minute
	conflictRetryMaxAttempts = 5 // Retries at 1m, 2m, 4m, 8m, and 16m.
	conflictRetryExhausted   = "exhausted"
	conflictExhaustedPrefix  = "conflict_review_retry_exhausted:"
)

func (e *Engine) conflictRetryCount(ds string) int {
	e.conflictRetryMu.Lock()
	defer e.conflictRetryMu.Unlock()
	return e.conflictRetries[ds]
}

func (e *Engine) setConflictRetryCount(ds string, n int) {
	e.conflictRetryMu.Lock()
	defer e.conflictRetryMu.Unlock()
	if n == 0 {
		delete(e.conflictRetries, ds)
		return
	}
	if e.conflictRetries == nil {
		e.conflictRetries = make(map[string]int)
	}
	e.conflictRetries[ds] = n
}

func persistedConflictFailures(prevErr, prevRetry, prevUpdated string) int {
	if prevErr == "" {
		return 0
	}
	if prevRetry == conflictRetryExhausted {
		return conflictRetryMaxAttempts
	}
	retry, retryErr := time.Parse(timestampLayout, prevRetry)
	updated, updatedErr := time.Parse(timestampLayout, prevUpdated)
	if retryErr != nil || updatedErr != nil || !retry.After(updated) {
		return 0
	}
	delay := retry.Sub(updated)
	count := 0
	for d := conflictRetryBaseDelay; count < conflictRetryMaxAttempts && delay >= d; d *= 2 {
		count++
	}
	return count
}

func applyConflictReviewTx(ctx context.Context, tx *sql.Tx, ds string, plan conflictReviewPlan) (nextRetries int, exhausted bool, err error) {
	if !plan.write {
		return 0, false, nil
	}
	if err := applySupersessions(ctx, tx, ds, plan.proposals); err != nil {
		return 0, false, err
	}
	lastError, retry := "", ""
	now := time.Now().UTC()
	stamp := now.Format(timestampLayout)
	if plan.err != nil {
		var prevErr, prevRetry, prevUpdated string
		err := tx.QueryRowContext(ctx, `SELECT conflict_last_error,conflict_next_retry_at,conflict_updated_at FROM datasets WHERE id=?`, ds).Scan(&prevErr, &prevRetry, &prevUpdated)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, false, err
		}
		nextRetries = 1
		if prevErr != "" {
			nextRetries += max(persistedConflictFailures(prevErr, prevRetry, prevUpdated), plan.priorFailures)
		}
		lastError = extractErrorClass(engine.ExtractModeConflictReview, plan.err)
		exhausted = nextRetries > conflictRetryMaxAttempts
		if exhausted {
			retry = conflictRetryExhausted
			if !strings.HasPrefix(lastError, conflictExhaustedPrefix) {
				lastError = conflictExhaustedPrefix + lastError
			}
		} else {
			delay := conflictRetryBaseDelay << (nextRetries - 1)
			retry = now.Add(delay).Format(timestampLayout)
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE datasets SET
  conflict_last_reviewed_seq=?, conflict_dirty=? OR (conflict_dirty=1 AND conflict_updated_at<>?),
  conflict_failed_entity_ids_json=?, conflict_last_error=?, conflict_next_retry_at=?, conflict_updated_at=?
 WHERE id=?`, plan.anchor, len(plan.failed) > 0, plan.updated, jsonList(plan.failed), lastError, retry, stamp, ds)
	return nextRetries, exhausted, err
}

const pendingConflictReview = "(conflict_dirty=1 OR (conflict_failed_entity_ids_json<>'' AND conflict_failed_entity_ids_json<>'[]'))"

const pendingAutoConflictReview = pendingConflictReview + " AND conflict_next_retry_at<>'" + conflictRetryExhausted + "'"

func (e *Engine) wakeConflictRecovery() {
	select {
	case e.conflictWake <- struct{}{}:
	default:
	}
}

// A single worker uses the persisted watermark rows as its queue. A fresh
// query after each review picks up any newly persisted retry deadline.
func (e *Engine) recoverConflictReviews() {
	for e.bgCtx.Err() == nil {
		e.modelMu.Lock()
		ready := !e.modelClosing && e.model.Mode == "ready" && len(e.model.config) > 0
		e.modelMu.Unlock()
		if !ready {
			if !e.waitForConflictRecovery(0) {
				return
			}
			continue
		}
		var ds, retry string
		err := e.store.Reader().QueryRowContext(e.bgCtx, `SELECT id,conflict_next_retry_at FROM datasets
 WHERE `+pendingAutoConflictReview+` ORDER BY conflict_next_retry_at,id LIMIT 1`).Scan(&ds, &retry)
		if errors.Is(err, sql.ErrNoRows) {
			if !e.waitForConflictRecovery(0) {
				return
			}
			continue
		}
		if err == nil {
			due, _ := time.Parse(timestampLayout, retry)
			if delay := time.Until(due); delay > 0 {
				if !e.waitForConflictRecovery(delay) {
					return
				}
				continue
			}
			err = e.reviewDatasetConflicts(e.bgCtx, ds, true)
			if err == nil {
				continue
			}
		}
		if !e.waitForConflictRecovery(time.Second) {
			return
		}
	}
}

func (e *Engine) waitForConflictRecovery(delay time.Duration) bool {
	var tick <-chan time.Time
	if delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		tick = timer.C
	}
	select {
	case <-e.bgCtx.Done():
		return false
	case <-e.conflictWake:
	case <-tick:
	}
	return true
}

// A supersession must be grounded in the facts of one reviewed subject.
func validSupersessionConfidence(confidence float64) bool {
	return !math.IsNaN(confidence) && !math.IsInf(confidence, 0) && confidence >= 0.6 && confidence <= 1.0
}

func groundedSupersessions(batch []conflictSubject, response conflictReview) []edgeSupersession {
	var grounded []edgeSupersession
	seen := map[[2]string]bool{}
	for _, subject := range batch {
		if !slices.Contains(response.Reviewed, subject.id) {
			continue
		}
		shown := make(map[string]bool, len(subject.facts))
		for _, fact := range subject.facts {
			shown[fact.id] = true
		}
		for _, proposal := range response.Supersessions {
			pair := [2]string{proposal.Old, proposal.New}
			if !shown[proposal.Old] || !shown[proposal.New] || proposal.Old == "" || proposal.New == "" || proposal.Old == proposal.New ||
				strings.TrimSpace(proposal.Evidence) == "" || !validSupersessionConfidence(proposal.Confidence) || seen[pair] {
				continue
			}
			grounded = append(grounded, proposal)
			seen[pair] = true
		}
	}
	return grounded
}

// Validate against the pre-update graph, then inspect the complete proposed
// chain before mutating any edge. A node may be both a successor and a source.
func applySupersessions(ctx context.Context, tx *sql.Tx, ds string, proposals []edgeSupersession) error {
	pending := map[string]string{}
	conflicting := map[string]bool{}
	lookup := func(id string) (sql.NullString, error) {
		var next sql.NullString
		err := tx.QueryRowContext(ctx, "SELECT superseded_by FROM edges WHERE dataset_id=? AND id=?", ds, id).Scan(&next)
		return next, err
	}
	for _, p := range proposals {
		if p.Old == p.New || !validSupersessionConfidence(p.Confidence) || pending[p.Old] == p.New {
			continue
		}
		old, err := lookup(p.Old)
		if isMissing(err) {
			continue
		}
		if err != nil {
			return err
		}
		next, err := lookup(p.New)
		if isMissing(err) {
			continue
		}
		if err != nil {
			return err
		}
		if old.Valid || next.Valid {
			continue
		}
		if prev, exists := pending[p.Old]; exists && prev != p.New {
			conflicting[p.Old] = true
		}
		pending[p.Old] = p.New
	}
	for old := range conflicting {
		delete(pending, old)
	}
	cyclic := map[string]bool{}
	for old := range pending {
		visited := map[string]bool{}
		for id := old; id != ""; {
			if visited[id] {
				cyclic[old] = true
				break
			}
			visited[id] = true
			if next := pending[id]; next != "" {
				id = next
				continue
			}
			next, err := lookup(id)
			if err != nil {
				return err
			}
			id = next.String
		}
	}
	var supersededIDs []string
	for old, next := range pending {
		if cyclic[old] {
			continue
		}
		result, err := tx.ExecContext(ctx, `UPDATE edges SET superseded_by=?,superseded_at=? WHERE dataset_id=? AND id=? AND superseded_by IS NULL`, next, nowText(), ds, old)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if count > 0 {
			supersededIDs = append(supersededIDs, old)
		}
	}
	return revokeGraphLexicalTx(ctx, tx, ds, GraphLexicalTargetEdge, supersededIDs)
}
