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

const onboardingQA = `m.kind='capture_qa' AND m.archive_state='available'
AND m.auxiliary_kind='' AND coalesce(json_extract(m.meta_json,'$.archive_subagent_role'),'')=''
AND coalesce(json_extract(m.meta_json,'$.archive_parent_id'),'')=''
AND m.agent_id<>'' AND m.user_id<>'' AND m.session_id<>''`

const captureAdmissionAt = `coalesce(nullif(json_extract(m.meta_json,'$.capture_created_at'),''),m.event_at)`

func (p *firstMemoryProgress) read(ctx context.Context, tx *sql.Tx, since time.Time) error {
	// The claim index narrows each status to the onboarding time window. Use
	// admission time, not the host-supplied event timestamp or the last retry.
	var created string
	err := tx.QueryRowContext(ctx, `SELECT project.id,project.dataset_id,m.session_id,m.user_id,m.agent_id,`+captureAdmissionAt+`
		FROM messages m JOIN projects project ON project.id=m.project_id AND project.dataset_id=m.dataset_id
		WHERE `+onboardingQA+` AND project.kind='project' AND project.status='active' AND project.is_protected=0
		AND m.capture_phase<>'cancelled_project_removed' AND memlane_v30_sort(`+captureAdmissionAt+`)<=?
		ORDER BY memlane_v30_sort(`+captureAdmissionAt+`) DESC,m.row_id LIMIT 1`, -since.UnixNano()).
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
	WHEN MAX(extract_result_unknown OR capture_phase='historical_unknown') THEN 'unknown'
	WHEN MAX(extract_phase IN ('claimed','dispatched','engine_waiting','engine_started')) THEN 'processing'
	WHEN MAX(extract_phase IN ('queued','debouncing','retry_backoff')) THEN 'queued'
	WHEN MAX(extract_phase IN ('failed_permanent','paused_config_error')) THEN 'failed'
	WHEN MAX(capture_phase='failed') THEN 'capture_failed'
	WHEN MAX(extract_phase IN ('succeeded','reviewed_empty','in_session_committed')) THEN 'finished'
	ELSE 'captured' END
	FROM messages m WHERE `+onboardingQA+` AND m.session_id=? AND m.user_id=? AND m.agent_id=?
	AND m.project_id=? AND memlane_catalog_identity(m.dataset_id)=memlane_catalog_identity(?) AND memlane_v30_sort(`+captureAdmissionAt+`)<=memlane_v30_sort(?)`,
		p.SessionID, p.UserID, p.AgentID, p.ProjectID, p.DatasetID, created).Scan(&p.State)
	if err != nil {
		return err
	}

	if p.State == "finished" {
		var published string
		err = tx.QueryRowContext(ctx, `SELECT coalesce((SELECT status FROM ops_records
			WHERE kind='app_config' AND ref_id='catalog_publish' AND scope_id=? ORDER BY updated_at DESC LIMIT 1),'succeeded')`,
			domain.CatalogIdentityKey(p.DatasetID)).Scan(&published)
		switch published {
		case "failed":
			p.State = "publish_failed"
		case "pending":
			p.State = "publishing"
		default:
			p.State = "no_memory"
		}
		return err
	}
	return nil
}

func (p *firstMemoryProgress) readFirstLesson(ctx context.Context, tx *sql.Tx, since time.Time) error {
	return tx.QueryRowContext(ctx, `SELECT project.id,d.dataset_id,d.session_id,qa.user_id,qa.agent_id,d.id
	FROM projects project JOIN memories d ON d.dataset_id=project.dataset_id
	JOIN messages qa ON qa.row_id=(
		SELECT m.row_id FROM messages m WHERE `+onboardingQA+`
		AND m.project_id=project.id AND m.dataset_id=d.dataset_id AND m.session_id=d.session_id
		AND m.capture_phase='saved' AND m.entry_id<>''
		AND memlane_v30_sort(`+captureAdmissionAt+`)<=?1
		AND memlane_v30_sort(`+captureAdmissionAt+`)>=memlane_v30_sort(d.created_at)
		AND (json_array_length(d.source_message_ids_json)=0 OR EXISTS (
			SELECT 1 FROM json_each(d.source_message_ids_json) WHERE value=m.entry_id))
		ORDER BY m.row_id LIMIT 1)
	WHERE project.kind='project' AND project.status='active' AND project.is_protected=0
	AND d.kind IN ('memory','direct') AND d.lifecycle_state IN ('active','stale')
	AND memlane_v30_sort(d.created_at)<=?1 AND d.session_id<>''
	AND NOT EXISTS (SELECT 1 FROM messages other WHERE other.dataset_id=d.dataset_id AND other.session_id=d.session_id
		AND other.kind IN ('capture_qa','capture_trace') AND other.agent_id<>'' AND other.user_id<>''
		AND (other.agent_id<>qa.agent_id OR other.user_id<>qa.user_id))
	ORDER BY memlane_v30_sort(d.created_at) DESC,d.id LIMIT 1`, -since.UnixNano()).
		Scan(&p.ProjectID, &p.DatasetID, &p.SessionID, &p.UserID, &p.AgentID, &p.DocID)
}
