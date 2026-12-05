package domain

import (
	"context"
	"database/sql"
)

// SessionArchiveSubject identifies the archive projections affected by a message edit.
type SessionArchiveSubject struct {
	DatasetID, SessionID string
}

// ApplyMessageArchiveDeltaTx runs after the message mutation in the same transaction.
// Either subject can be empty for insertion or deletion.
func ApplyMessageArchiveDeltaTx(ctx context.Context, tx *sql.Tx, before, after SessionArchiveSubject) error {
	if before.SessionID != "" {
		if err := RecomputeSessionSummaryTx(ctx, tx, before.DatasetID, before.SessionID); err != nil {
			return err
		}
	}
	if after.SessionID != "" && after != before {
		return RecomputeSessionSummaryTx(ctx, tx, after.DatasetID, after.SessionID)
	}
	return nil
}

// RecomputeSessionSummaryTx updates every agent/user variant of the session.
func RecomputeSessionSummaryTx(ctx context.Context, tx *sql.Tx, datasetID, sessionID string) error {
	if err := requireIDs(datasetID, sessionID); err != nil {
		return err
	}
	if err := execSQL(ctx, tx, `UPDATE sessions SET status='deleted',archive_msg_count=0,qa_count=0,trace_count=0,
		child_count=0,parent_session_id='',root_session_id=session_id,nesting_depth=0,is_top_level=1,
		title='',title_priority=2,title_event_at='',title_row_id=0,auxiliary_kind='',subagent_role='',
		started_at='',last_activity_at='',sort_ts_desc_key=0
		WHERE dataset_id=? AND session_id=? AND status='archived'`, datasetID, sessionID); err != nil {
		return err
	}
	if err := execSQL(ctx, tx, `WITH archived AS (
		SELECT *,memlane_v30_sort(event_at) AS sort_key FROM messages WHERE dataset_id=? AND session_id=?
		AND kind IN ('capture_qa','capture_trace') AND archive_state IN ('available','legacy_missing')
	), times AS (
		SELECT DISTINCT agent_id,user_id,
			first_value(event_at) OVER timeline AS last_at,
			last_value(event_at) OVER timeline AS first_at,
			first_value(sort_key) OVER timeline AS last_sort_key
		FROM archived WINDOW timeline AS (PARTITION BY agent_id,user_id ORDER BY sort_key,row_id DESC
			ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING)
	), titles AS (
		SELECT *, json_extract(meta_json,'$.archive_title') AS archive_title,
		row_number() OVER(PARTITION BY agent_id,user_id ORDER BY auxiliary_kind<>'',sort_key DESC,row_id) AS rank
		FROM archived WHERE kind='capture_qa' AND archive_state='available' AND json_extract(meta_json,'$.archive_title')<>''
	)
	INSERT INTO sessions(dataset_id,session_id,agent_id,user_id,project_id,parent_session_id,subagent_role,
		title,title_priority,title_event_at,title_row_id,auxiliary_kind,status,archive_msg_count,qa_count,trace_count,
		started_at,last_activity_at,sort_ts_desc_key,updated_at)
	SELECT a.dataset_id,a.session_id,a.agent_id,a.user_id,max(a.project_id),
		coalesce(max(json_extract(a.meta_json,'$.archive_parent_id')),''),
		coalesce(max(json_extract(a.meta_json,'$.archive_subagent_role')),''),
		coalesce(t.archive_title,''),coalesce(t.auxiliary_kind<>'',2),coalesce(t.event_at,''),coalesce(t.row_id,0),
		CASE WHEN min(a.auxiliary_kind)=max(a.auxiliary_kind) THEN min(a.auxiliary_kind) ELSE '' END,
		'archived',count(*),sum(a.kind='capture_qa' AND a.archive_state='available'),
		sum(a.kind='capture_trace' AND a.archive_state='available'),times.first_at,times.last_at,times.last_sort_key,max(a.updated_at)
	FROM archived a JOIN times USING(agent_id,user_id)
	LEFT JOIN titles t ON t.agent_id=a.agent_id AND t.user_id=a.user_id AND t.rank=1
	GROUP BY a.agent_id,a.user_id
	ON CONFLICT(dataset_id,session_id,agent_id,user_id) DO UPDATE SET
		project_id=excluded.project_id,parent_session_id=excluded.parent_session_id,subagent_role=excluded.subagent_role,
		title=excluded.title,title_priority=excluded.title_priority,title_event_at=excluded.title_event_at,title_row_id=excluded.title_row_id,
		auxiliary_kind=excluded.auxiliary_kind,status=excluded.status,archive_msg_count=excluded.archive_msg_count,
		qa_count=excluded.qa_count,trace_count=excluded.trace_count,started_at=excluded.started_at,
		last_activity_at=excluded.last_activity_at,sort_ts_desc_key=excluded.sort_ts_desc_key,updated_at=excluded.updated_at`, datasetID, sessionID); err != nil {
		return err
	}

	return execSQL(ctx, tx, `WITH RECURSIVE archived AS MATERIALIZED (
		SELECT session_id,agent_id,user_id,parent_session_id,auxiliary_kind FROM sessions
		WHERE dataset_id=? AND status='archived' AND archive_msg_count>0
		AND (agent_id,user_id) IN (SELECT agent_id,user_id FROM sessions WHERE dataset_id=? AND session_id=?)
	), ancestors AS (
		SELECT session_id,agent_id,user_id,session_id AS root_id,parent_session_id,
			0 AS depth,json_array(session_id) AS visited FROM archived
		UNION ALL
		SELECT a.session_id,a.agent_id,a.user_id,p.session_id,p.parent_session_id,
			a.depth+1,json_insert(a.visited,'$[#]',p.session_id)
		FROM ancestors a JOIN archived p ON p.session_id=a.parent_session_id AND p.agent_id=a.agent_id AND p.user_id=a.user_id
		WHERE a.depth<32 AND NOT EXISTS (SELECT 1 FROM json_each(a.visited) WHERE value=p.session_id)
	), roots AS (
		SELECT session_id,agent_id,user_id,root_id,max(depth) AS depth FROM ancestors GROUP BY session_id,agent_id,user_id
	), children AS (
		SELECT parent_session_id,agent_id,user_id,count(*) AS n FROM archived
		WHERE auxiliary_kind<>'codex_title' GROUP BY parent_session_id,agent_id,user_id
	)
	UPDATE sessions AS s SET root_session_id=r.root_id,nesting_depth=r.depth,is_top_level=(r.depth=0),child_count=coalesce(c.n,0)
	FROM roots r LEFT JOIN children c ON c.parent_session_id=r.session_id AND c.agent_id=r.agent_id AND c.user_id=r.user_id
	WHERE s.dataset_id=? AND s.session_id=r.session_id AND s.agent_id=r.agent_id AND s.user_id=r.user_id
	AND (s.root_session_id<>r.root_id OR s.nesting_depth<>r.depth OR s.is_top_level<>(r.depth=0) OR s.child_count<>coalesce(c.n,0))`, datasetID, datasetID, sessionID, datasetID)
}
