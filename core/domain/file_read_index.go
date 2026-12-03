package domain

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

const fileReadColumns = `
 file_rel_path TEXT NOT NULL DEFAULT '',
 source_message_row_id INTEGER NOT NULL DEFAULT 0,
`

const fileReadConstraint = `
 CHECK(record_kind<>'file_read' OR (
   dataset_id<>'' AND project_id<>'' AND session_id<>''
   AND file_rel_path<>'' AND source_message_row_id>0
   AND archive_state='' AND id='' AND capture_key=''
   AND payload_json='{}' AND status='' AND receipt_status=''
   AND delivery_purpose='' AND extract_target=''
 )),
`

const fileReadIndexes = `
CREATE UNIQUE INDEX idx_file_read_identity ON conversation(dataset_id,source_message_row_id,file_rel_path)
 WHERE record_kind='file_read';
CREATE INDEX idx_file_read_by_path ON conversation(dataset_id,file_rel_path,event_at DESC,session_id)
 WHERE record_kind='file_read';
CREATE INDEX idx_file_read_by_session ON conversation(dataset_id,session_id,event_at DESC,file_rel_path)
 WHERE record_kind='file_read';
CREATE INDEX idx_file_read_by_message ON conversation(source_message_row_id)
 WHERE record_kind='file_read';
CREATE INDEX idx_capture_messages_entry_id ON conversation(entry_id,dataset_id)
 WHERE record_kind='message' AND entry_id<>'';
`

const fileReadIndexView = `
DROP VIEW IF EXISTS file_read_index;
CREATE VIEW file_read_index AS
SELECT
 project_id,
 dataset_id,
 session_id,
 agent_id,
 user_id,
 source_message_row_id AS archive_id,
 message_id,
 tool_name,
 file_rel_path AS rel_path,
 event_at
FROM conversation
WHERE record_kind='file_read';
`

// CaptureFileReadInput describes a single normalized repo-relative file read
// extracted from an authorized capture_trace message.
type CaptureFileReadInput struct {
	RelPath  string
	ToolName string
}

// FileReadSessionSummary aggregates file_read index rows by session for a path.
type FileReadSessionSummary struct {
	SessionID    string
	AgentID      string
	SessionTitle string
	ReadCount    int
	FirstReadAt  string
	LastReadAt   string
	ArchiveIDs   []string
}

// FileReadFileSummary aggregates file_read index rows by relative path for a session.
type FileReadFileSummary struct {
	RelPath     string
	ToolNames   []string
	ReadCount   int
	FirstReadAt string
	LastReadAt  string
	ArchiveIDs  []string
}

// migrateFileReadIndex upgrades conversation from v26 to v27 without mutating
// historical v17/v24 constants. It preserves all existing columns (including
// v24 archive_session columns and v26 scheduler diagnostic columns), views,
// indexes, and the four archive_session_* triggers.
func migrateFileReadIndex(ctx context.Context, tx *sql.Tx) error {
	cols, err := storedMigrationColumns(ctx, tx, "conversation", "")
	if err != nil {
		return err
	}
	const ddl = conversationTableStart + conversationKinds + ",'archive_session','file_read'" +
		conversationColumns + archiveSessionColumns + sessionSchedulerConversationColumns + fileReadColumns +
		conversationFilterOwner + "registry(project_identity) ON DELETE CASCADE," +
		archiveSessionConstraint + fileReadConstraint + conversationConstraints
	return execSQL(ctx, tx, `
		DROP VIEW IF EXISTS file_read_index;
		DROP VIEW IF EXISTS capture_work_messages;
		DROP VIEW IF EXISTS capture_messages;
		ALTER TABLE conversation RENAME TO conversation_before_file_reads;`+ddl+`
		INSERT INTO conversation(`+cols+`) SELECT `+cols+` FROM conversation_before_file_reads;
		DROP TABLE conversation_before_file_reads;`+
		registryConversationIndexes+archiveSessionIndexes+fileReadIndexes+
		captureConversationViewsV26+fileReadIndexView+archiveSummaryTriggers())
}

func insertCaptureFileReadsTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID, datasetID, sessionID, agentID, userID, messageID, eventAt string,
	sourceRowID int64,
	reads []CaptureFileReadInput,
) error {
	if sourceRowID <= 0 || len(reads) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(reads))
	for _, r := range reads {
		relPath := strings.TrimSpace(r.RelPath)
		if relPath == "" {
			continue
		}
		if _, dup := seen[relPath]; dup {
			continue
		}
		seen[relPath] = struct{}{}
		toolName := strings.TrimSpace(r.ToolName)
		if err := execSQL(ctx, tx, `INSERT INTO conversation(
			message_row_id,record_kind,project_id,dataset_id,session_id,agent_id,user_id,
			message_id,tool_name,file_rel_path,source_message_row_id,event_at
		) VALUES (
			`+archiveSummaryBaseID+`-1,'file_read',?,memlane_catalog_identity(?),?,?,?,?,?,?,?,?
		) ON CONFLICT (dataset_id,source_message_row_id,file_rel_path) WHERE record_kind='file_read' DO NOTHING`,
			projectID, datasetID, sessionID, agentID, userID,
			messageID, toolName, relPath, sourceRowID, eventAt,
		); err != nil {
			return fmt.Errorf("insert file_read index (%s): %w", relPath, err)
		}
	}
	return nil
}

// QueryFileReadSessionsByPath returns sessions in datasetID that read relPath
// (exact match, or directory prefix match when relPath ends with "/").
// When sessionID is non-empty, results are further restricted to that session.
func (s *Store) QueryFileReadSessionsByPath(ctx context.Context, datasetID, relPath, sessionID string, limit int) ([]FileReadSessionSummary, error) {
	datasetID = strings.TrimSpace(datasetID)
	relPath = strings.TrimSpace(relPath)
	sessionID = strings.TrimSpace(sessionID)
	if datasetID == "" || relPath == "" {
		return nil, ErrInvalidArgument
	}
	if limit <= 0 {
		limit = 20
	}
	if limit > 50 {
		limit = 50
	}

	var conds []string
	var args []any
	conds = append(conds, "record_kind='file_read'", "dataset_id=memlane_catalog_identity(?)")
	args = append(args, datasetID)
	if strings.HasSuffix(relPath, "/") {
		conds = append(conds, "file_rel_path >= ? AND file_rel_path < ?")
		args = append(args, relPath, prefixUpperBound(relPath))
	} else {
		conds = append(conds, "file_rel_path = ?")
		args = append(args, relPath)
	}
	if sessionID != "" {
		conds = append(conds, "session_id = ?")
		args = append(args, sessionID)
	}

	type rawRow struct {
		sessionID string
		agentID   string
		eventAt   string
		archiveID int64
	}
	var rows []rawRow
	err := s.readTx(ctx, func(tx *sql.Tx) error {
		q := `SELECT session_id, agent_id, event_at, source_message_row_id
			FROM conversation
			WHERE ` + strings.Join(conds, " AND ") + `
			ORDER BY event_at DESC, source_message_row_id DESC`
		var qErr error
		rows, qErr = queryList(ctx, tx, func(r scanner) (rawRow, error) {
			var item rawRow
			err := r.Scan(&item.sessionID, &item.agentID, &item.eventAt, &item.archiveID)
			return item, err
		}, q, args...)
		return qErr
	})
	if err != nil {
		return nil, err
	}

	type sessionKey struct {
		sessionID string
		agentID   string
	}
	bySession := make(map[sessionKey]*FileReadSessionSummary)
	seenArchives := make(map[sessionKey]map[int64]struct{})
	order := make([]sessionKey, 0)
	for _, r := range rows {
		k := sessionKey{sessionID: r.sessionID, agentID: r.agentID}
		sum, ok := bySession[k]
		if !ok {
			sum = &FileReadSessionSummary{
				SessionID:   r.sessionID,
				AgentID:     r.agentID,
				FirstReadAt: r.eventAt,
				LastReadAt:  r.eventAt,
			}
			bySession[k] = sum
			seenArchives[k] = make(map[int64]struct{})
			order = append(order, k)
		}
		sum.ReadCount++
		if r.eventAt != "" && (sum.FirstReadAt == "" || r.eventAt < sum.FirstReadAt) {
			sum.FirstReadAt = r.eventAt
		}
		if r.eventAt > sum.LastReadAt {
			sum.LastReadAt = r.eventAt
		}
		if _, dup := seenArchives[k][r.archiveID]; !dup {
			seenArchives[k][r.archiveID] = struct{}{}
			sum.ArchiveIDs = append(sum.ArchiveIDs, strconv.FormatInt(r.archiveID, 10))
		}
	}

	out := make([]FileReadSessionSummary, 0, len(order))
	for _, k := range order {
		out = append(out, *bySession[k])
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].LastReadAt != out[j].LastReadAt {
			return out[i].LastReadAt > out[j].LastReadAt
		}
		if out[i].SessionID != out[j].SessionID {
			return out[i].SessionID < out[j].SessionID
		}
		return out[i].AgentID < out[j].AgentID
	})
	if len(out) > limit {
		out = out[:limit]
	}

	// Best-effort enrich session titles from archive_session summary rows.
	if len(out) > 0 {
		if err := s.readTx(ctx, func(tx *sql.Tx) error {
			for i := range out {
				var title string
				err := tx.QueryRowContext(ctx, `SELECT archive_title FROM conversation
					WHERE record_kind='archive_session'
					  AND dataset_id=memlane_catalog_identity(?)
					  AND session_id=?
					  AND agent_id=?
					LIMIT 1`, datasetID, out[i].SessionID, out[i].AgentID).Scan(&title)
				if err == nil {
					out[i].SessionTitle = title
				}
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// QueryFileReadsBySession returns repo-relative files read in (datasetID, sessionID).
// When relPath is non-empty, results are filtered by exact path or directory prefix.
func (s *Store) QueryFileReadsBySession(ctx context.Context, datasetID, sessionID, relPath string, limit int) ([]FileReadFileSummary, error) {
	datasetID = strings.TrimSpace(datasetID)
	sessionID = strings.TrimSpace(sessionID)
	relPath = strings.TrimSpace(relPath)
	if datasetID == "" || sessionID == "" {
		return nil, ErrInvalidArgument
	}
	if limit <= 0 {
		limit = 20
	}
	if limit > 50 {
		limit = 50
	}

	var conds []string
	var args []any
	conds = append(conds, "record_kind='file_read'", "dataset_id=memlane_catalog_identity(?)", "session_id=?")
	args = append(args, datasetID, sessionID)
	if relPath != "" {
		if strings.HasSuffix(relPath, "/") {
			conds = append(conds, "file_rel_path >= ? AND file_rel_path < ?")
			args = append(args, relPath, prefixUpperBound(relPath))
		} else {
			conds = append(conds, "file_rel_path = ?")
			args = append(args, relPath)
		}
	}

	type rawRow struct {
		relPath   string
		toolName  string
		eventAt   string
		archiveID int64
	}
	var rows []rawRow
	err := s.readTx(ctx, func(tx *sql.Tx) error {
		q := `SELECT file_rel_path, tool_name, event_at, source_message_row_id
			FROM conversation
			WHERE ` + strings.Join(conds, " AND ") + `
			ORDER BY event_at DESC, source_message_row_id DESC`
		var qErr error
		rows, qErr = queryList(ctx, tx, func(r scanner) (rawRow, error) {
			var item rawRow
			err := r.Scan(&item.relPath, &item.toolName, &item.eventAt, &item.archiveID)
			return item, err
		}, q, args...)
		return qErr
	})
	if err != nil {
		return nil, err
	}

	byPath := make(map[string]*FileReadFileSummary)
	seenTools := make(map[string]map[string]struct{})
	seenArchives := make(map[string]map[int64]struct{})
	order := make([]string, 0)
	for _, r := range rows {
		sum, ok := byPath[r.relPath]
		if !ok {
			sum = &FileReadFileSummary{
				RelPath:     r.relPath,
				FirstReadAt: r.eventAt,
				LastReadAt:  r.eventAt,
			}
			byPath[r.relPath] = sum
			seenTools[r.relPath] = make(map[string]struct{})
			seenArchives[r.relPath] = make(map[int64]struct{})
			order = append(order, r.relPath)
		}
		sum.ReadCount++
		if r.eventAt != "" && (sum.FirstReadAt == "" || r.eventAt < sum.FirstReadAt) {
			sum.FirstReadAt = r.eventAt
		}
		if r.eventAt > sum.LastReadAt {
			sum.LastReadAt = r.eventAt
		}
		if r.toolName != "" {
			if _, dup := seenTools[r.relPath][r.toolName]; !dup {
				seenTools[r.relPath][r.toolName] = struct{}{}
				sum.ToolNames = append(sum.ToolNames, r.toolName)
			}
		}
		if _, dup := seenArchives[r.relPath][r.archiveID]; !dup {
			seenArchives[r.relPath][r.archiveID] = struct{}{}
			sum.ArchiveIDs = append(sum.ArchiveIDs, strconv.FormatInt(r.archiveID, 10))
		}
	}

	out := make([]FileReadFileSummary, 0, len(order))
	for _, p := range order {
		sum := byPath[p]
		sort.Strings(sum.ToolNames)
		out = append(out, *sum)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].LastReadAt != out[j].LastReadAt {
			return out[i].LastReadAt > out[j].LastReadAt
		}
		return out[i].RelPath < out[j].RelPath
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// prefixUpperBound returns the exclusive upper bound for a string prefix range query.
func prefixUpperBound(prefix string) string {
	if prefix == "" {
		return ""
	}
	b := []byte(prefix)
	for i := len(b) - 1; i >= 0; i-- {
		if b[i] < 0xff {
			b[i]++
			return string(b[:i+1])
		}
	}
	return prefix + "\xff"
}
