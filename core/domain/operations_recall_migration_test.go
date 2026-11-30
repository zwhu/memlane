package domain

import (
	"database/sql"
	"errors"
	"path/filepath"
	"strconv"
	"testing"
)

func TestMigrateRecallOperationsPreservesEventIdentityAndForeignKeys(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "operations-v18.sqlite3")
	legacy, err := OpenPrivateSQLite(path)
	must(t, err)
	must(t, execSQL(ctx, legacy, storeBaseDDL+conversationUnifiedDDL+conversationUnifiedIndexes+captureConversationViews+operationsHistoryDDL+recallDDL+catalogDocumentsDDL+catalogDocumentIndexes+catalogDocumentViews+`
		INSERT INTO schema_meta VALUES(1,18,'created','updated');
		INSERT INTO operations(rid,kind,namespace,operation_id,legacy_updated_at,op_details_json)
		  VALUES(12,'legacy_history','registry_connection_operations','["original"]',10,'{"payload_json":"original"}');
		INSERT INTO recall_query_stats VALUES
		  ('automatic',2,1,1,5,NULL), (NULL,2,1,1,5,NULL), (NULL,3,2,1,6,'historical');
	`))
	in := RecallEventInput{AgentID: "old-agent", EventID: "same", Channel: "automatic", ReceivedAt: "old-time",
		Hits: []RecallHit{{DatasetID: "old-DS", DocumentID: "old-Doc"}}}
	hash, err := recallPayloadHash(in.Channel, in.Hits)
	must(t, err)
	must(t, execSQL(ctx, legacy, `INSERT INTO recall_events VALUES(?,?,?,?,?),('other-agent','same','explicit','newer-time','other-hash');`,
		in.AgentID, in.EventID, in.Channel, in.ReceivedAt, hash))
	must(t, execSQL(ctx, legacy, `INSERT INTO recall_hits VALUES('old-agent','same','old-DS','old-Doc'),('other-agent','same','other-DS','other-Doc');`))
	must(t, legacy.Close())

	store, err := OpenStore(path)
	must(t, err)
	t.Cleanup(func() { must(t, store.Close()) })
	var headerHash, receivedAt string
	must(t, store.DB().QueryRow(`SELECT payload_hash,received_at FROM recall_events WHERE agent_id=? AND event_id=?`, in.AgentID, in.EventID).Scan(&headerHash, &receivedAt))
	if headerHash != hash || receivedAt != in.ReceivedAt {
		t.Fatalf("changed event payload identity or time: %q %q", headerHash, receivedAt)
	}
	var total, hit, empty, docs int
	var last sql.NullString
	must(t, store.DB().QueryRow(`SELECT total_queries,hit_queries,empty_queries,total_hits,last_query_at FROM recall_query_stats WHERE channel='automatic'`).Scan(&total, &hit, &empty, &docs, &last))
	if total != 2 || hit != 1 || empty != 1 || docs != 5 || last.Valid {
		t.Fatalf("changed query information: %d %d %d %d %v", total, hit, empty, docs, last)
	}
	var distinctNulls int
	must(t, store.DB().QueryRow(`SELECT COUNT(DISTINCT total_queries) FROM recall_query_stats WHERE channel IS NULL`).Scan(&distinctNulls))
	if distinctNulls != 2 {
		t.Fatalf("lost a historical nullable stat key: %d", distinctNulls)
	}
	added, err := store.RecordRecallEvent(ctx, in)
	must(t, err)
	if added {
		t.Fatal("same event was recorded again after migration")
	}
	in.Hits = append(in.Hits, in.Hits[0])
	if recorded, err := store.RecordRecallQuery(ctx, in); err != nil || recorded {
		t.Fatalf("legacy query replay cannot infer its old hit count: recorded=%v err=%v", recorded, err)
	}
	var legacyCount sql.NullInt64
	must(t, store.DB().QueryRow(`SELECT query_hit_count FROM operations WHERE header_agent=? AND header_event=?`,
		in.AgentID, in.EventID).Scan(&legacyCount))
	if legacyCount.Valid {
		t.Fatalf("legacy receipt gained an invented raw count: %v", legacyCount)
	}
	in.Hits = in.Hits[:1]
	in.Hits[0].DocumentID = "different"
	if _, err := store.RecordRecallEvent(ctx, in); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed event payload returned %v", err)
	}
	must(t, store.RecordRecallQueryStat(ctx, "automatic", 3, "fresh"))
	must(t, store.DB().QueryRow(`SELECT total_queries,hit_queries,empty_queries,total_hits,last_query_at FROM recall_query_stats WHERE channel='automatic'`).Scan(&total, &hit, &empty, &docs, &last))
	if total != 3 || hit != 2 || empty != 1 || docs != 8 || last.String != "fresh" {
		t.Fatalf("unexpected updated query information: %d %d %d %d %v", total, hit, empty, docs, last)
	}
	_, err = store.DB().Exec(`INSERT INTO operations(kind,agent_id,event_id,dataset_id,document_id) VALUES('hit','missing-agent','same','ds','doc')`)
	if err == nil {
		t.Fatal("hit referencing a different agent's event was accepted")
	}
	_, err = store.DB().Exec(`DELETE FROM operations WHERE kind='recall' AND agent_id='old-agent' AND event_id='same'`)
	must(t, err)
	var remainingAgent, remainingDataset, remainingDoc string
	must(t, store.DB().QueryRow(`SELECT agent_id,dataset_id,document_id FROM recall_hits`).Scan(&remainingAgent, &remainingDataset, &remainingDoc))
	if remainingAgent != "other-agent" || remainingDataset != "other-DS" || remainingDoc != "other-Doc" {
		t.Fatalf("deleting event affected wrong hit: %s %s %s", remainingAgent, remainingDataset, remainingDoc)
	}
	var archived string
	must(t, store.DB().QueryRow(`SELECT op_details_json FROM operations WHERE kind='legacy_history' AND rid=12`).Scan(&archived))
	if archived != `{"payload_json":"original"}` {
		t.Fatalf("legacy operation changed: %s", archived)
	}
}

func TestRecordRecallQueryAtomicallyTracksRawCountsAndIdempotentReceipts(t *testing.T) {
	ctx := t.Context()
	store := newTestStore(t)
	one := RecallHit{DatasetID: "scope", DocumentID: "doc"}
	nonempty := RecallEventInput{AgentID: "agent", EventID: "with-hits", Channel: "explicit", ReceivedAt: "later", Hits: []RecallHit{one, one}}
	empty := RecallEventInput{AgentID: "agent", EventID: "without-hits", Channel: "explicit", ReceivedAt: "earlier"}
	for _, in := range []RecallEventInput{nonempty, empty} {
		for attempt := 0; attempt < 2; attempt++ {
			recorded, err := store.RecordRecallQuery(ctx, in)
			must(t, err)
			if recorded != (attempt == 0) {
				t.Fatalf("event %s attempt %d recorded=%v", in.EventID, attempt, recorded)
			}
		}
	}
	stats, err := store.GetRecallQueryStats(ctx)
	must(t, err)
	if len(stats) != 1 || stats[0] != (RecallQueryStat{
		Channel: "explicit", TotalQueries: 2, HitQueries: 1, EmptyQueries: 1, TotalHits: 2, LastQueryAt: "later",
	}) {
		t.Fatalf("query stats: %+v", stats)
	}
	var rawCount, emptyCount int
	must(t, store.DB().QueryRow(`SELECT
		(SELECT query_hit_count FROM operations WHERE header_agent='agent' AND header_event='with-hits'),
		(SELECT query_hit_count FROM operations WHERE header_agent='agent' AND header_event='without-hits')`).Scan(&rawCount, &emptyCount))
	if rawCount != 2 || emptyCount != 0 {
		t.Fatalf("query receipt counts: with hits=%d without hits=%d", rawCount, emptyCount)
	}
	_, err = store.DB().Exec(`CREATE TEMP TRIGGER fail_recall_stats BEFORE INSERT ON operations
		WHEN NEW.kind='recall_stats' BEGIN SELECT RAISE(ABORT,'test rollback'); END;`)
	must(t, err)
	nonempty.EventID = "rollback"
	if recorded, err := store.RecordRecallQuery(ctx, nonempty); err == nil || recorded {
		t.Fatalf("injected write failure returned recorded=%v err=%v", recorded, err)
	}
	var events, hits int
	must(t, store.DB().QueryRow(`SELECT (SELECT COUNT(*) FROM recall_events),(SELECT COUNT(*) FROM recall_hits)`).Scan(&events, &hits))
	doc, err := store.GetRecallDocCount(ctx, one.DatasetID, one.DocumentID)
	must(t, err)
	if events != 2 || hits != 1 || doc.TotalHits != 1 {
		t.Fatalf("failed query changed receipt or counts: events=%d hits=%d doc=%+v", events, hits, doc)
	}
}

func TestRecordRecallQueryRejectsChangedRawHitCountInEitherOrder(t *testing.T) {
	one := RecallHit{DatasetID: "scope", DocumentID: "doc"}
	for _, firstCount := range []int{1, 2} {
		t.Run(strconv.Itoa(firstCount), func(t *testing.T) {
			store := newTestStore(t)
			ctx := t.Context()
			in := RecallEventInput{AgentID: "agent", EventID: "same", Channel: "explicit", Hits: []RecallHit{one, one}}
			in.Hits = in.Hits[:firstCount]
			if recorded, err := store.RecordRecallQuery(ctx, in); err != nil || !recorded {
				t.Fatalf("recorded=%v err=%v", recorded, err)
			}
			in.Hits = in.Hits[:3-firstCount]
			if _, err := store.RecordRecallQuery(ctx, in); !errors.Is(err, ErrConflict) {
				t.Fatalf("changed raw hit count from %d to %d returned %v", firstCount, len(in.Hits), err)
			}
			if recorded, err := store.RecordRecallEvent(ctx, in); err != nil || recorded {
				t.Fatalf("direct event replay changed its old semantics: recorded=%v err=%v", recorded, err)
			}
			stats, err := store.GetRecallQueryStats(ctx)
			must(t, err)
			if len(stats) != 1 || stats[0].TotalQueries != 1 || stats[0].TotalHits != firstCount {
				t.Fatalf("changed receipt affected stats: %+v", stats)
			}
		})
	}
}
