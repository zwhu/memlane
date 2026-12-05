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

func (s *Server) rawDirectory() string {
	if s.cfg.Unified != nil {
		return s.cfg.Unified.RawSessionDirectory()
	}
	return domain.RawSessionDirectory(s.cfg.RawSessionsFromMessages)
}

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
	scope := domain.CaptureArchiveScope{DatasetID: sess.DatasetID, SessionID: sess.SessionID, AgentID: sess.AgentID, UserID: sess.UserID}
	var db *sql.DB
	if s.cfg.Unified != nil {
		db = s.cfg.Unified.Reader()
	} else {
		db = s.cfg.Store.DB()
	}
	err = snapshotDB(ctx, db, func(tx *sql.Tx) error {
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
		for _, row := range qaRows {
			item := engine.SessionQA{ManualExtractState: row.ManualState, AuxiliaryKind: row.AuxiliaryKind, ArchiveID: row.ArchiveID}
			id, body := row.ID, row.Body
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
			out.QAs = append(out.QAs, item)
		}
		traceRows, err := domain.ReadArchivedSessionPage(ctx, tx, scope, "capture_trace", upper, limit, traceOffset)
		if err != nil {
			return err
		}
		for _, row := range traceRows {
			var item engine.SessionTrace
			id, archiveID, body := row.ID, row.ArchiveID, row.Body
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
			out.Traces = append(out.Traces, item)
		}
		return nil
	})
	return out, s.cursors.encode(binding, []string{strconv.FormatInt(upper, 10)}), err
}

type archivedSessionQA struct {
	EntryID string
	QA      engine.SessionQA
}

func (s *Server) recentArchivedQA(ctx context.Context, datasetID, sessionID, agentID, userID string) ([]archivedSessionQA, error) {
	rows, err := s.cfg.Store.RecentArchivedQA(ctx, datasetID, sessionID, agentID, userID)
	if err != nil {
		return nil, err
	}
	var items []archivedSessionQA
	for _, row := range rows {
		var item archivedSessionQA
		entryID, body := row.ID, row.Body
		item.EntryID = strings.TrimSpace(entryID)
		_ = json.Unmarshal([]byte(body), &item.QA)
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
	if err := s.managedDataset(ctx, ds); err != nil {
		writeDomainError(w, err)
		return
	}
	var id, content string
	var err error
	if s.cfg.Unified != nil {
		id, content, err = s.cfg.Unified.ArchivedSessionMessage(ctx, ds, sid, agent, subject, kind, archiveID)
	} else {
		id, content, err = s.cfg.Store.ArchivedSessionMessage(ctx, ds, sid, agent, subject, kind, archiveID)
	}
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
