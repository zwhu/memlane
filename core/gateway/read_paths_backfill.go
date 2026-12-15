package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"slices"
	"strings"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/gateway/tracepolicy"
	"github.com/zwhu/memlane/core/hooks"
)

const traceReadPathsBackfillMigrationID = "app:migration:read_paths_from_traces_v1"

// ensureTraceReadPathsBackfill lazily guarantees H1 backfill has executed at
// least once for this Server (O(1) atomic fast-path after completion).
func (s *Server) ensureTraceReadPathsBackfill(ctx context.Context) {
	if s == nil || s.store == nil || s.traceBackfillDone.Load() {
		return
	}
	if _, err := s.runTraceReadPathsBackfillOnce(ctx); err != nil && !errors.Is(err, context.Canceled) {
		log.Printf("gateway trace read_paths backfill: %s", sanitizeError(err))
	}
}

// runTraceReadPathsBackfillOnce performs a one-time idempotent H1 backfill of
// historical successful direct-read capture_trace rows into their corresponding
// capture_qa.meta_json.read_paths (and QA FTS5 phrase columns) ordered strictly
// by monotonic row_id within each (dataset_id, session_id, agent_id, user_id)
// quadruple. Original capture_trace rows are never modified or deleted.
func (s *Server) runTraceReadPathsBackfillOnce(ctx context.Context) (touchedDatasets []string, err error) {
	if s == nil || s.store == nil {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	s.traceBackfillMu.Lock()
	defer s.traceBackfillMu.Unlock()

	if s.traceBackfillDone.Load() {
		return nil, nil
	}
	if done, checkErr := isTraceReadPathsBackfillDone(ctx, s.store); checkErr != nil {
		return nil, checkErr
	} else if done {
		s.traceBackfillDone.Store(true)
		return nil, nil
	}

	projects, err := s.store.ListProjects(ctx)
	if err != nil {
		return nil, err
	}

	for _, proj := range projects {
		if err := ctx.Err(); err != nil {
			return touchedDatasets, err
		}
		if !isEligibleHistoryProject(proj) {
			continue
		}
		pctx := buildProjectReadPathContext(proj)
		if pctx == nil {
			continue
		}
		touched, projErr := backfillProjectTraceReadPaths(ctx, s.store, proj.DatasetID, pctx)
		if projErr != nil {
			return touchedDatasets, projErr
		}
		if touched {
			touchedDatasets = append(touchedDatasets, proj.DatasetID)
			s.BumpDocReadsGen(proj.DatasetID)
		}
	}

	if err := markTraceReadPathsBackfillDone(ctx, s.store, len(touchedDatasets)); err != nil {
		return touchedDatasets, err
	}
	s.traceBackfillDone.Store(true)
	return touchedDatasets, nil
}

func isTraceReadPathsBackfillDone(ctx context.Context, store *domain.Store) (bool, error) {
	var status string
	err := store.Reader().QueryRowContext(ctx,
		`SELECT status FROM ops_records WHERE id=? AND kind='app_config'`,
		traceReadPathsBackfillMigrationID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return strings.EqualFold(strings.TrimSpace(status), "succeeded"), nil
}

func markTraceReadPathsBackfillDone(ctx context.Context, store *domain.Store, touchedCount int) error {
	now := domain.NowUTCMicro()
	payload, err := json.Marshal(map[string]any{
		"migration":        traceReadPathsBackfillMigrationID,
		"touched_datasets": touchedCount,
		"completed_at":     now,
	})
	if err != nil {
		return err
	}
	return store.WriteTx(ctx, func(tx *sql.Tx) error {
		_, execErr := tx.ExecContext(ctx,
			`INSERT INTO ops_records(id,kind,scope_id,subject_id,ref_id,status,error_code,attempt_count,schema_ver,payload_json,created_at,updated_at)
			 VALUES(?,'app_config','global','',?,'succeeded','',1,1,?,?,?)
			 ON CONFLICT(id) DO UPDATE SET
			   status='succeeded',
			   error_code='',
			   payload_json=excluded.payload_json,
			   updated_at=excluded.updated_at`,
			traceReadPathsBackfillMigrationID, traceReadPathsBackfillMigrationID, string(payload), now, now)
		return execErr
	})
}

type traceBackfillRow struct {
	rowID       int64
	sessionID   string
	agentID     string
	userID      string
	kind        string
	payloadJSON string
}

type qaReadPathMerge struct {
	rowID          int64
	readPaths      []string
	postErrorPaths []string
}

func backfillProjectTraceReadPaths(ctx context.Context, store *domain.Store, datasetID string, pctx *projectReadPathContext) (bool, error) {
	rows, err := store.Reader().QueryContext(ctx,
		`SELECT row_id, session_id, agent_id, user_id, kind, payload_json
		 FROM messages
		 WHERE dataset_id=? AND archive_state='available' AND kind IN ('capture_qa','capture_trace')
		 ORDER BY session_id ASC, agent_id ASC, user_id ASC, row_id ASC`,
		datasetID)
	if err != nil {
		return false, err
	}

	var merges []qaReadPathMerge
	mergeIndexByRowID := make(map[int64]int)
	addMerge := func(rowID int64, paths, postErr []string) {
		if rowID <= 0 || len(paths) == 0 {
			return
		}
		if idx, exists := mergeIndexByRowID[rowID]; exists {
			m := &merges[idx]
			for _, p := range paths {
				if !slices.Contains(m.readPaths, p) {
					m.readPaths = append(m.readPaths, p)
				}
			}
			for _, p := range postErr {
				if !slices.Contains(m.postErrorPaths, p) {
					m.postErrorPaths = append(m.postErrorPaths, p)
				}
			}
			return
		}
		mergeIndexByRowID[rowID] = len(merges)
		merges = append(merges, qaReadPathMerge{
			rowID:          rowID,
			readPaths:      slices.Clone(paths),
			postErrorPaths: slices.Clone(postErr),
		})
	}

	var (
		curQuad        [3]string
		hasQuad        bool
		pendingPaths   []string
		pendingPostErr []string
		seenErrInTurn  bool
		lastQARowID    int64
	)

	flushQuad := func() {
		if len(pendingPaths) > 0 && lastQARowID > 0 {
			addMerge(lastQARowID, pendingPaths, pendingPostErr)
		}
		pendingPaths = nil
		pendingPostErr = nil
		seenErrInTurn = false
		lastQARowID = 0
	}

	for rows.Next() {
		var r traceBackfillRow
		if scanErr := rows.Scan(&r.rowID, &r.sessionID, &r.agentID, &r.userID, &r.kind, &r.payloadJSON); scanErr != nil {
			_ = rows.Close()
			return false, scanErr
		}
		quad := [3]string{r.sessionID, r.agentID, r.userID}
		if !hasQuad {
			curQuad = quad
			hasQuad = true
		} else if quad != curQuad {
			flushQuad()
			curQuad = quad
		}

		switch r.kind {
		case "capture_trace":
			fields, host := unpackTraceBackfillFieldsAndHost(r.payloadJSON)
			if len(fields) == 0 {
				continue
			}
			cmdInfo, uncertainExit := tracepolicy.NormalizeAdmission("", nil, fields, host)
			failed, allowReadExtract := classifyBackfillTraceOutcome(fields, cmdInfo, uncertainExit)
			if failed {
				seenErrInTurn = true
				continue
			}
			if !allowReadExtract {
				continue
			}
			defaultCWD := ""
			if pctx.singleRoot != "" && tracepolicy.IsDirectReadTool(tracepolicy.ToolName(fields)) {
				defaultCWD = pctx.singleRoot
			}
			for _, rel := range tracepolicy.ExtractTraceDirectReadPaths(fields, cmdInfo, defaultCWD, pctx.projector) {
				if slices.Contains(pendingPaths, rel) {
					continue
				}
				pendingPaths = append(pendingPaths, rel)
				if seenErrInTurn {
					pendingPostErr = append(pendingPostErr, rel)
				}
			}
		case "capture_qa":
			lastQARowID = r.rowID
			if len(pendingPaths) > 0 {
				addMerge(r.rowID, pendingPaths, pendingPostErr)
			}
			pendingPaths = nil
			pendingPostErr = nil
			seenErrInTurn = false
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, err
	}
	if err := rows.Close(); err != nil {
		return false, err
	}
	flushQuad()

	if len(merges) == 0 {
		return false, nil
	}

	touched := false
	err = store.WriteTx(ctx, func(tx *sql.Tx) error {
		for _, m := range merges {
			_, changed, mErr := domain.MergeMessageReadPathsTx(ctx, tx, datasetID, m.rowID, m.readPaths, m.postErrorPaths, 0, nil)
			if mErr != nil {
				return mErr
			}
			if changed {
				touched = true
			}
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	return touched, nil
}

func unpackTraceBackfillFieldsAndHost(payloadJSON string) (map[string]any, string) {
	if strings.TrimSpace(payloadJSON) == "" {
		return nil, ""
	}
	var top map[string]any
	if json.Unmarshal([]byte(payloadJSON), &top) != nil || top == nil {
		return nil, ""
	}
	var host string
	if sm, ok := top["source_meta"].(map[string]any); ok {
		if ext, ok := sm["external_metadata"].(map[string]any); ok {
			if ak, ok := ext["agent_kind"].(string); ok && strings.TrimSpace(ak) != "" {
				host = strings.TrimSpace(ak)
			}
		}
	}
	var fields map[string]any
	switch inner := top["content"].(type) {
	case map[string]any:
		fields = inner
	case string:
		var nested map[string]any
		if json.Unmarshal([]byte(inner), &nested) == nil && nested != nil {
			fields = nested
		}
	}
	if fields == nil {
		fields = top
	}
	if host == "" {
		if ak, ok := fields["agent_kind"].(string); ok && strings.TrimSpace(ak) != "" {
			host = strings.TrimSpace(ak)
		}
	}
	return fields, host
}

func classifyBackfillTraceOutcome(fields map[string]any, cmdInfo hooks.TraceCommand, uncertainExit bool) (failed, allowReadExtract bool) {
	if isStoredTraceFailed(fields) {
		return true, false
	}
	if uncertainExit || cmdInfo.Ambiguous {
		return false, false
	}
	status := ""
	if s, ok := fields["status"].(string); ok {
		status = strings.ToLower(strings.TrimSpace(s))
	}
	switch status {
	case "", "ok", "success", "succeeded", "completed":
		return false, true
	default:
		// Explicitly exclude "unknown" and any unrecognized non-success status.
		return false, false
	}
}

func isStoredTraceFailed(fields map[string]any) bool {
	if hooks.TraceControlFailed(fields) {
		return true
	}
	for _, evKey := range []string{"event", "event_name", "hook_event_name"} {
		if ev, ok := fields[evKey].(string); ok && strings.EqualFold(strings.TrimSpace(ev), hooks.PostToolUseFailure) {
			return true
		}
	}
	if hasNonZeroExitCodeMap(fields) {
		return true
	}
	for _, retKey := range []string{"method_return_value", "result", "output", "tool_output"} {
		if nested, ok := fields[retKey].(map[string]any); ok {
			if hooks.TraceControlFailed(nested) || hasNonZeroExitCodeMap(nested) {
				return true
			}
		}
	}
	if status, ok := fields["status"].(string); ok {
		switch strings.ToLower(strings.TrimSpace(status)) {
		case "error", "failed", "declined":
			return true
		}
	}
	if errMsg, ok := fields["error_message"].(string); ok && strings.TrimSpace(errMsg) != "" {
		return true
	}
	return false
}

func hasNonZeroExitCodeMap(m map[string]any) bool {
	for _, key := range []string{"exit_code", "exitCode"} {
		switch v := m[key].(type) {
		case float64:
			if v != 0 {
				return true
			}
		case int:
			if v != 0 {
				return true
			}
		case int32:
			if v != 0 {
				return true
			}
		case int64:
			if v != 0 {
				return true
			}
		case json.Number:
			if n, err := v.Int64(); err == nil && n != 0 {
				return true
			}
		}
	}
	return false
}
