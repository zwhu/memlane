package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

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

type sessionHistoryResult struct {
	Label     string
	MsgCount  int
	ToolCalls int
	QAs       []sessionQA
	Traces    []sessionTrace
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
		return nil
	})
	return out, s.cursors.encode(binding, []string{strconv.FormatInt(upper, 10)}), err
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
