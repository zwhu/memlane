package domain

import (
	"context"
	"database/sql"
	"errors"
)

type ForgottenCursor struct {
	SortKey int64  `json:"sort_key"`
	ID      string `json:"id"`
}

type ForgottenMemory struct {
	ForgottenCursor
	Title        string `json:"title"`
	SupersededBy string `json:"superseded_by_id,omitempty"`
}

const forgottenPageSQL = `SELECT sort_ts_desc_key,id,title,coalesce(superseded_by_id,(
 SELECT json_extract(r.payload_json,'$.target_doc_id') FROM ops_records r
 WHERE r.kind='doc_redirect' AND r.scope_id=memories.dataset_id AND r.subject_id=memories.id
 AND r.ref_id='redirect' AND r.status='active' AND json_extract(r.payload_json,'$.target_dataset_id')=memories.dataset_id
 ),'') FROM memories INDEXED BY idx_memories_superseded WHERE dataset_id=? AND lifecycle_state='superseded'`

func (s *UnifiedStore) ListForgottenMemories(ctx context.Context, datasetID string, limit int, cursor *ForgottenCursor) ([]ForgottenMemory, error) {
	if datasetID == "" || limit < 1 || limit > 101 || (cursor != nil && cursor.ID == "") {
		return nil, ErrInvalidArgument
	}
	query, args := forgottenPageSQL, []any{datasetID}
	if cursor != nil {
		query += " AND (sort_ts_desc_key,id)>(?,?)"
		args = append(args, cursor.SortKey, cursor.ID)
	}
	rows, err := s.Reader().QueryContext(ctx, query+" ORDER BY sort_ts_desc_key,id LIMIT ?", append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ForgottenMemory, 0, limit)
	for rows.Next() {
		var item ForgottenMemory
		if err := rows.Scan(&item.SortKey, &item.ID, &item.Title, &item.SupersededBy); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// ForgottenIndexSync runs inside the coordinator transaction after lifecycle changes.
type ForgottenIndexSync func(context.Context, *sql.Tx, string, string, []string) error

const forgottenFamily = `WITH RECURSIVE
 links(src,dst) AS (
 SELECT id,superseded_by_id FROM memories WHERE dataset_id=@ds AND superseded_by_id IS NOT NULL
 UNION ALL
 SELECT subject_id,json_extract(payload_json,'$.target_doc_id') FROM ops_records
 WHERE kind='doc_redirect' AND scope_id=@ds AND ref_id='redirect' AND status='active'
 AND json_extract(payload_json,'$.target_dataset_id')=@ds
 ),
 downstream(id) AS (
 SELECT @id
 UNION SELECT l.dst FROM downstream d JOIN links l ON l.src=d.id WHERE l.dst<>''
 ),
 winners(id) AS (
 SELECT m.id FROM memories m JOIN memories target ON target.dataset_id=m.dataset_id AND target.id=@id
 WHERE m.dataset_id=@ds AND m.lifecycle_state IN ('active','stale')
 AND (m.id IN (SELECT id FROM downstream) OR
 (target.state_key<>'' AND m.lesson_type=target.lesson_type AND m.state_key=target.state_key))
 ),
 family(id) AS (
 SELECT d.id FROM downstream d LEFT JOIN memories m ON m.dataset_id=@ds AND m.id=d.id
 WHERE m.lifecycle_state IS NULL OR m.lifecycle_state<>'deleted'
 UNION SELECT id FROM winners
 UNION SELECT l.src FROM family f JOIN links l ON l.dst=f.id
 WHERE NOT EXISTS (SELECT 1 FROM memories m WHERE m.dataset_id=@ds AND m.id=l.src AND m.lifecycle_state<>'superseded')
 ) `

func (s *UnifiedStore) RestoreForgottenMemory(ctx context.Context, datasetID, memoryID string, onSyncFTS ForgottenIndexSync) error {
	if datasetID == "" || memoryID == "" || onSyncFTS == nil {
		return ErrInvalidArgument
	}
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		var state string
		err := tx.QueryRowContext(ctx, "SELECT lifecycle_state FROM memories WHERE dataset_id=? AND id=?", datasetID, memoryID).Scan(&state)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if state != "superseded" {
			return ErrConflict
		}

		rows, err := tx.QueryContext(ctx, forgottenFamily+`SELECT f.id,coalesce(m.lifecycle_state,'')
 FROM family f LEFT JOIN memories m ON m.dataset_id=@ds AND m.id=f.id WHERE f.id<>@id ORDER BY f.id`,
			sql.Named("ds", datasetID), sql.Named("id", memoryID))
		if err != nil {
			return err
		}
		type member struct{ id, state string }
		var family []member
		for rows.Next() {
			var m member
			if err := rows.Scan(&m.id, &m.state); err != nil {
				rows.Close()
				return err
			}
			family = append(family, m)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}

		now := NowUTCNS()
		var losers []string
		for _, m := range family {
			if m.state == "active" || m.state == "stale" {
				losers = append(losers, m.id)
			}
			if m.state != "" {
				if err := execSQL(ctx, tx, `UPDATE memories SET lifecycle_state='superseded',superseded_by_id=?,
 updated_at=?,sort_ts_desc_key=memlane_v30_sort(?) WHERE dataset_id=? AND id=?`, memoryID, now, now, datasetID, m.id); err != nil {
					return err
				}
			}
			if err := transferForgottenRecall(ctx, tx, datasetID, m.id, memoryID); err != nil {
				return err
			}
			if err := execSQL(ctx, tx, `INSERT INTO ops_records(id,kind,scope_id,subject_id,ref_id,status,payload_json,created_at,updated_at)
 VALUES('doc:redirect:'||json_array(?,?),'doc_redirect',?,?,'redirect','active',json_object('target_dataset_id',?,'target_doc_id',?),?,?)
 ON CONFLICT(kind,scope_id,subject_id,ref_id) WHERE ref_id<>'' DO UPDATE SET status='active',payload_json=excluded.payload_json,updated_at=excluded.updated_at`,
				datasetID, m.id, datasetID, m.id, datasetID, memoryID, now, now); err != nil {
				return err
			}
		}
		if err := execSQL(ctx, tx, "DELETE FROM ops_records WHERE kind='doc_redirect' AND scope_id=? AND subject_id=? AND ref_id='redirect'", datasetID, memoryID); err != nil {
			return err
		}
		if err := execSQL(ctx, tx, `UPDATE memories SET lifecycle_state='active',superseded_by_id=NULL,
 meta_json=json_remove(meta_json,'$.anchor_stale'),
 updated_at=?,sort_ts_desc_key=memlane_v30_sort(?) WHERE dataset_id=? AND id=?`, now, now, datasetID, memoryID); err != nil {
			return err
		}
		return onSyncFTS(ctx, tx, datasetID, memoryID, losers)
	})
}

func transferForgottenRecall(ctx context.Context, tx *sql.Tx, dataset, from, to string) error {
	var total, auto, explicit, rev int
	var last string
	err := tx.QueryRowContext(ctx, `SELECT coalesce(sum(total),0),coalesce(sum(auto),0),coalesce(sum(explicit),0),coalesce(sum(rev),0),coalesce(max(last),'')
 FROM (
 SELECT recall_total AS total,json_extract(meta_json,'$.recall_auto') AS auto,json_extract(meta_json,'$.recall_explicit') AS explicit,
 json_extract(meta_json,'$.recall_rev') AS rev,json_extract(meta_json,'$.last_recalled_at') AS last FROM memories WHERE dataset_id=? AND id=?
 UNION ALL SELECT json_extract(payload_json,'$.total_hits'),json_extract(payload_json,'$.auto_hits'),json_extract(payload_json,'$.explicit_hits'),
 json_extract(payload_json,'$.rev'),json_extract(payload_json,'$.last_recalled_at') FROM ops_records
 WHERE kind='recall_count' AND scope_id=? AND subject_id=? AND ref_id='count')`, dataset, from, dataset, from).Scan(&total, &auto, &explicit, &rev, &last)
	if err != nil {
		return err
	}
	if err := execSQL(ctx, tx, `UPDATE memories SET recall_total=recall_total+?, meta_json=json_set(meta_json,
 '$.recall_auto',coalesce(json_extract(meta_json,'$.recall_auto'),0)+?,
 '$.recall_explicit',coalesce(json_extract(meta_json,'$.recall_explicit'),0)+?,
 '$.recall_rev',coalesce(json_extract(meta_json,'$.recall_rev'),0)+?,
 '$.last_recalled_at',max(coalesce(json_extract(meta_json,'$.last_recalled_at'),''),?))
 WHERE dataset_id=? AND id=?`, total, auto, explicit, rev, last, dataset, to); err != nil {
		return err
	}
	if err := execSQL(ctx, tx, `UPDATE memories SET recall_total=0,
 meta_json=json_remove(meta_json,'$.recall_auto','$.recall_explicit','$.recall_rev','$.last_recalled_at')
 WHERE dataset_id=? AND id=?`, dataset, from); err != nil {
		return err
	}
	return execSQL(ctx, tx, "DELETE FROM ops_records WHERE kind='recall_count' AND scope_id=? AND subject_id=? AND ref_id='count'", dataset, from)
}
