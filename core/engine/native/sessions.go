package native

import (
	"context"
	"database/sql"
	"encoding/json"
	"regexp"
	"strings"

	"github.com/zwhu/memlane/core/engine"
)

var (
	sessionRequest      = regexp.MustCompile(`(?is)<USER_REQUEST>\s*(.*?)\s*</USER_REQUEST>`)
	sessionIgnoredBlock = []*regexp.Regexp{
		regexp.MustCompile(`(?is)<ADDITIONAL_METADATA>.*?</ADDITIONAL_METADATA>`),
		regexp.MustCompile(`(?is)<ADDITIONAL_METADATA>.*$`),
		regexp.MustCompile(`(?is)<USER_SETTINGS_CHANGE>.*?</USER_SETTINGS_CHANGE>`),
		regexp.MustCompile(`(?is)<USER_SETTINGS_CHANGE>.*$`),
		regexp.MustCompile(`(?i)</?USER_REQUEST>`),
	}
)

func truncateRunes(text string, limit int) (string, bool) {
	for offset := range text {
		if limit == 0 {
			return text[:offset], true
		}
		limit--
	}
	return text, false
}
func cleanSessionLabel(raw string) string {
	text := strings.TrimSpace(raw)
	if m := sessionRequest.FindStringSubmatch(text); len(m) == 2 {
		text = m[1]
	}
	for _, pattern := range sessionIgnoredBlock {
		text = pattern.ReplaceAllString(text, "")
	}
	label, _ := truncateRunes(strings.TrimSpace(text), 120)
	return label
}
func parsePayload(payload string) (map[string]any, error) {
	var nested string
	if len(payload) > 0 && payload[0] == '"' {
		if err := json.Unmarshal([]byte(payload), &nested); err != nil {
			return nil, err
		}
		payload = nested
	}
	return objectJSON(payload)
}
func agentFromPayload(payload string) (string, error) {
	meta, err := parsePayload(payload)
	return field(meta, "agent_id"), err
}
func formatQA(entry map[string]any) string {
	return "## Question\n\n" + field(entry, "question") + "\n\n## Answer\n\n" + field(entry, "answer")
}

func resolveSession(ctx context.Context, tx *sql.Tx, ref engine.SessionRef) (string, error) {
	if ref.DatasetID != "" {
		return ref.DatasetID, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT dataset_id FROM raw_entries WHERE user_id=? AND session_id=? LIMIT 2`, ref.UserID, ref.SessionID)
	if err != nil {
		return "", err
	}
	ds, err := collectRows(rows, func(rows *sql.Rows) (string, error) { var id string; err := rows.Scan(&id); return id, err })
	if err != nil || len(ds) == 0 {
		return "", err
	}
	if len(ds) > 1 {
		return "", engine.ErrConflict
	}
	return ds[0], nil
}
func readSessionInfo(ctx context.Context, tx *sql.Tx, ref engine.SessionRef) (engine.SessionCacheInfo, error) {
	info := engine.SessionCacheInfo{}
	args := []any{ref.DatasetID, ref.UserID, ref.SessionID}
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE kind='qa'),count(*) FILTER (WHERE kind='trace') FROM raw_entries WHERE dataset_id=? AND user_id=? AND session_id=?`, args...).Scan(&info.MsgCount, &info.ToolCalls); err != nil {
		return info, err
	}
	if info.MsgCount == 0 {
		return info, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT payload_json FROM raw_entries WHERE dataset_id=? AND user_id=? AND session_id=? AND kind='qa' ORDER BY created_at,id`, args...)
	if err != nil {
		return info, err
	}
	defer rows.Close()
	for rows.Next() {
		var payload string
		if err := rows.Scan(&payload); err != nil {
			return info, err
		}
		entry, err := parsePayload(payload)
		if err != nil {
			return info, err
		}
		if info.Label = cleanSessionLabel(field(entry, "question")); info.Label != "" {
			break
		}
	}
	return info, rows.Err()
}
func (e *Engine) HydrateSessionsFromCache(ctx context.Context, refs []engine.SessionRef) (map[engine.SessionRef]engine.SessionCacheInfo, error) {
	end, err := e.begin()
	if err != nil {
		return nil, err
	}
	defer end()
	out := make(map[engine.SessionRef]engine.SessionCacheInfo, len(refs))
	err = e.store.WithReadTx(ctx, func(tx *sql.Tx) error {
		for _, ref := range refs {
			ds, err := resolveSession(ctx, tx, ref)
			if err != nil {
				return err
			}
			if ds == "" {
				continue
			}
			lookup := ref
			lookup.DatasetID = ds
			info, err := readSessionInfo(ctx, tx, lookup)
			if err != nil {
				return err
			}
			if info.MsgCount+info.ToolCalls > 0 {
				out[ref] = info
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
func (e *Engine) ReadSessionHistory(ctx context.Context, req engine.SessionHistoryRequest) (engine.SessionHistoryResult, error) {
	out := engine.SessionHistoryResult{QAs: []engine.SessionQA{}, Traces: []engine.SessionTrace{}}
	end, err := e.begin()
	if err != nil {
		return out, err
	}
	defer end()
	limit := pageLimit(req.Limit, 20)
	err = e.store.WithReadTx(ctx, func(tx *sql.Tx) error {
		ref := engine.SessionRef{DatasetID: req.DatasetID, UserID: req.UserID, SessionID: req.SessionID}
		ds, err := resolveSession(ctx, tx, ref)
		if err != nil || ds == "" {
			return err
		}
		ref.DatasetID = ds
		info, err := readSessionInfo(ctx, tx, ref)
		if err != nil {
			return err
		}
		out.Label, out.MsgCount, out.ToolCalls = info.Label, info.MsgCount, info.ToolCalls
		const page = `SELECT id,payload_json FROM raw_entries WHERE dataset_id=? AND user_id=? AND session_id=? AND kind=? ORDER BY created_at,id LIMIT ? OFFSET ?`
		rows, err := tx.QueryContext(ctx, page, ds, ref.UserID, ref.SessionID, "qa", limit, max(req.QAOffset, 0))
		if err != nil {
			return err
		}
		out.QAs, err = collectRows(rows, func(rows *sql.Rows) (engine.SessionQA, error) {
			var qa engine.SessionQA
			var payload string
			if err := rows.Scan(&qa.ID, &payload); err != nil {
				return qa, err
			}
			meta, err := parsePayload(payload)
			if err != nil {
				return qa, err
			}
			if id := field(meta, "qa_id"); id != "" {
				qa.ID = id
			}
			qa.Question, qa.QuestionTruncated = truncateRunes(field(meta, "question"), 32000)
			qa.Answer, qa.AnswerTruncated = truncateRunes(field(meta, "answer"), 32000)
			qa.AuxiliaryKind = field(meta, "auxiliary_kind")
			qa.ManualExtractState = field(meta, "manual_extract_state")
			qa.ArchiveID = field(meta, "archive_id")
			return qa, nil
		})
		if err != nil {
			return err
		}
		rows, err = tx.QueryContext(ctx, page, ds, ref.UserID, ref.SessionID, "trace", limit, max(req.TraceOffset, 0))
		if err != nil {
			return err
		}
		out.Traces, err = collectRows(rows, func(rows *sql.Rows) (engine.SessionTrace, error) {
			var trace engine.SessionTrace
			var id, payload string
			if err := rows.Scan(&id, &payload); err != nil {
				return trace, err
			}
			if len(payload) > 0 && payload[0] == '"' {
				var nested string
				if err := json.Unmarshal([]byte(payload), &nested); err != nil {
					return trace, err
				}
				payload = nested
			}
			err := json.Unmarshal([]byte(payload), &trace)
			if trace.ID == "" {
				trace.ID = id
			}
			return trace, err
		})
		return err
	})
	if out.QAs == nil {
		out.QAs = []engine.SessionQA{}
	}
	if out.Traces == nil {
		out.Traces = []engine.SessionTrace{}
	}
	return out, err
}
func (e *Engine) DeleteSessionCache(ctx context.Context, scope engine.Scope, sessionID string) error {
	end, err := e.begin()
	if err != nil {
		return err
	}
	defer end()
	return e.store.WithWriteTx(ctx, func(tx *sql.Tx) error {
		ds := scope.DatasetID
		if err := requireDataset(ctx, tx, ds); err != nil {
			return err
		}
		const target = `dataset_id=? AND session_id=? AND (?='' OR user_id=?)`
		args := []any{ds, sessionID, scope.UserID, scope.UserID}
		var inFlight bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM extract_attempts a JOIN raw_entries r ON r.dataset_id=a.dataset_id
   WHERE r.dataset_id=? AND r.session_id=? AND (?='' OR r.user_id=?) AND a.phase IN ('engine_waiting','engine_started') AND (
    EXISTS(SELECT 1 FROM json_each(a.claimed_ids_json) WHERE value=r.id) OR
    EXISTS(SELECT 1 FROM extract_attempt_entries ee WHERE ee.attempt_id=a.attempt_id AND ee.raw_entry_id=r.id)
   ))`, args...).Scan(&inFlight)
		if err != nil {
			return err
		}
		if inFlight {
			return engine.ErrConflict
		}
		rows, err := tx.QueryContext(ctx, "SELECT id FROM raw_entries WHERE "+target, args...)
		if err != nil {
			return err
		}
		ids, err := collectRows(rows, func(rows *sql.Rows) (string, error) { var id string; err := rows.Scan(&id); return id, err })
		if err != nil || len(ids) == 0 {
			return err
		}
		if _, err := e.chunks.DeleteByRawEntriesTx(ctx, tx, ds, ids); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "DELETE FROM raw_entries WHERE "+target, args...)
		return err
	})
}
