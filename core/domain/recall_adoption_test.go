package domain

import (
	"errors"
	"testing"
)

func TestRecordMemoryAnchorAdoption(t *testing.T) {
	s := openUnifiedRepoTest(t)
	ctx := t.Context()
	must(t, execSQL(ctx, s.Writer(), `INSERT INTO memories(id,dataset_id,kind,title,content,content_hash,lifecycle_state,meta_json,created_at,updated_at)
		VALUES('m','d','memory','M','','','active','{"keep":"x"}','',''),
		('other','d','memory','O','','','active','{}','',''),
		('stale-m','d','memory','S','','','stale','{}','',''),
		('deleted-m','d','memory','D','','','deleted','{}','',''),
		('superseded-m','d','memory','P','','','superseded','{}','','')`))
	// Absent fields coalesce to zero values for existing callers.
	count, err := s.RecallCount(ctx, "d", "m")
	must(t, err)
	if count.AdoptedSessions != 0 || count.AdoptedReads != 0 || count.AdoptedEdits != 0 || count.LastAdoptedAt != "" || count.Rev != 0 {
		t.Fatalf("fresh memory adoption: %+v", count)
	}
	// Recall count fallback rows (raw QA) report zero adoption as well.
	_, err = s.RecordRecallQuery(ctx, RecallEventInput{AgentID: "a", EventID: "e", Channel: "automatic", Hits: []RecallHit{{"d", "m"}, {"d", "rawqa:x"}}})
	must(t, err)
	raw, err := s.RecallCount(ctx, "d", "rawqa:x")
	must(t, err)
	if raw.TotalHits != 1 || raw.AdoptedSessions != 0 || raw.LastAdoptedAt != "" {
		t.Fatalf("raw recall count: %+v", raw)
	}

	record := func(in AnchorAdoptionInput) bool {
		t.Helper()
		ok, err := s.RecordMemoryAnchorAdoption(ctx, in)
		must(t, err)
		return ok
	}
	// Session 1: read, then edit upgrade without a second session credit.
	if !record(AnchorAdoptionInput{DatasetID: "d", DocumentID: "m", AddSession: true, AddRead: true, AdoptedAt: "2026-12-07T01:00:00.000000Z"}) {
		t.Fatal("read adoption not applied")
	}
	record(AnchorAdoptionInput{DatasetID: "d", DocumentID: "m", AddEdit: true, AdoptedAt: "2026-12-07T01:05:00.000000Z"})
	count, err = s.RecallCount(ctx, "d", "m")
	must(t, err)
	if count.AdoptedSessions != 1 || count.AdoptedReads != 1 || count.AdoptedEdits != 1 ||
		count.LastAdoptedAt != "2026-12-07T01:05:00.000000Z" || count.Rev != 3 || count.TotalHits != 1 {
		t.Fatalf("session 1 adoption: %+v", count)
	}
	// Session 2: edit only; an older timestamp never moves last_adopted_at back.
	record(AnchorAdoptionInput{DatasetID: "d", DocumentID: "m", AddSession: true, AddEdit: true, AdoptedAt: "2026-12-06T00:00:00.000000Z"})
	count, err = s.RecallCount(ctx, "d", "m")
	must(t, err)
	if count.AdoptedSessions != 2 || count.AdoptedReads != 1 || count.AdoptedEdits != 2 || count.LastAdoptedAt != "2026-12-07T01:05:00.000000Z" {
		t.Fatalf("multi-session adoption: %+v", count)
	}
	var keep string
	must(t, s.Reader().QueryRowContext(ctx, `SELECT json_extract(meta_json,'$.keep') FROM memories WHERE id='m'`).Scan(&keep))
	if keep != "x" {
		t.Fatalf("unrelated meta field lost: %q", keep)
	}
	other, err := s.RecallCount(ctx, "d", "other")
	must(t, err)
	if other.AdoptedSessions != 0 || other.Rev != 0 {
		t.Fatalf("adoption leaked to another memory: %+v", other)
	}
	// Unknown memories, raw QA documents, and deleted/superseded rows are no-ops;
	// stale memories remain eligible; empty credits are rejected.
	if !record(AnchorAdoptionInput{DatasetID: "d", DocumentID: "stale-m", AddSession: true, AddRead: true}) {
		t.Fatal("stale memory adoption must be applied")
	}
	staleCount, err := s.RecallCount(ctx, "d", "stale-m")
	must(t, err)
	if staleCount.AdoptedSessions != 1 || staleCount.AdoptedReads != 1 || staleCount.Rev != 1 {
		t.Fatalf("stale adoption: %+v", staleCount)
	}
	for _, id := range []string{"deleted-m", "superseded-m"} {
		if record(AnchorAdoptionInput{DatasetID: "d", DocumentID: id, AddSession: true, AddRead: true}) {
			t.Fatalf("%s memory must not accept adoption", id)
		}
		got, err := s.RecallCount(ctx, "d", id)
		must(t, err)
		if got.AdoptedSessions != 0 || got.AdoptedReads != 0 || got.AdoptedEdits != 0 || got.Rev != 0 || got.LastAdoptedAt != "" {
			t.Fatalf("%s metadata mutated: %+v", id, got)
		}
	}
	if record(AnchorAdoptionInput{DatasetID: "d", DocumentID: "rawqa:x", AddSession: true, AddRead: true}) ||
		record(AnchorAdoptionInput{DatasetID: "other-ds", DocumentID: "m", AddSession: true, AddRead: true}) {
		t.Fatal("adoption must only touch an existing active/stale memory in its dataset")
	}
	if _, err := s.RecordMemoryAnchorAdoption(ctx, AnchorAdoptionInput{DatasetID: "d", DocumentID: "m"}); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("empty adoption credit: %v", err)
	}
	if _, err := s.RecordMemoryAnchorAdoption(ctx, AnchorAdoptionInput{DocumentID: "m", AddRead: true}); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("missing dataset: %v", err)
	}
}
