package domain

import (
	"errors"
	"testing"
)

func TestRecordRecallQueryExpandedRequestHash(t *testing.T) {
	store := openTestUnified(t)
	ctx := t.Context()
	a := RecallHit{DatasetID: "scope", DocumentID: "a"}
	b := RecallHit{DatasetID: "scope", DocumentID: "b"}
	in := RecallEventInput{AgentID: "agent", EventID: "legacy", Channel: "explicit", Hits: []RecallHit{b, a, b}}
	record := func(wantRecorded bool) {
		t.Helper()
		recorded, err := store.RecordRecallQuery(ctx, in)
		if err != nil || recorded != wantRecorded {
			t.Fatalf("event %q: recorded=%v err=%v", in.EventID, recorded, err)
		}
	}
	hash := func() string {
		t.Helper()
		var hash string
		must(t, store.Reader().QueryRow(`SELECT json_extract(payload_json,'$.request_hash') FROM ops_records
			WHERE kind='recall_event' AND subject_id=? AND ref_id=?`, in.AgentID, in.EventID).Scan(&hash))
		if hash == "" {
			t.Fatal("missing event request hash")
		}
		return hash
	}
	record(true)
	oldHash, err := recallPayloadHash(in.Channel, []RecallHit{a, b})
	must(t, err)
	if got := hash(); got != oldHash {
		t.Fatalf("legacy hash = %q, want %q", got, oldHash)
	}
	in.Queries = []string{}
	record(false)
	in.EventID = "expanded"
	in.Queries = []string{"包管理器", "pnpm"}
	record(true)
	expandedHash := hash()
	if expandedHash == oldHash {
		t.Fatal("expanded query did not change the request hash")
	}
	in.Hits = []RecallHit{a, b, a}
	record(false) // Same sorted and deduplicated hits, with the same raw hit count.
	in.Queries = []string{"包管理器", "npm"}
	if _, err := store.RecordRecallQuery(ctx, in); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed queries returned %v", err)
	}
	if got := hash(); got != expandedHash {
		t.Fatalf("conflicting replay changed the original hash: %q", got)
	}
	in.EventID = "empty-expanded"
	in.Hits = nil
	record(true)
	in.Hits = []RecallHit{}
	record(false)
}
