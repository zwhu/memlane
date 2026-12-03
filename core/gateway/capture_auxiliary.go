package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/hooks"
)

func captureSubject(agent domain.Agent, requested string) string {
	if requested != "" {
		return requested
	}
	if agent.PrincipalID != "" {
		return agent.PrincipalID
	}
	return agent.ID
}

func exactCodexCapturePair(req captureRequest, agent domain.Agent, project domain.Project, pending pendingPrompt, manual bool) bool {
	return !manual && (req.Mode == "" || req.Mode == "automatic") && agent.Kind == hooks.HostCodex && req.Host == hooks.HostCodex &&
		req.Provenance.Transcript == "null" && !req.Provenance.ExplicitSource && !req.Provenance.Incomplete &&
		pending.Provenance.Transcript == "null" && !pending.Provenance.ExplicitSource &&
		captureSubject(agent, req.UserID) == captureSubject(agent, "") &&
		pending.ProjectID == project.ID && req.TurnID != "" && req.TurnID == pending.TurnID &&
		req.MessageID != "" && req.ParentSessionID == "" && req.SubagentRole == "" &&
		req.SourceMeta.ExternalMetadata["parent_session_id"] == nil && req.SourceMeta.ExternalMetadata["subagent_role"] == nil
}

func writeAuxiliaryCaptureReceipt(w http.ResponseWriter, c domain.AuxiliaryCaptureReceipt) {
	visible := c.ArchiveState == "available"
	response := map[string]any{"ok": true, "accepted": visible, "archived": visible,
		"queued": false, "deduplicated": true, "status": "archived_only", "capture_key": c.CaptureKey, "archive_id": c.ArchiveID,
		"auxiliary_kind": c.Kind, "delivery_purpose": c.DeliveryPurpose, "project_id": c.ProjectID, "dataset_id": c.DatasetID}
	if !visible {
		response["status"] = "deleted"
	} else if c.DeliveryPurpose == "qa" {
		response["status"] = c.Status
		if c.InboxID != "" {
			response["inbox_id"] = c.InboxID
		}
	}
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) replayAuxiliaryCapture(w http.ResponseWriter, ctx context.Context, req captureRequest, agent domain.Agent, project domain.Project, content any, manual bool, stopHash string) bool {
	if agent.Kind != hooks.HostCodex || req.SessionID == "" || req.MessageID == "" {
		return false
	}
	subject := captureSubject(agent, req.UserID)
	key := tupleDigest(agent.ID, project.DatasetID, subject, req.SessionID, req.MessageID, string(req.Kind))
	if keyOverride := firstCaptureKey(req); keyOverride != "" {
		key = tupleDigest(agent.ID, project.DatasetID, keyOverride)
	}
	c, err := s.cfg.Store.GetAuxiliaryCaptureReceipt(ctx, key)
	if errors.Is(err, domain.ErrNotFound) {
		return false
	}
	if err != nil {
		writeDomainError(w, err)
		return true
	}
	fields := content.(map[string]any)
	answer, _ := fields["answer"].(string)
	question, _ := fields["question"].(string)
	if c.ProjectID != project.ID || c.DatasetID != project.DatasetID || c.AgentID != agent.ID || c.UserID != subject ||
		c.SessionID != req.SessionID || c.TurnID != req.TurnID || c.MessageID != req.MessageID ||
		manual || (req.Mode != "" && req.Mode != "automatic") || req.Host != hooks.HostCodex || req.Provenance.Transcript != "null" || req.Provenance.ExplicitSource || req.Provenance.Incomplete ||
		c.StopHash != "" && c.StopHash != stopHash || c.AnswerHash != digest([]byte(answer)) || strings.TrimSpace(question) != "" && c.QuestionHash != digest([]byte(question)) {
		writeError(w, http.StatusConflict, "capture_conflict", "capture key already has another payload or scope")
		return true
	}
	// A repeated Submit can accompany Stop. Check its exact prompt too, since
	// generated timestamps may vary while a changed question is a conflict.
	if pending, ok := s.prompts.peekPending(agent.ID, req.SessionID, project.DatasetID, req.TurnID, req.MessageID); ok &&
		pending.TurnID == req.TurnID && pending.ProjectID == project.ID {
		if c.QuestionHash != digest([]byte(pending.Prompt)) || pending.Provenance.Transcript != "null" ||
			pending.Provenance.ExplicitSource || pending.Provenance.Incomplete {
			writeError(w, http.StatusConflict, "capture_conflict", "capture key already has another payload or scope")
			return true
		}
		s.prompts.ackPending(agent.ID, req.SessionID, pending)
	}
	if c.ArchiveState == "available" {
		s.clearHookErrorForProjectAgent(project.ID, agent.ID)
	}
	writeAuxiliaryCaptureReceipt(w, c)
	return true
}

func captureStopHash(req captureRequest, fields map[string]any) string {
	stable := make(map[string]any, len(fields))
	for key, value := range fields {
		if key != "question" && key != "time" {
			stable[key] = value
		}
	}
	encoded, _ := json.Marshal(struct {
		Content        map[string]any
		Source         engine.SourceMeta
		ParentID, Role string
	}{stable, req.SourceMeta, req.ParentSessionID, req.SubagentRole})
	return digest(encoded)
}

func (s *Server) knownCaptureSource(ctx context.Context, datasetID, sessionID string) (bool, error) {
	var known bool
	err := s.cfg.Store.DB().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM conversation
		WHERE record_kind='relation' AND dataset_id=?1 AND session_id=?2 AND (parent_session_id<>'' OR subagent_role<>''))
		OR EXISTS(SELECT 1 FROM conversation WHERE record_kind='session' AND dataset_id=?1 AND session_id=?2
			AND (parent_session_id<>'' OR subagent_role<>''))`, datasetID, sessionID).Scan(&known)
	return known, err
}

func firstCaptureKey(req captureRequest) string {
	if req.CaptureKey != "" {
		return req.CaptureKey
	}
	return req.IdempotencyKey
}
