// SPDX-License-Identifier: Apache-2.0
// Adapted from Cognee ec6f40859e5f2df9e7862dde27d580ac3268ed43,
// review_conflicts.py. See prompts/NOTICE.

package native

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/zwhu/memlane/core/engine"
)

var _ ConflictReviewer = (*Engine)(nil)

type conflictFact struct {
	id, src, dst, rel, text, date string
}
type conflictSubject struct {
	id, name, kind string
	facts          []conflictFact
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
	calls := 0
	return e.reviewDatasetConflicts(ctx, ds, structuredRun{engine: e, model: model, calls: &calls})
}

func (e *Engine) conflictSnapshot(ctx context.Context, ds string) (s reviewSnapshot, err error) {
	err = e.store.WithReadTx(ctx, func(tx *sql.Tx) error {
		if err := requireDataset(ctx, tx, ds); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, "SELECT coalesce(max(seq),0) FROM edges WHERE dataset_id=?", ds).Scan(&s.start); err != nil {
			return err
		}
		failed := "[]"
		err := tx.QueryRowContext(ctx, `SELECT last_reviewed_seq,dirty,failed_entity_ids_json,updated_at FROM conflict_watermarks WHERE dataset_id=?`, ds).Scan(&s.last, &s.dirty, &failed, &s.updated)
		if err != nil && !isMissing(err) {
			return err
		}
		if isMissing(err) {
			failed = "[]"
		}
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
			rows, err := tx.QueryContext(ctx, `SELECT g.id,s.name,d.name,g.rel,g.fact_text,g.source_date
   FROM edges g JOIN entities s ON s.dataset_id=g.dataset_id AND s.id=g.src_id
   JOIN entities d ON d.dataset_id=g.dataset_id AND d.id=g.dst_id
   WHERE g.dataset_id=? AND g.superseded_by IS NULL AND (g.src_id=? OR g.dst_id=?) ORDER BY g.seq DESC`, ds, subject.id, subject.id)
			if err != nil {
				return err
			}
			subject.facts, err = collectRows(rows, func(rows *sql.Rows) (f conflictFact, err error) {
				err = rows.Scan(&f.id, &f.src, &f.dst, &f.rel, &f.text, &f.date)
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

func conflictBatches(subjects []conflictSubject) [][]conflictSubject {
	var batches [][]conflictSubject
	var batch []conflictSubject
	count := 0
	for _, subject := range subjects {
		for start := 0; start < len(subject.facts) || start == 0; {
			end := min(start+maxReviewEdges, len(subject.facts))
			if len(batch) == maxReviewSubjects || count+end-start > maxReviewEdges {
				batches = append(batches, batch)
				batch, count = nil, 0
			}
			piece := subject
			piece.facts = subject.facts[start:end]
			batch = append(batch, piece)
			count += end - start
			if end == len(subject.facts) {
				break
			}
			start = end
		}
	}
	if len(batch) > 0 {
		batches = append(batches, batch)
	}
	return batches
}

func (e *Engine) reviewDatasetConflicts(ctx context.Context, ds string, run structuredRun) error {
	snapshot, err := e.conflictSnapshot(ctx, ds)
	if err != nil {
		return err
	}
	if len(snapshot.subjects) == 0 && !snapshot.dirty {
		return nil
	}
	failed := map[string]bool{}
	var proposals []edgeSupersession
	var callErr error
	successes := 0
	for _, batch := range conflictBatches(snapshot.subjects) {
		var input strings.Builder
		for _, subject := range batch {
			fmt.Fprintf(&input, "Subject [e:%s] %s (%s)\n", subject.id, subject.name, subject.kind)
			for _, fact := range subject.facts {
				fmt.Fprintf(&input, "[%s] (%s) %s --%s--> %s | %s\n", fact.id, fact.date, fact.src, fact.rel, fact.dst, clipped(fact.text, 600))
			}
		}
		var response conflictReview
		err := run.call(ctx, getPrompt("conflict_review"), input.String(), "ConflictReview", ConflictReviewSchema, &response)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			callErr = err
		} else {
			successes++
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
		anchor = snapshot.last
		next = next[:maxFailedSubjects]
	}
	err = e.store.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if err := applySupersessions(ctx, tx, ds, proposals); err != nil {
			return err
		}
		lastError, retry := "", ""
		if len(next) > 0 {
			lastError, retry = "conflict_review_incomplete", time.Now().UTC().Add(time.Minute).Format(timestampLayout)
			if callErr != nil {
				lastError = extractErrorClass(callErr)
			}
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO conflict_watermarks(dataset_id,last_reviewed_seq,dirty,failed_entity_ids_json,last_error,next_retry_at,updated_at)
  VALUES(?,?,?,?,?,?,?) ON CONFLICT(dataset_id) DO UPDATE SET last_reviewed_seq=excluded.last_reviewed_seq,
  dirty=excluded.dirty OR (conflict_watermarks.dirty AND conflict_watermarks.updated_at<>?),
  failed_entity_ids_json=excluded.failed_entity_ids_json,last_error=excluded.last_error,next_retry_at=excluded.next_retry_at,updated_at=excluded.updated_at`,
			ds, anchor, len(next) > 0, jsonList(next), lastError, retry, nowText(), snapshot.updated)
		return err
	})
	if err != nil {
		return err
	}
	if successes == 0 {
		return callErr
	}
	return nil
}

// A supersession must be grounded in the facts of one reviewed subject.
func groundedSupersessions(batch []conflictSubject, response conflictReview) []edgeSupersession {
	var grounded []edgeSupersession
	for _, subject := range batch {
		if !slices.Contains(response.Reviewed, subject.id) {
			continue
		}
		shown := make(map[string]bool, len(subject.facts))
		for _, fact := range subject.facts {
			shown[fact.id] = true
		}
		for _, proposal := range response.Supersessions {
			if shown[proposal.Old] && shown[proposal.New] {
				grounded = append(grounded, proposal)
			}
		}
	}
	return grounded
}

// Validate against the pre-update graph, then inspect the complete proposed
// chain before mutating any edge. A node may be both a successor and a source.
func applySupersessions(ctx context.Context, tx *sql.Tx, ds string, proposals []edgeSupersession) error {
	pending := map[string]string{}
	lookup := func(id string) (sql.NullString, error) {
		var next sql.NullString
		err := tx.QueryRowContext(ctx, "SELECT superseded_by FROM edges WHERE dataset_id=? AND id=?", ds, id).Scan(&next)
		return next, err
	}
	for _, p := range proposals {
		if p.Old == p.New || p.Confidence < 0.6 || pending[p.Old] != "" {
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
		pending[p.Old] = p.New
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
	for old, next := range pending {
		if cyclic[old] {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE edges SET superseded_by=?,superseded_at=? WHERE dataset_id=? AND id=? AND superseded_by IS NULL`, next, nowText(), ds, old); err != nil {
			return err
		}
	}
	return nil
}
