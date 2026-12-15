package domain

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
)

type RecallHit struct{ DatasetID, DocumentID string }

type RecallEventInput struct {
	AgentID, EventID, Channel, ReceivedAt string
	ProjectDatasetID, SessionID, UserID   string
	Hits                                  []RecallHit
	Queries                               []string // Canonical primary and expansion terms, when expansion was used.
}

type RecallDocCount struct {
	DatasetID, DocumentID             string
	TotalHits, AutoHits, ExplicitHits int
	LastRecalledAt                    string
	Rev                               int64
	// Anchor adoption: distinct (agent, session) recall windows in which an
	// anchored repository file of this memory was subsequently read or edited.
	AdoptedSessions, AdoptedReads, AdoptedEdits int
	LastAdoptedAt                               string
}

// AnchorAdoptionInput credits one recall session's adoption of a memory. The
// caller enforces per-session idempotency: AddSession is set only on the first
// touch, AddRead/AddEdit only on the first read/edit touch in that session.
type AnchorAdoptionInput struct {
	DatasetID, DocumentID        string
	AgentID, EventID             string
	AddSession, AddRead, AddEdit bool
	AdoptedAt                    string
}

type RecallQueryStat struct {
	Channel      string `json:"channel"`
	TotalQueries int    `json:"total_queries"`
	HitQueries   int    `json:"hit_queries"`
	EmptyQueries int    `json:"empty_queries"`
	TotalHits    int    `json:"total_hits"`
	LastQueryAt  string `json:"last_query_at"`
}

func validRecallChannel(channel string) bool {
	return channel == "automatic" || channel == "explicit"
}

func recallPayloadHash(channel string, hits []RecallHit) (string, error) {
	// Match the legacy JSON fingerprint for persisted event identities.
	var payload strings.Builder
	payload.WriteString(`["` + channel + `", [`)
	for i, hit := range hits {
		dataset, _ := json.Marshal(hit.DatasetID)
		document, _ := json.Marshal(hit.DocumentID)
		if i > 0 {
			payload.WriteString(", ")
		}
		payload.WriteByte('[')
		payload.Write(dataset)
		payload.WriteString(", ")
		payload.Write(document)
		payload.WriteByte(']')
	}
	payload.WriteString("]]")
	digest := sha256.Sum256([]byte(payload.String()))
	return hex.EncodeToString(digest[:]), nil
}

func recallEventRequestHash(channel string, hits []RecallHit, queries []string) (string, error) {
	if len(queries) == 0 {
		return recallPayloadHash(channel, hits)
	}
	if hits == nil {
		hits = []RecallHit{}
	}
	payload, err := json.Marshal(struct {
		Channel string      `json:"channel"`
		Hits    []RecallHit `json:"hits"`
		Queries []string    `json:"queries"`
	}{channel, hits, queries})
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(payload)
	return hex.EncodeToString(digest[:]), nil
}

func (s *Store) GetRecallDocCount(ctx context.Context, dataset, document string) (RecallDocCount, error) {
	return s.RecallCount(ctx, dataset, document)
}

func (s *Store) GetRecallQueryStats(ctx context.Context) ([]RecallQueryStat, error) {
	return ReadRecallQueryStats(ctx, s.Reader())
}

func ReadRecallQueryStats(ctx context.Context, db sqlReader) ([]RecallQueryStat, error) {
	return queryList(ctx, db, func(row scanner) (p RecallQueryStat, err error) {
		err = row.Scan(&p.Channel, &p.TotalQueries, &p.HitQueries, &p.EmptyQueries, &p.TotalHits, &p.LastQueryAt)
		return
	}, `SELECT ref_id,coalesce(json_extract(payload_json,'$.total_queries'),0),
		coalesce(json_extract(payload_json,'$.hit_queries'),0),coalesce(json_extract(payload_json,'$.empty_queries'),0),
		coalesce(json_extract(payload_json,'$.total_hits'),0),coalesce(json_extract(payload_json,'$.last_query_at'),'')
		FROM ops_records WHERE kind='recall_stat' AND scope_id='global' AND subject_id='channel' ORDER BY ref_id`)
}

func (s *UnifiedStore) RecordRecallQuery(ctx context.Context, in RecallEventInput) (bool, error) {
	return s.recordUnifiedRecall(ctx, in, true)
}

func (s *UnifiedStore) RecordRecallEvent(ctx context.Context, in RecallEventInput) (bool, error) {
	return s.recordUnifiedRecall(ctx, in, false)
}

func (s *UnifiedStore) recordUnifiedRecall(ctx context.Context, in RecallEventInput, countQuery bool) (bool, error) {
	if err := requireIDs(in.AgentID, in.EventID); err != nil {
		return false, err
	}
	if !validRecallChannel(in.Channel) || len(in.Hits) > 100 || (!countQuery && len(in.Hits) == 0) {
		return false, ErrInvalidArgument
	}
	hits := slices.Clone(in.Hits)
	for _, hit := range hits {
		if err := requireIDs(hit.DatasetID, hit.DocumentID); err != nil {
			return false, err
		}
	}
	slices.SortFunc(hits, func(a, b RecallHit) int {
		if cmp := strings.Compare(a.DatasetID, b.DatasetID); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.DocumentID, b.DocumentID)
	})
	hits = slices.Compact(hits)
	hash, err := recallEventRequestHash(in.Channel, hits, in.Queries)
	if err != nil {
		return false, err
	}
	eventHits := make([]map[string]string, 0, len(hits))
	for _, h := range hits {
		eventHits = append(eventHits, map[string]string{"dataset_id": h.DatasetID, "document_id": h.DocumentID})
	}
	payloadMap := map[string]any{"channel": in.Channel, "request_hash": hash, "query_hit_count": len(hits), "queries": in.Queries, "hits": eventHits}
	if sid := strings.TrimSpace(in.SessionID); sid != "" {
		payloadMap["session_id"] = sid
	}
	if uid := strings.TrimSpace(in.UserID); uid != "" {
		payloadMap["user_id"] = uid
	}
	payload, err := json.Marshal(payloadMap)
	if err != nil {
		return false, err
	}
	scopeID := strings.TrimSpace(in.ProjectDatasetID)
	now := defaultText(in.ReceivedAt, NowUTCMicro())
	inserted := false
	err = s.WriteTx(ctx, func(tx *sql.Tx) error {
		existing, err := queryScalar[string](ctx, tx, `SELECT coalesce(json_extract(payload_json,'$.request_hash'),'') FROM ops_records
			WHERE id='recall:event:'||json_array(?,?) AND kind='recall_event'`, in.AgentID, in.EventID)
		if err == nil {
			if existing != hash {
				return ErrConflict
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err := execSQL(ctx, tx, `INSERT INTO ops_records(id,kind,scope_id,subject_id,ref_id,status,payload_json,created_at,updated_at)
			VALUES('recall:event:'||json_array(?,?),'recall_event',?,?,?,'committed',?,?,?)`, in.AgentID, in.EventID, scopeID, in.AgentID, in.EventID, string(payload), now, now); err != nil {
			return err
		}
		for _, hit := range hits {
			if err := incrementUnifiedRecall(ctx, tx, hit, in.Channel, now); err != nil {
				return err
			}
		}
		inserted = true
		if countQuery {
			return recordUnifiedRecallStat(ctx, tx, in.Channel, len(hits), now)
		}
		return nil
	})
	return inserted && err == nil, err
}

func incrementUnifiedRecall(ctx context.Context, tx *sql.Tx, h RecallHit, channel, now string) error {
	automatic, explicit := channel == "automatic", channel == "explicit"
	n, err := execAffected(ctx, tx, `UPDATE memories SET recall_total=recall_total+1,meta_json=json_set(meta_json,
		'$.recall_auto',coalesce(json_extract(meta_json,'$.recall_auto'),0)+?,
		'$.recall_explicit',coalesce(json_extract(meta_json,'$.recall_explicit'),0)+?,
		'$.recall_rev',coalesce(json_extract(meta_json,'$.recall_rev'),0)+1,
		'$.last_recalled_at',max(coalesce(json_extract(meta_json,'$.last_recalled_at'),''),?)) WHERE dataset_id=? AND id=?`,
		automatic, explicit, now, h.DatasetID, h.DocumentID)
	if err != nil || n > 0 {
		return err
	}
	return execSQL(ctx, tx, `INSERT INTO ops_records(id,kind,scope_id,subject_id,ref_id,status,payload_json,created_at,updated_at)
		VALUES('recall:count:'||json_array(?,?),'recall_count',?,?,'count','active',
			json_object('total_hits',1,'auto_hits',?,'explicit_hits',?,'rev',1,'last_recalled_at',?),?,?)`+opsRecordConflict+`payload_json=json_set(ops_records.payload_json,
			'$.total_hits',coalesce(json_extract(ops_records.payload_json,'$.total_hits'),0)+1,
			'$.auto_hits',coalesce(json_extract(ops_records.payload_json,'$.auto_hits'),0)+?,
			'$.explicit_hits',coalesce(json_extract(ops_records.payload_json,'$.explicit_hits'),0)+?,
			'$.rev',coalesce(json_extract(ops_records.payload_json,'$.rev'),0)+1,
			'$.last_recalled_at',max(coalesce(json_extract(ops_records.payload_json,'$.last_recalled_at'),''),?)),updated_at=?`,
		h.DatasetID, h.DocumentID, h.DatasetID, h.DocumentID, automatic, explicit, now, now, now, automatic, explicit, now, now)
}

// RecordMemoryAnchorAdoption atomically adds one session's adoption credit to
// memories.meta_json (Schema v30 has no dedicated column or ops kind for it).
// It reports false when no active/stale memory row matched (raw QA, deleted,
// superseded, or unknown ids).
func (s *UnifiedStore) RecordMemoryAnchorAdoption(ctx context.Context, in AnchorAdoptionInput) (bool, error) {
	if err := requireIDs(in.DatasetID, in.DocumentID); err != nil {
		return false, err
	}
	if !in.AddSession && !in.AddRead && !in.AddEdit {
		return false, ErrInvalidArgument
	}
	at := defaultText(strings.TrimSpace(in.AdoptedAt), NowUTCMicro())
	updated := false
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		n, err := execAffected(ctx, tx, `UPDATE memories SET meta_json=json_set(meta_json,
		'$.recall_adopted_sessions',coalesce(json_extract(meta_json,'$.recall_adopted_sessions'),0)+?,
		'$.recall_adopted_reads',coalesce(json_extract(meta_json,'$.recall_adopted_reads'),0)+?,
		'$.recall_adopted_edits',coalesce(json_extract(meta_json,'$.recall_adopted_edits'),0)+?,
		'$.recall_rev',coalesce(json_extract(meta_json,'$.recall_rev'),0)+1,
		'$.last_adopted_at',max(coalesce(json_extract(meta_json,'$.last_adopted_at'),''),?)) WHERE dataset_id=? AND id=? AND lifecycle_state IN ('active','stale')`,
			in.AddSession, in.AddRead, in.AddEdit, at, in.DatasetID, in.DocumentID)
		if err != nil {
			return err
		}
		updated = n > 0
		if !updated || (!in.AddRead && !in.AddEdit) {
			return nil
		}
		agentID, eventID := strings.TrimSpace(in.AgentID), strings.TrimSpace(in.EventID)
		if agentID == "" || eventID == "" {
			return nil
		}
		return appendRecallEventAdoptionTx(ctx, tx, agentID, eventID, in.DocumentID, in.AddRead, in.AddEdit, at)
	})
	return updated && err == nil, err
}

func appendRecallEventAdoptionTx(ctx context.Context, tx *sql.Tx, agentID, eventID, docID string, addRead, addEdit bool, at string) error {
	var rawPayload string
	err := tx.QueryRowContext(ctx, `SELECT payload_json FROM ops_records WHERE id='recall:event:'||json_array(?,?) AND kind='recall_event'`, agentID, eventID).Scan(&rawPayload)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(rawPayload), &payload); err != nil || payload == nil {
		return nil
	}
	changed := false
	appendUnique := func(field string) {
		var list []string
		if existing, ok := payload[field].([]any); ok {
			for _, v := range existing {
				if text, ok := v.(string); ok && text != "" {
					list = append(list, text)
				}
			}
		}
		if !slices.Contains(list, docID) {
			list = append(list, docID)
			payload[field] = list
			changed = true
		}
	}
	if addRead {
		appendUnique("adopted_reads")
	}
	if addEdit {
		appendUnique("adopted_edits")
	}
	if !changed {
		return nil
	}
	nextPayload, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return execSQL(ctx, tx, `UPDATE ops_records SET payload_json=?,updated_at=? WHERE id='recall:event:'||json_array(?,?) AND kind='recall_event'`,
		string(nextPayload), at, agentID, eventID)
}

func (s *UnifiedStore) RecallCount(ctx context.Context, dataset, id string) (RecallDocCount, error) {
	out := RecallDocCount{DatasetID: dataset, DocumentID: id}
	err := s.Reader().QueryRowContext(ctx, `SELECT recall_total,coalesce(json_extract(meta_json,'$.recall_auto'),0),
		coalesce(json_extract(meta_json,'$.recall_explicit'),0),coalesce(json_extract(meta_json,'$.last_recalled_at'),''),
		coalesce(json_extract(meta_json,'$.recall_rev'),0),coalesce(json_extract(meta_json,'$.recall_adopted_sessions'),0),
		coalesce(json_extract(meta_json,'$.recall_adopted_reads'),0),coalesce(json_extract(meta_json,'$.recall_adopted_edits'),0),
		coalesce(json_extract(meta_json,'$.last_adopted_at'),'') FROM memories WHERE dataset_id=? AND id=?
		UNION ALL SELECT json_extract(payload_json,'$.total_hits'),json_extract(payload_json,'$.auto_hits'),
		json_extract(payload_json,'$.explicit_hits'),json_extract(payload_json,'$.last_recalled_at'),json_extract(payload_json,'$.rev'),0,0,0,''
		FROM ops_records WHERE kind='recall_count' AND scope_id=? AND subject_id=? AND ref_id='count' LIMIT 1`,
		dataset, id, dataset, id).Scan(&out.TotalHits, &out.AutoHits, &out.ExplicitHits, &out.LastRecalledAt, &out.Rev,
		&out.AdoptedSessions, &out.AdoptedReads, &out.AdoptedEdits, &out.LastAdoptedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	return out, err
}

func recordUnifiedRecallStat(ctx context.Context, tx *sql.Tx, channel string, hits int, now string) error {
	return execSQL(ctx, tx, `INSERT INTO ops_records(id,kind,scope_id,subject_id,ref_id,status,payload_json,created_at,updated_at)
				VALUES('recall:stat:'||?,'recall_stat','global','channel',?,'active',
					json_object('total_queries',1,'hit_queries',?>0,'empty_queries',?=0,'total_hits',?,'last_query_at',?),?,?)`+opsRecordConflict+`payload_json=json_set(ops_records.payload_json,
					'$.total_queries',coalesce(json_extract(ops_records.payload_json,'$.total_queries'),0)+1,
					'$.hit_queries',coalesce(json_extract(ops_records.payload_json,'$.hit_queries'),0)+(? > 0),
					'$.empty_queries',coalesce(json_extract(ops_records.payload_json,'$.empty_queries'),0)+(? = 0),
					'$.total_hits',coalesce(json_extract(ops_records.payload_json,'$.total_hits'),0)+?,
					'$.last_query_at',max(coalesce(json_extract(ops_records.payload_json,'$.last_query_at'),''),?)),updated_at=?`,
		channel, channel, hits, hits, hits, now, now, now, hits, hits, hits, now, now)
}
