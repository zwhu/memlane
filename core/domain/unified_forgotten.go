package domain

import (
	"context"
	"database/sql"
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

type ForgottenMemoryDetail struct {
	ForgottenMemory
	DatasetID           string `json:"dataset_id"`
	Content             string `json:"content"`
	MimeType            string `json:"mime_type"`
	ContentHash         string `json:"content_hash,omitempty"`
	EffectiveDate       string `json:"effective_date,omitempty"`
	CreatedAt           string `json:"created_at,omitempty"`
	UpdatedAt           string `json:"updated_at,omitempty"`
	Category            string `json:"category,omitempty"`
	LessonType          string `json:"lesson_type,omitempty"`
	SupersededByTitle   string `json:"superseded_by_title,omitempty"`
	SupersededByContent string `json:"superseded_by_content,omitempty"`
	SupersededByState   string `json:"superseded_by_state,omitempty"`
	SupersededByDate    string `json:"superseded_by_date,omitempty"`
	BytesTotal          int    `json:"bytes_total"`
	Truncated           bool   `json:"truncated"`
}

const forgottenDetailSQL = `WITH target AS (
 SELECT m.sort_ts_desc_key,m.id,m.title,m.dataset_id,m.content,m.content_hash,
  m.effective_date,m.created_at,m.updated_at,m.category,m.lesson_type,
  coalesce(nullif(m.superseded_by_id,''),(
   SELECT json_extract(r.payload_json,'$.target_doc_id') FROM ops_records r
   WHERE r.kind='doc_redirect' AND r.scope_id=m.dataset_id AND r.subject_id=m.id
   AND r.ref_id='redirect' AND r.status='active' AND json_extract(r.payload_json,'$.target_dataset_id')=m.dataset_id
   LIMIT 1
  ),'') AS superseded_by_id
 FROM memories m
 WHERE m.dataset_id=? AND m.id=? AND m.lifecycle_state='superseded'
)
SELECT t.sort_ts_desc_key,t.id,t.title,t.superseded_by_id,t.dataset_id,t.content,t.content_hash,
 t.effective_date,t.created_at,t.updated_at,t.category,t.lesson_type,
 CASE WHEN s.lifecycle_state='deleted' THEN '' ELSE coalesce(s.title,'') END,
 CASE WHEN s.lifecycle_state='deleted' THEN '' ELSE coalesce(s.content,'') END,
 CASE WHEN t.superseded_by_id='' THEN '' WHEN s.id IS NULL THEN 'missing' ELSE s.lifecycle_state END,
 CASE WHEN s.lifecycle_state='deleted' THEN '' ELSE coalesce(s.effective_date,'') END
FROM target t
LEFT JOIN memories s ON s.dataset_id=t.dataset_id AND s.id=t.superseded_by_id AND t.superseded_by_id<>''`

func (s *UnifiedStore) GetForgottenMemory(ctx context.Context, datasetID, memoryID string) (ForgottenMemoryDetail, error) {
	if datasetID == "" || memoryID == "" {
		return ForgottenMemoryDetail{}, ErrInvalidArgument
	}
	return queryRow(ctx, s.Reader(), func(row scanner) (detail ForgottenMemoryDetail, err error) {
		err = row.Scan(
			&detail.SortKey,
			&detail.ID,
			&detail.Title,
			&detail.SupersededBy,
			&detail.DatasetID,
			&detail.Content,
			&detail.ContentHash,
			&detail.EffectiveDate,
			&detail.CreatedAt,
			&detail.UpdatedAt,
			&detail.Category,
			&detail.LessonType,
			&detail.SupersededByTitle,
			&detail.SupersededByContent,
			&detail.SupersededByState,
			&detail.SupersededByDate,
		)
		if err != nil {
			return ForgottenMemoryDetail{}, rowError(err)
		}
		detail.MimeType = "text/markdown"
		detail.BytesTotal = len(detail.Content)
		detail.Truncated = false
		return detail, nil
	}, forgottenDetailSQL, datasetID, memoryID)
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
	return queryList(ctx, s.Reader(), func(row scanner) (item ForgottenMemory, err error) {
		err = row.Scan(&item.SortKey, &item.ID, &item.Title, &item.SupersededBy)
		return
	}, query+" ORDER BY sort_ts_desc_key,id LIMIT ?", append(args, limit)...)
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
		state, err := queryRequiredScalar[string](ctx, tx, "SELECT lifecycle_state FROM memories WHERE dataset_id=? AND id=?", datasetID, memoryID)
		if err != nil {
			return err
		}
		if state != "superseded" {
			return ErrConflict
		}

		type member struct{ id, state string }
		family, err := queryList(ctx, tx, func(row scanner) (m member, err error) {
			err = row.Scan(&m.id, &m.state)
			return
		}, forgottenFamily+`SELECT f.id,coalesce(m.lifecycle_state,'')
	FROM family f LEFT JOIN memories m ON m.dataset_id=@ds AND m.id=f.id WHERE f.id<>@id ORDER BY f.id`,
			sql.Named("ds", datasetID), sql.Named("id", memoryID))
		if err != nil {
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
 VALUES('doc:redirect:'||json_array(?,?),'doc_redirect',?,?,'redirect','active',json_object('target_dataset_id',?,'target_doc_id',?),?,?)`+opsRecordConflict+`status='active',payload_json=excluded.payload_json,updated_at=excluded.updated_at`,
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
	var adoptedSessions, adoptedReads, adoptedEdits int
	var last, lastAdopted string
	err := tx.QueryRowContext(ctx, `SELECT coalesce(sum(total),0),coalesce(sum(auto),0),coalesce(sum(explicit),0),coalesce(sum(rev),0),coalesce(max(last),''),
 coalesce(sum(adopted_sessions),0),coalesce(sum(adopted_reads),0),coalesce(sum(adopted_edits),0),coalesce(max(last_adopted),'')
 FROM (
 SELECT recall_total AS total,json_extract(meta_json,'$.recall_auto') AS auto,json_extract(meta_json,'$.recall_explicit') AS explicit,
 json_extract(meta_json,'$.recall_rev') AS rev,json_extract(meta_json,'$.last_recalled_at') AS last,
 json_extract(meta_json,'$.recall_adopted_sessions') AS adopted_sessions,json_extract(meta_json,'$.recall_adopted_reads') AS adopted_reads,
 json_extract(meta_json,'$.recall_adopted_edits') AS adopted_edits,json_extract(meta_json,'$.last_adopted_at') AS last_adopted FROM memories WHERE dataset_id=? AND id=?
 UNION ALL SELECT json_extract(payload_json,'$.total_hits'),json_extract(payload_json,'$.auto_hits'),json_extract(payload_json,'$.explicit_hits'),
 json_extract(payload_json,'$.rev'),json_extract(payload_json,'$.last_recalled_at'),0,0,0,'' FROM ops_records
 WHERE kind='recall_count' AND scope_id=? AND subject_id=? AND ref_id='count')`, dataset, from, dataset, from).Scan(
		&total, &auto, &explicit, &rev, &last, &adoptedSessions, &adoptedReads, &adoptedEdits, &lastAdopted)
	if err != nil {
		return err
	}
	if err := execSQL(ctx, tx, `UPDATE memories SET recall_total=recall_total+?, meta_json=json_set(meta_json,
 '$.recall_auto',coalesce(json_extract(meta_json,'$.recall_auto'),0)+?,
 '$.recall_explicit',coalesce(json_extract(meta_json,'$.recall_explicit'),0)+?,
 '$.recall_rev',coalesce(json_extract(meta_json,'$.recall_rev'),0)+?,
 '$.last_recalled_at',max(coalesce(json_extract(meta_json,'$.last_recalled_at'),''),?),
 '$.recall_adopted_sessions',coalesce(json_extract(meta_json,'$.recall_adopted_sessions'),0)+?,
 '$.recall_adopted_reads',coalesce(json_extract(meta_json,'$.recall_adopted_reads'),0)+?,
 '$.recall_adopted_edits',coalesce(json_extract(meta_json,'$.recall_adopted_edits'),0)+?,
 '$.last_adopted_at',max(coalesce(json_extract(meta_json,'$.last_adopted_at'),''),?))
 WHERE dataset_id=? AND id=?`, total, auto, explicit, rev, last, adoptedSessions, adoptedReads, adoptedEdits, lastAdopted, dataset, to); err != nil {
		return err
	}
	if err := execSQL(ctx, tx, `UPDATE memories SET recall_total=0,
 meta_json=json_remove(meta_json,'$.recall_auto','$.recall_explicit','$.recall_rev','$.last_recalled_at',
  '$.recall_adopted_sessions','$.recall_adopted_reads','$.recall_adopted_edits','$.last_adopted_at')
 WHERE dataset_id=? AND id=?`, dataset, from); err != nil {
		return err
	}
	return execSQL(ctx, tx, "DELETE FROM ops_records WHERE kind='recall_count' AND scope_id=? AND subject_id=? AND ref_id='count'", dataset, from)
}
