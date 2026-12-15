package gateway

import (
	"cmp"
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
	"github.com/zwhu/memlane/kit/agents/history"
)

const (
	traceReadPathsBackfillMigrationID           = "app:migration:read_paths_from_traces_v1"
	localTranscriptReadPathsBackfillMigrationID = "app:migration:read_paths_from_local_transcripts_v1"
)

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

// runLocalTranscriptReadPathsBackfillOnce performs a one-time idempotent
// background backfill for pre-upgrade live sessions (which have 0
// legacy_history watermarks) by reading local 5-host transcripts ONLY for
// sessions already present in the sessions table (status<>'deleted') and
// merging extracted read_paths into existing available capture_qa rows.
// It NEVER imports new sessions or inserts new messages/sessions rows.
func (s *Server) runLocalTranscriptReadPathsBackfillOnce(ctx context.Context) (touchedDatasets []string, err error) {
	if s == nil || s.store == nil {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	s.localTranscriptBackfillMu.Lock()
	defer s.localTranscriptBackfillMu.Unlock()

	if s.localTranscriptBackfillDone.Load() {
		return nil, nil
	}
	if done, checkErr := isLocalTranscriptReadPathsBackfillDone(ctx, s.store); checkErr != nil {
		return nil, checkErr
	} else if done {
		s.localTranscriptBackfillDone.Store(true)
		return nil, nil
	}

	// Fast empty-DB short-circuit (<1ms, zero disk scan).
	var activeSessionCount int
	if err := s.store.Reader().QueryRowContext(ctx,
		`SELECT count(*) FROM sessions WHERE status<>'deleted'`).Scan(&activeSessionCount); err != nil {
		return nil, err
	}
	if activeSessionCount == 0 {
		if err := markLocalTranscriptReadPathsBackfillDone(ctx, s.store, 0); err != nil {
			return nil, err
		}
		s.localTranscriptBackfillDone.Store(true)
		return nil, nil
	}

	projects, err := s.store.ListProjects(ctx)
	if err != nil {
		return nil, err
	}
	projectByDataset := make(map[string]domain.Project, len(projects))
	canonicalByDataset := make(map[string][]string, len(projects))
	for _, proj := range projects {
		if !isEligibleHistoryProject(proj) {
			continue
		}
		canon := domain.CanonicalProjectAliases(proj.Aliases)
		if len(canon) == 0 {
			continue
		}
		projectByDataset[proj.DatasetID] = proj
		canonicalByDataset[proj.DatasetID] = canon
	}
	if len(projectByDataset) == 0 {
		if err := markLocalTranscriptReadPathsBackfillDone(ctx, s.store, 0); err != nil {
			return nil, err
		}
		s.localTranscriptBackfillDone.Store(true)
		return nil, nil
	}

	type existingSessionRef struct {
		datasetID       string
		projectID       string
		sessionID       string
		agentID         string
		userID          string
		parentSessionID string
		rootSessionID   string
	}
	sessionsByID := make(map[string][]existingSessionRef)
	rows, err := s.store.Reader().QueryContext(ctx,
		`SELECT dataset_id, session_id, agent_id, user_id, coalesce(parent_session_id,''), coalesce(root_session_id,'')
		 FROM sessions
		 WHERE status<>'deleted'`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var ds, sid, aid, uid, psid, rsid string
		if scanErr := rows.Scan(&ds, &sid, &aid, &uid, &psid, &rsid); scanErr != nil {
			_ = rows.Close()
			return nil, scanErr
		}
		proj, ok := projectByDataset[ds]
		if !ok {
			continue
		}
		sid = strings.TrimSpace(sid)
		if sid == "" {
			continue
		}
		sessionsByID[sid] = append(sessionsByID[sid], existingSessionRef{
			datasetID:       ds,
			projectID:       proj.ID,
			sessionID:       sid,
			agentID:         aid,
			userID:          uid,
			parentSessionID: strings.TrimSpace(psid),
			rootSessionID:   strings.TrimSpace(rsid),
		})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	if len(sessionsByID) == 0 {
		if err := markLocalTranscriptReadPathsBackfillDone(ctx, s.store, 0); err != nil {
			return nil, err
		}
		s.localTranscriptBackfillDone.Store(true)
		return nil, nil
	}

	sources, err := history.ScanSources(ctx, history.ScanOptions{
		IncludeSubagent: true,
		Discovery:       s.cfg.DiscoveryOptions,
	})
	if err != nil {
		return nil, err
	}

	// Build local source parent/child graph so multi-hop Swarm helper worktree
	// UUIDs (<= 8 hops) belonging to the same dataset are all recognized by
	// ProjectRelativeReadPathForSession without ever leaking across projects.
	srcParentByID := make(map[string]string, len(sources))
	srcChildrenByID := make(map[string][]string, len(sources))
	for _, src := range sources {
		sh := strings.TrimSpace(src.SessionIDHint)
		ph := strings.TrimSpace(src.ParentSessionIDHint)
		if sh != "" && ph != "" && sh != ph {
			if _, exists := srcParentByID[sh]; !exists {
				srcParentByID[sh] = ph
			}
			if !slices.Contains(srcChildrenByID[ph], sh) {
				srcChildrenByID[ph] = append(srcChildrenByID[ph], sh)
			}
		}
	}
	// Also capture DB-level parent/child session links scoped by dataset.
	dbChildrenByDataset := make(map[string]map[string][]string)
	for _, refs := range sessionsByID {
		for _, ref := range refs {
			if ref.parentSessionID != "" && ref.parentSessionID != ref.sessionID {
				byParent := dbChildrenByDataset[ref.datasetID]
				if byParent == nil {
					byParent = make(map[string][]string)
					dbChildrenByDataset[ref.datasetID] = byParent
				}
				if !slices.Contains(byParent[ref.parentSessionID], ref.sessionID) {
					byParent[ref.parentSessionID] = append(byParent[ref.parentSessionID], ref.sessionID)
				}
			}
		}
	}

	touchedSet := make(map[string]string) // datasetID -> projectID
	for _, src := range sources {
		if err := ctx.Err(); err != nil {
			return touchedDatasets, err
		}
		sidHint := strings.TrimSpace(src.SessionIDHint)
		parentHint := strings.TrimSpace(src.ParentSessionIDHint)
		directMatches := sessionsByID[sidHint]
		parentMatches := sessionsByID[parentHint]
		if len(directMatches) == 0 && len(parentMatches) == 0 {
			continue
		}

		// Group matched targets by dataset so we parse once per dataset with that
		// dataset's canonical project aliases + session IDs (supporting deleted
		// Antigravity Swarm worktree paths).
		type datasetTargets struct {
			datasetID string
			projectID string
			direct    []existingSessionRef
			parents   []existingSessionRef
		}
		byDataset := make(map[string]*datasetTargets)
		addTarget := func(ref existingSessionRef, isDirect bool) {
			dt := byDataset[ref.datasetID]
			if dt == nil {
				dt = &datasetTargets{datasetID: ref.datasetID, projectID: ref.projectID}
				byDataset[ref.datasetID] = dt
			}
			if isDirect {
				dt.direct = append(dt.direct, ref)
			} else {
				dt.parents = append(dt.parents, ref)
			}
		}
		for _, ref := range directMatches {
			addTarget(ref, true)
		}
		for _, ref := range parentMatches {
			addTarget(ref, false)
		}

		for _, dt := range byDataset {
			if err := ctx.Err(); err != nil {
				return touchedDatasets, err
			}
			canon := canonicalByDataset[dt.datasetID]
			if len(canon) == 0 {
				continue
			}
			sessionIDs := make([]string, 0, 8+len(dt.direct)+len(dt.parents))
			seenSID := make(map[string]struct{}, 8)
			appendSID := func(id string) {
				id = strings.TrimSpace(id)
				if id == "" {
					return
				}
				if _, dup := seenSID[id]; dup {
					return
				}
				seenSID[id] = struct{}{}
				sessionIDs = append(sessionIDs, id)
			}
			appendSID(sidHint)
			appendSID(parentHint)
			for _, ref := range dt.direct {
				appendSID(ref.sessionID)
				appendSID(ref.parentSessionID)
				appendSID(ref.rootSessionID)
			}
			for _, ref := range dt.parents {
				appendSID(ref.sessionID)
				appendSID(ref.parentSessionID)
				appendSID(ref.rootSessionID)
			}
			// Expand <= 8 hops along SessionIDHint <-> ParentSessionIDHint & same-dataset DB links.
			const maxSessionGraphHops = 8
			frontier := slices.Clone(sessionIDs)
			dbChildren := dbChildrenByDataset[dt.datasetID]
			for hop := 0; hop < maxSessionGraphHops && len(frontier) > 0; hop++ {
				var next []string
				enqueue := func(id string) {
					id = strings.TrimSpace(id)
					if id == "" {
						return
					}
					if _, dup := seenSID[id]; dup {
						return
					}
					// If this ID exists in DB, ensure it belongs to dt.datasetID.
					if refs := sessionsByID[id]; len(refs) > 0 {
						belongs := false
						for _, r := range refs {
							if r.datasetID == dt.datasetID {
								belongs = true
								break
							}
						}
						if !belongs {
							return
						}
					}
					seenSID[id] = struct{}{}
					sessionIDs = append(sessionIDs, id)
					next = append(next, id)
				}
				for _, cur := range frontier {
					if p, ok := srcParentByID[cur]; ok {
						enqueue(p)
					}
					for _, c := range srcChildrenByID[cur] {
						enqueue(c)
					}
					for _, c := range dbChildren[cur] {
						enqueue(c)
					}
					for _, r := range sessionsByID[cur] {
						if r.datasetID == dt.datasetID {
							enqueue(r.parentSessionID)
							enqueue(r.rootSessionID)
						}
					}
				}
				frontier = next
			}

			pctx := buildSessionReadPathContext(canon, sessionIDs...)
			parsed, parseErr := parseAndFilterHistorySource(ctx, src, nil, false, pctx)
			if parseErr != nil {
				continue
			}

			hasAnyPaths := len(parsed.trailingReadPaths) > 0
			if !hasAnyPaths {
				for _, t := range parsed.turns {
					if len(t.ReadPaths) > 0 || len(t.PostErrorReadPaths) > 0 || t.ReadPathsTruncated > 0 {
						hasAnyPaths = true
						break
					}
				}
			}
			if !hasAnyPaths {
				continue
			}

			datasetChanged := false
			subEventAt := cmp.Or(parsed.meta.LastEventAt, parsed.meta.StartedAt, src.StartedAtHint)

			// Case A: Direct session matches -> enrich existing available capture_qa rows.
			anyDirectHasQARows := false
			for _, ref := range dt.direct {
				changed, hasQARows, mergeErr := backfillDirectSessionLocalTranscript(ctx, s.store, dt.datasetID, ref.sessionID, ref.agentID, ref.userID, parsed)
				if mergeErr != nil {
					return touchedDatasets, mergeErr
				}
				if hasQARows {
					anyDirectHasQARows = true
				}
				if changed {
					datasetChanged = true
				}
			}

			// Case B: Subagent with no available capture_qa rows in DB (including 0-QA
			// subagents or active trace-only subagents whose disk transcript has turns)
			// -> bubble all read paths into the same-dataset parent session's time-aligned
			// capture_qa.meta_json.subagent_read_paths.
			if !anyDirectHasQARows {
				parentRefs := slices.Clone(dt.parents)
				if len(parentRefs) == 0 {
					for _, ref := range dt.direct {
						if ref.parentSessionID != "" {
							for _, pref := range sessionsByID[ref.parentSessionID] {
								if pref.datasetID == dt.datasetID {
									parentRefs = append(parentRefs, pref)
								}
							}
						}
					}
				}
				subPaths := collectAllParsedReadPaths(parsed)
				if len(subPaths) > 0 && len(parentRefs) > 0 {
					for _, pref := range parentRefs {
						changed, mergeErr := backfillSubagentToParentQA(ctx, s.store, dt.datasetID, pref.sessionID, pref.agentID, pref.userID, subEventAt, subPaths)
						if mergeErr != nil {
							return touchedDatasets, mergeErr
						}
						if changed {
							datasetChanged = true
						}
					}
				}
			}

			if datasetChanged {
				touchedSet[dt.datasetID] = dt.projectID
			}
		}
	}

	for ds, projID := range touchedSet {
		touchedDatasets = append(touchedDatasets, ds)
		s.BumpDocReadsGen(ds)
		s.PublishEvent("session_updated", projID, ds)
	}
	slices.Sort(touchedDatasets)

	if err := markLocalTranscriptReadPathsBackfillDone(ctx, s.store, len(touchedDatasets)); err != nil {
		return touchedDatasets, err
	}
	s.localTranscriptBackfillDone.Store(true)
	return touchedDatasets, nil
}

func buildSessionReadPathContext(canonicalAliases []string, sessionIDs ...string) *projectReadPathContext {
	if len(canonicalAliases) == 0 {
		return nil
	}
	singleRoot := ""
	if len(canonicalAliases) == 1 {
		singleRoot = canonicalAliases[0]
	}
	sids := slices.Clone(sessionIDs)
	return &projectReadPathContext{
		projector: func(rawPath, cwd string) (string, bool) {
			return domain.ProjectRelativeReadPathForSession(rawPath, cwd, canonicalAliases, sids...)
		},
		singleRoot: singleRoot,
	}
}

func collectAllParsedReadPaths(parsed parsedHistoryCandidate) []string {
	seen := make(map[string]struct{})
	var out []string
	add := func(paths []string) {
		for _, p := range paths {
			if len(out) >= domain.MaxTurnReadPaths {
				return
			}
			if _, dup := seen[p]; dup {
				continue
			}
			seen[p] = struct{}{}
			out = append(out, p)
		}
	}
	for _, t := range parsed.turns {
		add(t.ReadPaths)
	}
	add(parsed.trailingReadPaths)
	return out
}

func backfillDirectSessionLocalTranscript(ctx context.Context, store *domain.Store, datasetID, sessionID, agentID, userID string, parsed parsedHistoryCandidate) (changed bool, hasQARows bool, err error) {
	rows, err := store.Reader().QueryContext(ctx,
		`SELECT row_id, agent_id, kind, archive_state,
		        coalesce(capture_key,''),
		        coalesce(native_idem_key,''),
		        coalesce(json_extract(meta_json,'$.message_id'),''),
		        coalesce(json_extract(meta_json,'$.read_paths'),'[]'),
		        payload_json
		 FROM messages
		 WHERE dataset_id=? AND session_id=? AND agent_id=? AND user_id=?
		   AND archive_state='available' AND kind='capture_qa'
		 ORDER BY event_at ASC, row_id ASC`,
		datasetID, sessionID, agentID, userID)
	if err != nil {
		return false, false, err
	}
	var tier1Rows []domain.HistoryTier1Row
	qaHashToRowIDs := make(map[string][]int64)
	var latestQARowID int64
	for rows.Next() {
		var (
			rowID                                        int64
			rowAgentID, kind, archiveState               string
			captureKey, nativeIdem, msgID, readPathsJSON string
			payloadJSON                                  string
		)
		if scanErr := rows.Scan(&rowID, &rowAgentID, &kind, &archiveState, &captureKey, &nativeIdem, &msgID, &readPathsJSON, &payloadJSON); scanErr != nil {
			_ = rows.Close()
			return false, false, scanErr
		}
		latestQARowID = rowID
		tier1Rows = append(tier1Rows, domain.HistoryTier1Row{
			RowID:         rowID,
			AgentID:       rowAgentID,
			Kind:          kind,
			ArchiveState:  archiveState,
			CaptureKey:    captureKey,
			NativeIdemKey: nativeIdem,
			MessageID:     msgID,
			ReadPaths:     domain.DecodeJSONStringSlice(readPathsJSON),
		})
		var top map[string]any
		if json.Unmarshal([]byte(payloadJSON), &top) == nil && top != nil {
			body, _ := top["content"].(map[string]any)
			if body == nil {
				body = top
			}
			q, _ := body["question"].(string)
			a, _ := body["answer"].(string)
			if q != "" || a != "" {
				hRaw, hUnwrapped := qaPreviewHashes(q, a)
				if !slices.Contains(qaHashToRowIDs[hRaw], rowID) {
					qaHashToRowIDs[hRaw] = append(qaHashToRowIDs[hRaw], rowID)
				}
				if hUnwrapped != hRaw && !slices.Contains(qaHashToRowIDs[hUnwrapped], rowID) {
					qaHashToRowIDs[hUnwrapped] = append(qaHashToRowIDs[hUnwrapped], rowID)
				}
			}
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, false, err
	}
	_ = rows.Close()

	if len(tier1Rows) == 0 {
		return false, false, nil
	}
	hasQARows = true

	matcher := domain.NewHistoryTier1Matcher(datasetID, sessionID, agentID, tier1Rows)
	type pendingMerge struct {
		rowID     int64
		readPaths []string
		postErr   []string
		truncated int
	}
	var merges []pendingMerge
	mergeIdx := make(map[int64]int)
	addMerge := func(rowID int64, rp, pe []string, trunc int) {
		if rowID <= 0 || (len(rp) == 0 && len(pe) == 0 && trunc <= 0) {
			return
		}
		if idx, exists := mergeIdx[rowID]; exists {
			m := &merges[idx]
			for _, p := range rp {
				if !slices.Contains(m.readPaths, p) {
					m.readPaths = append(m.readPaths, p)
				}
			}
			for _, p := range pe {
				if !slices.Contains(m.postErr, p) {
					m.postErr = append(m.postErr, p)
				}
			}
			m.truncated += trunc
			return
		}
		mergeIdx[rowID] = len(merges)
		merges = append(merges, pendingMerge{
			rowID:     rowID,
			readPaths: slices.Clone(rp),
			postErr:   slices.Clone(pe),
			truncated: trunc,
		})
	}

	for idx, turn := range parsed.turns {
		if len(turn.ReadPaths) == 0 && len(turn.PostErrorReadPaths) == 0 && turn.ReadPathsTruncated == 0 {
			continue
		}
		turnIdent, rawMsgID, _, _ := domain.HistoryTurnIdentity(turn, idx)
		rowID, _, unique := matcher.MatchUniqueQA(turnIdent, rawMsgID)
		if !unique || rowID <= 0 {
			hRaw, hUnwrapped := qaPreviewHashes(turn.Question, turn.Answer)
			if ids := qaHashToRowIDs[hRaw]; len(ids) == 1 {
				rowID = ids[0]
			} else if ids := qaHashToRowIDs[hUnwrapped]; len(ids) == 1 {
				rowID = ids[0]
			} else {
				rowID = 0
			}
		}
		if rowID > 0 {
			addMerge(rowID, turn.ReadPaths, turn.PostErrorReadPaths, turn.ReadPathsTruncated)
		}
	}
	if len(parsed.trailingReadPaths) > 0 && latestQARowID > 0 {
		addMerge(latestQARowID, parsed.trailingReadPaths, parsed.trailingPostErrorReadPaths, parsed.trailingReadPathsTruncated)
	}
	if len(merges) == 0 {
		return false, true, nil
	}

	anyChanged := false
	err = store.WriteTx(ctx, func(tx *sql.Tx) error {
		for _, m := range merges {
			_, rowChanged, mergeErr := domain.MergeMessageReadPathsTx(ctx, tx, datasetID, m.rowID, m.readPaths, m.postErr, m.truncated, nil)
			if mergeErr != nil {
				return mergeErr
			}
			if rowChanged {
				anyChanged = true
			}
		}
		return nil
	})
	return anyChanged, true, err
}

func backfillSubagentToParentQA(ctx context.Context, store *domain.Store, datasetID, parentSessionID, parentAgentID, parentUserID, subEventAt string, subPaths []string) (bool, error) {
	if len(subPaths) == 0 {
		return false, nil
	}
	subEventAt = strings.TrimSpace(subEventAt)
	var parentQARowID int64
	var err error
	if subEventAt != "" {
		// Prefer earliest parent capture_qa at or after subEventAt (same-turn alignment).
		err = store.Reader().QueryRowContext(ctx,
			`SELECT row_id FROM messages
			 WHERE dataset_id=? AND session_id=? AND agent_id=? AND user_id=?
			   AND archive_state='available' AND kind='capture_qa'
			   AND event_at>=?
			 ORDER BY event_at ASC, row_id ASC
			 LIMIT 1`,
			datasetID, parentSessionID, parentAgentID, parentUserID, subEventAt).Scan(&parentQARowID)
		if errors.Is(err, sql.ErrNoRows) {
			// Fallback to latest parent capture_qa at or before subEventAt.
			err = store.Reader().QueryRowContext(ctx,
				`SELECT row_id FROM messages
				 WHERE dataset_id=? AND session_id=? AND agent_id=? AND user_id=?
				   AND archive_state='available' AND kind='capture_qa'
				   AND event_at<=?
				 ORDER BY event_at DESC, row_id DESC
				 LIMIT 1`,
				datasetID, parentSessionID, parentAgentID, parentUserID, subEventAt).Scan(&parentQARowID)
		}
	} else {
		err = store.Reader().QueryRowContext(ctx,
			`SELECT row_id FROM messages
			 WHERE dataset_id=? AND session_id=? AND agent_id=? AND user_id=?
			   AND archive_state='available' AND kind='capture_qa'
			 ORDER BY event_at DESC, row_id DESC
			 LIMIT 1`,
			datasetID, parentSessionID, parentAgentID, parentUserID).Scan(&parentQARowID)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var changed bool
	err = store.WriteTx(ctx, func(tx *sql.Tx) error {
		var mergeErr error
		_, changed, mergeErr = domain.MergeMessageReadPathsTx(ctx, tx, datasetID, parentQARowID, nil, nil, 0, subPaths)
		return mergeErr
	})
	return changed, err
}

func isLocalTranscriptReadPathsBackfillDone(ctx context.Context, store *domain.Store) (bool, error) {
	var status string
	err := store.Reader().QueryRowContext(ctx,
		`SELECT status FROM ops_records WHERE (id=? OR subject_id=?) AND kind='app_config' LIMIT 1`,
		localTranscriptReadPathsBackfillMigrationID, localTranscriptReadPathsBackfillMigrationID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return strings.EqualFold(strings.TrimSpace(status), "succeeded"), nil
}

func markLocalTranscriptReadPathsBackfillDone(ctx context.Context, store *domain.Store, touchedCount int) error {
	now := domain.NowUTCMicro()
	payload, err := json.Marshal(map[string]any{
		"migration":        localTranscriptReadPathsBackfillMigrationID,
		"touched_datasets": touchedCount,
		"completed_at":     now,
	})
	if err != nil {
		return err
	}
	return store.WriteTx(ctx, func(tx *sql.Tx) error {
		_, execErr := tx.ExecContext(ctx,
			`INSERT INTO ops_records(id,kind,scope_id,subject_id,ref_id,status,error_code,attempt_count,schema_ver,payload_json,created_at,updated_at)
			 VALUES(?,'app_config','global',?,?,'succeeded','',1,1,?,?,?)
			 ON CONFLICT(id) DO UPDATE SET
			   subject_id=excluded.subject_id,
			   status='succeeded',
			   error_code='',
			   payload_json=excluded.payload_json,
			   updated_at=excluded.updated_at`,
			localTranscriptReadPathsBackfillMigrationID,
			localTranscriptReadPathsBackfillMigrationID,
			localTranscriptReadPathsBackfillMigrationID,
			string(payload), now, now)
		return execErr
	})
}
