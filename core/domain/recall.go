package domain

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"strings"
)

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

func (s *Store) GetRecallDocCount(ctx context.Context, dataset, document string) (RecallDocCount, error) {
	return s.RecallCount(ctx, dataset, document)
}

func (s *Store) GetRecallQueryStats(ctx context.Context) ([]RecallQueryStat, error) {
	return queryList(ctx, s.Reader(), func(row scanner) (p RecallQueryStat, err error) {
		err = row.Scan(&p.Channel, &p.TotalQueries, &p.HitQueries, &p.EmptyQueries, &p.TotalHits, &p.LastQueryAt)
		return
	}, `SELECT ref_id,coalesce(json_extract(payload_json,'$.total_queries'),0),
		coalesce(json_extract(payload_json,'$.hit_queries'),0),coalesce(json_extract(payload_json,'$.empty_queries'),0),
		coalesce(json_extract(payload_json,'$.total_hits'),0),coalesce(json_extract(payload_json,'$.last_query_at'),'')
		FROM ops_records WHERE kind='recall_stat' AND scope_id='global' AND subject_id='channel' ORDER BY ref_id`)
}

func (s *Store) RecordRecallQueryStat(ctx context.Context, channel string, hits int, at string) error {
	if !validRecallChannel(channel) || hits < 0 {
		return ErrInvalidArgument
	}
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		return recordUnifiedRecallStat(ctx, tx, channel, hits, defaultText(at, NowUTCMicro()))
	})
}
