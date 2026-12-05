package legacymigrate

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

type rememberArchiveFields struct{ EventAt, Title string }

const rememberCaptureOrigin = "mcp_remember"

func rememberArchiveContent(kind, payload string, legacy bool) (rememberArchiveFields, bool) {
	var envelope struct {
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal([]byte(payload), &envelope) != nil {
		return rememberArchiveFields{}, false
	}
	body := envelope.Content
	if legacy {
		var encoded string
		if json.Unmarshal(body, &encoded) == nil && encoded != "" {
			body = json.RawMessage(encoded)
		}
	}
	return validateRememberContent(kind, body)
}

func validateRememberContent(kind string, body json.RawMessage) (rememberArchiveFields, bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(body, &fields) != nil || fields == nil {
		return rememberArchiveFields{}, false
	}
	// Validate the fields used by archive readers. Return values and tool
	// parameters are arbitrary JSON, as are caller-defined extensions.
	textFields := []string{"time"}
	switch kind {
	case "capture_qa":
		textFields = append(textFields, "question", "answer", "prompt_time")
	case "capture_trace":
		textFields = append(textFields, "origin_function", "tool_name", "status", "error_message", "call_id")
	}
	values := make(map[string]string, len(textFields))
	for _, key := range textFields {
		if raw, exists := fields[key]; exists {
			var value *string
			if json.Unmarshal(raw, &value) != nil || value == nil {
				return rememberArchiveFields{}, false
			}
			values[key] = *value
		}
	}
	archive := rememberArchiveFields{}
	if event, err := time.Parse(time.RFC3339Nano, values["time"]); err == nil {
		archive.EventAt = FormatUTCMicro(event)
	}
	if kind == "capture_qa" {
		runes := []rune(strings.TrimSpace(values["question"]))
		archive.Title = string(runes[:min(len(runes), 160)])
	}
	return archive, true
}

type rememberArchiveMigration struct {
	available, missing, deleted, skipped int
}

func migrateRememberArchive(ctx context.Context, tx *sql.Tx) (rememberArchiveMigration, error) {
	var counts rememberArchiveMigration
	type candidate struct {
		rowID                                                                                  int64
		id, agent, dataset, project, user, session, key, kind, payload, created, receiptDigest string
		couldHaveWritten                                                                       bool
	}
	var after int64
	for {
		batch, err := queryList(ctx, tx, func(row scanner) (candidate, error) {
			var c candidate
			err := row.Scan(&c.rowID, &c.id, &c.agent, &c.dataset, &c.project, &c.user, &c.session, &c.key, &c.kind, &c.payload, &c.created, &c.receiptDigest, &c.couldHaveWritten)
			return c, err
		}, `SELECT message_row_id,id,agent_id,dataset_id,project_id,user_id,session_id,capture_key,kind,payload_json,created_at,payload_sha256,
			(`+captureArchiveDispatchSQL+`)<>'never_dispatched'
			FROM conversation WHERE message_row_id>? AND record_kind='message'
			AND kind IN ('capture_qa','capture_trace') AND archive_state=''
			ORDER BY message_row_id LIMIT 128`, after)
		if err != nil || len(batch) == 0 {
			return counts, err
		}
		for _, row := range batch {
			after = row.rowID
			identity, _ := json.Marshal([]string{"mcp", row.agent, row.dataset, row.key})
			sum := sha256.Sum256(identity)
			if requireIDs(row.id, row.agent, row.dataset, row.project, row.user, row.session, row.key) != nil || row.id != hex.EncodeToString(sum[:]) {
				counts.skipped++
				continue
			}
			scope := CaptureArchiveScope{DatasetID: row.dataset, SessionID: row.session, AgentID: row.agent, UserID: row.user}
			var state string
			err := tx.QueryRowContext(ctx, captureArchiveCleanupStateSQL, scope.args()...).Scan(&state)
			if err == nil {
				// v27 erasure ignored unarchived MCP work. Reopen completed
				// cleanup for a possible write and preserve ownership uncertainty.
				if row.couldHaveWritten && state != "needs_review" {
					ambiguous, err := captureArchiveCleanupAmbiguous(ctx, tx, scope)
					if err != nil {
						return counts, err
					}
					state = "pending"
					if ambiguous || !legacyRememberEmptyEngineUser(row.payload, row.receiptDigest) {
						state = "needs_review"
					}
					if err := execSQL(ctx, tx, `UPDATE conversation SET archive_cleanup_state=?
						WHERE record_kind='message' AND archive_state='deleted' AND `+captureArchiveScopeSQL, append([]any{state}, scope.args()...)...); err != nil {
						return counts, err
					}
				}
				if err := execSQL(ctx, tx, `UPDATE conversation `+captureArchiveTombstoneSetSQL+` WHERE message_row_id=?`,
					state, NowUTCMicro(), row.rowID); err != nil {
					return counts, err
				}
				counts.deleted++
				continue
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return counts, err
			}
			archive, valid := rememberArchiveContent(row.kind, row.payload, true)
			at := row.created
			if stamp, err := time.Parse(time.RFC3339Nano, at); err == nil {
				at = FormatUTCMicro(stamp)
			}
			cleanup := ""
			if (!valid || row.couldHaveWritten) && !legacyRememberEmptyEngineUser(row.payload, row.receiptDigest) {
				cleanup = "needs_review"
			}
			if valid {
				// Insert at the wrapper boundary to preserve the original JSON bytes
				// of content, even when it was stored with noncanonical formatting.
				body := strings.TrimRight(row.payload, " \t\r\n")
				marked := body[:len(body)-1] + `,"capture_origin":"` + rememberCaptureOrigin + `"}` + row.payload[len(body):]
				err = execSQL(ctx, tx, `UPDATE conversation SET archive_state='available',archived_at=?,event_at=?,archive_title=?,archive_cleanup_state=?,
					payload_json=CASE WHEN json_type(payload_json,'$.capture_origin') IS NULL THEN ?
						ELSE json_set(payload_json,'$.capture_origin',?) END WHERE message_row_id=?`,
					at, defaultText(archive.EventAt, at), archive.Title, cleanup, marked, rememberCaptureOrigin, row.rowID)
				counts.available++
			} else {
				err = execSQL(ctx, tx, `UPDATE conversation SET archive_state='legacy_missing',archived_at=?,event_at=?,archive_cleanup_state=? WHERE message_row_id=?`,
					at, at, cleanup, row.rowID)
				counts.missing++
			}
			if err != nil {
				return counts, err
			}
		}
	}
}

func legacyRememberEmptyEngineUser(payload, receiptDigest string) bool {
	var envelope map[string]json.RawMessage
	if json.Unmarshal([]byte(payload), &envelope) != nil {
		return false
	}
	if value, exists := envelope["engine_user_id"]; exists {
		return string(value) == `""`
	}
	if value, exists := envelope["user_id"]; exists && string(value) != `""` {
		return false
	}
	// An intact original wrapper proves absence. Its digest distinguishes it
	// from a pruned payload and from a partially preserved historical wrapper.
	hash := sha256.Sum256([]byte(payload))
	return envelope["content"] != nil && hex.EncodeToString(hash[:]) == receiptDigest
}
