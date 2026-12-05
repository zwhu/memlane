package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/domain/legacymigrate"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/engine/native"
)

// TestScale50kRealSQLiteConcurrency exercises the storage workload through
// the production repositories, including a reader pinned to a WAL snapshot.
func TestScale50kRealSQLiteConcurrency(t *testing.T) {
	const (
		size       = 50_000
		rounds     = 100
		pageSize   = 30
		pageBudget = 70 * time.Millisecond
	)
	setup := t.Context()
	store, err := domain.OpenUnifiedStore(filepath.Join(t.TempDir(), "memlane.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.UpsertProject(setup, domain.Project{ID: "project", DatasetID: "dataset", Name: "Scale"}, 0); err != nil {
		t.Fatal(err)
	}
	const numbers = `WITH RECURSIVE numbers(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM numbers WHERE n < ?) `
	err = store.WriteTx(setup, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(setup, `INSERT INTO agents(id,name,created_at,updated_at) VALUES('agent','Scale','','')`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(setup, numbers+`INSERT INTO sessions(dataset_id,session_id,project_id,updated_at,sort_ts_desc_key)
			SELECT 'dataset',printf('session-%05d',n),'project','',-n FROM numbers`, size); err != nil {
			return err
		}
		_, err := tx.ExecContext(setup, numbers+`INSERT INTO memories(id,dataset_id,kind,title,content,content_hash,session_id,effective_date,sort_ts_desc_key,created_at,updated_at)
			SELECT printf('memory-%05d',n),'dataset','memory','Scale','Synthetic memory','seed',printf('session-%05d',n),'2026-12-05',-n,'','' FROM numbers`, size)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(setup, 2*time.Minute)
	defer cancel()
	reader, err := store.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Rollback()
	var sessionCount, memoryCount int
	if err := reader.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM sessions),(SELECT count(*) FROM memories)`).Scan(&sessionCount, &memoryCount); err != nil {
		t.Fatal(err)
	}
	if sessionCount != size || memoryCount != size {
		t.Fatalf("seeded %d sessions and %d memories", sessionCount, memoryCount)
	}
	revision, err := store.RegistryRevision(ctx)
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	start := make(chan struct{})
	run := func(name string, task func() error) {
		wg.Go(func() {
			<-start
			if err := task(); err != nil {
				t.Errorf("%s: %v", name, err)
				cancel()
			}
		})
	}
	run("capture archive", func() error {
		for i := range rounds {
			_, err := store.InsertMessage(ctx, domain.UnifiedMessage{
				TaskID: fmt.Sprintf("ingest-%d", i), DatasetID: "dataset", ProjectID: "project",
				SessionID: fmt.Sprintf("live-%d", i), AgentID: "agent", Kind: "capture_qa", ArchiveState: "available",
				EventAt: "2026-12-05T00:00:00Z", PayloadJSON: `{"content":{"question":"How?","answer":"Atomically."}}`,
			})
			if err != nil {
				return err
			}
		}
		return nil
	})
	run("ACL changes", func() error {
		for i := range rounds {
			access := domain.AccessMaintain
			if i%2 == 0 {
				access = domain.AccessRead
			}
			if err := store.SetACLOverride(ctx, domain.ACLOverride{
				TargetKind: "project", TargetID: "project", AgentID: "agent", Access: &access,
			}, revision+i); err != nil {
				return err
			}
		}
		return nil
	})
	run("recall accounting", func() error {
		for i := range rounds {
			channel := "automatic"
			if i%2 == 0 {
				channel = "explicit"
			}
			saved, err := store.RecordRecallQuery(ctx, domain.RecallEventInput{
				AgentID: "agent", EventID: fmt.Sprintf("event-%d", i), Channel: channel,
				Hits: []domain.RecallHit{{DatasetID: "dataset", DocumentID: "memory-00001"}},
			})
			if err != nil || !saved {
				return fmt.Errorf("recall event %d was not recorded (saved=%t, error=%v)", i, saved, err)
			}
		}
		return nil
	})
	for _, view := range []string{"project_date", "project_recall"} {
		run(view, func() error {
			var samples []time.Duration
			for range rounds {
				started := time.Now()
				first, err := store.ListMemoryPage(ctx, view, "dataset", nil, pageSize)
				if err != nil {
					return err
				}
				samples = append(samples, time.Since(started))
				if len(first) != pageSize {
					return fmt.Errorf("first page has %d rows", len(first))
				}
				started = time.Now()
				second, err := store.ListMemoryPage(ctx, view, "dataset", &first[pageSize-1].UnifiedPageCursor, pageSize)
				if err != nil {
					return err
				}
				samples = append(samples, time.Since(started))
				if len(second) != pageSize {
					return fmt.Errorf("second page has %d rows", len(second))
				}
			}
			slices.Sort(samples)
			p95 := samples[(len(samples)*95+99)/100-1]
			t.Logf("%s page latency P95 = %v (%d samples)", view, p95, len(samples))
			if p95 > pageBudget {
				return fmt.Errorf("P95 %v exceeded %v", p95, pageBudget)
			}
			return nil
		})
	}
	close(start)
	wg.Wait()
	if t.Failed() {
		return
	}
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "ANALYZE")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.CheckHotQueryPlans(ctx, "dataset", "session-00001"); err != nil {
		t.Fatal(err)
	}
	var oldMessages, newMessages int
	if err := reader.QueryRowContext(ctx, `SELECT count(*) FROM messages`).Scan(&oldMessages); err != nil {
		t.Fatal(err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT count(*) FROM messages`).Scan(&newMessages); err != nil {
		t.Fatal(err)
	}
	if oldMessages != 0 || newMessages != rounds {
		t.Fatalf("snapshot sees %d messages, current reader sees %d", oldMessages, newMessages)
	}
	recall, err := store.RecallCount(ctx, "dataset", "memory-00001")
	if err != nil {
		t.Fatal(err)
	}
	if recall.TotalHits != rounds {
		t.Fatalf("recall total = %d, want %d", recall.TotalHits, rounds)
	}
	if recall.AutoHits != rounds/2 || recall.ExplicitHits != rounds/2 {
		t.Fatalf("automatic hits = %d, explicit hits = %d", recall.AutoHits, recall.ExplicitHits)
	}
	finalRevision, err := store.RegistryRevision(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if finalRevision != revision+rounds {
		t.Fatalf("registry revision = %d, want %d", finalRevision, revision+rounds)
	}
}

func TestUnifiedGatewayEndToEndSingleDB(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	legacyPath := filepath.Join(t.TempDir(), "memlane.sqlite3")
	legacy, err := legacymigrate.OpenV29ForTest(legacyPath)
	check(err)
	check(legacy.Close())
	useUnified, err := domain.IsUnifiedDatabase(ctx, legacyPath)
	check(err)
	if useUnified {
		t.Fatal("daemon probe selected unified mode for v29")
	}
	root := t.TempDir()
	dbPath := filepath.Join(root, "memlane.sqlite3")
	store, err := domain.OpenUnifiedStore(dbPath)
	check(err)
	t.Cleanup(func() { check(store.Close()) })
	unified, err := domain.IsUnifiedDatabase(ctx, dbPath)
	check(err)
	if !unified {
		t.Fatal("daemon probe did not recognize v30")
	}
	check(store.UpsertProject(ctx, domain.Project{ID: "p", DatasetID: "d", Name: "Project", AutoCapture: true, ToolGraphJSON: `{"enabled":true}`}, 0))
	check(store.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO agents(id,kind,name,principal_id,created_at,updated_at) VALUES('agent','codex','Agent','principal','','')`)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO model_profiles(profile_id,revision,digest,mode,bridge_kind,model,is_active,created_at)
			VALUES('active',1,'test-digest','agent_bridge','codex','test-model',1,'')`)
		return err
	}))
	maintain := domain.AccessMaintain
	acl := domain.ACLOverride{TargetKind: "project", TargetID: "p", AgentID: "agent", Access: &maintain, Capture: new(true), AutoProcess: new(true)}
	check(store.SetACLOverride(ctx, acl, 1))

	secondStarted := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	calls := 0
	const management = "test-management-token-only"
	const agent = "test-agent-token-only"
	completer := unifiedGatewayCompleter{unifiedIntegrationCompleter(func() error {
		calls++
		if calls == 2 {
			close(secondStarted)
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	})}
	stack, err := MountGatewayStack(StackConfig{Unified: store, Native: &native.Config{StorePath: root, Completer: completer},
		ManagementToken: management, AgentTokens: map[string]string{"agent": agent}})
	check(err)
	srv := stack.Gateway
	t.Cleanup(func() { check(stack.Profiles.Close(context.Background())) })
	check(srv.ApplyActiveGeneration(ctx))
	eng := stack.EngineCloser.(*native.Engine)
	t.Cleanup(func() { check(eng.Close()) })
	request := func(method, path, token string, body any, want int, out any) {
		t.Helper()
		raw, err := json.Marshal(body)
		check(err)
		req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(string(raw)))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()
		srv.Handler().ServeHTTP(recorder, req)
		res := recorder.Result()
		defer res.Body.Close()
		if res.StatusCode != want {
			t.Fatalf("%s %s status=%d, want %d", method, path, res.StatusCode, want)
		}
		if out != nil {
			check(json.NewDecoder(res.Body).Decode(out))
		}
	}
	for _, path := range []string{"/api/overview/bootstrap", "/api/projects", "/api/projects/p", "/api/projects/p/graph",
		"/v1/capabilities", "/v1/runtime/monitor", "/api/agents"} {
		request("GET", path, management, nil, 200, nil)
	}
	var active struct {
		Profile string `json:"active_profile_id"`
	}
	request("GET", "/api/generation/state", management, nil, 200, &active)
	if active.Profile != "active" {
		t.Fatal("missing active model profile")
	}
	request("GET", "/mcp", agent, nil, 200, nil)
	request("POST", "/mcp", agent, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{"protocolVersion": "2025-03-26"}}, 200, nil)
	fakeCredential := "sk-" + strings.Repeat("x", 32)
	var filtered struct {
		Filtered bool `json:"filtered"`
	}
	request("POST", "/ingest", agent, map[string]any{"project_id": "p", "session_id": "filtered", "mode": "manual", "kind": "capture_qa",
		"content": map[string]any{"question": "question", "answer": fakeCredential}}, 200, &filtered)
	if !filtered.Filtered {
		t.Fatal("credential capture was not filtered")
	}
	var skipped struct {
		Status   string `json:"status"`
		Accepted bool   `json:"accepted"`
	}
	request("POST", "/ingest", agent, map[string]any{"project_id": "p", "session_id": "low-signal", "kind": "capture_trace",
		"content": map[string]any{"origin_function": "Read", "status": "success", "method_params": map[string]any{"path": "source.go"}}}, 200, &skipped)
	if skipped.Status != "skipped_low_signal_trace" || skipped.Accepted {
		t.Fatalf("trace admission status=%q", skipped.Status)
	}
	request("POST", "/ingest", agent, map[string]any{"project_id": "p", "session_id": "self", "kind": "capture_trace",
		"content": map[string]any{"origin_function": "mcp__memlane__remember", "status": "success"}}, 200, &skipped)
	if skipped.Status != "skipped_self_tool" || skipped.Accepted {
		t.Fatal("Memlane self capture was admitted")
	}
	var filteredCount int
	check(store.Reader().QueryRowContext(ctx, `SELECT count(*) FROM messages`).Scan(&filteredCount))
	if filteredCount != 0 {
		t.Fatal("filtered capture entered the delivery queue")
	}
	check(store.Reader().QueryRowContext(ctx, `SELECT count(*) FROM ops_records WHERE kind='filter_event'
	    AND json_extract(payload_json,'$.category')='secret_value' AND instr(payload_json,?)=0`, fakeCredential).Scan(&filteredCount))
	if filteredCount != 1 {
		t.Fatal("missing safe filter audit")
	}
	ingest := func(kind, key string, content any) {
		t.Helper()
		request("POST", "/ingest", agent, map[string]any{"project_id": "p", "session_id": "session", "mode": "manual", "user_id": "engine-subject",
			"kind": kind, "capture_key": key, "content": content}, 202, nil)
	}
	ingest("document", "document", "A reference document.")
	worked, err := srv.Inbox().ProcessOnce(ctx)
	check(err)
	if !worked {
		t.Fatal("document work was not processed")
	}
	var docPhase string
	check(store.Reader().QueryRowContext(ctx, `SELECT extract_phase FROM messages WHERE kind='document'`).Scan(&docPhase))
	if docPhase != "succeeded" {
		t.Fatalf("document commit hook left phase %s", docPhase)
	}
	ingest("capture_trace", "trace", map[string]any{"tool_name": "read", "origin_function": "read", "status": "success"})
	for i := range 5 {
		ingest("capture_qa", fmt.Sprintf("qa-%d", i), map[string]any{
			"question": fmt.Sprintf("Storage question %d", i), "answer": strings.Repeat("Storage uses SQLite. ", 420),
		})
	}
	for range 6 {
		worked, err := srv.Inbox().ProcessOnce(ctx)
		check(err)
		if !worked {
			t.Fatal("queued delivery was not processed")
		}
	}

	finished := make(chan error, 1)
	go func() { _, err := srv.Inbox().ProcessOnce(ctx); finished <- err }()
	defer func() {
		unblock()
		if finished != nil {
			<-finished
		}
	}()
	select {
	case <-secondStarted:
	case err := <-finished:
		finished = nil
		t.Fatalf("extraction ended before second group: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("second group did not reach the completion barrier")
	}
	var firstID string
	check(store.Reader().QueryRowContext(ctx, `SELECT json_extract(payload_json,'$.document_ids[0]')
		FROM ops_records WHERE kind='extract_group_run' AND status='committed'`).Scan(&firstID))
	for _, channel := range []string{"automatic", "explicit"} {
		var recall struct {
			EventID string             `json:"event_id"`
			Hits    []engine.SearchHit `json:"hits"`
		}
		request("POST", "/recall", agent, map[string]any{"project_id": "p", "query": "commit barrier", "channel": channel}, 200, &recall)
		if recall.EventID == "" || len(recall.Hits) != 1 || recall.Hits[0].DocumentID != firstID || recall.Hits[0].Score <= 1 {
			t.Fatalf("%s recall did not return the committed BM25 hit", channel)
		}
	}
	count, err := store.RecallCount(ctx, "d", firstID)
	check(err)
	if count.AutoHits != 1 || count.ExplicitHits != 1 {
		t.Fatalf("recall counts = %+v", count)
	}

	var knowledge struct {
		Items []struct {
			DocumentID string `json:"document_id"`
		}
	}
	request("GET", "/api/projects/p/knowledge", management, nil, 200, &knowledge)
	if len(knowledge.Items) != 2 || !slices.ContainsFunc(knowledge.Items, func(item struct {
		DocumentID string `json:"document_id"`
	}) bool {
		return item.DocumentID == firstID
	}) {
		t.Fatal("first group was not visible in project knowledge")
	}
	var correctArchiveMetadata int
	check(store.Reader().QueryRowContext(ctx, `SELECT count(*) FROM messages WHERE user_id='principal'
	    AND json_extract(meta_json,'$.engine_user_id')='engine-subject' AND
	    ((kind='capture_qa' AND json_type(meta_json,'$.archive_title')='text') OR
	        (kind<>'capture_qa' AND json_type(meta_json,'$.archive_title') IS NULL))`).Scan(&correctArchiveMetadata))
	if correctArchiveMetadata != 7 {
		t.Fatalf("archive identity and title applied to %d records", correctArchiveMetadata)
	}
	var archiveRead struct {
		Result struct {
			Structured struct {
				Messages []json.RawMessage `json:"messages"`
			} `json:"structuredContent"`
		}
	}
	request("POST", "/mcp", agent, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": map[string]any{
		"name": "read_archive", "arguments": map[string]any{"project_id": "p", "session_id": "session", "limit": 1},
	}}, 200, &archiveRead)
	if len(archiveRead.Result.Structured.Messages) != 1 {
		t.Fatalf("MCP archive returned %d QA messages", len(archiveRead.Result.Structured.Messages))
	}
	var raw struct {
		Items []struct {
			SessionID    string `json:"session_id"`
			MessageCount int    `json:"msg_count"`
			ToolCalls    int    `json:"tool_calls"`
		}
	}
	request("GET", "/api/raw-records", management, nil, 200, &raw)
	if len(raw.Items) != 1 || raw.Items[0].SessionID != "session" || raw.Items[0].MessageCount != 5 || raw.Items[0].ToolCalls != 1 {
		t.Fatalf("raw records did not aggregate QA and Trace: %+v", raw.Items)
	}

	none := domain.AccessNone
	acl.Access = &none
	check(store.SetACLOverride(ctx, acl, 2))
	unblock()
	err = <-finished
	finished = nil
	if !errors.Is(err, domain.ErrForbidden) || calls != 2 {
		t.Fatalf("second group did not stop on ACL revocation, calls=%d err=%v", calls, err)
	}
	var memories, receipts, blocked, committed int
	check(store.Reader().QueryRowContext(ctx, `SELECT
	  (SELECT count(*) FROM memories WHERE kind='memory'),
	  (SELECT count(*) FROM ops_records WHERE kind='extract_group_run' AND status='committed'),
	  (SELECT count(*) FROM messages WHERE extract_phase='failed_permanent'),
	  (SELECT count(*) FROM messages WHERE kind<>'document' AND extract_phase IN ('succeeded','reviewed_empty'))`).Scan(&memories, &receipts, &blocked, &committed))
	if memories != 1 || receipts != 1 || blocked == 0 || committed+blocked != 6 {
		t.Fatalf("partial publication: memories=%d receipts=%d blocked=%d committed=%d", memories, receipts, blocked, committed)
	}
	request("POST", "/recall", agent, map[string]any{"project_id": "p", "query": "commit barrier"}, 403, nil)
	check(eng.VerifySearchIndexIntegrity(ctx))
	request("GET", "/api/raw-records/session-history?dataset_id=d&session_id=session&agent_id=agent&user_id=principal", management, nil, 200, nil)
	request("POST", "/api/generation/profiles", management, map[string]any{
		"profile_id": "next", "mode": "agent_bridge", "bridge_kind": "codex", "model": "next-test-model", "operation_id": "save-next",
	}, 201, nil)
	request("GET", "/v1/generation/operations/save-next", management, nil, 200, nil)
	request("PUT", "/api/generation/next", management, map[string]any{"profile_id": "next", "revision": 1, "operation_id": "select-next"}, 200, nil)
	request("POST", "/api/generation/activate", management, map[string]any{"profile_id": "next", "revision": 1, "operation_id": "activate-next"}, 200, nil)
	request("GET", "/api/generation/state", management, nil, 200, &active)
	if active.Profile != "next" {
		t.Fatal("model activation did not persist its selection")
	}
	if _, err := os.Stat(filepath.Join(root, "memory.sqlite3")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a separate engine DB was opened")
	}
}

type unifiedGatewayCompleter struct{ unifiedIntegrationCompleter }

func (c unifiedGatewayCompleter) Complete(ctx context.Context, req native.CompletionRequest) (native.CompletionResponse, error) {
	if slices.Equal(req.JSONSchema, native.GraphExtractionSchema) {
		return native.CompletionResponse{Content: `{"entities":[],"edges":[]}`, ModelDigest: req.ExpectedModelDigest}, nil
	}
	return c.unifiedIntegrationCompleter.Complete(ctx, req)
}
