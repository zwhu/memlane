package domain

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

const recallDDL = `
CREATE TABLE IF NOT EXISTS recall_events (
 agent_id TEXT NOT NULL, event_id TEXT NOT NULL, channel TEXT NOT NULL CHECK(channel IN ('automatic','explicit')),
 received_at TEXT NOT NULL, payload_hash TEXT NOT NULL, PRIMARY KEY(agent_id,event_id)
);
CREATE INDEX IF NOT EXISTS idx_recall_events_received ON recall_events(received_at DESC,agent_id,event_id);
CREATE TABLE IF NOT EXISTS recall_hits (
 agent_id TEXT NOT NULL, event_id TEXT NOT NULL, dataset_id TEXT NOT NULL, document_id TEXT NOT NULL,
 PRIMARY KEY(agent_id,event_id,dataset_id,document_id),
 FOREIGN KEY(agent_id,event_id) REFERENCES recall_events(agent_id,event_id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_recall_hits_document ON recall_hits(dataset_id,document_id);
CREATE INDEX IF NOT EXISTS idx_recall_hits_dataset_event ON recall_hits(dataset_id,agent_id,event_id);
CREATE TABLE IF NOT EXISTS recall_query_stats (
 channel TEXT PRIMARY KEY CHECK(channel IN ('automatic','explicit')), total_queries INTEGER NOT NULL DEFAULT 0,
 hit_queries INTEGER NOT NULL DEFAULT 0, empty_queries INTEGER NOT NULL DEFAULT 0, total_hits INTEGER NOT NULL DEFAULT 0,
 last_query_at TEXT DEFAULT ''
);
`

const recallDocCountsDDL = `
CREATE TABLE IF NOT EXISTS recall_doc_counts (
 dataset_id TEXT NOT NULL, document_id TEXT NOT NULL, total_hits INTEGER NOT NULL DEFAULT 0,
 auto_hits INTEGER NOT NULL DEFAULT 0, explicit_hits INTEGER NOT NULL DEFAULT 0, last_recalled_at TEXT DEFAULT '',
 rev INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(dataset_id,document_id)
);
CREATE INDEX IF NOT EXISTS idx_recall_doc_counts_rev ON recall_doc_counts(rev);
`

type RecallHit struct{ DatasetID, DocumentID string }

type RecallEventInput struct {
	AgentID, EventID, Channel, ReceivedAt string
	Hits                                  []RecallHit
	Queries                               []string // Canonical primary and expansion terms, when expansion was used.
}

type RecallDocCount struct {
	DatasetID, DocumentID             string
	TotalHits, AutoHits, ExplicitHits int
	LastRecalledAt                    string
	Rev                               int64
}

type RecallQueryStat struct {
	Channel                                           string
	TotalQueries, HitQueries, EmptyQueries, TotalHits int
	LastQueryAt                                       string
}

func validRecallChannel(channel string) bool {
	return channel == "automatic" || channel == "explicit"
}

func (s *Store) RecordRecallEvent(ctx context.Context, in RecallEventInput) (bool, error) {
	return s.recordRecallEvent(ctx, in, false)
}

// RecordRecallQuery atomically records the event and its channel's query totals.
func (s *Store) RecordRecallQuery(ctx context.Context, in RecallEventInput) (bool, error) {
	return s.recordRecallEvent(ctx, in, true)
}

func (s *Store) recordRecallEvent(ctx context.Context, in RecallEventInput, countQuery bool) (bool, error) {
	if err := requireIDs(in.AgentID, in.EventID); err != nil {
		return false, err
	}
	if !validRecallChannel(in.Channel) || (!countQuery && len(in.Hits) == 0) || len(in.Hits) > 100 {
		return false, fmt.Errorf("invalid recall event: %w", ErrInvalidArgument)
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
	recorded := false
	err = s.WithTx(ctx, func(tx *sql.Tx) error {
		var oldHash string
		var oldQueryHitCount sql.NullInt64
		queryHitCount := sql.NullInt64{Int64: int64(len(in.Hits)), Valid: countQuery}
		err := tx.QueryRowContext(ctx, `SELECT request_hash,query_hit_count FROM operations WHERE header_agent=? AND header_event=?`,
			in.AgentID, in.EventID).Scan(&oldHash, &oldQueryHitCount)
		if err == nil {
			if oldHash != hash || (countQuery && oldQueryHitCount.Valid && oldQueryHitCount.Int64 != queryHitCount.Int64) {
				return fmt.Errorf("recall event payload changed: %w", ErrConflict)
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		at := defaultText(in.ReceivedAt, NowUTCMicro())
		if err := execSQL(ctx, tx, `INSERT INTO operations(kind,agent_id,event_id,channel,event_at,request_hash,query_hit_count) VALUES('recall',?,?,?,?,?,?)`,
			in.AgentID, in.EventID, in.Channel, at, hash, queryHitCount); err != nil {
			return err
		}
		var rev int64
		if len(hits) > 0 {
			if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(rev),0)+1 FROM recall_doc_counts`).Scan(&rev); err != nil {
				return err
			}
		}
		bumpedDatasets := map[string]bool{}
		for _, hit := range hits {
			if err := execSQL(ctx, tx, `INSERT INTO operations(kind,agent_id,event_id,dataset_id,document_id) VALUES('hit',?,?,?,?)`, in.AgentID, in.EventID, hit.DatasetID, hit.DocumentID); err != nil {
				return err
			}
			targetDS, targetDoc, err := resolveDocRedirectTx(ctx, tx, hit.DatasetID, hit.DocumentID)
			if err != nil {
				return err
			}
			targetDS = CatalogIdentityKey(targetDS)
			targetDoc = CatalogIdentityKey(targetDoc)
			if err := execSQL(ctx, tx, `INSERT INTO catalog(record_kind,has_recall,dataset_id,doc_id,total_hits,auto_hits,explicit_hits,last_recalled_at,rev)
				VALUES('document',1,?,?,1,?,?,?,?)
				ON CONFLICT(dataset_id,doc_id) WHERE record_kind='document' DO UPDATE SET has_recall=1, total_hits=total_hits+1,auto_hits=auto_hits+excluded.auto_hits,
				explicit_hits=explicit_hits+excluded.explicit_hits,last_recalled_at=MAX(COALESCE(last_recalled_at,''),excluded.last_recalled_at),rev=excluded.rev`,
				targetDS, targetDoc, boolToInt(in.Channel == "automatic"), boolToInt(in.Channel == "explicit"), at, rev); err != nil {
				return err
			}
			var catalogDS string
			err = tx.QueryRowContext(ctx, `UPDATE catalog SET recall_count=recall_count+1,recall_desc_key=-(recall_count+1)
				WHERE record_kind='document' AND visible=1 AND memlane_catalog_identity(dataset_id)=? AND memlane_catalog_identity(doc_id)=? RETURNING dataset_id`,
				CatalogIdentityKey(targetDS), CatalogIdentityKey(targetDoc)).Scan(&catalogDS)
			if err == nil && catalogDS != "" {
				bumpedDatasets[catalogDS] = true
			} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		for ds := range bumpedDatasets {
			if err := bumpCatalogVersionTx(ctx, tx, ds); err != nil {
				return err
			}
		}
		if countQuery {
			if err := upsertRecallQueryStatTx(ctx, tx, in.Channel, len(in.Hits), at); err != nil {
				return err
			}
		}
		recorded = true
		return nil
	})
	return recorded && err == nil, err
}

func recallPayloadHash(channel string, hits []RecallHit) (string, error) {
	// Match the legacy JSON fingerprint for persisted event identities.
	var payload strings.Builder
	payload.WriteString(`["` + channel + `", [`)
	for i, hit := range hits {
		dataset, err := json.Marshal(hit.DatasetID)
		if err != nil {
			return "", err
		}
		doc, err := json.Marshal(hit.DocumentID)
		if err != nil {
			return "", err
		}
		if i > 0 {
			payload.WriteString(", ")
		}
		payload.WriteByte('[')
		payload.Write(dataset)
		payload.WriteString(", ")
		payload.Write(doc)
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

func (s *Store) RecordRecallQueryStat(ctx context.Context, channel string, hitCount int, at string) error {
	if !validRecallChannel(channel) || hitCount < 0 {
		return fmt.Errorf("invalid recall query stat: %w", ErrInvalidArgument)
	}
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		return upsertRecallQueryStatTx(ctx, tx, channel, hitCount, defaultText(at, NowUTCMicro()))
	})
}

func upsertRecallQueryStatTx(ctx context.Context, tx *sql.Tx, channel string, hitCount int, at string) error {
	return execSQL(ctx, tx, `INSERT INTO operations(kind,channel,total_queries,hit_queries,empty_queries,total_hits,last_query_at)
		VALUES('recall_stats',?,1,?,?,?,?)
		ON CONFLICT(channel) WHERE kind='recall_stats' DO UPDATE SET total_queries=total_queries+1,hit_queries=hit_queries+excluded.hit_queries,
		empty_queries=empty_queries+excluded.empty_queries,total_hits=total_hits+excluded.total_hits,
		last_query_at=MAX(COALESCE(last_query_at,''),excluded.last_query_at)`, channel, boolToInt(hitCount > 0), boolToInt(hitCount == 0), hitCount, at)
}

const recallDocColumns = "dataset_id,document_id,total_hits,auto_hits,explicit_hits,last_recalled_at,rev"

func scanRecallDocCount(row scanner) (RecallDocCount, error) {
	var c RecallDocCount
	var last sql.NullString
	err := row.Scan(&c.DatasetID, &c.DocumentID, &c.TotalHits, &c.AutoHits, &c.ExplicitHits, &last, &c.Rev)
	c.LastRecalledAt = last.String
	return c, rowError(err)
}

func (s *Store) GetRecallDocCount(ctx context.Context, datasetID, documentID string) (RecallDocCount, error) {
	return scanRecallDocCount(s.db.QueryRowContext(ctx, `SELECT `+recallDocColumns+` FROM recall_doc_counts WHERE dataset_id=? AND document_id=?`, datasetID, documentID))
}

func (s *Store) ListRecallDocCounts(ctx context.Context, datasetID string) ([]RecallDocCount, error) {
	return queryList(ctx, s.db, scanRecallDocCount, `SELECT `+recallDocColumns+` FROM recall_doc_counts WHERE dataset_id=? ORDER BY document_id`, datasetID)
}

func (s *Store) GetRecallQueryStats(ctx context.Context) ([]RecallQueryStat, error) {
	return queryList(ctx, s.db, func(row scanner) (RecallQueryStat, error) {
		var stat RecallQueryStat
		var last sql.NullString
		err := row.Scan(&stat.Channel, &stat.TotalQueries, &stat.HitQueries, &stat.EmptyQueries, &stat.TotalHits, &last)
		stat.LastQueryAt = last.String
		return stat, rowError(err)
	}, `SELECT channel,total_queries,hit_queries,empty_queries,total_hits,last_query_at FROM recall_query_stats WHERE channel IS NOT NULL ORDER BY channel`)
}

// migrateRecallDocCountTx merges recall counters from an auto-replaced old doc_id (and any
// non-canonical variant rows of newDocID) into canonical (datasetID, newDocID) and deletes the
// old/non-canonical rows to avoid double counting, while leaving historical recall_events and
// recall_hits untouched.
func migrateRecallDocCountTx(ctx context.Context, tx *sql.Tx, datasetID, oldDocID, newDocID string) error {
	datasetID = CatalogIdentityKey(datasetID)
	newDocID = CatalogIdentityKey(newDocID)
	if oldDocID == "" || newDocID == "" || CatalogIdentityKey(oldDocID) == CatalogIdentityKey(newDocID) {
		return nil
	}
	normDS := CatalogIdentityKey(datasetID)
	normOldDoc := CatalogIdentityKey(oldDocID)
	normNewDoc := CatalogIdentityKey(newDocID)
	if normDS == "" || normOldDoc == "" || normNewDoc == "" {
		return nil
	}
	type rawRow struct {
		ds, doc        string
		total, a, e    int
		lastRecalledAt string
	}
	rows, err := queryList(ctx, tx, func(row scanner) (rawRow, error) {
		var r rawRow
		var last sql.NullString
		err := row.Scan(&r.ds, &r.doc, &r.total, &r.a, &r.e, &last)
		r.lastRecalledAt = last.String
		return r, err
	}, `SELECT dataset_id,document_id,total_hits,auto_hits,explicit_hits,last_recalled_at
		FROM recall_doc_counts
		WHERE memlane_catalog_identity(dataset_id)=?
		  AND (memlane_catalog_identity(document_id)=?
		       OR (memlane_catalog_identity(document_id)=? AND (dataset_id<>? OR document_id<>?)))`,
		normDS, normOldDoc, normNewDoc, datasetID, newDocID)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		return nil
	}
	var totalHits, autoHits, explicitHits int
	var lastRecalledAt string
	for _, r := range rows {
		totalHits += r.total
		autoHits += r.a
		explicitHits += r.e
		if r.lastRecalledAt > lastRecalledAt {
			lastRecalledAt = r.lastRecalledAt
		}
	}
	var rev int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(rev),0)+1 FROM recall_doc_counts`).Scan(&rev); err != nil {
		return err
	}
	if err := execSQL(ctx, tx, `INSERT INTO catalog(record_kind,has_recall,dataset_id,doc_id,total_hits,auto_hits,explicit_hits,last_recalled_at,rev)
		VALUES('document',1,?,?,?,?,?,?,?)
		ON CONFLICT(dataset_id,doc_id) WHERE record_kind='document' DO UPDATE SET has_recall=1,
		total_hits=total_hits+excluded.total_hits,
		auto_hits=auto_hits+excluded.auto_hits,
		explicit_hits=explicit_hits+excluded.explicit_hits,
		last_recalled_at=MAX(COALESCE(last_recalled_at,''),excluded.last_recalled_at),
		rev=excluded.rev`,
		datasetID, newDocID, totalHits, autoHits, explicitHits, lastRecalledAt, rev); err != nil {
		return err
	}
	for _, r := range rows {
		if r.ds == datasetID && r.doc == newDocID {
			continue
		}
		if err := execSQL(ctx, tx, `DELETE FROM catalog WHERE record_kind='document'
			AND dataset_id=? AND doc_id=? AND visible=0 AND has_provenance=0`, r.ds, r.doc); err != nil {
			return err
		}
		if err := execSQL(ctx, tx, `UPDATE catalog SET has_recall=0,total_hits=0,auto_hits=0,explicit_hits=0,last_recalled_at='',rev=0
			WHERE record_kind='document' AND dataset_id=? AND doc_id=?`, r.ds, r.doc); err != nil {
			return err
		}
	}
	return nil
}
