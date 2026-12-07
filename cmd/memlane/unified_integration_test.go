package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/engine/native"
)

type unifiedIntegrationCompleter func() error

func (c unifiedIntegrationCompleter) Complete(_ context.Context, req native.CompletionRequest) (native.CompletionResponse, error) {
	if req.SchemaName == "LessonAdjudication" {
		return native.CompletionResponse{
			Content:     `{"decisions":[]}`,
			ModelDigest: req.ExpectedModelDigest,
		}, nil
	}
	return native.CompletionResponse{
		Content:     `{"lessons":[{"title":"Storage","statement":"Atomic publication","why_learned":"Observed rollback","lesson_type":"convention","source_indices":[1],"search_terms":["commit barrier"]}],"entities":[],"edges":[]}`,
		ModelDigest: req.ExpectedModelDigest,
	}, c()
}

func (unifiedIntegrationCompleter) Probe(context.Context, engine.ProbeRequest) (engine.ProbeResult, error) {
	return engine.ProbeResult{}, errors.New("unexpected probe")
}

func TestUnifiedAtomicGroupPublication(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	store, err := domain.OpenUnifiedStore(filepath.Join(t.TempDir(), "unified.sqlite3"))
	check(err)
	defer store.Close()
	check(store.UpsertProject(ctx, domain.Project{ID: "p", DatasetID: "d", Name: "Project"}, 0))
	_, err = store.Writer().ExecContext(ctx, `INSERT INTO agents(id,name,created_at,updated_at) VALUES('agent','Agent','','')`)
	check(err)
	maintain := domain.AccessMaintain
	acl := domain.ACLOverride{TargetKind: "project", TargetID: "p", AgentID: "agent", Access: &maintain}
	check(store.SetACLOverride(ctx, acl, 1))
	scope := engine.Scope{DatasetID: "d"}
	groups := map[string]domain.UnifiedGroupCommit{}
	sessions := []string{"first", "second"}
	var rows []int64
	for _, session := range sessions {
		entry := "entry-" + session
		row, err := store.InsertMessage(ctx, domain.UnifiedMessage{
			EntryID: entry, DatasetID: "d", ProjectID: "p", SessionID: session, AgentID: "agent", Kind: "capture_trace",
			ArchiveState: "available", CapturePhase: "saved", ExtractPhase: "engine_started", AttemptID: "attempt", BatchID: "batch",
			PayloadJSON: `{"content":{"tool_name":"read","status":"success"}}`, EventAt: "2026-12-04T00:00:00Z",
		})
		check(err)
		rows = append(rows, row)
		var stamp string
		check(store.Reader().QueryRowContext(ctx, "SELECT updated_at FROM messages WHERE row_id=?", row).Scan(&stamp))
		key, err := json.Marshal([]any{"d", session, []string{entry}})
		check(err)
		groups[fmt.Sprintf("%x", sha256.Sum256(key))] = domain.UnifiedGroupCommit{Members: []domain.UnifiedMessageVersion{{RowID: row, UpdatedAt: stamp}}}
	}

	var eng *native.Engine
	calls := 0
	completer := unifiedIntegrationCompleter(func() error {
		calls++
		if calls != 2 {
			return nil
		}
		hits, err := eng.Search(ctx, engine.SearchRequest{Scopes: []engine.Scope{scope}, Query: "commit barrier"})
		if err != nil {
			return err
		}
		if len(hits.Hits) != 1 {
			return fmt.Errorf("first group was not visible during the second completion: %d hits", len(hits.Hits))
		}
		none := domain.AccessNone
		acl.Access = &none
		return store.SetACLOverride(ctx, acl, 2)
	})
	eng, err = native.OpenWithHandles(ctx, native.Config{Completer: completer}, store.WriteCoordinator)
	check(err)
	defer eng.Close()
	hook := domain.BuildGroupCommitHook(domain.UnifiedCommitLease{ProjectID: "p", DatasetID: "d", AgentID: "agent", AttemptID: "attempt", BatchID: "batch", RegistryRevision: 2}, groups)
	out, err := eng.Extract(ctx, engine.ExtractRequest{Scope: scope, Mode: engine.ExtractModeSessions, SessionIDs: sessions, AttemptID: "attempt", OnGroupCommitTx: hook})
	if !errors.Is(err, domain.ErrForbidden) || len(out.TouchedDocIDs) != 1 || calls != 2 {
		t.Fatalf("partial commit: documents=%d calls=%d error=%v", len(out.TouchedDocIDs), calls, err)
	}
	var first, second string
	check(store.Reader().QueryRowContext(ctx, "SELECT extract_phase FROM messages WHERE row_id=?", rows[0]).Scan(&first))
	check(store.Reader().QueryRowContext(ctx, "SELECT extract_phase FROM messages WHERE row_id=?", rows[1]).Scan(&second))
	if first != "succeeded" || second != "engine_started" {
		t.Fatalf("unexpected message phases: %s, %s", first, second)
	}
	var receipts, memories int
	check(store.Reader().QueryRowContext(ctx, `SELECT (SELECT count(*) FROM ops_records WHERE kind='extract_group_run' AND status='committed'
	 AND json_extract(payload_json,'$.document_ids[0]')=?),(SELECT count(*) FROM memories)`, out.TouchedDocIDs[0]).Scan(&receipts, &memories))
	if receipts != 1 || memories != 1 {
		t.Fatalf("receipts=%d memories=%d", receipts, memories)
	}
	hits, err := eng.Search(ctx, engine.SearchRequest{Scopes: []engine.Scope{scope}, Query: "commit barrier"})
	check(err)
	if len(hits.Hits) != 1 || hits.Hits[0].DocumentID != out.TouchedDocIDs[0] {
		t.Fatalf("unexpected committed search results: %d", len(hits.Hits))
	}
	check(eng.VerifySearchIndexIntegrity(ctx))
}
