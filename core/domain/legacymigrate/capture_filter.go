package legacymigrate

const captureFilterDDL = `
CREATE TABLE IF NOT EXISTS capture_filter_events (
 id TEXT PRIMARY KEY, project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
 agent_id TEXT NOT NULL, host_kind TEXT NOT NULL, session_id TEXT NOT NULL,
 tool_name TEXT NOT NULL, rule TEXT NOT NULL, category TEXT NOT NULL, source TEXT NOT NULL,
 reason TEXT NOT NULL, next_action TEXT NOT NULL, occurred_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_capture_filter_project_time ON capture_filter_events(project_id,occurred_at DESC,id);
CREATE INDEX IF NOT EXISTS idx_capture_filter_time ON capture_filter_events(occurred_at DESC,id);
`

const captureFilterColumns = "filter_id,project_id,agent_id,host_kind,session_id,tool_name,rule,category,source,reason,next_action,occurred_at"
