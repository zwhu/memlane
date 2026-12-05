package native

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/zwhu/memlane/core/engine"
)

const sessionWorkVersion = 2
const sessionCheckpointTimeout = 5 * time.Second

type sessionRawVersion struct {
	ID      string `json:"id"`
	Version string `json:"version"`
}

func rawVersion(row RawEntryRow) sessionRawVersion {
	return sessionRawVersion{
		ID: row.ID,
		Version: contentHash(jsonList([]any{
			row.SessionID, row.UserID, row.AgentID, row.Kind, row.ContentHash, row.Payload, row.ContextDate, row.CreatedAt,
		})),
	}
}

type sessionWorkGroup struct {
	Session       string                        `json:"session"`
	Window        BudgetWindow                  `json:"window"`
	QAIDs         map[string]string             `json:"qa_ids,omitempty"`
	Outcome       DistillState                  `json:"outcome,omitempty"`
	Similar       string                        `json:"similar,omitempty"`
	Result        *distillOutput                `json:"result,omitempty"`
	Failures      int                           `json:"failures,omitempty"`
	AutomaticUsed bool                          `json:"automatic_used,omitempty"`
	ManualRetry   string                        `json:"manual_retry,omitempty"`
	LastOutcome   string                        `json:"last_outcome,omitempty"`
	SplitLessons  []lessonOutput                `json:"split_lessons,omitempty"`
	LastFailure   string                        `json:"last_failure,omitempty"`
	Diagnostics   []engine.ExtractionDiagnostic `json:"diagnostics,omitempty"`
	FailureDetail *engine.ExtractionDiagnostic  `json:"failure_detail,omitempty"`
}

type sessionWork struct {
	key, version, glossary string
	raw                    []sessionRawVersion
	references             []string
	groups                 []sessionWorkGroup
}

func sessionWorkKey(req engine.ExtractRequest) string {
	if req.SessionWorkID == "" || len(req.ExpectedEntryIDs) == 0 {
		return ""
	}
	return contentHash(jsonList([]any{req.SessionWorkID, req.Scope, extractionDigest(req)}))
}

func sessionInputVersion(req engine.ExtractRequest, model modelSnapshot, claimed []RawEntryRow) string {
	versions := make([]sessionRawVersion, 0, len(claimed))
	for _, row := range sortedEntries(claimed) {
		versions = append(versions, rawVersion(row))
	}
	return contentHash(jsonList([]any{
		sessionWorkVersion, req.Scope, model.ModelDigest, model.OutputLanguage,
		getPrompt("coding_distill_and_graph"), CodingDistillAndGraphSchema, CodingDistillOnlySchema, sessionGraphSchema, versions,
	}))
}

func (e *Engine) loadSessionWork(ctx context.Context, req engine.ExtractRequest, model modelSnapshot, claimed, qa []RawEntryRow) (work sessionWork, err error) {
	work.key = sessionWorkKey(req)
	work.version = sessionInputVersion(req, model, claimed)
	if work.key != "" {
		err := e.readSessionWork(ctx, req.Scope, &work)
		if err == nil {
			return work, nil
		}
		if !isMissing(err) && !errors.Is(err, engine.ErrNotFound) && !errors.Is(err, engine.ErrConflict) {
			return work, err
		}
	}
	work = sessionWork{key: work.key, version: work.version}
	if err = e.planSessionWork(ctx, req, claimed, qa, &work); err != nil || work.key == "" {
		return work, err
	}
	if err = e.reusePreviousSessionGroups(ctx, req, model, &work); err != nil {
		return work, err
	}
	err = e.store.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if err := verifySessionRawVersions(ctx, tx, req.Scope, work.raw); err != nil {
			return err
		}
		if err := verifySessionReferences(ctx, tx, req.Scope.DatasetID, work.references); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO session_extract_work(work_key,dataset_id,input_version,raw_versions_json,references_json,glossary,groups_json)
			VALUES(?,?,?,?,?,?,?) ON CONFLICT(work_key) DO UPDATE SET input_version=excluded.input_version,
			raw_versions_json=excluded.raw_versions_json,references_json=excluded.references_json,glossary=excluded.glossary,groups_json=excluded.groups_json`,
			work.key, req.Scope.DatasetID, work.version, jsonList(work.raw), jsonList(work.references), work.glossary, jsonList(work.groups))
		return err
	})
	return work, err
}

func (e *Engine) readSessionWork(ctx context.Context, scope engine.Scope, work *sessionWork) error {
	return e.store.WithReadTx(ctx, func(tx *sql.Tx) error {
		var version, raw, references, groups string
		err := tx.QueryRowContext(ctx, `SELECT input_version,raw_versions_json,references_json,glossary,groups_json
				FROM session_extract_work WHERE work_key=? AND dataset_id=?`,
			work.key, scope.DatasetID).Scan(&version, &raw, &references, &work.glossary, &groups)
		if err != nil {
			return err
		}
		if version != work.version {
			return engine.ErrConflict
		}
		if err := errors.Join(json.Unmarshal([]byte(raw), &work.raw), json.Unmarshal([]byte(references), &work.references),
			json.Unmarshal([]byte(groups), &work.groups)); err != nil {
			return err
		}
		if err := verifySessionRawVersions(ctx, tx, scope, work.raw); err != nil {
			return err
		}
		return verifySessionReferences(ctx, tx, scope.DatasetID, work.references)
	})
}

// A detached trace changes the journal key. Carry over only groups whose
// source window and model inputs still match the newly authorized plan.
func (e *Engine) reusePreviousSessionGroups(ctx context.Context, req engine.ExtractRequest, model modelSnapshot, work *sessionWork) error {
	if req.PreviousSessionAttemptID == "" {
		return nil
	}
	var members, key string
	err := e.store.Reader().QueryRowContext(ctx, `SELECT claimed_ids_json,session_work_key FROM extract_attempts
		WHERE attempt_id=? AND dataset_id=? AND mode='sessions' AND phase='failed'`,
		req.PreviousSessionAttemptID, req.Scope.DatasetID).Scan(&members, &key)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	prior := req
	prior.ExpectedEntryIDs = nil
	if err := json.Unmarshal([]byte(members), &prior.ExpectedEntryIDs); err != nil {
		return err
	}
	if key == "" || key == work.key || sessionWorkKey(prior) != key {
		return nil
	}
	for _, id := range req.ExpectedEntryIDs {
		if !slices.Contains(prior.ExpectedEntryIDs, id) {
			return nil
		}
	}
	claimed, _, err := e.readSessionEntries(ctx, prior)
	if errors.Is(err, engine.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	previous := sessionWork{key: key, version: sessionInputVersion(prior, model, claimed)}
	err = e.readSessionWork(ctx, req.Scope, &previous)
	if isMissing(err) || errors.Is(err, engine.ErrNotFound) || errors.Is(err, engine.ErrConflict) {
		return nil
	}
	if err != nil {
		return err
	}
	if work.glossary != previous.glossary || !slices.Equal(work.references, previous.references) {
		return nil
	}
	for i, group := range work.groups {
		for _, saved := range previous.groups {
			if (saved.Result != nil || saved.SplitLessons != nil) && group.Session == saved.Session &&
				group.Similar == saved.Similar && maps.Equal(group.QAIDs, saved.QAIDs) &&
				jsonList(group.Window) == jsonList(saved.Window) {
				saved.Window = group.Window
				work.groups[i] = saved
				break
			}
		}
	}
	return nil
}

func verifySessionReferences(ctx context.Context, tx *sql.Tx, datasetID string, ids []string) error {
	for _, reference := range ids {
		kind, id, _ := strings.Cut(reference, ":")
		var query string
		switch kind {
		case "document":
			query = "SELECT EXISTS(SELECT 1 FROM documents WHERE dataset_id=? AND id=? AND lifecycle_state='active')"
		case "entity":
			query = "SELECT EXISTS(SELECT 1 FROM entities WHERE dataset_id=? AND id=?)"
		default:
			return engine.ErrConflict
		}
		var present bool
		if err := tx.QueryRowContext(ctx, query, datasetID, id).Scan(&present); err != nil {
			return err
		}
		if !present {
			return engine.ErrNotFound
		}
	}
	return nil
}

func verifySessionRawVersions(ctx context.Context, tx *sql.Tx, scope engine.Scope, versions []sessionRawVersion) error {
	expected := make(map[string]string, len(versions))
	for _, entry := range versions {
		expected[entry.ID] = entry.Version
	}
	rows, err := tx.QueryContext(ctx, `SELECT id,dataset_id,session_id,user_id,agent_id,kind,content_hash,payload_json,context_date,distill_state,created_at
		FROM raw_entries WHERE dataset_id=? AND (?='' OR user_id=?) AND id IN (SELECT json_extract(value,'$.id') FROM json_each(?))`,
		scope.DatasetID, scope.UserID, scope.UserID, jsonList(versions))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		row, err := scanRawEntry(rows)
		if err != nil {
			return err
		}
		if rawVersion(row).Version != expected[row.ID] {
			return engine.ErrConflict
		}
		delete(expected, row.ID)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(expected) != 0 {
		return engine.ErrNotFound
	}
	return nil
}

func authorizeExtractWork(ctx context.Context, req engine.ExtractRequest) error {
	if req.AuthorizeWork != nil {
		return req.AuthorizeWork(ctx)
	}
	if req.AuthorizeSessionWork != nil {
		return req.AuthorizeSessionWork(ctx)
	}
	return nil
}

func authorizeExtractResult(ctx context.Context, req engine.ExtractRequest) error {
	if req.AuthorizeResult != nil {
		return req.AuthorizeResult(ctx)
	}
	if req.AuthorizeSessionResult != nil {
		return req.AuthorizeSessionResult(ctx)
	}
	return authorizeExtractWork(ctx, req)
}

func (e *Engine) persistSessionGroup(ctx context.Context, key, version string, index int, group *sessionWorkGroup) error {
	if key == "" {
		return nil
	}
	raw, err := json.Marshal(group)
	if err != nil {
		return err
	}
	// A definite result must survive cancellation as well as a later transport attempt.
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), sessionCheckpointTimeout)
	defer cancel()
	res, err := e.store.Writer().ExecContext(finish, `UPDATE session_extract_work SET groups_json=json_set(groups_json,?,json(?)) WHERE work_key=? AND input_version=?`,
		fmt.Sprintf("$[%d]", index), string(raw), key, version)
	if err != nil {
		return err
	}
	updated, err := res.RowsAffected()
	if err == nil && updated != 1 {
		return engine.ErrNotFound
	}
	return err
}

func (e *Engine) runSessionGroup(ctx context.Context, req engine.ExtractRequest, run structuredRun, work *sessionWork, index int, texts map[string]sourceEntryTexts) (bool, error) {
	group := &work.groups[index]
	var discoveredSplit bool
	verifyResult := func() error {
		verify, cancel := context.WithTimeout(context.WithoutCancel(ctx), sessionCheckpointTimeout)
		defer cancel()
		if err := authorizeExtractResult(verify, req); err != nil {
			return err
		}
		return e.verifySessionJournal(verify, req.Scope.DatasetID, *work)
	}
	persist := func() error {
		return e.persistSessionGroup(ctx, work.key, work.version, index, group)
	}
	for {
		if err := run.beforeCall(ctx); err != nil {
			group.LastOutcome = "unavailable_unissued"
			if sessionWorkInvalidated(err) {
				group.LastOutcome = "auth_lost"
			}
			return discoveredSplit, errors.Join(err, persist())
		}
		previousManual := group.ManualRetry
		previousAutomatic := group.AutomaticUsed
		switch {
		case group.Failures == 0:
		case !group.AutomaticUsed:
			group.AutomaticUsed = true
		case req.SessionRetryID != "" && group.ManualRetry != req.SessionRetryID:
			group.ManualRetry = req.SessionRetryID
		default:
			if group.FailureDetail == nil {
				return discoveredSplit, &schemaError{group.LastFailure}
			}
			return discoveredSplit, &outputDiagnosticError{
				schemaError: &schemaError{group.LastFailure},
				diagnostic:  *group.FailureDetail,
			}
		}
		correction := group.Failures > 0
		var correctionNote string
		if correction {
			correctionNote = sessionCorrectionFeedback(group.LastFailure, group.FailureDetail)
			if err := persist(); err != nil {
				return discoveredSplit, err
			}
		}
		calls := *run.calls
		var lessonsSucceeded, lessonsCheckpointed bool
		onSplitLessons := func(lessons []lessonOutput) error {
			lessonsSucceeded = true
			if err := verifyResult(); err != nil {
				return err
			}
			group.SplitLessons = slices.Clone(lessons)
			if err := persist(); err != nil {
				group.SplitLessons = nil
				return err
			}
			lessonsCheckpointed = work.key != ""
			return nil
		}
		var diagnostics []engine.ExtractionDiagnostic
		result, discovered, err := e.distillWindow(ctx, run, req.Scope.DatasetID, work.glossary, group.Similar, group.Window,
			texts, correctionNote, &diagnostics, group.SplitLessons, onSplitLessons)
		discoveredSplit = discoveredSplit || discovered
		for _, diagnostic := range diagnostics {
			recordExtractionDiagnostic(&group.Diagnostics, diagnostic)
		}
		if err == nil {
			err = verifyResult()
			if err == nil {
				group.Result = &result
				group.LastOutcome = "succeeded"
				group.LastFailure, group.FailureDetail, group.SplitLessons = "", nil, nil
				if err := persist(); err != nil {
					group.Result = nil
					return discoveredSplit, err
				}
				return discoveredSplit, nil
			}
		}
		if sessionGroupErrorPriority(err) > 1 {
			unissued := *run.calls == calls || sessionModelUnavailable(err)
			switch {
			case sessionWorkInvalidated(err):
				group.LastOutcome = "auth_lost"
			case unissued:
				group.LastOutcome = "unavailable_unissued"
			default:
				group.LastOutcome = "transport_uncertain"
			}
			if correction && (knownTransientCompletion(err) || *run.calls == calls || (sessionModelUnavailable(err) && (!lessonsSucceeded || lessonsCheckpointed))) {
				group.AutomaticUsed, group.ManualRetry = previousAutomatic, previousManual
			}
			return discoveredSplit, errors.Join(err, persist())
		}
		group.Failures++
		group.LastOutcome = "definite_failed"
		group.SplitLessons = nil
		group.LastFailure = extractErrorClass(req.Mode, err)
		diagnostic := sessionErrorDiagnostic(err)
		group.FailureDetail = &diagnostic
		recordExtractionDiagnostic(&group.Diagnostics, diagnostic)
		if persistErr := persist(); persistErr != nil {
			return discoveredSplit, persistErr
		}
		if correction {
			return discoveredSplit, err
		}
	}
}

func sessionModelUnavailable(err error) bool {
	switch completionErrorCode(err) {
	case "generation_not_configured", "generation_handoff_in_progress", "bridge_inactive", "bridge_busy",
		"codex_model_unavailable", "codex_process_unavailable", "antigravity_process_unavailable", "pi_process_unavailable":
		return true
	}
	return false
}

func publishExtractWork(ctx context.Context, req engine.ExtractRequest, publish func() error) error {
	if req.GuardPublication != nil {
		return req.GuardPublication(ctx, publish)
	}
	if req.GuardSessionPublication != nil {
		return req.GuardSessionPublication(ctx, publish)
	}
	if err := authorizeExtractResult(ctx, req); err != nil {
		return err
	}
	return publish()
}

func (e *Engine) verifySessionJournal(ctx context.Context, datasetID string, work sessionWork) error {
	if work.key == "" && len(work.references) == 0 {
		return nil
	}
	return e.store.WithReadTx(ctx, func(tx *sql.Tx) error {
		if work.key != "" {
			var present bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM session_extract_work WHERE work_key=? AND input_version=?)`,
				work.key, work.version).Scan(&present); err != nil {
				return err
			}
			if !present {
				return engine.ErrNotFound
			}
		}
		return verifySessionReferences(ctx, tx, datasetID, work.references)
	})
}

func sessionWorkInvalidated(err error) bool {
	return errors.Is(err, engine.ErrUnauthorized) || errors.Is(err, engine.ErrForbidden) ||
		errors.Is(err, engine.ErrConflict) || errors.Is(err, engine.ErrNotFound) || errors.Is(err, ErrEngineClosed)
}

func sessionGroupErrorPriority(err error) int {
	switch {
	case err == nil:
		return 0
	case sessionWorkInvalidated(err), errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded),
		strings.HasSuffix(completionErrorCode(err), "_process_cleanup_unknown"):
		return 3
	case isDefiniteSessionOutputError(err):
		return 1
	default:
		return 2
	}
}

func (e *Engine) distillSessions(ctx context.Context, req engine.ExtractRequest, run structuredRun, out *engine.ExtractResult) (results []sessionOutput, work sessionWork, discoveredSplit bool, failure, err error) {
	if err = authorizeExtractWork(ctx, req); err != nil {
		return
	}
	claimed, qa, err := e.readSessionEntries(ctx, req)
	if err != nil {
		return
	}
	work, err = e.loadSessionWork(ctx, req, run.model, claimed, qa)
	if err != nil {
		return
	}
	run.beforeCall = func(check context.Context) error {
		if err := authorizeExtractWork(check, req); err != nil {
			return err
		}
		return e.verifySessionJournal(check, req.Scope.DatasetID, work)
	}
	texts := buildSourceEntryTexts(claimed)
	stopIssuing := false
	for index := range work.groups {
		group := &work.groups[index]
		if group.Outcome != "" {
			results = append(results, sessionOutput{session: group.Session, window: group.Window, outcome: group.Outcome})
			continue
		}
		if group.Result != nil && !stopIssuing && ctx.Err() == nil {
			if validationErr := e.validateGraph(ctx, req.Scope.DatasetID, group.Result.graphOutput, len(group.Result.Lessons)); validationErr != nil {
				if completionErrorCode(validationErr) != "graph_endpoint_invalid" {
					err = validationErr
					return
				}
				// A graph endpoint may have come from the wider canonical entity
				// store. Recompute this group if that endpoint was pruned.
				detail := sessionErrorDiagnostic(validationErr)
				detail.Code = "group_graph_dependency_changed"
				recordExtractionDiagnostic(&group.Diagnostics, detail)
				group.Result, group.SplitLessons, group.FailureDetail = nil, nil, nil
				group.Failures, group.AutomaticUsed, group.ManualRetry, group.LastFailure, group.LastOutcome = 0, false, "", "", ""
				if err = e.persistSessionGroup(ctx, work.key, work.version, index, group); err != nil {
					return
				}
			}
		}
		if group.Result != nil {
			out.ReusedGroups++
		} else if !stopIssuing && ctx.Err() == nil {
			discovered, groupErr := e.runSessionGroup(ctx, req, run, &work, index, texts)
			discoveredSplit = discoveredSplit || discovered
			priority := sessionGroupErrorPriority(groupErr)
			stopIssuing = priority > 1
			if priority > sessionGroupErrorPriority(failure) {
				failure = groupErr
				detail := sessionErrorDiagnostic(groupErr)
				detail.Group = index + 1
				out.Failure = &detail
			}
		}
		for _, detail := range group.Diagnostics {
			detail = sanitizeExtractionDiagnostic(detail)
			if detail.Code == "" {
				continue
			}
			detail.Group = index + 1
			out.Diagnostics = append(out.Diagnostics, detail)
		}
		if group.Result == nil {
			out.PendingGroups++
			continue
		}
		results = append(results, sessionOutput{session: group.Session, window: group.Window, qaIDs: group.QAIDs, result: *group.Result})
	}
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if failure != nil {
		results = nil
	}
	return
}

func finishSessionWork(ctx context.Context, tx *sql.Tx, req engine.ExtractRequest, work sessionWork) error {
	if err := verifySessionRawVersions(ctx, tx, req.Scope, work.raw); err != nil {
		return err
	}
	if work.key == "" {
		return nil
	}
	res, err := tx.ExecContext(ctx, "DELETE FROM session_extract_work WHERE work_key=? AND input_version=?", work.key, work.version)
	if err != nil {
		return err
	}
	deleted, err := res.RowsAffected()
	if err == nil && deleted != 1 {
		return engine.ErrConflict
	}
	return err
}

func sessionRunJSON(out engine.ExtractResult) string {
	return jsonList(engine.ExtractResult{
		ModelCalls: out.ModelCalls, ReusedGroups: out.ReusedGroups, PendingGroups: out.PendingGroups, Diagnostics: out.Diagnostics, Failure: out.Failure,
	})
}

func (e *Engine) replaySessionWork(ctx context.Context, req engine.ExtractRequest, attemptID, key string) (out engine.ExtractResult, err error) {
	if key == "" {
		return out, nil
	}
	var previous string
	err = e.store.Reader().QueryRowContext(ctx, `SELECT attempt_id FROM extract_attempts
		WHERE dataset_id=? AND session_work_key=? AND phase='committed' ORDER BY rowid LIMIT 1`, req.Scope.DatasetID, key).Scan(&previous)
	if isMissing(err) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	if err := authorizeExtractWork(ctx, req); err != nil {
		return out, err
	}
	out, err = e.replayExtraction(ctx, previous, extractionDigest(req))
	if err != nil || !out.OK || !slices.Equal(sortedStrings(out.CoveredEntryIDs), sortedStrings(req.ExpectedEntryIDs)) {
		return engine.ExtractResult{}, errors.Join(err, engine.ErrConflict)
	}
	out.ModelCalls, out.ReusedGroups, out.PendingGroups = 0, 0, 0
	writeReceipt := func(tx *sql.Tx) error {
		if err := verifySessionReceiptMembers(ctx, tx, req, previous, len(out.CoveredEntryIDs)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO extract_attempt_entries(attempt_id,dataset_id,raw_entry_id,outcome,output_doc_id)
			SELECT ?,dataset_id,raw_entry_id,outcome,output_doc_id FROM extract_attempt_entries WHERE attempt_id=?`,
			attemptID, previous); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE extract_attempts SET phase='committed',model_digest=?,pipeline_run_id=?,covered_entry_ids_json=?,
			touched_doc_ids_json=?,session_run_json=?,finished_at=? WHERE attempt_id=?`,
			out.ModelDigest, out.PipelineRunID, jsonList(out.CoveredEntryIDs), jsonList(out.TouchedDocIDs), sessionRunJSON(out), nowText(), attemptID)
		return err
	}
	if err := publishExtractWork(ctx, req, func() error { return e.store.WithWriteTx(ctx, writeReceipt) }); err != nil {
		return engine.ExtractResult{}, err
	}
	return out, nil
}

func sortedStrings(values []string) []string {
	sorted := slices.Clone(values)
	slices.Sort(sorted)
	return slices.Compact(sorted)
}

func (e *Engine) verifySessionReceiptMembers(ctx context.Context, req engine.ExtractRequest, attempt string, count int) error {
	return e.store.WithReadTx(ctx, func(tx *sql.Tx) error {
		return verifySessionReceiptMembers(ctx, tx, req, attempt, count)
	})
}

func verifySessionReceiptMembers(ctx context.Context, tx *sql.Tx, req engine.ExtractRequest, attempt string, count int) error {
	var members int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM extract_attempt_entries ee
		JOIN raw_entries r ON (r.dataset_id,r.id)=(ee.dataset_id,ee.raw_entry_id)
		WHERE ee.attempt_id=? AND r.dataset_id=? AND (?='' OR r.user_id=?)
		AND r.id IN (SELECT value FROM json_each(?))
		AND (? OR r.session_id IN (SELECT value FROM json_each(?)))`,
		attempt, req.Scope.DatasetID, req.Scope.UserID, req.Scope.UserID, jsonList(req.ExpectedEntryIDs),
		len(req.SessionIDs) == 0, jsonList(req.SessionIDs)).Scan(&members); err != nil {
		return err
	}
	if members != count {
		return engine.ErrNotFound
	}
	return nil
}

// CanResumeInterruptedSessionExtraction proves that this exact pinned attempt
// stopped at a process restart before the atomic publication transaction.
func (e *Engine) CanResumeInterruptedSessionExtraction(ctx context.Context, req engine.ExtractRequest) (bool, error) {
	key := sessionWorkKey(req)
	if req.Mode != engine.ExtractModeSessions || key == "" || req.AttemptID == "" {
		return false, nil
	}
	end, err := e.begin()
	if err != nil {
		return false, err
	}
	defer end()
	var proven bool
	err = e.store.WithReadTx(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM extract_attempts a WHERE
			a.attempt_id=? AND a.dataset_id=? AND a.mode='sessions' AND a.phase='failed'
			AND a.error_class='interrupted_by_restart' AND a.session_work_key=? AND a.input_digest=?
			AND NOT EXISTS(SELECT 1 FROM extract_attempt_entries ee WHERE ee.attempt_id=a.attempt_id)
			AND NOT EXISTS(SELECT 1 FROM extract_attempts current WHERE current.dataset_id=a.dataset_id
				AND current.session_work_key=a.session_work_key AND current.phase='committed'))`,
			req.AttemptID, req.Scope.DatasetID, key, extractionDigest(req)).Scan(&proven)
		if err != nil || !proven {
			return err
		}
		var present int
		ids := sortedStrings(req.ExpectedEntryIDs)
		err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM raw_entries WHERE dataset_id=? AND (?='' OR user_id=?)
			AND (? OR session_id IN (SELECT value FROM json_each(?)))
			AND id IN (SELECT value FROM json_each(?))`, req.Scope.DatasetID, req.Scope.UserID, req.Scope.UserID,
			len(req.SessionIDs) == 0, jsonList(req.SessionIDs), jsonList(ids)).Scan(&present)
		proven = present == len(ids)
		return err
	})
	return proven, err
}
