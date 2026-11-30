package domain

import (
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestCatalogEvidenceSurvivesProjectionRebuild(t *testing.T) {
	ctx := t.Context()
	store := openCatalogPublishTestStore(t)
	must(t, store.UpsertProject(ctx, Project{ID: "p", Name: "Project", DatasetID: "ds"}))
	older := DocumentProvenance{
		DatasetID: "ds", DocumentID: "old", LessonType: "state", StateKey: "state",
		FirstSourceDate: "2026-11-01", SourceDateStatus: "linked_qa", SourceQAIDs: []string{"old-qa"},
	}
	newer := older
	newer.DocumentID, newer.FirstSourceDate, newer.SourceQAIDs = "new", "2026-11-20", []string{"new-qa"}
	lockedOld, err := store.LockDocumentProvenance(ctx, older)
	must(t, err)
	lockedNew, err := store.LockDocumentProvenance(ctx, newer)
	must(t, err)
	if lockedOld.FirstSourceDate != older.FirstSourceDate || lockedNew.FirstSourceDate != newer.FirstSourceDate {
		t.Fatalf("two versions of one key lost their dates: old=%+v new=%+v", lockedOld, lockedNew)
	}
	_, err = store.DB().Exec(`INSERT INTO catalog(record_kind,dataset_id,provenance_type,provenance_key,first_source_date,source_date_status)
		VALUES('key_evidence','ds','pitfall','key-only','2026-10-01','session_date')`)
	must(t, err)

	project := CatalogPublishInput{DatasetID: "ds", Exists: true, Docs: []CatalogPublishDoc{{
		CatalogDoc: CatalogDoc{DocID: "new", Kind: "knowledge", IsKnowledge: true, LessonType: "state", StateKey: "state"},
		Provenance: &newer,
	}}}
	_, err = store.PublishDatasetCatalog(ctx, project)
	must(t, err)
	recorded, err := store.RecordRecallEvent(ctx, RecallEventInput{AgentID: "agent", EventID: "first", Channel: "explicit",
		Hits: []RecallHit{{DatasetID: "ds", DocumentID: "new"}, {DatasetID: "ds", DocumentID: "outside"}}})
	must(t, err)
	if !recorded {
		t.Fatal("recall event was not recorded")
	}

	must(t, store.ClearCatalogProjection(ctx))
	docs, err := store.ListCatalogDocs(ctx, "ds", "knowledge", 10)
	must(t, err)
	if len(docs) != 0 {
		t.Fatalf("cleared projection still lists %d documents", len(docs))
	}
	for _, want := range []DocumentProvenance{lockedOld, lockedNew} {
		got, err := store.GetDocumentProvenance(ctx, want.DatasetID, want.DocumentID)
		must(t, err)
		if got.FirstSourceDate != want.FirstSourceDate || got.SyncSeq != want.SyncSeq {
			t.Fatalf("projection clearing changed document evidence: got=%+v want=%+v", got, want)
		}
	}
	key, err := store.GetKeyedProvenance(ctx, "ds", "pitfall", "key-only")
	must(t, err)
	if key.FirstSourceDate != "2026-10-01" {
		t.Fatalf("key-only evidence changed: %+v", key)
	}
	_, err = store.PublishDatasetCatalog(ctx, project)
	must(t, err)
	docs, err = store.ListCatalogDocs(ctx, "ds", "knowledge", 10)
	must(t, err)
	hidden, err := store.GetRecallDocCount(ctx, "ds", "outside")
	must(t, err)
	if len(docs) != 1 || docs[0].DocID != "new" || docs[0].RecallCount != 1 || docs[0].RecallDescKey != -1 || hidden.TotalHits != 1 {
		t.Fatalf("projection rebuild changed visible sorting or historical counts: docs=%+v outside=%+v", docs, hidden)
	}
}

func TestMigrateCatalogPreservesNullableDatasetStateKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "catalog-v17.sqlite3")
	legacy, err := OpenPrivateSQLite(path)
	must(t, err)
	_, err = legacy.Exec(storeBaseDDL + conversationUnifiedDDL + conversationUnifiedIndexes + captureConversationViews + catalogDDL + `
		INSERT INTO schema_meta VALUES(1,17,'created','updated');
		INSERT INTO catalog(dataset_id,has_snapshot,doc_count,publish_phase,publish_error) VALUES
			(NULL,1,4,'failed','first'), (NULL,0,0,'pending','second'), ('',1,7,'ok','blank');
	`)
	must(t, err)
	must(t, legacy.Close())
	for i := 0; i < 2; i++ {
		store, err := OpenStore(path)
		must(t, err)
		var matched, total int
		err = store.DB().QueryRow(`SELECT COUNT(*), SUM(CASE
			WHEN dataset_id IS NULL AND has_snapshot=1 AND doc_count=4 AND publish_phase='failed' AND publish_error='first' THEN 1
			WHEN dataset_id IS NULL AND has_snapshot=0 AND doc_count=0 AND publish_phase='pending' AND publish_error='second' THEN 1
			WHEN dataset_id='' AND has_snapshot=1 AND doc_count=7 AND publish_phase='ok' AND publish_error='blank' THEN 1
			ELSE 0 END) FROM catalog_dataset_states`).Scan(&total, &matched)
		must(t, err)
		if matched != 3 || total != 3 {
			t.Fatalf("legacy state rows: %d matched, %d total", matched, total)
		}
		for _, kind := range []string{"document", "key_evidence", "redirect"} {
			if _, err := store.DB().Exec(`INSERT INTO catalog(record_kind,dataset_id) VALUES(?,NULL)`, kind); err == nil {
				t.Fatalf("%s accepted a NULL dataset_id", kind)
			}
		}
		must(t, store.Close())
	}
}

func TestCatalogDistinguishesNonUUIDDatasetAndDocumentIDs(t *testing.T) {
	ctx := t.Context()
	store := openCatalogPublishTestStore(t)
	for _, project := range []Project{{ID: "a", Name: "A", DatasetID: "scope-a"}, {ID: "b", Name: "B", DatasetID: "scopea"}} {
		must(t, store.UpsertProject(ctx, project))
		_, err := store.PublishDatasetCatalog(ctx, CatalogPublishInput{
			DatasetID: project.DatasetID, Exists: true,
			Docs: []CatalogPublishDoc{
				{CatalogDoc: CatalogDoc{DocID: "doc-a", Kind: "knowledge", IsKnowledge: true}},
				{CatalogDoc: CatalogDoc{DocID: "doca", Kind: "knowledge", IsKnowledge: true}},
			},
		})
		must(t, err)
	}
	must(t, store.WithTx(ctx, func(tx *sql.Tx) error {
		return recordDocRedirectTx(ctx, tx, "scope-a", "old-a", "doc-a")
	}))
	for _, hit := range []RecallHit{{DatasetID: "scope-a", DocumentID: "old-a"}, {DatasetID: "scopea", DocumentID: "old-a"}} {
		_, err := store.RecordRecallEvent(ctx, RecallEventInput{AgentID: "agent", EventID: hit.DatasetID, Channel: "explicit", Hits: []RecallHit{hit}})
		must(t, err)
	}
	assertDocs := func(dataset string, want map[string]int) {
		t.Helper()
		docs, err := store.ListCatalogDocs(ctx, dataset, "knowledge", 10)
		must(t, err)
		if len(docs) != len(want) {
			t.Fatalf("dataset %s: got %d docs, want %d", dataset, len(docs), len(want))
		}
		for _, doc := range docs {
			if n, ok := want[doc.DocID]; !ok || n != doc.RecallCount {
				t.Fatalf("dataset %s document %s: got %d, want %d", dataset, doc.DocID, doc.RecallCount, n)
			}
		}
	}
	assertDocs("scope-a", map[string]int{"doc-a": 1, "doca": 0})
	assertDocs("scopea", map[string]int{"doc-a": 0, "doca": 0})
	count, err := store.GetRecallDocCount(ctx, "scopea", "old-a")
	must(t, err)
	if count.TotalHits != 1 {
		t.Fatalf("other dataset lost its distinct recall: %+v", count)
	}
	must(t, store.DeleteProject(ctx, "a"))
	assertDocs("scope-a", nil)
	assertDocs("scopea", map[string]int{"doc-a": 0, "doca": 0})
}

func TestRecallKeepsMalformedWrappedUUIDDistinct(t *testing.T) {
	ctx := t.Context()
	store := openCatalogPublishTestStore(t)
	const uuid = "12345678-1234-1234-abcd-123456789abc"
	const wrapped = "(" + uuid + ")"
	must(t, store.UpsertProject(ctx, Project{ID: "p", Name: "P", DatasetID: "scope"}))
	_, err := store.PublishDatasetCatalog(ctx, CatalogPublishInput{DatasetID: "scope", Exists: true,
		Docs: []CatalogPublishDoc{
			{CatalogDoc: CatalogDoc{DocID: uuid, Kind: "knowledge", IsKnowledge: true}},
			{CatalogDoc: CatalogDoc{DocID: wrapped, Kind: "knowledge", IsKnowledge: true}},
		},
	})
	must(t, err)
	_, err = store.RecordRecallEvent(ctx, RecallEventInput{AgentID: "a", EventID: "wrapped", Channel: "explicit",
		Hits: []RecallHit{{DatasetID: "scope", DocumentID: wrapped}}})
	must(t, err)
	wrappedCount, err := store.GetRecallDocCount(ctx, "scope", wrapped)
	must(t, err)
	if wrappedCount.TotalHits != 1 {
		t.Fatalf("wrapped document did not keep its hit: %+v", wrappedCount)
	}
	if _, err := store.GetRecallDocCount(ctx, "scope", uuid); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bare document changed when wrapped form was recalled: %v", err)
	}
	for _, spelling := range []string{"1234567812341234ABCD123456789ABC", "URN:UUID:" + uuid, "{" + uuid + "}", strings.ToUpper(uuid)} {
		_, err := store.RecordRecallEvent(ctx, RecallEventInput{AgentID: "a", EventID: spelling, Channel: "explicit",
			Hits: []RecallHit{{DatasetID: "scope", DocumentID: spelling}}})
		must(t, err)
	}
	bareCount, err := store.GetRecallDocCount(ctx, "scope", uuid)
	must(t, err)
	if bareCount.TotalHits != 4 {
		t.Fatalf("valid UUID spellings should share four hits: %+v", bareCount)
	}
}
