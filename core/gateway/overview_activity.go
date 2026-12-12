package gateway

import (
	"context"
	"encoding/json"
	"time"
)

// activityRun is one row of the overview activity feed ("pipeline_runs").
// The native store has no pipeline-run table, so capture and extraction
// activity is projected from the session directory and its archived QA.
type activityRun struct {
	ID                string `json:"id"`
	RunID             string `json:"pipeline_run_id"`
	ParentID          string `json:"parent_operation_id"`
	DatasetID         string `json:"dataset_id"`
	Kind              string `json:"kind"`
	Pipeline          string `json:"pipeline_name"`
	Operation         string `json:"operation_name"`
	Status            string `json:"status"`
	Outcome           string `json:"outcome"`
	Background        bool   `json:"background"`
	ErrorClass        string `json:"error_class"`
	Origin            string `json:"origin"`
	ExtractBridgeKind string `json:"extract_bridge_kind,omitempty"`
	ExtractProvider   string `json:"extract_provider,omitempty"`
	ExtractModel      string `json:"extract_model,omitempty"`
	CreatedAt         string `json:"created_at"`
	StartedAt         string `json:"started_at"`
	EndedAt           string `json:"ended_at"`
}

const activityExtractRunning = `('claimed','dispatched','engine_waiting','engine_started')`
const activityExtractFailed = `('failed_permanent','paused_config_error','evidence_rejected')`
const activityExtractDone = `('succeeded','reviewed_empty')`

// loadActivityRuns emits, for each of the most recently active top-level
// sessions of active projects, one capture run and — once extraction has
// started for any of its QA — one extraction run with an honest state.
// QA that is only queued (e.g. waiting for the session-end fallback) has no
// extraction run yet.
func (out *overviewSnapshot) loadActivityRuns(ctx context.Context, db sqlRead, limit int) error {
	type sessionActivity struct {
		dataset, session, agent, user, lastActivity     string
		stateRank                                       int
		sortKey                                         int64
		startedAt, errorCode                            string
		extractBridgeKind, extractProvider, extractModel string
	}
	rows, err := readRows(ctx, db, `WITH top AS (
		SELECT s.dataset_id,s.session_id,s.agent_id,s.user_id,s.last_activity_at,s.sort_ts_desc_key
		FROM sessions s JOIN projects p ON p.dataset_id=s.dataset_id AND p.status='active' AND p.kind='project'
		WHERE s.is_top_level=1 AND s.status<>'deleted' AND s.auxiliary_kind<>'codex_title' AND (s.qa_count>0 OR s.trace_count>0)
		ORDER BY s.sort_ts_desc_key,s.dataset_id,s.user_id,s.agent_id,s.session_id LIMIT ?1),
	candidates AS (
		SELECT m.dataset_id,m.session_id,m.agent_id,m.user_id,m.row_id,
			CASE
				WHEN m.extract_phase IN `+activityExtractRunning+` THEN 1
				WHEN m.extract_result_unknown=1 THEN 2
				WHEN m.extract_phase IN `+activityExtractFailed+` THEN 3
				WHEN m.extract_phase='retry_backoff' THEN 4
				WHEN m.extract_phase IN `+activityExtractDone+` THEN 5
				ELSE 0
			END AS state_rank,
			memlane_v30_sort(m.updated_at) AS sort_key,
			coalesce(nullif(json_extract(m.meta_json,'$.extract_dispatched_at'),''),nullif(json_extract(m.meta_json,'$.extract_engine_started_at'),''),'') AS started_at,
			coalesce(json_extract(m.meta_json,'$.extract_error_code'),'') AS error_code,
			coalesce(json_extract(m.meta_json,'$.extract_bridge_kind'),'') AS extract_bridge_kind,
			coalesce(json_extract(m.meta_json,'$.extract_provider'),'') AS extract_provider,
			coalesce(json_extract(m.meta_json,'$.extract_model'),'') AS extract_model
		FROM top t JOIN messages m ON m.dataset_id=t.dataset_id AND m.session_id=t.session_id AND m.agent_id=t.agent_id
			AND m.user_id=t.user_id AND m.archive_state='available' AND m.kind='capture_qa' AND m.auxiliary_kind=''
	),
	ranked AS (
		SELECT dataset_id,session_id,agent_id,user_id,state_rank,sort_key,started_at,error_code,
			extract_bridge_kind,extract_provider,extract_model,
			row_number() OVER (
				PARTITION BY dataset_id,session_id,agent_id,user_id
				ORDER BY state_rank ASC,sort_key ASC,(error_code='') ASC,row_id DESC
			) AS rn
		FROM candidates
		WHERE state_rank>0
	)
	SELECT t.dataset_id,t.session_id,t.agent_id,t.user_id,t.last_activity_at,
		coalesce(r.state_rank,0),coalesce(r.sort_key,0),coalesce(r.started_at,''),coalesce(r.error_code,''),
		coalesce(r.extract_bridge_kind,''),coalesce(r.extract_provider,''),coalesce(r.extract_model,'')
	FROM top t LEFT JOIN ranked r ON r.dataset_id=t.dataset_id AND r.session_id=t.session_id
		AND r.agent_id=t.agent_id AND r.user_id=t.user_id AND r.rn=1
	ORDER BY t.sort_ts_desc_key,t.dataset_id,t.user_id,t.agent_id,t.session_id`, []any{limit + 1},
		func(row rowScanner) (sessionActivity, error) {
			var a sessionActivity
			err := row.Scan(&a.dataset, &a.session, &a.agent, &a.user, &a.lastActivity,
				&a.stateRank, &a.sortKey, &a.startedAt, &a.errorCode,
				&a.extractBridgeKind, &a.extractProvider, &a.extractModel)
			return a, err
		})
	if err != nil {
		return err
	}
	out.PipelineRunsMore = len(rows) > limit
	rows = rows[:min(limit, len(rows))]
	out.PipelineRuns = make([]activityRun, 0, 2*len(rows))
	for _, a := range rows {
		key, err := json.Marshal([]string{a.dataset, a.session, a.agent, a.user})
		if err != nil {
			return err
		}
		capture := "capture:" + string(key)
		out.PipelineRuns = append(out.PipelineRuns, activityRun{ID: capture, RunID: capture, DatasetID: a.dataset,
			Kind: "capture", Pipeline: "add", Operation: "add", Status: "captured", Outcome: "succeeded",
			Origin: a.agent, CreatedAt: a.lastActivity})
		if a.stateRank == 0 || a.sortKey == 0 {
			continue
		}
		at := time.Unix(0, -a.sortKey).UTC()
		ts := at.Format(time.RFC3339Nano)
		startedAt := ts
		if parsed, ok := parseActivityTimestamp(a.startedAt); ok && !parsed.After(at) {
			startedAt = parsed.UTC().Format(time.RFC3339Nano)
		}
		run := activityRun{ID: "extraction:" + string(key), DatasetID: a.dataset, Kind: "extraction", Pipeline: "cognify",
			Operation: "cognify", Origin: a.agent, CreatedAt: ts, StartedAt: startedAt}
		run.RunID = run.ID
		// Precedence keeps unresolved work visible: a running or unknown attempt
		// outranks an earlier failure, which outranks earlier successes, while
		// binding timestamp, start time, and error code strictly to the winning state.
		switch a.stateRank {
		case 1:
			run.Status = "processing"
		case 2:
			// Started but the result still needs reconciliation; never report it as done or failed.
			run.Status, run.Background = "result_unknown", true
		case 3:
			run.Status, run.Outcome, run.ErrorClass, run.EndedAt = "failed", "failed", a.errorCode, ts
			run.ExtractBridgeKind, run.ExtractProvider, run.ExtractModel = a.extractBridgeKind, a.extractProvider, a.extractModel
		case 4:
			run.Status = "retrying"
		case 5:
			run.Status, run.Outcome, run.EndedAt = "succeeded", "succeeded", ts
		default:
			continue
		}
		out.PipelineRuns = append(out.PipelineRuns, run)
	}
	return nil
}

func parseActivityTimestamp(raw string) (time.Time, bool) {
	if raw == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t, true
	}
	return time.Time{}, false
}
