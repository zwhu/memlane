package domain

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"modernc.org/sqlite"
)

type UnifiedTableDigest struct {
	Rows   int
	SHA256 string
}

var unifiedDigestOrder = []struct{ table, key string }{
	{"projects", "dataset_id"}, {"agents", "id"}, {"acl_overrides", "target_kind,target_id,agent_id"},
	{"model_profiles", "profile_id,revision"}, {"sessions", "dataset_id,session_id,agent_id,user_id"},
	{"messages", "row_id"}, {"memories", "id"}, {"search_chunks", "chunk_rowid"},
	{"graph_entities", "id"}, {"graph_edges", "seq"}, {"ops_records", "id"},
}

func unifiedDigests(ctx context.Context, db sqlReader) (map[string]UnifiedTableDigest, error) {
	result := make(map[string]UnifiedTableDigest, len(unifiedDigestOrder))
	for _, item := range unifiedDigestOrder {
		rows, err := db.QueryContext(ctx, "SELECT * FROM "+item.table+" ORDER BY "+item.key)
		if err != nil {
			return nil, err
		}
		digest, err := digestV30Rows(rows)
		if err != nil {
			return nil, fmt.Errorf("digest %s: %w", item.table, err)
		}
		result[item.table] = digest
	}
	return result, nil
}

func digestV30Rows(rows *sql.Rows) (UnifiedTableDigest, error) {
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return UnifiedTableDigest{}, err
	}
	values := make([]any, len(columns))
	targets := make([]any, len(columns))
	for i := range targets {
		targets[i] = &values[i]
	}
	h := sha256.New()
	encoder := json.NewEncoder(h)
	count := 0
	for rows.Next() {
		if err := rows.Scan(targets...); err != nil {
			return UnifiedTableDigest{}, err
		}
		if err := encoder.Encode(values); err != nil {
			return UnifiedTableDigest{}, err
		}
		count++
	}
	return UnifiedTableDigest{count, fmt.Sprintf("%x", h.Sum(nil))}, rows.Err()
}

// VerifyUnifiedMigration reopens the materialized database read-only and checks
// all migrated table rows against the prepublication manifest.
func VerifyUnifiedMigration(ctx context.Context, path string, report UnifiedMigrationReport) error {
	path, err := sqliteAbsolutePath(path)
	if err != nil {
		return err
	}
	if err := requireV30Regular(path); err != nil {
		return err
	}
	db, err := openUnifiedReader(path, false)
	if err != nil {
		return err
	}
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := unifiedVersion(ctx, tx, false); err != nil {
		return err
	}
	if err := verifyV30Invariants(ctx, tx); err != nil {
		return err
	}
	actual, err := unifiedDigests(ctx, tx)
	if err != nil {
		return err
	}
	for _, item := range unifiedDigestOrder {
		if actual[item.table] != report.Tables[item.table] {
			return fmt.Errorf("migration reconciliation failed for %s: %w", item.table, ErrConflict)
		}
	}
	// FTS5 exposes integrity-check as INSERT. Run it on a private online
	// snapshot so neither the final file nor its journal is writable here.
	temp, err := os.MkdirTemp("", "memlane-v30-check-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temp)
	copyPath := filepath.Join(temp, v30DomainName)
	file, err := os.OpenFile(copyPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := conn.Raw(func(driverConn any) (err error) {
		backup, err := driverConn.(interface {
			NewBackup(string) (*sqlite.Backup, error)
		}).NewBackup(copyPath)
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, backup.Finish()) }()
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			more, err := backup.Step(128)
			if err != nil || !more {
				return err
			}
		}
	}); err != nil {
		return err
	}
	snapshot, err := openMigrationSQLite(copyPath, "rw")
	if err != nil {
		return err
	}
	return errors.Join(checkV30FTS(ctx, snapshot), snapshot.Close())
}

func checkV30FTS(ctx context.Context, db sqlExecer) error {
	if err := execSQL(ctx, db, "INSERT INTO search_fts(search_fts, rank) VALUES('integrity-check', 1)"); err != nil {
		return fmt.Errorf("search_fts integrity: %w", err)
	}
	return nil
}

func verifyV30Invariants(ctx context.Context, db sqlReader) error {
	var check string
	if err := db.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&check); err != nil {
		return err
	}
	if check != "ok" {
		return fmt.Errorf("SQLite integrity check: %w", ErrConflict)
	}
	for _, item := range []struct{ name, query string }{
		{"foreign keys", "SELECT 1 FROM pragma_foreign_key_check LIMIT 1"},
		{"graph source hashes", `SELECT 1 FROM graph_edges e,json_each(e.sources_json) j
 LEFT JOIN memories m ON m.dataset_id=e.dataset_id AND m.id=json_extract(CASE WHEN j.type='object' THEN j.value END,'$.document_id')
 AND m.content_hash=json_extract(CASE WHEN j.type='object' THEN j.value END,'$.content_hash') AND m.lifecycle_state IN ('active','stale')
 GROUP BY e.id,m.id,m.content_hash HAVING m.id IS NULL OR count(*)<>1 LIMIT 1`},
		{"graph edges without evidence", `SELECT 1 FROM graph_edges WHERE json_array_length(sources_json)=0 LIMIT 1`},
		{"archive tombstones", `SELECT 1 FROM messages m WHERE archive_state='deleted' AND
 (payload_json<>'{}' OR EXISTS(SELECT 1 FROM search_chunks c WHERE c.dataset_id=m.dataset_id AND c.message_row_id=m.row_id)) LIMIT 1`},
		{"QA eligibility", `SELECT 1 FROM search_chunks c JOIN messages m ON m.row_id=c.message_row_id AND m.dataset_id=c.dataset_id
 WHERE c.source_kind='qa' AND (m.archive_state<>'available' OR m.extract_result_unknown<>0
 OR json_extract(m.meta_json,'$.session_end_result_unknown')=1 OR m.delivery_purpose NOT IN ('qa','in_session_pending')) LIMIT 1`},
	} {
		if err := v30NoRows(ctx, db, item.name, item.query); err != nil {
			return err
		}
	}
	return nil
}

func v30NoRows(ctx context.Context, db sqlReader, name, query string) error {
	var one int
	err := db.QueryRowContext(ctx, query).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return fmt.Errorf("reconcile %s: %w", name, errors.Join(ErrConflict, err))
}

func verifyV30Conversion(ctx context.Context, tx *sql.Tx) error {
	for _, item := range []struct{ name, query string }{
		{"datasets", `SELECT 1 FROM old_native.datasets n LEFT JOIN projects p ON p.dataset_id=n.id WHERE p.dataset_id IS NULL LIMIT 1`},
		{"project registry", `SELECT 1 FROM old_domain.registry r LEFT JOIN projects p
 ON p.dataset_id=coalesce(nullif(r.dataset_id,''),'legacy-project:'||r.id) AND p.id=r.id
 WHERE r.record_kind IN ('project','common') AND p.dataset_id IS NULL LIMIT 1`},
		{"ACL", `SELECT 1 FROM old_domain.registry r LEFT JOIN acl_overrides a
 ON a.target_kind=r.target_kind AND a.target_id=r.target_id AND a.agent_id=r.agent_id
 WHERE r.record_kind='acl' AND EXISTS (SELECT 1 FROM agents agent WHERE agent.id=r.agent_id)
 AND (a.agent_id IS NULL OR a.access IS NOT r.access OR a.capture IS NOT r.capture OR a.auto_process IS NOT r.auto_process) LIMIT 1`},
		{"memory content, dates and recall counts", `SELECT 1 FROM old_native.documents d
 LEFT JOIN memories m ON m.dataset_id=d.dataset_id AND m.id=d.id
 LEFT JOIN old_domain.catalog c ON c.record_kind='document' AND c.dataset_id=d.dataset_id AND c.doc_id=d.id
 WHERE m.id IS NULL OR m.content IS NOT d.content OR m.content_hash IS NOT d.content_hash
 OR m.effective_date IS NOT coalesce(nullif(c.effective_date,''),d.effective_date) OR m.recall_total<>coalesce(c.total_hits,0)
 UNION ALL SELECT 1 FROM memories m LEFT JOIN old_native.documents d ON d.dataset_id=m.dataset_id AND d.id=m.id WHERE d.id IS NULL LIMIT 1`},
		{"archive messages", `SELECT 1 FROM old_domain.conversation c LEFT JOIN messages m ON m.row_id=c.message_row_id
 WHERE c.record_kind='message' AND (m.row_id IS NULL OR m.agent_id IS NOT c.agent_id OR m.user_id IS NOT c.user_id
 OR m.dataset_id IS NOT c.dataset_id OR m.session_id IS NOT c.session_id
 OR m.extract_result_unknown<>(c.status='unconfirmed' OR c.extract_result_unknown<>0)
 OR ((c.archive_state='deleted' OR c.archive_cleanup_state IN ('pending','needs_review')) AND m.archive_state<>'deleted')) LIMIT 1`},
		{"archive sessions", `SELECT 1 FROM old_domain.conversation c LEFT JOIN sessions s
 ON s.dataset_id=c.dataset_id AND s.session_id=c.session_id AND s.agent_id=c.agent_id AND s.user_id=c.user_id
 WHERE c.record_kind='session'
 AND NOT EXISTS(SELECT 1 FROM sessions a WHERE a.dataset_id=c.dataset_id AND a.session_id=c.session_id AND a.status='archived')
 AND NOT EXISTS(SELECT 1 FROM messages m WHERE m.dataset_id=c.dataset_id AND m.session_id=c.session_id AND m.archive_state='deleted')
 AND (s.session_id IS NULL OR s.sort_ts_desc_key<>memlane_v30_sort(c.last_activity_at)) LIMIT 1`},
		{"graph entities", `SELECT 1 FROM old_native.entities e LEFT JOIN graph_entities g ON g.dataset_id=e.dataset_id AND g.id=e.id
 WHERE g.id IS NULL OR g.norm_name IS NOT e.norm_name OR g.summary IS NOT e.summary LIMIT 1`},
		{"archived session coverage", `SELECT 1 FROM old_domain.conversation a
 WHERE a.record_kind='archive_session' AND EXISTS (SELECT 1 FROM messages m
 WHERE m.dataset_id=a.dataset_id AND m.session_id=a.session_id AND m.agent_id=a.agent_id AND m.user_id=a.user_id
 AND m.archive_state IN ('available','legacy_missing')) AND NOT EXISTS (SELECT 1 FROM sessions s
 WHERE s.dataset_id=a.dataset_id AND s.session_id=a.session_id AND s.agent_id=a.agent_id AND s.user_id=a.user_id
 AND s.status='archived' AND s.sort_ts_desc_key=memlane_v30_sort(s.last_activity_at)) LIMIT 1`},
		{"edge dispositions and evidence", `SELECT 1 FROM old_native.edges e
 LEFT JOIN graph_edges g ON g.dataset_id=e.dataset_id AND g.id=e.id
 LEFT JOIN ops_records q ON q.kind='migration_quarantine' AND q.scope_id=e.dataset_id AND q.subject_id='edges' AND q.ref_id=e.id
 WHERE (g.id IS NULL)=(q.id IS NULL) OR (g.id IS NOT NULL AND
 (g.src_id IS NOT e.src_id OR g.dst_id IS NOT e.dst_id OR g.rel IS NOT e.rel OR g.fact_text IS NOT e.fact_text
 OR g.superseded_by IS NOT e.superseded_by)) LIMIT 1`},
		{"edge evidence preservation", `SELECT 1 FROM v30_valid_sources s JOIN graph_edges g ON g.dataset_id=s.dataset_id AND g.id=s.edge_id
 WHERE NOT EXISTS (SELECT 1 FROM json_each(g.sources_json) j WHERE json_extract(j.value,'$.document_id')=s.document_id
 AND json_extract(j.value,'$.content_hash')=s.content_hash) LIMIT 1`},
		{"raw entry dispositions", `SELECT 1 FROM old_native.raw_entries r
 LEFT JOIN v30_raw_resolved x ON x.dataset_id=r.dataset_id AND x.id=r.id
 LEFT JOIN ops_records q ON q.kind='migration_quarantine' AND q.scope_id=r.dataset_id AND q.subject_id='raw_entries' AND q.ref_id=r.id
 WHERE (x.id IS NULL)=(q.id IS NULL) LIMIT 1`},
	} {
		if err := v30NoRows(ctx, tx, item.name, item.query); err != nil {
			return err
		}
	}
	if err := verifyV30Invariants(ctx, tx); err != nil {
		return err
	}
	return checkV30FTS(ctx, tx)
}
