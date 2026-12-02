package domain

import (
	"errors"
	"testing"
)

func TestRecordRecallQueryExpandedRequestHash(t *testing.T) {
	store := newTestStore(t)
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
		var hash, operationHash string
		must(t, store.DB().QueryRow(`SELECT e.payload_hash,o.request_hash FROM recall_events e JOIN operations o
			ON o.header_agent=e.agent_id AND o.header_event=e.event_id WHERE e.agent_id=? AND e.event_id=?`, in.AgentID, in.EventID).Scan(&hash, &operationHash))
		if hash != operationHash || hash == "" {
			t.Fatalf("event hash %q differs from operation hash %q", hash, operationHash)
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
