package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/engine/native"
	"github.com/zwhu/memlane/core/gateway"
	"github.com/zwhu/memlane/core/gateway/mcp"
)

func TestInSessionRememberEndToEnd(t *testing.T) {
	ctx := t.Context()
	require := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	root := t.TempDir()
	store, err := domain.OpenUnifiedStore(filepath.Join(root, "memlane.sqlite3"))
	require(err)
	t.Cleanup(func() { _ = store.Close() })
	for _, project := range []string{"primary", "other"} {
		revision, err := store.RegistryRevision(ctx)
		require(err)
		require(store.UpsertProject(ctx, domain.Project{ID: project, DatasetID: project + "-dataset", Name: project, AutoCapture: true}, revision))
	}
	write := func(query string, args ...any) {
		t.Helper()
		require(store.WriteTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, query, args...)
			return err
		}))
	}
	write("INSERT INTO agents(id,kind,name,principal_id,created_at,updated_at) VALUES('actor','codex','Actor','owner','','')")
	setProcess := func(project string, allowed bool) {
		t.Helper()
		revision, err := store.RegistryRevision(ctx)
		require(err)
		require(store.SetACLOverride(ctx, domain.ACLOverride{TargetKind: "project", TargetID: project, AgentID: "actor",
			Access: new(domain.AccessMaintain), Capture: new(true), AutoProcess: &allowed}, revision))
	}
	setProcess("primary", true)
	setProcess("other", true)
	profile, err := store.SaveGenerationProfile(ctx, domain.GenerationProfile{ProfileID: "host", Mode: "in_session"}, "")
	require(err)
	require(store.SetActiveGeneration(ctx, profile.ProfileID, profile.Revision))
	const agentToken = "synthetic-slice4a-token"
	const managementToken = "synthetic-slice4a-management"
	stack, err := MountGatewayStack(StackConfig{Native: &native.Config{StorePath: root}, Config: gateway.Config{Store: store,
		ManagementToken: managementToken, AgentTokens: map[string]string{"actor": agentToken}}})
	require(err)
	t.Cleanup(func() { _ = stack.Engine.Close() })
	t.Cleanup(func() { _ = stack.Profiles.Close(context.Background()) })
	require(stack.Gateway.ApplyActiveGeneration(ctx))
	request := func(token, path string, body any, status int, out any) {
		t.Helper()
		raw, err := json.Marshal(body)
		require(err)
		rec := testGatewayRequest(t, stack.Gateway.Handler(), "POST", path, token, string(raw), status)
		if out != nil {
			require(json.Unmarshal(rec.Body.Bytes(), out))
		}
	}
	drainOne := func() {
		t.Helper()
		worked, err := stack.Gateway.Inbox().ProcessOnce(ctx)
		require(err)
		if !worked {
			t.Fatal("expected capture or fallback work")
		}
	}
	ingest := func(project, session, message, mode, question, answer, wantPurpose, wantPhase string) string {
		t.Helper()
		var res struct {
			Task    string `json:"task_id"`
			Purpose string `json:"delivery_purpose"`
		}
		request(agentToken, "/ingest", map[string]any{"kind": "capture_qa", "project_id": project, "session_id": session,
			"message_id": message, "mode": mode, "content": map[string]string{"question": question, "answer": answer}}, 202, &res)
		if res.Purpose != wantPurpose {
			t.Fatalf("capture purpose = %q, want %q", res.Purpose, wantPurpose)
		}
		drainOne()
		task, err := store.GatewayTask(ctx, "actor", res.Task)
		require(err)
		if task.ExtractPhase != wantPhase || task.EntryID == "" {
			t.Fatalf("archive phase = %q, want %q with an entry ID", task.ExtractPhase, wantPhase)
		}
		return task.EntryID
	}
	ordinary := func(project, session, id string) string {
		t.Helper()
		return ingest(project, session, id, "", "What changed?", "The archive uses atomic publication.", "in_session_pending", "in_session_waiting")
	}
	type rpcReply struct {
		Result struct {
			IsError bool               `json:"isError"`
			Output  mcp.RememberResult `json:"structuredContent"`
		} `json:"result"`
	}
	remember := func(session, key, scope string, ids []string, want string) mcp.RememberResult {
		t.Helper()
		var reply rpcReply
		request(agentToken, "/mcp", map[string]any{"jsonrpc": "2.0", "method": "tools/call", "id": 1,
			"params": map[string]any{"name": "remember", "arguments": map[string]any{
				"kind": "memory", "project_id": "primary", "scope": scope, "session_id": session,
				"idempotency_key": key, "title": "Archive state", "statement": "Publish archive records atomically " + key,
				"why_learned": "Verified rollback", "lesson_type": "convention",
				"source_message_ids": ids, "search_terms": []string{"quartz reflection"},
			}}}, 200, &reply)
		if want == "denied" {
			if !reply.Result.IsError {
				t.Fatal("expected the tool to reject the source or scope")
			}
		} else if reply.Result.IsError || !reply.Result.Output.OK || reply.Result.Output.Status != want {
			t.Fatalf("remember result = %+v, want %s", reply.Result, want)
		}
		return reply.Result.Output
	}
	phase := func(entry, want string) {
		t.Helper()
		var got string
		require(store.Reader().QueryRowContext(ctx, "SELECT extract_phase FROM messages WHERE entry_id=?", entry).Scan(&got))
		if got != want {
			t.Fatalf("source phase = %q, want %q", got, want)
		}
	}

	main := ordinary("primary", "live", "qa")
	var rawRecalled struct {
		Hits []engine.SearchHit `json:"hits"`
	}
	request(agentToken, "/recall", map[string]any{"project_id": "primary", "query": "atomic publication", "kind": "qa"}, 200, &rawRecalled)
	if !slices.ContainsFunc(rawRecalled.Hits, func(hit engine.SearchHit) bool { return hit.DocumentID == "rawqa:"+main }) {
		t.Fatalf("in_session_pending QA %q was absent from recall: %+v", main, rawRecalled.Hits)
	}
	rows, err := store.Reader().QueryContext(ctx, "PRAGMA foreign_key_check")
	require(err)
	violated := rows.Next()
	require(rows.Err())
	require(rows.Close())
	if violated {
		t.Fatal("foreign_key_check reported a violation on in_session_pending QA")
	}
	var integrity string
	require(store.Reader().QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&integrity))
	if integrity != "ok" {
		t.Fatalf("integrity_check on in_session_pending QA: %s", integrity)
	}
	first := remember("live", "first", "", []string{main}, "saved")
	phase(main, "in_session_committed")
	var recalled struct {
		Hits []engine.SearchHit `json:"hits"`
	}
	request(agentToken, "/recall", map[string]any{"project_id": "primary", "query": "quartz reflection"}, 200, &recalled)
	if first.DocumentID == "" || !slices.ContainsFunc(recalled.Hits, func(hit engine.SearchHit) bool { return hit.DocumentID == first.DocumentID }) {
		t.Fatal("committed reflection was absent from recall")
	}
	replay := remember("live", "first", "", []string{main}, "saved")
	if replay.DocumentID != first.DocumentID || !replay.Deduplicated {
		t.Fatal("lost-response retry did not return the original receipt")
	}

	revoked := ordinary("primary", "revoked", "qa")
	setProcess("primary", false)
	remember("revoked", "revoked", "", []string{revoked}, "denied")
	phase(revoked, "in_session_waiting")
	archived := ingest("primary", "archived", "qa", "", "Ordinary question", "Ordinary response", "archive_only", "not_required")
	remember("archived", "archived", "", []string{archived}, "denied")
	ingest("primary", "manual", "qa", "manual", "Manual question", "Manual response", "qa", "queued")
	setProcess("primary", true)
	aux := ingest("primary", "aux", "qa", "", "Generate a concise, single-line task title of at most 36 characters and under five words where possible. Start with an imperative verb. Capitalize only the first word unless the user's language, proper nouns, acronyms, or code terms require otherwise. Preserve ticket references exactly. Write in the user's language. Do not use quotes, markdown, or trailing punctuation. Do not answer the request.\n\nUser prompt:\nA task",
		`{"title":"Review task"}`, "archive_only", "not_required")
	remember("aux", "aux", "", []string{aux}, "denied")
	var indexed int
	require(store.Reader().QueryRowContext(ctx, `SELECT count(*) FROM search_chunks c JOIN messages m ON m.row_id=c.message_row_id WHERE m.entry_id IN (?,?)`, archived, aux).Scan(&indexed))
	if indexed != 0 {
		t.Fatal("archive-only QA entered search")
	}

	valid := ordinary("primary", "mixed", "valid")
	foreign := ordinary("other", "mixed", "foreign")
	tombstone := ordinary("primary", "mixed", "deleted")
	write("UPDATE messages SET archive_state='deleted' WHERE entry_id=?", tombstone)
	remember("mixed", "foreign", "", []string{valid, foreign}, "denied")
	remember("mixed", "deleted", "", []string{valid, tombstone}, "denied")
	remember("mixed", "common", "common", []string{valid}, "denied")
	remember("mixed", "first", "", []string{valid}, "denied")
	phase(valid, "in_session_waiting")

	failed := ordinary("primary", "failed", "qa")
	request(agentToken, "/session-end", map[string]any{"project_id": "primary", "session_id": "failed"}, 202, nil)
	phase(failed, "in_session_failed")
	remember("failed", "retry", "", []string{failed}, "saved")
	phase(failed, "in_session_committed")

	backup := ordinary("primary", "fallback", "qa")
	// Replace the dormant host-only model with an explicitly configured backup.
	started, finish := make(chan struct{}), make(chan struct{})
	var startOnce, finishOnce sync.Once
	var armed atomic.Bool
	unblock := func() { finishOnce.Do(func() { close(finish) }) }
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			t.Errorf("unexpected fallback request path %q", r.URL.Path)
		}
		if armed.Load() {
			startOnce.Do(func() { close(started) })
			<-finish
		}
		answer, _ := unifiedIntegrationCompleter(func() error { return nil }).Complete(r.Context(), native.CompletionRequest{})
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{
			"finish_reason": "stop", "message": map[string]string{"content": answer.Content},
		}}})
	}))
	defer provider.Close()
	defer unblock()
	// This model uses a local harness. The configured completion and worker
	// still run through the production model and lease APIs.
	write("UPDATE model_profiles SET provider='custom',model='backup',endpoint=? WHERE is_active=1", provider.URL)
	_, err = stack.Engine.ApplyModel(ctx, engine.ApplyModelRequest{
		OperationID: "fallback-model", GenerationConfig: map[string]any{"mode": "in_session", "provider": "custom", "model": "backup", "endpoint": provider.URL},
	})
	require(err)
	// Drain the explicit manual QA before allowing the fallback session to run.
	drainOne()
	armed.Store(true)
	request(agentToken, "/session-end", map[string]any{"project_id": "primary", "session_id": "fallback"}, 202, nil)
	done := make(chan error, 1)
	go func() {
		_, err := stack.Gateway.Inbox().ProcessOnce(ctx)
		done <- err
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("worker returned before contacting fallback: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("fallback never reached the model")
	}
	remember("fallback", "late", "", []string{backup}, "denied")
	unblock()
	require(<-done)
	phase(backup, "succeeded")
	var before, after int
	require(store.Reader().QueryRowContext(ctx, "SELECT count(*) FROM memories WHERE kind='memory'").Scan(&before))
	remember("fallback", "late", "", []string{backup}, "already_processed")
	require(store.Reader().QueryRowContext(ctx, "SELECT count(*) FROM memories WHERE kind='memory'").Scan(&after))
	if before != after {
		t.Fatal("late host submission wrote a second memory")
	}
}
