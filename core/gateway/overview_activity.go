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
	ID         string `json:"id"`
	RunID      string `json:"pipeline_run_id"`
	ParentID   string `json:"parent_operation_id"`
	DatasetID  string `json:"dataset_id"`
	Kind       string `json:"kind"`
	Pipeline   string `json:"pipeline_name"`
	Operation  string `json:"operation_name"`
	Status     string `json:"status"`
	Outcome    string `json:"outcome"`
	Background bool   `json:"background"`
	ErrorClass string `json:"error_class"`
	Origin     string `json:"origin"`
	CreatedAt  string `json:"created_at"`
	StartedAt  string `json:"started_at"`
	EndedAt    string `json:"ended_at"`
}

const activityExtractRunning = `('claimed','dispatched','engine_waiting','engine_started')`
const activityExtractFailed = `('failed_permanent','paused_config_error')`
const activityExtractDone = `('succeeded','reviewed_empty')`

// loadActivityRuns emits, for each of the most recently active top-level
// sessions of active projects, one capture run and — once extraction has
// started for any of its QA — one extraction run with an honest state.
// QA that is only queued (e.g. waiting for the session-end fallback) has no
// extraction run yet.
func (out *overviewSnapshot) loadActivityRuns(ctx context.Context, db sqlRead, limit int) error {
	type sessionActivity struct {
		dataset, session, agent, user, lastActivity string
		running, failed, retrying, done, unknown    bool
		latestSort                                  int64
		errorCode                                   string
	}
	rows, err := readRows(ctx, db, `WITH top AS (
		SELECT s.dataset_id,s.session_id,s.agent_id,s.user_id,s.last_activity_at,s.sort_ts_desc_key
		FROM sessions s JOIN projects p ON p.dataset_id=s.dataset_id AND p.status='active' AND p.kind='project'
		WHERE s.is_top_level=1 AND s.status<>'deleted' AND s.auxiliary_kind<>'codex_title' AND (s.qa_count>0 OR s.trace_count>0)
		ORDER BY s.sort_ts_desc_key,s.dataset_id,s.user_id,s.agent_id,s.session_id LIMIT ?1)
	SELECT t.dataset_id,t.session_id,t.agent_id,t.user_id,t.last_activity_at,
		coalesce(max(m.extract_phase IN `+activityExtractRunning+`),0),
		coalesce(max(m.extract_phase IN `+activityExtractFailed+`),0),
		coalesce(max(m.extract_phase='retry_backoff'),0),
		coalesce(max(m.extract_phase IN `+activityExtractDone+`),0),
		coalesce(max(m.extract_result_unknown),0),
		coalesce(min(CASE WHEN m.extract_result_unknown=1 OR m.extract_phase IN `+activityExtractRunning+` OR m.extract_phase IN `+activityExtractFailed+`
			OR m.extract_phase IN `+activityExtractDone+` OR m.extract_phase='retry_backoff' THEN memlane_v30_sort(m.updated_at) END),0),
		coalesce(max(CASE WHEN m.extract_phase IN `+activityExtractFailed+` THEN coalesce(json_extract(m.meta_json,'$.extract_error_code'),'') END),'')
	FROM top t LEFT JOIN messages m ON m.dataset_id=t.dataset_id AND m.session_id=t.session_id AND m.agent_id=t.agent_id
		AND m.user_id=t.user_id AND m.archive_state='available' AND m.kind='capture_qa' AND m.auxiliary_kind=''
	GROUP BY t.dataset_id,t.session_id,t.agent_id,t.user_id
	ORDER BY t.sort_ts_desc_key,t.dataset_id,t.user_id,t.agent_id,t.session_id`, []any{limit + 1},
		func(row rowScanner) (sessionActivity, error) {
			var a sessionActivity
			err := row.Scan(&a.dataset, &a.session, &a.agent, &a.user, &a.lastActivity,
				&a.running, &a.failed, &a.retrying, &a.done, &a.unknown, &a.latestSort, &a.errorCode)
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
		if a.latestSort == 0 {
			continue
		}
		run := activityRun{ID: "extraction:" + string(key), DatasetID: a.dataset, Kind: "extraction", Pipeline: "cognify",
			Operation: "cognify", Origin: a.agent, CreatedAt: time.Unix(0, -a.latestSort).UTC().Format(time.RFC3339Nano)}
		run.RunID, run.StartedAt = run.ID, run.CreatedAt
		// Precedence keeps unresolved work visible: a running or unknown attempt
		// outranks an earlier failure, which outranks earlier successes.
		switch {
		case a.running:
			run.Status = "processing"
		case a.unknown:
			// Started but the result still needs reconciliation; never report it as done or failed.
			run.Status, run.Background = "result_unknown", true
		case a.failed:
			run.Status, run.Outcome, run.ErrorClass, run.EndedAt = "failed", "failed", a.errorCode, run.CreatedAt
		case a.retrying:
			run.Status = "retrying"
		case a.done:
			run.Status, run.Outcome, run.EndedAt = "succeeded", "succeeded", run.CreatedAt
		default:
			continue
		}
		out.PipelineRuns = append(out.PipelineRuns, run)
	}
	return nil
}
