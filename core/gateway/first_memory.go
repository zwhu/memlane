package gateway

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"time"

	"github.com/zwhu/memlane/core/domain"
)

type firstMemoryProgress struct {
	State     string `json:"state"`
	ProjectID string `json:"project_id,omitempty"`
	DatasetID string `json:"dataset_id,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	UserID    string `json:"user_id,omitempty"`
	AgentID   string `json:"agent_id,omitempty"`
	DocID     string `json:"doc_id,omitempty"`
}

func (s *Server) firstMemory(w http.ResponseWriter, r *http.Request) {
	since, err := time.Parse(time.RFC3339Nano, r.URL.Query().Get("since"))
	if err != nil || since.IsZero() {
		writeDomainError(w, domain.ErrInvalidArgument)
		return
	}
	var progress firstMemoryProgress
	err = snapshot(r.Context(), s.cfg.Store, func(tx *sql.Tx) error {
		return progress.read(r.Context(), tx, since)
	})
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, progress)
}

const onboardingQA = `m.record_kind='message' AND m.kind='capture_qa' AND m.archive_state='available'
AND m.archive_auxiliary_kind='' AND m.archive_subagent_role='' AND m.archive_parent_id=''
AND m.agent_id<>'' AND m.user_id<>'' AND m.session_id<>''`

func (p *firstMemoryProgress) read(ctx context.Context, tx *sql.Tx, since time.Time) error {
	// The claim index narrows each status to the onboarding time window. Use
	// admission time, not the host-supplied event timestamp or the last retry.
	var created string
	err := tx.QueryRowContext(ctx, `SELECT project.id,project.dataset_id,m.session_id,m.user_id,m.agent_id,m.created_at
	FROM conversation m INDEXED BY idx_capture_messages_claim JOIN registered_projects project ON project.id=m.project_id
	WHERE `+onboardingQA+` AND m.status IN ('pending','processing','succeeded','failed','unconfirmed')
	AND m.created_at>=? AND memlane_catalog_identity(project.dataset_id)=memlane_catalog_identity(m.dataset_id)
	ORDER BY m.created_at,m.message_row_id LIMIT 1`, domain.FormatUTCMicro(since)).
		Scan(&p.ProjectID, &p.DatasetID, &p.SessionID, &p.UserID, &p.AgentID, &created)
	if errors.Is(err, sql.ErrNoRows) {
		p.State = "waiting_session"
		return nil
	}
	if err != nil {
		return err
	}

	// An earlier session can finish without producing knowledge. Look for the
	// earliest published, readable lesson across all new captures before
	// falling back to the first session's own extraction receipts.
	err = p.readFirstLesson(ctx, tx, since)
	if err == nil {
		p.State = "ready"
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	// A session's work can span several batches. Retain the exact archive
	// identity when checking activity, including after a second host connects.
	err = tx.QueryRowContext(ctx, `SELECT CASE
	WHEN MAX(extract_result_unknown OR status='unconfirmed') THEN 'unknown'
	WHEN MAX(extract_work_phase IN ('claimed','dispatched','engine_waiting','engine_started')) THEN 'processing'
	WHEN MAX(extract_work_phase IN ('queued','debouncing')) THEN 'queued'
	WHEN MAX(extract_work_phase='failed') THEN 'failed'
	WHEN MAX(status='failed') THEN 'capture_failed'
	WHEN MAX(extract_work_phase='succeeded') THEN 'finished'
	ELSE 'captured' END
	FROM conversation m WHERE `+onboardingQA+` AND m.session_id=? AND m.user_id=? AND m.agent_id=?
	AND m.project_id=? AND memlane_catalog_identity(m.dataset_id)=memlane_catalog_identity(?) AND m.created_at>=?`,
		p.SessionID, p.UserID, p.AgentID, p.ProjectID, p.DatasetID, created).Scan(&p.State)
	if err != nil {
		return err
	}

	if p.State == "finished" {
		var published string
		err = tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT publish_phase FROM catalog_dataset_states
			WHERE publish_phase IS NOT NULL AND memlane_catalog_identity(dataset_id)=?1
			ORDER BY (dataset_id=?1) DESC,publish_updated_at DESC,dataset_id LIMIT 1),'')`,
			domain.CatalogIdentityKey(p.DatasetID)).Scan(&published)
		p.State = "publishing"
		switch published {
		case "ok":
			p.State = "no_memory"
		case "failed":
			p.State = "publish_failed"
		}
		return err
	}
	return nil
}

func (p *firstMemoryProgress) readFirstLesson(ctx context.Context, tx *sql.Tx, since time.Time) error {
	// Only the catalog projector can resolve session_id from a unique
	// session_learnings tag. A session without source QA IDs is usable when
	// the archive proves one host subject. The official cache user ID is an
	// engine identity and must not substitute for the archive subject.
	// Keep the document-side key bare for the indexed dataset/time lookup.
	// Older snapshots retain the actual spelling needed by the body reader.
	return tx.QueryRowContext(ctx, `SELECT project.id,d.dataset_id,d.session_id,qa.user_id,qa.agent_id,d.doc_id
	FROM registered_projects project CROSS JOIN catalog d
	JOIN conversation qa ON qa.message_row_id=(
		SELECT m.message_row_id FROM conversation m WHERE `+onboardingQA+`
			AND m.project_id=project.id AND m.session_id=d.session_id AND m.receipt_status='saved' AND m.entry_id<>''
			AND (m.dataset_id=project.dataset_id OR memlane_catalog_identity(m.dataset_id)=memlane_catalog_identity(project.dataset_id))
			AND m.created_at>=?1 AND m.created_at<=substr(d.created_at_ns,1,26)||'+00:00'
			AND (d.source_qa_ids_json IN ('[]','null') OR EXISTS (
				SELECT 1 FROM json_each(d.source_qa_ids_json) WHERE value=m.entry_id))
		LIMIT 1)
	WHERE `+visibleDocument+` AND d.dataset_id IN (
		SELECT project.dataset_id UNION SELECT memlane_catalog_identity(project.dataset_id)
		UNION SELECT ds.dataset_id FROM catalog_dataset_states ds
			WHERE ds.has_snapshot=1 AND memlane_catalog_identity(ds.dataset_id)=memlane_catalog_identity(project.dataset_id)
	) AND d.kind='knowledge' AND d.is_knowledge=1
	AND d.common_category='' AND d.sort_ts_desc_key<=?2 AND d.created_at_ns>=?3 AND d.session_id<>''
	AND NOT EXISTS (SELECT 1 FROM conversation owner WHERE owner.record_kind='message'
		AND owner.session_id=d.session_id AND (owner.agent_id<>qa.agent_id OR owner.user_id<>qa.user_id)
		AND owner.agent_id<>'' AND owner.user_id<>'' AND owner.kind IN ('capture_qa','capture_trace')
		AND memlane_catalog_identity(owner.dataset_id)=memlane_catalog_identity(project.dataset_id))
	ORDER BY d.created_at_ns,d.doc_id,project.id LIMIT 1`, domain.FormatUTCMicro(since), -since.UnixNano(), domain.FormatUTCNS(since)).
		Scan(&p.ProjectID, &p.DatasetID, &p.SessionID, &p.UserID, &p.AgentID, &p.DocID)
}
