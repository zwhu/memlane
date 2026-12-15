package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/gateway/mcp"
)

type sessionQA struct {
	AuxiliaryKind      string   `json:"auxiliary_kind,omitempty"`
	ManualExtractState string   `json:"manual_extract_state,omitempty"`
	ArchiveID          string   `json:"archive_id,omitempty"`
	EntryID            string   `json:"entry_id,omitempty"`
	ID                 string   `json:"qa_id"`
	Question           string   `json:"question"`
	Answer             string   `json:"answer"`
	QuestionTruncated  bool     `json:"question_truncated"`
	AnswerTruncated    bool     `json:"answer_truncated"`
	ReadPaths          []string `json:"read_paths,omitempty"`
	PostErrorReadPaths []string `json:"post_error_read_paths,omitempty"`
	SubagentReadPaths  []string `json:"subagent_read_paths,omitempty"`
	ReadPathsTruncated int      `json:"read_paths_truncated,omitempty"`
}

type sessionTrace struct {
	ArchiveID string          `json:"archive_id,omitempty"`
	Truncated bool            `json:"truncated,omitempty"`
	ID        string          `json:"trace_id"`
	Name      string          `json:"origin_function"`
	Status    string          `json:"status"`
	Params    json.RawMessage `json:"method_params"`
	Result    json.RawMessage `json:"method_return_value"`
	Error     string          `json:"error_message"`
}

type sessionRecallHit struct {
	DatasetID      string `json:"dataset_id"`
	DocumentID     string `json:"document_id"`
	HitKind        string `json:"hit_kind"`
	Title          string `json:"title,omitempty"`
	LifecycleState string `json:"lifecycle_state,omitempty"`
	AdoptionStatus string `json:"adoption_status"`
	RecalledAt     string `json:"recalled_at,omitempty"`
	Channel        string `json:"channel,omitempty"`
	SessionID      string `json:"session_id,omitempty"`
	EntryID        string `json:"entry_id,omitempty"`
	MessageID      string `json:"message_id,omitempty"`
	UserID         string `json:"user_id,omitempty"`
	AgentID        string `json:"agent_id,omitempty"`
	ArchiveID      string `json:"archive_id,omitempty"`
}

type sessionHistoryResult struct {
	Label                  string
	MsgCount               int
	ToolCalls              int
	QAs                    []sessionQA
	Traces                 []sessionTrace
	SessionRecalls         []sessionRecallHit
	SessionRecallsRecorded bool
}

func (s *Server) readArchivedSession(ctx context.Context, sess rawItem, qaOffset, traceOffset, limit int, cursor string) (sessionHistoryResult, string, error) {
	out := sessionHistoryResult{Label: sess.Label, QAs: []sessionQA{}, Traces: []sessionTrace{}}
	binding := cursorBinding{Endpoint: "raw-session-history", Dataset: sess.DatasetID, Filter: tupleDigest(sess.SessionID, sess.AgentID, sess.UserID)}
	var upper int64
	var err error
	if cursor != "" {
		values, decodeErr := s.cursors.decode(binding, cursor, 1)
		if decodeErr != nil {
			return out, "", decodeErr
		}
		upper, err = strconv.ParseInt(values[0], 10, 64)
		if err != nil {
			return out, "", domain.ErrInvalidArgument
		}
	}
	scope := sess.archiveScope()
	var latestEventAt string
	err = snapshot(ctx, s.store, func(tx *sql.Tx) error {
		if cursor == "" {
			var err error
			upper, err = domain.ArchivedSessionUpper(ctx, tx, scope)
			if err != nil {
				return err
			}
		}
		messages, tools, err := domain.ArchivedSessionCounts(ctx, tx, scope, upper)
		if err != nil {
			return err
		}
		out.MsgCount, out.ToolCalls = messages, tools
		qaRows, err := domain.ReadArchivedSessionPage(ctx, tx, scope, "capture_qa", upper, limit, qaOffset)
		if err != nil {
			return err
		}
		var qaArchiveIDs []string
		for _, row := range qaRows {
			if row.ArchiveID != "" {
				qaArchiveIDs = append(qaArchiveIDs, row.ArchiveID)
			}
		}
		qaMetaByID, err := domain.ReadArchivedSessionQAMeta(ctx, tx, scope, qaArchiveIDs)
		if err != nil {
			return err
		}
		for _, row := range qaRows {
			var content struct {
				Question string `json:"question"`
				Answer   string `json:"answer"`
			}
			// A malformed field in one message must not hide the session.
			_ = json.Unmarshal([]byte(row.Body), &content)
			var qaMeta struct {
				ReadPaths          []string `json:"read_paths"`
				PostErrorReadPaths []string `json:"post_error_read_paths"`
				SubagentReadPaths  []string `json:"subagent_read_paths"`
				ReadPathsTruncated int      `json:"read_paths_truncated"`
			}
			if rawMeta := qaMetaByID[row.ArchiveID]; rawMeta != "" {
				_ = json.Unmarshal([]byte(rawMeta), &qaMeta)
			}
			question, answer := truncateRunes(content.Question, 16000), truncateRunes(content.Answer, 16000)
			out.QAs = append(out.QAs, sessionQA{
				ID: row.ID, ArchiveID: row.ArchiveID, EntryID: row.EntryID, ManualExtractState: row.ManualState, AuxiliaryKind: row.AuxiliaryKind,
				Question: question, Answer: answer, QuestionTruncated: question != content.Question, AnswerTruncated: answer != content.Answer,
				ReadPaths: qaMeta.ReadPaths, PostErrorReadPaths: qaMeta.PostErrorReadPaths,
				SubagentReadPaths: qaMeta.SubagentReadPaths, ReadPathsTruncated: qaMeta.ReadPathsTruncated,
			})
		}
		traceRows, err := domain.ReadArchivedSessionPage(ctx, tx, scope, "capture_trace", upper, limit, traceOffset)
		if err != nil {
			return err
		}
		for _, row := range traceRows {
			var item sessionTrace
			_ = json.Unmarshal([]byte(row.Body), &item)
			item.ID, item.ArchiveID = row.ID, row.ArchiveID
			name, status, errorText := truncateRunes(item.Name, 1024), truncateRunes(item.Status, 256), truncateRunes(item.Error, 12000)
			item.Truncated = name != item.Name || status != item.Status || errorText != item.Error
			item.Name, item.Status, item.Error = name, status, errorText
			for _, field := range []*json.RawMessage{&item.Params, &item.Result} {
				if len(*field) > 24000 {
					*field = json.RawMessage(`"预览已截断"`)
					item.Truncated = true
				}
			}
			out.Traces = append(out.Traces, item)
		}
		if qaOffset == 0 && traceOffset == 0 {
			recalls, err := loadSessionRecalls(ctx, tx, sess)
			if err != nil {
				return err
			}
			out.SessionRecalls = recalls
		}
		_ = tx.QueryRowContext(ctx, `SELECT coalesce(max(event_at),'') FROM messages
			WHERE dataset_id=? AND session_id=? AND agent_id=? AND user_id=? AND archive_state='available'`,
			scope.DatasetID, scope.SessionID, scope.AgentID, scope.UserID).Scan(&latestEventAt)
		return nil
	})
	if err == nil {
		if len(out.SessionRecalls) > 0 {
			out.SessionRecallsRecorded = true
		} else {
			latestTS, hasLatest := maxParsedEventTime(latestEventAt, sess.LastActivityAt, sess.StartedAt)
			if startedAt, startErr := s.ensureSessionRecallTrackingStartedAt(ctx); startErr == nil && startedAt != "" && hasLatest {
				if startedTS, ok := parseGatewayEventTime(startedAt); ok && !latestTS.Before(startedTS) {
					out.SessionRecallsRecorded = true
				}
			}
		}
	}
	return out, s.cursors.encode(binding, []string{strconv.FormatInt(upper, 10)}), err
}

func maxParsedEventTime(stamps ...string) (time.Time, bool) {
	var best time.Time
	hasBest := false
	for _, raw := range stamps {
		ts, ok := parseGatewayEventTime(raw)
		if !ok {
			continue
		}
		if !hasBest || ts.After(best) {
			best = ts
			hasBest = true
		}
	}
	return best, hasBest
}

const sessionRecallTrackingStartedConfigID = "app:feature:session_recall_tracking_started_at"

func (s *Server) ensureSessionRecallTrackingStartedAt(ctx context.Context) (string, error) {
	if s == nil || s.store == nil {
		return "", nil
	}
	s.recallTrackingStartedMu.Lock()
	defer s.recallTrackingStartedMu.Unlock()
	if s.recallTrackingStartedAt != "" {
		return s.recallTrackingStartedAt, nil
	}
	readStored := func() (string, bool, error) {
		var started string
		err := s.store.Reader().QueryRowContext(ctx,
			`SELECT coalesce(json_extract(payload_json,'$.started_at'),'') FROM ops_records WHERE id=? AND kind='app_config'`,
			sessionRecallTrackingStartedConfigID).Scan(&started)
		if errors.Is(err, sql.ErrNoRows) {
			return "", false, nil
		}
		if err != nil {
			return "", false, err
		}
		started = strings.TrimSpace(started)
		return started, started != "", nil
	}
	if stored, ok, err := readStored(); err != nil {
		return "", err
	} else if ok {
		s.recallTrackingStartedAt = stored
		return stored, nil
	}

	nowUTC := domain.NowUTCMicro()
	startedAt := nowUTC
	startedTS, hasStartedTS := parseGatewayEventTime(startedAt)
	var earliest string
	if err := s.store.Reader().QueryRowContext(ctx,
		`SELECT coalesce(min(created_at),'') FROM ops_records
		 WHERE kind='recall_event' AND coalesce(json_extract(payload_json,'$.session_id'),'')<>''`).Scan(&earliest); err == nil {
		earliest = strings.TrimSpace(earliest)
		if earliest != "" {
			if earliestTS, ok := parseGatewayEventTime(earliest); ok && (!hasStartedTS || earliestTS.Before(startedTS)) {
				startedAt = earliest
			} else if !ok && earliest < startedAt {
				startedAt = earliest
			}
		}
	}
	payload, err := json.Marshal(map[string]any{"started_at": startedAt})
	if err != nil {
		return "", err
	}
	if err := s.store.WriteTx(ctx, func(tx *sql.Tx) error {
		_, execErr := tx.ExecContext(ctx,
			`INSERT INTO ops_records(id,kind,scope_id,subject_id,ref_id,status,error_code,attempt_count,schema_ver,payload_json,created_at,updated_at)
			 VALUES(?,'app_config','global','',?,'succeeded','',1,1,?,?,?)
			 ON CONFLICT(id) DO NOTHING`,
			sessionRecallTrackingStartedConfigID, sessionRecallTrackingStartedConfigID, string(payload), nowUTC, nowUTC)
		return execErr
	}); err != nil {
		return "", err
	}
	if stored, ok, err := readStored(); err == nil && ok {
		s.recallTrackingStartedAt = stored
		return stored, nil
	}
	s.recallTrackingStartedAt = startedAt
	return startedAt, nil
}

func adoptionStatusRank(status string) int {
	switch status {
	case "edit":
		return 2
	case "read":
		return 1
	default:
		return 0
	}
}

func loadSessionRecalls(ctx context.Context, tx *sql.Tx, sess rawItem) ([]sessionRecallHit, error) {
	if strings.TrimSpace(sess.SessionID) == "" || strings.TrimSpace(sess.AgentID) == "" || strings.TrimSpace(sess.DatasetID) == "" {
		return nil, nil
	}
	var commonDS string
	_ = tx.QueryRowContext(ctx, `SELECT coalesce(dataset_id,'') FROM projects WHERE kind='common' AND status='active' AND is_protected=0 LIMIT 1`).Scan(&commonDS)
	sessDSKey := domain.CatalogIdentityKey(sess.DatasetID)
	commonDSKey := domain.CatalogIdentityKey(commonDS)
	canonicalAllowedDS := func(raw string) (string, bool) {
		k := domain.CatalogIdentityKey(raw)
		if k == "" {
			return "", false
		}
		if k == sessDSKey {
			return sess.DatasetID, true
		}
		if commonDSKey != "" && k == commonDSKey {
			return commonDS, true
		}
		return "", false
	}

	type eventRow struct {
		id          string
		payloadJSON string
		createdAt   string
	}
	// Two UNION ALL branches with explicit ref_id<>'' ensure SQLite uses
	// idx_ops_records_identity (kind, scope_id, subject_id) on both branches
	// without scanning unrelated recall_events or building a TEMP B-TREE.
	rows, err := readRows(ctx, tx, `SELECT id,payload_json,created_at FROM ops_records
		WHERE kind='recall_event' AND scope_id=?1 AND subject_id=?2 AND ref_id<>''
		AND json_extract(payload_json,'$.session_id')=?3
		UNION ALL
		SELECT id,payload_json,created_at FROM ops_records
		WHERE kind='recall_event' AND scope_id='' AND subject_id=?2 AND ref_id<>''
		AND json_extract(payload_json,'$.session_id')=?3`, []any{sess.DatasetID, sess.AgentID, sess.SessionID}, func(row rowScanner) (eventRow, error) {
		var r eventRow
		err := row.Scan(&r.id, &r.payloadJSON, &r.createdAt)
		return r, err
	})
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	slices.SortFunc(rows, func(a, b eventRow) int {
		if cmp := strings.Compare(a.createdAt, b.createdAt); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.id, b.id)
	})
	var out []sessionRecallHit
	index := map[[2]string]int{}
	for _, r := range rows {
		var payload struct {
			Channel string `json:"channel"`
			UserID  string `json:"user_id"`
			Hits    []struct {
				DatasetID  string `json:"dataset_id"`
				DocumentID string `json:"document_id"`
			} `json:"hits"`
			AdoptedReads []string `json:"adopted_reads"`
			AdoptedEdits []string `json:"adopted_edits"`
		}
		if json.Unmarshal([]byte(r.payloadJSON), &payload) != nil {
			continue
		}
		if uid := strings.TrimSpace(payload.UserID); uid != "" && sess.UserID != "" && uid != sess.UserID && uid != domain.HistoryLocalUserID {
			continue
		}
		reads := make(map[string]bool, len(payload.AdoptedReads))
		for _, id := range payload.AdoptedReads {
			reads[id] = true
		}
		edits := make(map[string]bool, len(payload.AdoptedEdits))
		for _, id := range payload.AdoptedEdits {
			edits[id] = true
		}
		for _, h := range payload.Hits {
			ds, ok := canonicalAllowedDS(strings.TrimSpace(h.DatasetID))
			doc := strings.TrimSpace(h.DocumentID)
			if !ok || doc == "" {
				continue
			}
			status := "none"
			if edits[doc] {
				status = "edit"
			} else if reads[doc] {
				status = "read"
			}
			key := [2]string{ds, doc}
			if idx, exists := index[key]; exists {
				if adoptionStatusRank(status) > adoptionStatusRank(out[idx].AdoptionStatus) {
					out[idx].AdoptionStatus = status
				}
				if r.createdAt > out[idx].RecalledAt {
					out[idx].RecalledAt = r.createdAt
				}
				if out[idx].Channel == "" && payload.Channel != "" {
					out[idx].Channel = payload.Channel
				}
				continue
			}
			hitKind := "memory"
			if strings.HasPrefix(doc, "rawqa:") {
				hitKind = "raw_qa"
			}
			index[key] = len(out)
			out = append(out, sessionRecallHit{
				DatasetID:      ds,
				DocumentID:     doc,
				HitKind:        hitKind,
				AdoptionStatus: status,
				RecalledAt:     r.createdAt,
				Channel:        payload.Channel,
			})
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	byDataset := map[string][]string{}
	var rawQAWanted [][2]string
	for _, hit := range out {
		if hit.HitKind == "memory" {
			byDataset[hit.DatasetID] = append(byDataset[hit.DatasetID], hit.DocumentID)
		} else if entryID, ok := strings.CutPrefix(hit.DocumentID, "rawqa:"); ok && entryID != "" {
			rawQAWanted = append(rawQAWanted, [2]string{hit.DatasetID, entryID})
		}
	}
	foundMem := map[[2]string]bool{}
	for ds, ids := range byDataset {
		rawIDs, _ := json.Marshal(ids)
		memRows, err := tx.QueryContext(ctx, `SELECT m.id,m.title,m.lifecycle_state FROM memories m
			JOIN projects p ON p.dataset_id=m.dataset_id AND p.status='active' AND p.is_protected=0
			WHERE m.dataset_id=? AND m.id IN (SELECT value FROM json_each(?))`, ds, string(rawIDs))
		if err != nil {
			return nil, err
		}
		for memRows.Next() {
			var id, title, state string
			if memRows.Scan(&id, &title, &state) == nil {
				key := [2]string{ds, id}
				foundMem[key] = true
				if idx, ok := index[key]; ok {
					out[idx].LifecycleState = state
					if state == "deleted" {
						out[idx].Title = ""
					} else {
						out[idx].Title = title
					}
				}
			}
		}
		memErr := memRows.Err()
		memRows.Close()
		if memErr != nil {
			return nil, memErr
		}
	}
	for i := range out {
		if out[i].HitKind == "memory" && !foundMem[[2]string{out[i].DatasetID, out[i].DocumentID}] {
			out[i].Title = ""
			out[i].LifecycleState = "deleted"
		}
	}
	if len(rawQAWanted) > 0 {
		encoded, err := json.Marshal(rawQAWanted)
		if err != nil {
			return nil, err
		}
		qaRows, err := tx.QueryContext(ctx, `WITH wanted AS (
				SELECT json_extract(value,'$[0]') dataset_id,json_extract(value,'$[1]') entry_id FROM json_each(?)
			), ranked AS (
				SELECT w.dataset_id,w.entry_id,m.session_id,
					coalesce(nullif(json_extract(m.meta_json,'$.message_id'),''),m.entry_id) AS message_id,
					m.user_id,m.agent_id,cast(m.row_id AS TEXT) AS archive_id,
					row_number() OVER (PARTITION BY w.dataset_id,w.entry_id ORDER BY m.updated_at DESC,m.row_id DESC) AS rank
				FROM wanted w
				JOIN messages m ON m.dataset_id=w.dataset_id AND m.entry_id=w.entry_id
				JOIN projects p ON p.dataset_id=m.dataset_id AND p.status='active' AND p.is_protected=0
				WHERE m.kind='capture_qa' AND m.archive_state='available' AND m.session_id<>''
			)
			SELECT dataset_id,entry_id,session_id,message_id,user_id,agent_id,archive_id
			FROM ranked WHERE rank=1`, string(encoded))
		if err != nil {
			return nil, err
		}
		for qaRows.Next() {
			var ds, entryID, sid, msgID, uid, aid, archID string
			if qaRows.Scan(&ds, &entryID, &sid, &msgID, &uid, &aid, &archID) == nil {
				key := [2]string{ds, "rawqa:" + entryID}
				if idx, ok := index[key]; ok {
					out[idx].SessionID = sid
					out[idx].EntryID = entryID
					out[idx].MessageID = msgID
					out[idx].UserID = uid
					out[idx].AgentID = aid
					out[idx].ArchiveID = archID
					out[idx].LifecycleState = "active"
				}
			}
		}
		qaErr := qaRows.Err()
		qaRows.Close()
		if qaErr != nil {
			return nil, qaErr
		}
	}
	for i := range out {
		if out[i].HitKind == "raw_qa" && out[i].SessionID == "" {
			out[i].LifecycleState = "deleted"
		}
	}
	return out, nil
}

type archivedSessionQA struct {
	EntryID string
	QA      sessionQA
}

func (s *Server) recentArchivedQA(ctx context.Context, datasetID, sessionID, agentID, userID string) ([]archivedSessionQA, error) {
	rows, err := s.store.RecentArchivedQA(ctx, datasetID, sessionID, agentID, userID)
	if err != nil {
		return nil, err
	}
	var items []archivedSessionQA
	for _, row := range rows {
		item := archivedSessionQA{EntryID: strings.TrimSpace(row.ID)}
		_ = json.Unmarshal([]byte(row.Body), &item.QA)
		item.QA.Question = strings.TrimSpace(item.QA.Question)
		items = append(items, item)
	}
	return items, nil
}

func (s *Server) rawSessionMessage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()
	ds, sid, agent, subject := q.Get("dataset_id"), q.Get("session_id"), q.Get("agent_id"), q.Get("user_id")
	kind, archiveID := q.Get("kind"), q.Get("archive_id")
	if ds == "" || sid == "" || agent == "" || subject == "" || archiveID == "" || kind != "capture_qa" && kind != "capture_trace" {
		writeDomainError(w, domain.ErrInvalidArgument)
		return
	}
	if writeDomainError(w, s.managedDataset(ctx, ds)) {
		return
	}
	id, content, err := s.store.ArchivedSessionMessage(ctx, ds, sid, agent, subject, kind, archiveID)
	writeStoreResult(w, http.StatusOK, map[string]any{"archive_id": archiveID, "message_id": id, "kind": kind, "content": json.RawMessage(content)}, err)
}

func (s *Server) rawSessionCleanup(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	query := r.URL.Query()
	expectedDataset := domain.CatalogIdentityKey(query.Get("dataset_id"))
	scope := domain.CaptureArchiveScope{SessionID: r.PathValue("sid"), AgentID: query.Get("agent_id"), UserID: query.Get("user_id")}
	if expectedDataset == "" || scope.SessionID == "" || scope.AgentID == "" || scope.UserID == "" {
		writeDomainError(w, domain.ErrInvalidArgument)
		return
	}
	s.registryMu.Lock()
	defer s.registryMu.Unlock()
	project, err := s.archiveProject(ctx, r.PathValue("id"), expectedDataset)
	if writeDomainError(w, err) {
		return
	}
	scope.DatasetID = project.DatasetID
	status := http.StatusOK
	var state string
	if r.Method == http.MethodDelete {
		// Serialize with claim handoff so a stale worker cannot send a new write after cleanup.
		s.inbox.deliveryMu.Lock()
		defer s.inbox.deliveryMu.Unlock()
		state, err = s.store.EraseCaptureArchive(ctx, scope)
		if err == nil {
			s.turnReads.clearSession(scope.AgentID, scope.SessionID, scope.DatasetID)
			s.BumpDocReadsGen(scope.DatasetID)
		}
		if err == nil && state == "pending" {
			s.inbox.Notify()
		}
		if state != "complete" {
			status = http.StatusAccepted
		}
	} else {
		state, err = s.store.CaptureArchiveCleanupState(ctx, scope)
	}
	writeStoreResult(w, status, map[string]any{"archive_deleted": true, "cache_cleanup": state}, err)
}

func (s *Server) extractArchivedQA(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var input struct {
		AgentID   string `json:"agent_id"`
		UserID    string `json:"user_id"`
		ArchiveID string `json:"archive_id"`
	}
	if !s.decodeBody(w, r, &input) {
		return
	}
	if input.AgentID == "" || input.UserID == "" || input.ArchiveID == "" {
		writeDomainError(w, domain.ErrInvalidArgument)
		return
	}
	s.registryMu.Lock()
	defer s.registryMu.Unlock()
	project, err := s.archiveProject(ctx, r.PathValue("id"), "")
	if writeDomainError(w, err) {
		return
	}
	acl, err := s.store.EvaluateProjectACL(ctx, project.ID, input.AgentID)
	if err != nil || acl.Access != domain.AccessMaintain {
		writeDomainError(w, domain.ErrForbidden)
		return
	}
	scope := domain.CaptureArchiveScope{DatasetID: project.DatasetID, SessionID: r.PathValue("sid"), AgentID: input.AgentID, UserID: input.UserID}
	queued, ok := s.queueArchivedQA(w, ctx, project.ID, scope, []string{input.ArchiveID})
	if !ok {
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"archive_qa_queued": queued})
}

func (s *Server) archiveProject(ctx context.Context, id, expectedDataset string) (domain.Project, error) {
	project, err := s.store.GetProject(ctx, id)
	if err != nil {
		return project, err
	}
	if expectedDataset != "" && expectedDataset != domain.CatalogIdentityKey(project.DatasetID) {
		return project, domain.ErrConflict
	}
	if project.DatasetID == "" || domain.IsProtectedProject(project.Name, project.DatasetName) {
		return project, domain.ErrForbidden
	}
	return project, nil
}

func (s *Server) queueArchivedQA(w http.ResponseWriter, ctx context.Context, projectID string, scope domain.CaptureArchiveScope, archiveIDs []string) (int, bool) {
	queued, err := s.store.QueueArchivedQA(ctx, projectID, scope, archiveIDs, s.captureLimits())
	if errors.Is(err, domain.ErrInboxCapacityExceeded) {
		writeError(w, http.StatusInsufficientStorage, "inbox_capacity_exceeded", "capture inbox capacity limit reached")
		return 0, false
	}
	if writeDomainError(w, err) {
		return 0, false
	}
	s.inbox.Notify()
	if queued > 0 {
		s.PublishEvent("queue_updated", projectID, scope.DatasetID)
	}
	return queued, true
}

func (s *Server) ReadArchive(ctx context.Context, agent domain.Agent, req mcp.ReadArchiveRequest) (mcp.ReadArchiveResponse, error) {
	return mcp.NewDefaultArchiveService(s.store, s.cfg.Engine).ReadArchive(ctx, agent, req)
}

func (s *Server) addChildrenPreviews(ctx context.Context, tx *sql.Tx, items []rawItem) error {
	var parents []string
	var args []any
	for i, item := range items {
		if item.Kind == "session" && item.ChildCount > 0 {
			parents = append(parents, "(?,?,?,?,?,?,?)")
			args = append(args, i, item.ProjectID, item.DatasetID, item.SessionID, item.AgentID, item.UserID, item.Archived)
		}
	}
	if len(parents) == 0 {
		return nil
	}
	// The ordinal retains the exact parent even when subjects reuse the same session ID.
	query := `WITH parents(ordinal,project_id,dataset,session,agent,user,archived) AS (VALUES ` + strings.Join(parents, ",") + `),
		children AS (SELECT p.ordinal,` + rawSessionColumns + `
			FROM ` + s.store.RawSessionDirectory() + ` x JOIN parents p ON memlane_catalog_identity(x.dataset_id)=memlane_catalog_identity(p.dataset)
			AND x.parent_session_id=p.session AND (p.archived=0 OR (x.agent_id=p.agent AND x.user_id=p.user))
			WHERE x.is_top_level=0 AND x.auxiliary_kind<>'codex_title')
		SELECT * FROM (SELECT ROW_NUMBER() OVER(PARTITION BY ordinal ORDER BY k1,k3,k4) AS rank, children.* FROM children)
		WHERE rank<=5 ORDER BY ordinal,rank`
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var rank, ordinal int
		child, err := scanRawWithPrefix(rows, &rank, &ordinal)
		if err != nil {
			return err
		}
		parent := &items[ordinal]
		parent.ChildrenPreview = append(parent.ChildrenPreview, child.item)
		parent.ChildrenHasMore = parent.ChildCount > len(parent.ChildrenPreview)
	}
	return rows.Err()
}
