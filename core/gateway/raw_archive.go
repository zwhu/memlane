package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
)

const rawSessionCleanupRetryInterval = time.Minute

// Both readers use the same hierarchy, catalog fallback and tombstone rules.
const archiveSessionSummaries = `archived AS MATERIALIZED (
	SELECT dataset_id,session_id,agent_id,user_id,started_at,last_activity_at,sort_ts_desc_key,
		parent_session_id,subagent_role,msg_count,tool_calls,archive_title,archive_auxiliary_kind AS auxiliary_kind
	FROM conversation WHERE record_kind='archive_session'
	 AND dataset_id IN (SELECT memlane_catalog_identity(dataset_id) FROM registered_projects WHERE dataset_id<>'')
)`

// Retained for read-path rollback and row-for-row comparison across migrations.
const archiveSessionMessages = `archive_messages AS NOT MATERIALIZED (
		SELECT dataset_id,session_id,agent_id,user_id,kind,event_at,message_row_id,archive_state,
			archive_parent_id,archive_subagent_role,archive_auxiliary_kind,archive_title
		FROM conversation INDEXED BY idx_capture_messages_archive
		WHERE record_kind='message' AND archive_state IN ('available','legacy_missing')
	), managed_datasets AS MATERIALIZED (
		SELECT DISTINCT memlane_catalog_identity(dataset_id) AS identity FROM registered_projects WHERE dataset_id<>''
	), raw_datasets(dataset_id) AS (
		-- The first column of the message index can find the next dataset without visiting every message.
		SELECT MIN(dataset_id) FROM archive_messages
		UNION ALL
		SELECT (SELECT MIN(m.dataset_id) FROM archive_messages m WHERE m.dataset_id>d.dataset_id)
		FROM raw_datasets d WHERE d.dataset_id IS NOT NULL
	), archive_datasets AS MATERIALIZED (
		SELECT d.dataset_id,memlane_catalog_identity(d.dataset_id) AS identity
		FROM raw_datasets d
		WHERE memlane_catalog_identity(d.dataset_id) IN (SELECT identity FROM managed_datasets)
	), sessions_by_dataset_key AS (
		-- Aggregate messages in archive-index order, then merge the small set of
		-- session rows whose stored dataset keys refer to the same UUID.
		SELECT m.dataset_id,m.session_id,m.agent_id,m.user_id,
			MIN(m.event_at) AS started_at,MAX(m.event_at) AS last_activity_at,
			COUNT(*) FILTER (WHERE m.kind='capture_qa' AND m.archive_state='available') AS msg_count,
			COUNT(*) FILTER (WHERE m.kind='capture_trace' AND m.archive_state='available') AS tool_calls,
			MAX(m.archive_parent_id) AS parent_session_id,MAX(m.archive_subagent_role) AS subagent_role,
			MIN(m.archive_auxiliary_kind) AS min_kind,MAX(m.archive_auxiliary_kind) AS max_kind
		FROM archive_messages m
		WHERE m.dataset_id IN (SELECT dataset_id FROM archive_datasets)
		GROUP BY m.dataset_id,m.session_id,m.agent_id,m.user_id
	), archived AS (
		SELECT d.identity AS dataset_id,g.session_id,g.agent_id,g.user_id,
			MIN(g.started_at) AS started_at,MAX(g.last_activity_at) AS last_activity_at,
			-CAST(unixepoch(MAX(g.last_activity_at),'subsec')*1000000000 AS INTEGER) AS sort_ts_desc_key,
			SUM(g.msg_count) AS msg_count,SUM(g.tool_calls) AS tool_calls,
			MAX(g.parent_session_id) AS parent_session_id,MAX(g.subagent_role) AS subagent_role,
			CASE WHEN MIN(g.min_kind)=MAX(g.max_kind) THEN MAX(g.max_kind) ELSE '' END AS auxiliary_kind
		FROM sessions_by_dataset_key g JOIN archive_datasets d ON d.dataset_id=g.dataset_id
		GROUP BY d.identity,g.session_id,g.agent_id,g.user_id
	)`

const archiveMessageTitle = `COALESCE((SELECT m.archive_title FROM archive_messages m
		  WHERE m.dataset_id IN (SELECT d.dataset_id FROM archive_datasets d WHERE d.identity=a.dataset_id)
		  AND m.session_id=a.session_id AND m.agent_id=a.agent_id AND m.user_id=a.user_id
		  AND m.kind='capture_qa' AND m.archive_state='available' AND m.archive_title<>''
		  ORDER BY (m.archive_auxiliary_kind<>'') ASC,m.event_at,m.message_row_id LIMIT 1),'')`

const rawHierarchy = `, child_counts AS (
		SELECT dataset_id,agent_id,user_id,parent_session_id,COUNT(*) FILTER (WHERE auxiliary_kind<>'codex_title') AS children
		FROM archived
		GROUP BY dataset_id,agent_id,user_id,parent_session_id
	), ancestors AS (
		SELECT a.dataset_id,a.agent_id,a.user_id,a.session_id,a.session_id AS root_id,a.parent_session_id,
			0 AS depth,json_array(a.session_id) AS visited
		FROM archived a
		UNION ALL
		SELECT a.dataset_id,a.agent_id,a.user_id,a.session_id,p.session_id,p.parent_session_id,
			a.depth+1,json_insert(a.visited,'$[#]',p.session_id)
		FROM ancestors a JOIN archived p ON p.dataset_id=a.dataset_id AND p.agent_id=a.agent_id AND p.user_id=a.user_id
		 AND p.session_id=a.parent_session_id
		WHERE a.depth<32 AND NOT EXISTS(SELECT 1 FROM json_each(a.visited) WHERE value=p.session_id)
	), roots AS (
		SELECT dataset_id,agent_id,user_id,session_id,root_id,depth,
			ROW_NUMBER() OVER (PARTITION BY dataset_id,agent_id,user_id,session_id ORDER BY depth DESC) AS rank
		FROM ancestors
	)
	SELECT a.dataset_id,a.session_id,a.agent_id,a.user_id,a.started_at,a.last_activity_at,a.sort_ts_desc_key,
		a.parent_session_id,r.root_id AS root_session_id,a.subagent_role,
		r.depth AS nesting_depth,(r.depth=0) AS is_top_level,
		COALESCE(c.children,0) AS child_count,
		'' AS status, a.msg_count,a.tool_calls,1 AS archived,
`

const rawDirectoryTail = ` AS archive_title, a.auxiliary_kind
	FROM archived a JOIN roots r ON r.dataset_id=a.dataset_id AND r.agent_id=a.agent_id AND r.user_id=a.user_id
	 AND r.session_id=a.session_id AND r.rank=1
	LEFT JOIN child_counts c ON c.dataset_id=a.dataset_id AND c.agent_id=a.agent_id AND c.user_id=a.user_id
	 AND c.parent_session_id=a.session_id
	UNION ALL
	SELECT c.dataset_id,c.session_id,c.agent_id,c.user_id,c.started_at,c.last_activity_at,c.sort_ts_desc_key,
		c.parent_session_id,c.root_session_id,c.subagent_role,c.nesting_depth,c.is_top_level,c.child_count,c.status,0,0,0,'',''
	FROM conversation c
	WHERE c.record_kind='session' AND NOT EXISTS (SELECT 1 FROM archived a WHERE a.dataset_id=memlane_catalog_identity(c.dataset_id) AND a.session_id=c.session_id)
	AND NOT EXISTS (SELECT 1 FROM capture_messages m WHERE m.session_id=c.session_id AND m.archive_state='deleted' AND memlane_catalog_identity(m.dataset_id)=memlane_catalog_identity(c.dataset_id))
)`

const rawSessionSource = `(WITH RECURSIVE ` + archiveSessionSummaries + rawHierarchy + `a.archive_title` + rawDirectoryTail

const rawSessionSourceFromMessages = `(WITH RECURSIVE ` + archiveSessionMessages + rawHierarchy + archiveMessageTitle + rawDirectoryTail

func (s *Server) rawDirectory() string {
	if s.cfg.RawSessionsFromMessages {
		return rawSessionSourceFromMessages
	}
	return rawSessionSource
}

const archivedSessionRows = ` FROM capture_messages m
	WHERE memlane_catalog_identity(m.dataset_id)=memlane_catalog_identity(?)
	AND EXISTS(SELECT 1 FROM registered_projects p WHERE memlane_catalog_identity(p.dataset_id)=memlane_catalog_identity(m.dataset_id)) AND m.session_id=? AND m.agent_id=? AND m.user_id=?
	AND m.archive_state='available'`

func (s *Server) readArchivedSession(ctx context.Context, sess rawItem, qaOffset, traceOffset, limit int, cursor string) (engine.SessionHistoryResult, string, error) {
	out := engine.SessionHistoryResult{Label: sess.Label, QAs: []engine.SessionQA{}, Traces: []engine.SessionTrace{}}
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
	args := []any{sess.DatasetID, sess.SessionID, sess.AgentID, sess.UserID}
	err = snapshot(ctx, s.cfg.Store, func(tx *sql.Tx) error {
		if cursor == "" {
			if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(m.message_row_id),0)"+archivedSessionRows, args...).Scan(&upper); err != nil {
				return err
			}
		}
		bounded := archivedSessionRows + " AND m.message_row_id<=?"
		countArgs := append(args, upper)
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(m.kind='capture_qa'),0),
			COALESCE(SUM(m.kind='capture_trace'),0)`+bounded, countArgs...).Scan(&out.MsgCount, &out.ToolCalls); err != nil {
			return err
		}
		pageQuery := `SELECT m.message_id,CAST(m.message_row_id AS TEXT),json_extract(m.payload_json,'$.content')` + bounded +
			" AND m.kind=? ORDER BY m.event_at,m.message_row_id LIMIT ? OFFSET ?"
		qaPage := strings.Replace(pageQuery, "SELECT ", `SELECT CASE
			WHEN m.archive_auxiliary_kind<>'' THEN ''
			WHEN m.archive_manual_requested_at<>'' THEN 'queued'
			WHEN m.delivery_purpose='archive_only' THEN 'available'
			ELSE '' END,m.archive_auxiliary_kind,`, 1)
		out.QAs, err = readRows(ctx, tx, qaPage, append(countArgs, "capture_qa", limit, qaOffset), func(row rowScanner) (engine.SessionQA, error) {
			var id, body string
			var item engine.SessionQA
			if err := row.Scan(&item.ManualExtractState, &item.AuxiliaryKind, &id, &item.ArchiveID, &body); err != nil {
				return item, err
			}
			var content struct {
				Question string `json:"question"`
				Answer   string `json:"answer"`
			}
			// A legacy body may contain fields of a different type. Other
			// rows in the session remain readable.
			_ = json.Unmarshal([]byte(body), &content)
			item.ID = id
			item.Question = truncateRunes(content.Question, 16000)
			item.Answer = truncateRunes(content.Answer, 16000)
			item.QuestionTruncated = item.Question != content.Question
			item.AnswerTruncated = item.Answer != content.Answer
			return item, nil
		})
		if err != nil {
			return err
		}
		out.Traces, err = readRows(ctx, tx, pageQuery, append(countArgs, "capture_trace", limit, traceOffset), func(row rowScanner) (engine.SessionTrace, error) {
			var id, archiveID, body string
			var item engine.SessionTrace
			if err := row.Scan(&id, &archiveID, &body); err != nil {
				return item, err
			}
			_ = json.Unmarshal([]byte(body), &item)
			item.ID, item.ArchiveID = id, archiveID
			name, status, errorText := truncateRunes(item.Name, 1024), truncateRunes(item.Status, 256), truncateRunes(item.Error, 12000)
			item.Truncated = name != item.Name || status != item.Status || errorText != item.Error
			item.Name, item.Status, item.Error = name, status, errorText
			for _, field := range []*json.RawMessage{&item.Params, &item.Result} {
				if len(*field) > 24000 {
					*field = json.RawMessage(`"预览已截断"`)
					item.Truncated = true
				}
			}
			return item, nil
		})
		return err
	})
	return out, s.cursors.encode(binding, []string{strconv.FormatInt(upper, 10)}), err
}

type archivedSessionQA struct {
	EntryID string
	QA      engine.SessionQA
}

func (s *Server) recentArchivedQA(ctx context.Context, datasetID, sessionID, agentID, userID string) ([]archivedSessionQA, error) {
	return readRows(ctx, s.cfg.Store.DB(), `SELECT COALESCE(m.entry_id,''), COALESCE(json_extract(m.payload_json,'$.content'),'') FROM capture_work_messages m
		WHERE memlane_catalog_identity(m.dataset_id)=memlane_catalog_identity(?)
		AND EXISTS(SELECT 1 FROM registered_projects p WHERE memlane_catalog_identity(p.dataset_id)=memlane_catalog_identity(m.dataset_id)) AND m.session_id=? AND m.agent_id=? AND m.user_id=? AND m.kind='capture_qa' AND m.archive_state='available' AND m.archive_auxiliary_kind=''
		ORDER BY m.event_at DESC,m.message_row_id DESC LIMIT 6`,
		[]any{datasetID, sessionID, agentID, userID}, func(row rowScanner) (archivedSessionQA, error) {
			var entryID, body string
			var item archivedSessionQA
			if err := row.Scan(&entryID, &body); err != nil {
				return item, err
			}
			item.EntryID = strings.TrimSpace(entryID)
			_ = json.Unmarshal([]byte(body), &item.QA)
			item.QA.Question = strings.TrimSpace(item.QA.Question)
			return item, nil
		})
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
	if err := s.managedDataset(ctx, ds); err != nil {
		writeDomainError(w, err)
		return
	}
	var id, content string
	err := s.cfg.Store.DB().QueryRowContext(ctx, "SELECT m.message_id,json_extract(m.payload_json,'$.content')"+
		archivedSessionRows+" AND m.kind=? AND m.message_row_id=?", ds, sid, agent, subject, kind, archiveID).Scan(&id, &content)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"archive_id": archiveID, "message_id": id, "kind": kind, "content": json.RawMessage(content)})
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
	project, err := s.cfg.Store.GetProject(ctx, r.PathValue("id"))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	if expectedDataset != domain.CatalogIdentityKey(project.DatasetID) {
		writeDomainError(w, domain.ErrConflict)
		return
	}
	if project.DatasetID == "" || domain.IsProtectedProject(project.Name, project.DatasetName) {
		writeDomainError(w, domain.ErrForbidden)
		return
	}
	scope.DatasetID = project.DatasetID
	if r.Method != http.MethodDelete {
		state, err := s.cfg.Store.CaptureArchiveCleanupState(ctx, scope)
		if err != nil {
			writeDomainError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"archive_deleted": true, "cache_cleanup": state})
		return
	}

	// Serialize with claim handoff so a stale worker cannot send a new write
	// after the cleanup has completed.
	s.inbox.claimMu.Lock()
	defer s.inbox.claimMu.Unlock()
	state, err := s.cfg.Store.EraseCaptureArchive(ctx, scope)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	if state == "pending" {
		s.inbox.Notify()
	}

	status := http.StatusAccepted
	if state == "complete" {
		status = http.StatusOK
	}
	writeJSON(w, status, map[string]any{"archive_deleted": true, "cache_cleanup": state})
}

func (s *Server) finishRawSessionCleanup(ctx context.Context, cleaner engine.SessionCacheCleaner, scope domain.CaptureArchiveScope) error {
	err := cleaner.DeleteSessionCache(ctx, engine.Scope{DatasetID: scope.DatasetID}, scope.SessionID)
	var outcome string
	switch {
	case err == nil:
		outcome = "complete"
	case errors.Is(err, engine.ErrConflict):
		outcome = "needs_review"
	default:
		if ctx.Err() == nil {
			log.Printf("gateway archive cache cleanup pending: %s", sanitizeError(err))
		}
		return nil
	}
	finish, cancelFinish := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancelFinish()
	return s.cfg.Store.SetCaptureArchiveCleanupOutcome(finish, scope, outcome)
}

func (s *Server) retryDueRawSessionCleanup(ctx context.Context, now time.Time) (bool, error) {
	cleaner, supported := s.cfg.Engine.(engine.SessionCacheCleaner)
	if !supported {
		return false, nil
	}
	s.registryMu.Lock()
	s.inbox.claimMu.Lock()
	if !s.inbox.heavySlotsAvailableLocked() {
		s.inbox.claimMu.Unlock()
		s.registryMu.Unlock()
		return false, nil
	}
	scope, ready, err := s.cfg.Store.ClaimDueCaptureArchiveCleanup(ctx,
		domain.FormatUTCMicro(now.Add(-rawSessionCleanupRetryInterval)), domain.FormatUTCMicro(now), s.inbox.allActiveDatasetsSnapshot())
	if err == nil && ready {
		s.inbox.markDatasetAllActive(scope.DatasetID)
	}
	s.inbox.claimMu.Unlock()
	s.registryMu.Unlock()
	if errors.Is(err, domain.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !ready {
		return true, nil
	}
	defer s.inbox.releaseDatasetAll(scope.DatasetID)
	return true, s.finishRawSessionCleanup(ctx, cleaner, scope)
}

func (s *Server) extractArchivedQA(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var input struct {
		AgentID   string `json:"agent_id"`
		UserID    string `json:"user_id"`
		ArchiveID string `json:"archive_id"`
	}
	if !decodeJSON(w, r, s.cfg.MaxBodyBytes, &input) {
		return
	}
	if input.AgentID == "" || input.UserID == "" || input.ArchiveID == "" {
		writeDomainError(w, domain.ErrInvalidArgument)
		return
	}
	s.registryMu.Lock()
	defer s.registryMu.Unlock()
	project, err := s.cfg.Store.GetProject(ctx, r.PathValue("id"))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	if project.DatasetID == "" || domain.IsProtectedProject(project.Name, project.DatasetName) {
		writeDomainError(w, domain.ErrForbidden)
		return
	}
	acl, err := s.cfg.Store.EvaluateProjectACL(ctx, project.ID, input.AgentID)
	if err != nil || acl.Access != domain.AccessMaintain {
		writeDomainError(w, domain.ErrForbidden)
		return
	}
	scope := domain.CaptureArchiveScope{DatasetID: project.DatasetID, SessionID: r.PathValue("sid"), AgentID: input.AgentID, UserID: input.UserID}
	queued, err := s.cfg.Store.QueueArchivedQA(ctx, project.ID, scope, []string{input.ArchiveID}, s.captureLimits())
	if errors.Is(err, domain.ErrInboxCapacityExceeded) {
		writeError(w, http.StatusInsufficientStorage, "inbox_capacity_exceeded", "capture inbox capacity limit reached")
		return
	}
	if err != nil {
		writeDomainError(w, err)
		return
	}
	s.inbox.Notify()
	writeJSON(w, http.StatusAccepted, map[string]any{"archive_qa_queued": queued})
}
