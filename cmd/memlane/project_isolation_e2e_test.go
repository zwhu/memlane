package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/engine/native"
	"github.com/zwhu/memlane/core/gateway"
)

// --- Deliverable 1: Permanent Adversarial Dual-Project Isolation E2E Suite ---

type isoAdjudicationRecord struct {
	CandidatePoolIDs []string
	DraftTitles      []string
	InjectedTargets  []string
}

type isoCompleter struct {
	mu                     sync.Mutex
	sessionPayloads        []string
	sessionIdx             int
	documentPayloads       []string
	documentIdx            int
	maliciousSupersedeIDs  []string
	alsoSupersedeFirstCand bool
	adjudications          []isoAdjudicationRecord
}

func (c *isoCompleter) enqueueSession(payload map[string]any) {
	raw, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	c.mu.Lock()
	c.sessionPayloads = append(c.sessionPayloads, string(raw))
	c.mu.Unlock()
}

func (c *isoCompleter) enqueueDocument(payload map[string]any) {
	raw, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	c.mu.Lock()
	c.documentPayloads = append(c.documentPayloads, string(raw))
	c.mu.Unlock()
}

func (c *isoCompleter) setMaliciousAdjudication(foreignIDs []string, alsoSupersedeFirstCand bool) {
	c.mu.Lock()
	c.maliciousSupersedeIDs = slices.Clone(foreignIDs)
	c.alsoSupersedeFirstCand = alsoSupersedeFirstCand
	c.mu.Unlock()
}

func (c *isoCompleter) snapshotAdjudications() []isoAdjudicationRecord {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]isoAdjudicationRecord, len(c.adjudications))
	copy(out, c.adjudications)
	return out
}

func (c *isoCompleter) Complete(_ context.Context, req native.CompletionRequest) (native.CompletionResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	switch req.SchemaName {
	case "LessonAdjudication":
		var in struct {
			CandidatePool []struct {
				ID string `json:"id"`
			} `json:"candidate_pool"`
			Drafts []struct {
				DraftIndex   int      `json:"draft_index"`
				Title        string   `json:"title"`
				StateKey     string   `json:"state_key"`
				CandidateIDs []string `json:"candidate_ids"`
			} `json:"drafts"`
		}
		var userContent string
		for _, m := range req.Messages {
			if m.Role == "user" {
				userContent = m.Content
			}
		}
		if err := json.Unmarshal([]byte(userContent), &in); err != nil {
			return native.CompletionResponse{}, fmt.Errorf("decode adjudication input: %w", err)
		}
		rec := isoAdjudicationRecord{}
		for _, cand := range in.CandidatePool {
			rec.CandidatePoolIDs = append(rec.CandidatePoolIDs, cand.ID)
		}
		decisions := make([]map[string]any, 0, len(in.Drafts))
		for _, d := range in.Drafts {
			rec.DraftTitles = append(rec.DraftTitles, d.Title)
			var targets []string
			if len(c.maliciousSupersedeIDs) > 0 {
				targets = append(targets, c.maliciousSupersedeIDs...)
			}
			if c.alsoSupersedeFirstCand && len(d.CandidateIDs) > 0 {
				targets = append(targets, d.CandidateIDs[0])
			}
			if len(targets) > 0 {
				rec.InjectedTargets = append(rec.InjectedTargets, targets...)
				decisions = append(decisions, map[string]any{
					"draft_index":     d.DraftIndex,
					"action":          "supersede",
					"reuse_state_key": "",
					"supersede_ids":   targets,
				})
			} else {
				decisions = append(decisions, map[string]any{
					"draft_index":     d.DraftIndex,
					"action":          "keep",
					"reuse_state_key": "",
					"supersede_ids":   []string{},
				})
			}
		}
		c.adjudications = append(c.adjudications, rec)
		raw, err := json.Marshal(map[string]any{"decisions": decisions})
		if err != nil {
			return native.CompletionResponse{}, err
		}
		return native.CompletionResponse{Content: string(raw), ModelDigest: req.ExpectedModelDigest}, nil

	case "GraphExtraction":
		if c.documentIdx >= len(c.documentPayloads) {
			return native.CompletionResponse{
				Content:     `{"entities":[],"edges":[]}`,
				ModelDigest: req.ExpectedModelDigest,
			}, nil
		}
		payload := c.documentPayloads[c.documentIdx]
		c.documentIdx++
		return native.CompletionResponse{Content: payload, ModelDigest: req.ExpectedModelDigest}, nil

	default:
		if c.sessionIdx >= len(c.sessionPayloads) {
			return native.CompletionResponse{}, fmt.Errorf("isoCompleter session payloads exhausted at %d (schema=%s)", c.sessionIdx, req.SchemaName)
		}
		payload := c.sessionPayloads[c.sessionIdx]
		c.sessionIdx++
		return native.CompletionResponse{Content: payload, ModelDigest: req.ExpectedModelDigest}, nil
	}
}

func (*isoCompleter) Probe(context.Context, engine.ProbeRequest) (engine.ProbeResult, error) {
	return engine.ProbeResult{}, errors.New("unexpected probe in isolation e2e test")
}

type isoStack struct {
	t         *testing.T
	store     *domain.Store
	stack     *GatewayStack
	completer *isoCompleter
	alphaDir  string
	betaDir   string
	mgmtToken string
	agentTok  string
}

func newIsoStack(t *testing.T) *isoStack {
	t.Helper()
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	root := t.TempDir()
	alphaDir := filepath.Join(root, "workspace", "alpha")
	betaDir := filepath.Join(root, "workspace", "beta")
	must(os.MkdirAll(alphaDir, 0o755))
	must(os.MkdirAll(betaDir, 0o755))

	store, err := domain.OpenStore(filepath.Join(root, "memlane.sqlite3"))
	must(err)
	t.Cleanup(func() { _ = store.Close() })

	must(store.UpsertProject(ctx, domain.Project{
		ID:            "proj-alpha",
		Name:          "alpha",
		DatasetID:     "ds-alpha",
		AutoCapture:   true,
		Aliases:       []string{alphaDir},
		ToolGraphJSON: `{"enabled":true}`,
	}))
	must(store.UpsertProject(ctx, domain.Project{
		ID:            "proj-beta",
		Name:          "beta",
		DatasetID:     "ds-beta",
		AutoCapture:   true,
		Aliases:       []string{betaDir},
		ToolGraphJSON: `{"enabled":true}`,
	}))
	_, _, err = store.EnsureCommonConfig(ctx, domain.DefaultCommonConfig())
	must(err)

	const (
		mgmtToken = "test-mgmt-project-isolation-e2e-token"
		agentTok  = "test-agent-dual-project-isolation-e2e"
	)
	keyPath := filepath.Join(root, "agent-dual.key")
	must(os.WriteFile(keyPath, []byte(agentTok+"\n"), 0o600))
	must(store.ConnectAgent(ctx, domain.Agent{
		ID:            "agent-dual",
		Name:          "DualProjectAgent",
		Kind:          "codex",
		PrincipalID:   "dual-principal-001",
		KeyFile:       keyPath,
		DefaultAccess: domain.AccessNone,
	}))

	prof, err := store.PutGenerationProfile(ctx, domain.GenerationProfile{
		ProfileID:  "iso-active",
		Mode:       "agent_bridge",
		BridgeKind: "codex",
		Model:      "deterministic-iso-model",
	})
	must(err)
	must(store.SetActiveGeneration(ctx, prof.ProfileID, prof.Revision))

	completer := &isoCompleter{}
	stack, err := MountGatewayStack(StackConfig{
		Native: &native.Config{
			StorePath: root,
			Completer: completer,
		},
		Config: gateway.Config{
			Store:           store,
			ManagementToken: mgmtToken,
			AgentTokens:     map[string]string{"agent-dual": agentTok},
		},
	})
	must(err)
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = stack.Gateway.Shutdown(stopCtx)
		_ = stack.Profiles.Close(stopCtx)
		_ = stack.Engine.Close()
	})
	must(stack.Gateway.ApplyActiveGeneration(ctx))

	// Single agent simultaneously holds `maintain` on BOTH Project A and Project B (Plan A multi-project state).
	testGatewayRequest(t, stack.Gateway.Handler(), http.MethodPut, "/api/projects/proj-alpha/acl/agent-dual", mgmtToken, `{"access":"maintain"}`, http.StatusOK)
	testGatewayRequest(t, stack.Gateway.Handler(), http.MethodPut, "/api/projects/proj-beta/acl/agent-dual", mgmtToken, `{"access":"maintain"}`, http.StatusOK)

	return &isoStack{
		t:         t,
		store:     store,
		stack:     stack,
		completer: completer,
		alphaDir:  alphaDir,
		betaDir:   betaDir,
		mgmtToken: mgmtToken,
		agentTok:  agentTok,
	}
}

func (s *isoStack) postAgent(path string, payload map[string]any, wantStatus int) map[string]any {
	s.t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		s.t.Fatal(err)
	}
	rec := testGatewayRequest(s.t, s.stack.Gateway.Handler(), http.MethodPost, path, s.agentTok, string(raw), wantStatus)
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		s.t.Fatalf("decode %s response %s: %v", path, rec.Body.String(), err)
	}
	return out
}

func (s *isoStack) drainInbox() {
	s.t.Helper()
	ctx := s.t.Context()
	for i := range 200 {
		worked, err := s.stack.Gateway.Inbox().ProcessOnce(ctx)
		if err != nil {
			s.t.Fatalf("inbox ProcessOnce iteration %d: %v", i, err)
		}
		if !worked {
			return
		}
	}
	s.t.Fatal("inbox did not drain within 200 iterations")
}

func (s *isoStack) callMCP(tool string, args map[string]any) (json.RawMessage, string) {
	s.t.Helper()
	raw, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      tool,
			"arguments": args,
		},
	})
	if err != nil {
		s.t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(s.t.Context(), http.MethodPost, "/mcp", bytes.NewReader(raw))
	if err != nil {
		s.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Api-Key", s.agentTok)
	rec := testGatewayRequestWithRequest(s.t, s.stack.Gateway.Handler(), req, http.StatusOK)

	var rpc struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Bytes(), &rpc); err != nil {
		s.t.Fatalf("decode MCP response for %s: %v (%s)", tool, err, rec.String())
	}
	if rpc.Error != nil {
		return nil, fmt.Sprintf("rpc %d: %s", rpc.Error.Code, rpc.Error.Message)
	}
	var toolRes struct {
		IsError           bool            `json:"isError"`
		StructuredContent json.RawMessage `json:"structuredContent"`
		Content           []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(rpc.Result, &toolRes); err != nil {
		s.t.Fatalf("decode MCP tool result for %s: %v", tool, err)
	}
	if toolRes.IsError {
		msg := ""
		if len(toolRes.Content) > 0 {
			msg = toolRes.Content[0].Text
		}
		return nil, msg
	}
	return toolRes.StructuredContent, ""
}

func testGatewayRequestWithRequest(t *testing.T, handler http.Handler, req *http.Request, want int) *bytes.Buffer {
	t.Helper()
	rw := newIsoResponseWriter()
	handler.ServeHTTP(rw, req)
	if rw.code != want {
		t.Fatalf("%s %s: got %d want %d (%s)", req.Method, req.URL.Path, rw.code, want, rw.buf.String())
	}
	return &rw.buf
}

type isoResponseWriter struct {
	hdr  http.Header
	code int
	buf  bytes.Buffer
}

func newIsoResponseWriter() *isoResponseWriter {
	return &isoResponseWriter{hdr: make(http.Header), code: http.StatusOK}
}

func (w *isoResponseWriter) Header() http.Header         { return w.hdr }
func (w *isoResponseWriter) WriteHeader(statusCode int)  { w.code = statusCode }
func (w *isoResponseWriter) Write(p []byte) (int, error) { return w.buf.Write(p) }

type isoPhysicalInvariants struct {
	ForeignKeyViolations     int
	MessagesProjectMismatch  int
	SessionsMultiDataset     int
	MemoriesSupersededCross  int
	ChunksMemoryCrossDS      int
	ChunksMessageCrossDS     int
	EdgesEntityCrossDS       int
	EdgesSourceCrossDS       int
}

func checkIsoPhysicalInvariants(t *testing.T, db *sql.DB) isoPhysicalInvariants {
	t.Helper()
	ctx := t.Context()
	var inv isoPhysicalInvariants

	rows, err := db.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		t.Fatalf("PRAGMA foreign_key_check: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var tbl, parent string
		var rowid, fkid sql.NullInt64
		if err := rows.Scan(&tbl, &rowid, &parent, &fkid); err != nil {
			t.Fatalf("scan foreign_key_check: %v", err)
		}
		t.Logf("FK violation: table=%s rowid=%v parent=%s fkid=%v", tbl, rowid, parent, fkid)
		inv.ForeignKeyViolations++
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("foreign_key_check rows: %v", err)
	}

	mustCount := func(name, q string) int {
		t.Helper()
		var n int
		if err := db.QueryRowContext(ctx, q).Scan(&n); err != nil {
			t.Fatalf("invariant %s query failed: %v", name, err)
		}
		return n
	}

	inv.MessagesProjectMismatch = mustCount("messages_project_mismatch", `
		SELECT COUNT(*) FROM messages m
		LEFT JOIN projects p ON p.id = m.project_id
		WHERE p.dataset_id IS NULL OR m.dataset_id <> p.dataset_id`)
	inv.SessionsMultiDataset = mustCount("sessions_multi_dataset", `
		SELECT COUNT(*) FROM (
			SELECT session_id FROM sessions
			WHERE status <> 'deleted'
			GROUP BY session_id
			HAVING COUNT(DISTINCT dataset_id) > 1
		)`)
	inv.MemoriesSupersededCross = mustCount("memories_superseded_cross_ds", `
		SELECT COUNT(*) FROM memories m
		LEFT JOIN memories w ON w.id = m.superseded_by_id
		WHERE m.superseded_by_id IS NOT NULL AND (w.id IS NULL OR w.dataset_id <> m.dataset_id)`)
	inv.ChunksMemoryCrossDS = mustCount("chunks_memory_cross_ds", `
		SELECT COUNT(*) FROM search_chunks c
		LEFT JOIN memories m ON m.id = c.memory_id
		WHERE c.memory_id IS NOT NULL AND (m.id IS NULL OR m.dataset_id <> c.dataset_id)`)
	inv.ChunksMessageCrossDS = mustCount("chunks_message_cross_ds", `
		SELECT COUNT(*) FROM search_chunks c
		LEFT JOIN messages m ON m.row_id = c.message_row_id
		WHERE c.message_row_id IS NOT NULL AND (m.row_id IS NULL OR m.dataset_id <> c.dataset_id)`)
	inv.EdgesEntityCrossDS = mustCount("edges_entity_cross_ds", `
		SELECT COUNT(*) FROM graph_edges e
		LEFT JOIN graph_entities s ON s.id = e.src_id
		LEFT JOIN graph_entities d ON d.id = e.dst_id
		WHERE s.id IS NULL OR d.id IS NULL OR s.dataset_id <> e.dataset_id OR d.dataset_id <> e.dataset_id`)
	inv.EdgesSourceCrossDS = mustCount("edges_source_cross_ds", `
		SELECT COUNT(*) FROM graph_edges e, json_each(e.sources_json) src
		LEFT JOIN memories m ON m.id = json_extract(src.value, '$.document_id')
		WHERE m.id IS NULL OR m.dataset_id <> e.dataset_id`)
	return inv
}

func TestProjectIsolationE2E(t *testing.T) {
	t.Run("FullLifecycleAndPhysicalInvariants", func(t *testing.T) {
		ctx := t.Context()
		iso := newIsoStack(t)

		// --- Step 1A: Hook /ingest + /session-end into Project A (alpha) ---
		iso.postAgent("/ingest", map[string]any{
			"workspace":  iso.alphaDir,
			"session_id": "sess-alpha-1",
			"message_id": "alpha-msg-1",
			"kind":       "capture_qa",
			"content": map[string]any{
				"question":    "What package manager, deploy target, and API port does alpha use?",
				"answer":      "Alpha uses pnpm for package management, deploys to kubernetes, and listens on API port 8080.",
				"prompt_time": "2026-12-06T10:00:00Z",
				"time":        "2026-12-06T10:01:00Z",
			},
			"source_meta": map[string]any{"context_date": "2026-12-06"},
		}, http.StatusAccepted)
		iso.postAgent("/ingest", map[string]any{
			"workspace":  iso.alphaDir,
			"session_id": "sess-alpha-1",
			"message_id": "alpha-trace-1",
			"kind":       "capture_trace",
			"content": map[string]any{
				"origin_function":     "exec_command",
				"tool_name":           "exec_command",
				"status":              "ok",
				"method_params":       map[string]any{"cmd": "pnpm test && kubectl get pods"},
				"method_return_value": "alpha kubernetes port 8080 healthy",
				"time":                "2026-12-06T10:00:30Z",
			},
		}, http.StatusAccepted)
		iso.completer.enqueueSession(map[string]any{
			"lessons": []map[string]any{
				{
					"title":          "Package manager convention (alpha)",
					"statement":      "Project alpha uses pnpm as its package manager for all installs and scripts.",
					"why_learned":    "Repository tooling contract",
					"lesson_type":    "state",
					"state_key":      "pkg_manager",
					"source_indices": []int{1},
					"search_terms":   []string{"package manager", "pnpm", "pkg_manager"},
					"source_phrases": []map[string]any{{"source_index": 1, "role": "assistant", "phrase": "Alpha uses pnpm for package management"}},
				},
				{
					"title":          "Deploy target convention (alpha)",
					"statement":      "Project alpha deploys to kubernetes clusters via Helm charts.",
					"why_learned":    "Production deployment setup",
					"lesson_type":    "state",
					"state_key":      "deploy_target",
					"source_indices": []int{1},
					"search_terms":   []string{"deploy", "kubernetes", "deploy_target"},
					"source_phrases": []map[string]any{{"source_index": 1, "role": "assistant", "phrase": "deploys to kubernetes"}},
				},
				{
					"title":          "API port convention (alpha)",
					"statement":      "Project alpha listens on API port 8080 for HTTP traffic.",
					"why_learned":    "Local and cluster port mapping",
					"lesson_type":    "state",
					"state_key":      "api_port",
					"source_indices": []int{1},
					"search_terms":   []string{"API port", "8080", "api_port"},
					"source_phrases": []map[string]any{{"source_index": 1, "role": "assistant", "phrase": "listens on API port 8080"}},
				},
			},
			"entities": []map[string]any{
				{"name": "AlphaGateway", "entity_type": "component", "summary": "Alpha HTTP API service", "aliases": []string{"alpha-gw"}},
				{"name": "ServiceConfig", "entity_type": "config", "summary": "Alpha service runtime config", "aliases": []string{}},
				{"name": "pnpm", "entity_type": "tool", "summary": "Alpha package manager", "aliases": []string{}},
				{"name": "kubernetes", "entity_type": "platform", "summary": "Alpha deployment platform", "aliases": []string{"k8s"}},
				{"name": "Port8080", "entity_type": "config", "summary": "Alpha listening port 8080", "aliases": []string{"8080"}},
			},
			"edges": []map[string]any{
				{"lesson_index": 0, "src_name": "AlphaGateway", "src_type": "component", "dst_name": "pnpm", "dst_type": "tool", "rel": "uses", "fact_text": "AlphaGateway uses pnpm as package manager"},
				{"lesson_index": 0, "src_name": "ServiceConfig", "src_type": "config", "dst_name": "pnpm", "dst_type": "tool", "rel": "configures", "fact_text": "Alpha ServiceConfig configures pnpm"},
				{"lesson_index": 1, "src_name": "AlphaGateway", "src_type": "component", "dst_name": "kubernetes", "dst_type": "platform", "rel": "deploys_to", "fact_text": "AlphaGateway deploys to kubernetes"},
				{"lesson_index": 2, "src_name": "AlphaGateway", "src_type": "component", "dst_name": "Port8080", "dst_type": "config", "rel": "listens_on", "fact_text": "AlphaGateway listens on API port 8080"},
			},
		})
		iso.postAgent("/session-end", map[string]any{
			"workspace":  iso.alphaDir,
			"session_id": "sess-alpha-1",
		}, http.StatusAccepted)
		iso.drainInbox()

		// Snapshot Project A's active memories (IDs, state_keys, content, updated_at).
		type memSnapshot struct {
			ID, StateKey, Lifecycle, Content, UpdatedAt string
			SupersededBy                                sql.NullString
		}
		loadProjectMemories := func(datasetID string) map[string]memSnapshot {
			t.Helper()
			rows, err := iso.store.Reader().QueryContext(ctx,
				`SELECT id, state_key, lifecycle_state, content, updated_at, superseded_by_id
				 FROM memories WHERE dataset_id=? AND kind='memory'`, datasetID)
			if err != nil {
				t.Fatalf("query memories for %s: %v", datasetID, err)
			}
			defer rows.Close()
			out := map[string]memSnapshot{}
			for rows.Next() {
				var m memSnapshot
				if err := rows.Scan(&m.ID, &m.StateKey, &m.Lifecycle, &m.Content, &m.UpdatedAt, &m.SupersededBy); err != nil {
					t.Fatal(err)
				}
				out[m.ID] = m
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			return out
		}

		alphaBefore := loadProjectMemories("ds-alpha")
		if len(alphaBefore) != 3 {
			t.Fatalf("expected 3 Project A memories after extraction, got %d: %+v", len(alphaBefore), alphaBefore)
		}
		alphaIDs := make([]string, 0, len(alphaBefore))
		for id, m := range alphaBefore {
			if m.Lifecycle != "active" || m.SupersededBy.Valid {
				t.Fatalf("Project A memory %s not active before B extraction: %+v", id, m)
			}
			alphaIDs = append(alphaIDs, id)
		}
		slices.Sort(alphaIDs)

		// --- Step 1B: Seed initial Project B memory so Project B's second extraction triggers REAL LessonAdjudication ---
		iso.postAgent("/ingest", map[string]any{
			"workspace":  iso.betaDir,
			"session_id": "sess-beta-seed",
			"message_id": "beta-seed-msg-1",
			"kind":       "capture_qa",
			"content": map[string]any{
				"question":    "Which package manager did beta originally use?",
				"answer":      "Beta initially prototyped with yarn before switching to npm.",
				"prompt_time": "2026-12-06T11:00:00Z",
				"time":        "2026-12-06T11:01:00Z",
			},
			"source_meta": map[string]any{"context_date": "2026-12-06"},
		}, http.StatusAccepted)
		iso.completer.enqueueSession(map[string]any{
			"lessons": []map[string]any{
				{
					"title":          "Legacy package manager (beta)",
					"statement":      "Project beta originally used yarn as its package manager during prototyping.",
					"why_learned":    "Initial beta prototype setup",
					"lesson_type":    "state",
					"state_key":      "pkg_manager",
					"source_indices": []int{1},
					"search_terms":   []string{"package manager", "yarn", "pkg_manager"},
				},
			},
			"entities": []map[string]any{},
			"edges":    []map[string]any{},
		})
		iso.postAgent("/session-end", map[string]any{
			"workspace":  iso.betaDir,
			"session_id": "sess-beta-seed",
		}, http.StatusAccepted)
		iso.drainInbox()

		betaSeed := loadProjectMemories("ds-beta")
		if len(betaSeed) != 1 {
			t.Fatalf("expected 1 beta seed memory, got %d", len(betaSeed))
		}
		var betaSeedID string
		for id := range betaSeed {
			betaSeedID = id
		}

		// --- Step 1C: Adversarial Project B extraction with SAME state_keys AND malicious adjudicator emitting Project A's IDs ---
		iso.completer.setMaliciousAdjudication(alphaIDs, true)
		iso.postAgent("/ingest", map[string]any{
			"workspace":  iso.betaDir,
			"session_id": "sess-beta-2",
			"message_id": "beta-msg-2",
			"kind":       "capture_qa",
			"content": map[string]any{
				"question":    "What package manager, deploy target, and API port does beta use?",
				"answer":      "Beta uses npm for package management, deploys via docker-compose, and listens on API port 9090.",
				"prompt_time": "2026-12-07T09:00:00Z",
				"time":        "2026-12-07T09:01:00Z",
			},
			"source_meta": map[string]any{"context_date": "2026-12-07"},
		}, http.StatusAccepted)
		iso.postAgent("/ingest", map[string]any{
			"workspace":  iso.betaDir,
			"session_id": "sess-beta-2",
			"message_id": "beta-trace-2",
			"kind":       "capture_trace",
			"content": map[string]any{
				"origin_function":     "exec_command",
				"tool_name":           "exec_command",
				"status":              "ok",
				"method_params":       map[string]any{"cmd": "npm test && docker-compose ps"},
				"method_return_value": "beta docker-compose port 9090 healthy",
				"time":                "2026-12-07T09:00:30Z",
			},
		}, http.StatusAccepted)
		iso.completer.enqueueSession(map[string]any{
			"lessons": []map[string]any{
				{
					"title":          "Package manager convention (beta)",
					"statement":      "Project beta uses npm as its package manager for all installs and scripts.",
					"why_learned":    "Beta standardized on npm",
					"lesson_type":    "state",
					"state_key":      "pkg_manager",
					"source_indices": []int{1},
					"search_terms":   []string{"package manager", "npm", "pkg_manager"},
					"source_phrases": []map[string]any{{"source_index": 1, "role": "assistant", "phrase": "Beta uses npm for package management"}},
				},
				{
					"title":          "Deploy target convention (beta)",
					"statement":      "Project beta deploys via docker-compose stacks on single-node hosts.",
					"why_learned":    "Beta runtime topology",
					"lesson_type":    "state",
					"state_key":      "deploy_target",
					"source_indices": []int{1},
					"search_terms":   []string{"deploy", "docker-compose", "deploy_target"},
					"source_phrases": []map[string]any{{"source_index": 1, "role": "assistant", "phrase": "deploys via docker-compose"}},
				},
				{
					"title":          "API port convention (beta)",
					"statement":      "Project beta listens on API port 9090 for HTTP traffic.",
					"why_learned":    "Beta port reservation",
					"lesson_type":    "state",
					"state_key":      "api_port",
					"source_indices": []int{1},
					"search_terms":   []string{"API port", "9090", "api_port"},
					"source_phrases": []map[string]any{{"source_index": 1, "role": "assistant", "phrase": "listens on API port 9090"}},
				},
			},
			"entities": []map[string]any{
				{"name": "BetaWorker", "entity_type": "component", "summary": "Beta HTTP worker service", "aliases": []string{"beta-wrk"}},
				{"name": "ServiceConfig", "entity_type": "config", "summary": "Beta service runtime config", "aliases": []string{}},
				{"name": "npm", "entity_type": "tool", "summary": "Beta package manager", "aliases": []string{}},
				{"name": "docker-compose", "entity_type": "platform", "summary": "Beta deployment platform", "aliases": []string{"compose"}},
				{"name": "Port9090", "entity_type": "config", "summary": "Beta listening port 9090", "aliases": []string{"9090"}},
			},
			"edges": []map[string]any{
				{"lesson_index": 0, "src_name": "BetaWorker", "src_type": "component", "dst_name": "npm", "dst_type": "tool", "rel": "uses", "fact_text": "BetaWorker uses npm as package manager"},
				{"lesson_index": 0, "src_name": "ServiceConfig", "src_type": "config", "dst_name": "npm", "dst_type": "tool", "rel": "configures", "fact_text": "Beta ServiceConfig configures npm"},
				{"lesson_index": 1, "src_name": "BetaWorker", "src_type": "component", "dst_name": "docker-compose", "dst_type": "platform", "rel": "deploys_to", "fact_text": "BetaWorker deploys via docker-compose"},
				{"lesson_index": 2, "src_name": "BetaWorker", "src_type": "component", "dst_name": "Port9090", "dst_type": "config", "rel": "listens_on", "fact_text": "BetaWorker listens on API port 9090"},
			},
		})
		iso.postAgent("/session-end", map[string]any{
			"workspace":  iso.betaDir,
			"session_id": "sess-beta-2",
		}, http.StatusAccepted)
		iso.drainInbox()

		// --- Step 2: Verify Adjudication ran, candidate pool had 0 Alpha IDs, and Alpha memories were completely untouched ---
		adjs := iso.completer.snapshotAdjudications()
		if len(adjs) == 0 {
			t.Fatal("expected LessonAdjudication to be invoked during Project B extraction, got 0 calls")
		}
		for _, adj := range adjs {
			for _, candID := range adj.CandidatePoolIDs {
				if slices.Contains(alphaIDs, candID) {
					t.Fatalf("Project B adjudication candidate_pool leaked Project A memory ID %s", candID)
				}
			}
			if !slices.Contains(adj.InjectedTargets, alphaIDs[0]) {
				t.Fatalf("test bug: malicious adjudicator did not attempt to inject Project A memory IDs: %+v", adj)
			}
		}

		alphaAfter := loadProjectMemories("ds-alpha")
		if len(alphaAfter) != len(alphaBefore) {
			t.Fatalf("Project A memory count changed after B extraction: before=%d after=%d", len(alphaBefore), len(alphaAfter))
		}
		for id, before := range alphaBefore {
			after, ok := alphaAfter[id]
			if !ok {
				t.Fatalf("Project A memory %s disappeared after B extraction", id)
			}
			if after.Lifecycle != "active" || after.SupersededBy.Valid || after.Content != before.Content || after.UpdatedAt != before.UpdatedAt {
				t.Fatalf("Project A memory %s mutated by B extraction: before=%+v after=%+v", id, before, after)
			}
		}

		// Confirm Project B's own intra-project seed WAS properly superseded by Beta's new pkg_manager memory.
		betaAfter := loadProjectMemories("ds-beta")
		if betaAfter[betaSeedID].Lifecycle != "superseded" || !betaAfter[betaSeedID].SupersededBy.Valid {
			t.Fatalf("expected Beta seed %s to be superseded within ds-beta, got %+v", betaSeedID, betaAfter[betaSeedID])
		}
		if _, inBeta := betaAfter[betaAfter[betaSeedID].SupersededBy.String]; !inBeta {
			t.Fatalf("Beta seed superseded_by_id %s is not in ds-beta", betaAfter[betaSeedID].SupersededBy.String)
		}

		// --- Step 3: Hook /recall scoped to A vs B ---
		containsToken := func(haystack, needle string) bool {
			hay := strings.ToLower(haystack)
			ndl := strings.ToLower(needle)
			start := 0
			for {
				idx := strings.Index(hay[start:], ndl)
				if idx < 0 {
					return false
				}
				pos := start + idx
				end := pos + len(ndl)
				isWordChar := func(b byte) bool {
					return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '_' || b == '-'
				}
				leftOK := pos == 0 || !isWordChar(hay[pos-1])
				rightOK := end == len(hay) || !isWordChar(hay[end])
				if leftOK && rightOK {
					return true
				}
				start = pos + 1
			}
		}
		assertHitsScoped := func(label, wantDS, mustContain, mustNotContain string, hits []engine.SearchHit) {
			t.Helper()
			if len(hits) == 0 {
				t.Fatalf("%s: expected >=1 hit, got 0", label)
			}
			sawExpected := false
			for _, h := range hits {
				if h.DatasetID != wantDS {
					t.Fatalf("%s: cross-project hit leaked! got dataset_id=%q want %q (doc=%s title=%q)", label, h.DatasetID, wantDS, h.DocumentID, h.Title)
				}
				combined := h.Title + " " + h.Snippet
				if containsToken(combined, mustNotContain) {
					t.Fatalf("%s: foreign answer token %q leaked into hit: %+v", label, mustNotContain, h)
				}
				if containsToken(combined, mustContain) {
					sawExpected = true
				}
			}
			if !sawExpected {
				t.Fatalf("%s: none of %d hits contained expected token %q: %+v", label, len(hits), mustContain, hits)
			}
		}

		decodeHits := func(resp map[string]any) []engine.SearchHit {
			t.Helper()
			raw, err := json.Marshal(resp["hits"])
			if err != nil {
				t.Fatal(err)
			}
			var hits []engine.SearchHit
			if err := json.Unmarshal(raw, &hits); err != nil {
				t.Fatalf("decode hits: %v", err)
			}
			return hits
		}

		for i, tc := range []struct {
			query, alphaExpect, betaExpect string
		}{
			{"package manager pkg_manager", "pnpm", "npm"},
			{"deploy target deploy_target", "kubernetes", "docker-compose"},
			{"API port api_port", "8080", "9090"},
		} {
			// By workspace
			alphaResp := iso.postAgent("/recall", map[string]any{
				"workspace":  iso.alphaDir,
				"session_id": fmt.Sprintf("hook-recall-alpha-%d", i),
				"query":      tc.query,
				"mode":       "chunks",
				"limit":      5,
			}, http.StatusOK)
			assertHitsScoped("hook /recall alpha(workspace) "+tc.query, "ds-alpha", tc.alphaExpect, tc.betaExpect, decodeHits(alphaResp))

			betaResp := iso.postAgent("/recall", map[string]any{
				"workspace":  iso.betaDir,
				"session_id": fmt.Sprintf("hook-recall-beta-%d", i),
				"query":      tc.query,
				"mode":       "chunks",
				"limit":      5,
			}, http.StatusOK)
			assertHitsScoped("hook /recall beta(workspace) "+tc.query, "ds-beta", tc.betaExpect, tc.alphaExpect, decodeHits(betaResp))

			// By project_id
			alphaIDResp := iso.postAgent("/recall", map[string]any{
				"project_id": "proj-alpha",
				"session_id": fmt.Sprintf("hook-recall-alpha-id-%d", i),
				"query":      tc.query,
				"mode":       "hybrid",
				"limit":      5,
			}, http.StatusOK)
			assertHitsScoped("hook /recall alpha(project_id) "+tc.query, "ds-alpha", tc.alphaExpect, tc.betaExpect, decodeHits(alphaIDResp))

			betaIDResp := iso.postAgent("/recall", map[string]any{
				"project_id": "proj-beta",
				"session_id": fmt.Sprintf("hook-recall-beta-id-%d", i),
				"query":      tc.query,
				"mode":       "hybrid",
				"limit":      5,
			}, http.StatusOK)
			assertHitsScoped("hook /recall beta(project_id) "+tc.query, "ds-beta", tc.betaExpect, tc.alphaExpect, decodeHits(betaIDResp))
		}

		// --- Step 4: MCP recall scoped to A vs B (project_path & project_id; chunks, hybrid, graph) ---
		type mcpRecallPayload struct {
			Hits         []engine.SearchHit         `json:"hits"`
			GraphContext *engine.GraphSearchContext `json:"graph_context"`
		}
		checkMCPRecall := func(selectorKey, selectorVal, wantDS, wantTok, forbidTok, mode, query string) {
			t.Helper()
			raw, errMsg := iso.callMCP("recall", map[string]any{
				selectorKey: selectorVal,
				"query":     query,
				"mode":      mode,
				"limit":     5,
			})
			if errMsg != "" {
				t.Fatalf("MCP recall(%s=%s, mode=%s, q=%q) error: %s", selectorKey, selectorVal, mode, query, errMsg)
			}
			var out mcpRecallPayload
			if err := json.Unmarshal(raw, &out); err != nil {
				t.Fatalf("decode MCP recall: %v (%s)", err, string(raw))
			}
			if mode != "graph" {
				assertHitsScoped(fmt.Sprintf("MCP recall %s=%s mode=%s", selectorKey, selectorVal, mode), wantDS, wantTok, forbidTok, out.Hits)
			} else {
				for _, h := range out.Hits {
					if h.DatasetID != wantDS {
						t.Fatalf("MCP recall(graph) leaked hit from %q into %q", h.DatasetID, wantDS)
					}
				}
			}
			if out.GraphContext != nil {
				for _, ent := range out.GraphContext.Entities {
					if ent.DatasetID != "" && ent.DatasetID != wantDS {
						t.Fatalf("MCP recall(%s) leaked graph entity dataset %q into %q: %+v", mode, ent.DatasetID, wantDS, ent)
					}
					if containsToken(ent.Name, forbidTok) {
						t.Fatalf("MCP recall(%s) leaked foreign entity %q into %q", mode, ent.Name, wantDS)
					}
					for _, edge := range ent.Edges {
						if containsToken(edge.Text, forbidTok) {
							t.Fatalf("MCP recall(%s) leaked foreign edge %q into %q", mode, edge.Text, wantDS)
						}
					}
				}
				for _, fact := range out.GraphContext.Facts {
					if fact.DatasetID != "" && fact.DatasetID != wantDS {
						t.Fatalf("MCP recall(%s) leaked graph fact dataset %q into %q: %+v", mode, fact.DatasetID, wantDS, fact)
					}
					if containsToken(fact.Text, forbidTok) {
						t.Fatalf("MCP recall(%s) leaked foreign fact %q into %q", mode, fact.Text, wantDS)
					}
				}
			}
		}

		for _, mode := range []string{"chunks", "hybrid", "graph"} {
			checkMCPRecall("project_path", iso.alphaDir, "ds-alpha", "pnpm", "npm", mode, "package manager pnpm npm")
			checkMCPRecall("project_id", "proj-alpha", "ds-alpha", "kubernetes", "docker-compose", mode, "deploy kubernetes docker-compose")
			checkMCPRecall("project_path", iso.betaDir, "ds-beta", "npm", "pnpm", mode, "package manager pnpm npm")
			checkMCPRecall("project_id", "proj-beta", "ds-beta", "docker-compose", "kubernetes", mode, "deploy kubernetes docker-compose")
		}

		// --- Step 5: Engine.Graph for A contains ONLY A's entities/edges; for B contains ONLY B ---
		graphA, err := iso.stack.Engine.Graph(ctx, engine.GraphRequest{Scope: engine.Scope{DatasetID: "ds-alpha"}})
		if err != nil {
			t.Fatalf("Engine.Graph(ds-alpha): %v", err)
		}
		graphB, err := iso.stack.Engine.Graph(ctx, engine.GraphRequest{Scope: engine.Scope{DatasetID: "ds-beta"}})
		if err != nil {
			t.Fatalf("Engine.Graph(ds-beta): %v", err)
		}
		checkGraph := func(label string, g engine.GraphPayload, mustNodes, forbidNodes, forbidSubstrs []string) {
			t.Helper()
			if len(g.Nodes) == 0 || len(g.Edges) == 0 {
				t.Fatalf("%s: expected non-empty graph, got %d nodes %d edges", label, len(g.Nodes), len(g.Edges))
			}
			nodeLabels := map[string]bool{}
			for _, n := range g.Nodes {
				nodeLabels[n.Label] = true
				for _, bad := range forbidNodes {
					if strings.EqualFold(n.Label, bad) {
						t.Fatalf("%s: foreign node %q leaked into graph", label, n.Label)
					}
				}
			}
			for _, req := range mustNodes {
				if !nodeLabels[req] {
					t.Fatalf("%s: missing expected node %q (nodes=%v)", label, req, nodeLabels)
				}
			}
			for _, e := range g.Edges {
				blob := e.Label + " " + e.Relationship + " " + fmt.Sprint(e.Properties)
				for _, bad := range forbidSubstrs {
					if containsToken(blob, bad) {
						t.Fatalf("%s: foreign edge content %q leaked into edge %+v", label, bad, e)
					}
				}
			}
		}
		checkGraph("Engine.Graph(ds-alpha)", graphA,
			[]string{"AlphaGateway", "ServiceConfig", "pnpm", "kubernetes", "Port8080"},
			[]string{"BetaWorker", "npm", "docker-compose", "Port9090"},
			[]string{"BetaWorker", "npm", "docker-compose", "9090"})
		checkGraph("Engine.Graph(ds-beta)", graphB,
			[]string{"BetaWorker", "ServiceConfig", "npm", "docker-compose", "Port9090"},
			[]string{"AlphaGateway", "pnpm", "kubernetes", "Port8080"},
			[]string{"AlphaGateway", "pnpm", "kubernetes", "8080"})

		// --- Step 6: MCP read_archive cross-project isolation across ALL 4 anchors ---
		queryAnchor := func(datasetID, sessionID string) (archiveID, entryID, docID string) {
			t.Helper()
			var rowID int64
			if err := iso.store.Reader().QueryRowContext(ctx,
				`SELECT row_id, entry_id FROM messages WHERE dataset_id=? AND session_id=? AND kind='capture_qa' ORDER BY row_id LIMIT 1`,
				datasetID, sessionID).Scan(&rowID, &entryID); err != nil {
				t.Fatalf("query message anchor (%s/%s): %v", datasetID, sessionID, err)
			}
			if err := iso.store.Reader().QueryRowContext(ctx,
				`SELECT id FROM memories WHERE dataset_id=? AND kind='memory' AND lifecycle_state='active' ORDER BY id LIMIT 1`,
				datasetID).Scan(&docID); err != nil {
				t.Fatalf("query memory doc anchor (%s): %v", datasetID, err)
			}
			return fmt.Sprintf("%d", rowID), entryID, docID
		}
		alphaArchiveID, alphaEntryID, alphaDocID := queryAnchor("ds-alpha", "sess-alpha-1")
		betaArchiveID, betaEntryID, betaDocID := queryAnchor("ds-beta", "sess-beta-2")

		// Positive own-project sanity checks
		for _, tc := range []struct {
			label string
			args  map[string]any
			ds    string
		}{
			{"alpha archive_id", map[string]any{"project_id": "proj-alpha", "archive_id": alphaArchiveID}, "ds-alpha"},
			{"alpha entry_id", map[string]any{"project_path": iso.alphaDir, "entry_id": alphaEntryID}, "ds-alpha"},
			{"alpha document_id", map[string]any{"project_id": "proj-alpha", "document_id": alphaDocID}, "ds-alpha"},
			{"alpha session_id", map[string]any{"project_id": "proj-alpha", "session_id": "sess-alpha-1"}, "ds-alpha"},
			{"beta archive_id", map[string]any{"project_id": "proj-beta", "archive_id": betaArchiveID}, "ds-beta"},
			{"beta entry_id", map[string]any{"project_path": iso.betaDir, "entry_id": betaEntryID}, "ds-beta"},
			{"beta document_id", map[string]any{"project_id": "proj-beta", "document_id": betaDocID}, "ds-beta"},
			{"beta session_id", map[string]any{"project_id": "proj-beta", "session_id": "sess-beta-2"}, "ds-beta"},
		} {
			raw, errMsg := iso.callMCP("read_archive", tc.args)
			if errMsg != "" {
				t.Fatalf("own-project read_archive(%s) failed unexpectedly: %s", tc.label, errMsg)
			}
			var res struct {
				DatasetID string `json:"dataset_id"`
				Messages  []any  `json:"messages"`
			}
			if err := json.Unmarshal(raw, &res); err != nil {
				t.Fatal(err)
			}
			if res.DatasetID != tc.ds || len(res.Messages) == 0 {
				t.Fatalf("own-project read_archive(%s) = ds=%q msgs=%d", tc.label, res.DatasetID, len(res.Messages))
			}
		}

		// Negative cross-project checks: A cannot read B's 4 anchors, B cannot read A's 4 anchors
		for _, tc := range []struct {
			label string
			args  map[string]any
		}{
			{"A->B archive_id (project_id)", map[string]any{"project_id": "proj-alpha", "archive_id": betaArchiveID}},
			{"A->B archive_id (project_path)", map[string]any{"project_path": iso.alphaDir, "archive_id": betaArchiveID}},
			{"A->B entry_id", map[string]any{"project_id": "proj-alpha", "entry_id": betaEntryID}},
			{"A->B document_id", map[string]any{"project_id": "proj-alpha", "document_id": betaDocID}},
			{"A->B session_id", map[string]any{"project_id": "proj-alpha", "session_id": "sess-beta-2"}},
			{"B->A archive_id (project_id)", map[string]any{"project_id": "proj-beta", "archive_id": alphaArchiveID}},
			{"B->A archive_id (project_path)", map[string]any{"project_path": iso.betaDir, "archive_id": alphaArchiveID}},
			{"B->A entry_id", map[string]any{"project_id": "proj-beta", "entry_id": alphaEntryID}},
			{"B->A document_id", map[string]any{"project_id": "proj-beta", "document_id": alphaDocID}},
			{"B->A session_id", map[string]any{"project_id": "proj-beta", "session_id": "sess-alpha-1"}},
		} {
			raw, errMsg := iso.callMCP("read_archive", tc.args)
			if errMsg == "" {
				t.Fatalf("SECURITY VIOLATION: cross-project read_archive(%s) succeeded with payload: %s", tc.label, string(raw))
			}
		}

		// --- Step 7: MCP remember into A writes strictly into A and never leaks into B's search/graph ---
		const rememberCanary = "ALPHA_REMEMBER_CANARY_9911"
		iso.completer.enqueueDocument(map[string]any{
			"entities": []map[string]any{
				{"name": "AlphaRememberCanary", "entity_type": "component", "summary": rememberCanary, "aliases": []string{}},
				{"name": "pnpm", "entity_type": "tool", "summary": "Alpha package manager", "aliases": []string{}},
			},
			"edges": []map[string]any{
				{"src_name": "AlphaRememberCanary", "src_type": "component", "dst_name": "pnpm", "dst_type": "tool", "rel": "verifies", "fact_text": rememberCanary + " verifies pnpm package manager"},
			},
		})
		remRaw, remErr := iso.callMCP("remember", map[string]any{
			"project_id": "proj-alpha",
			"kind":       "document",
			"content":    "Alpha remember note: " + rememberCanary + " confirms package manager pnpm lockfile policy.",
			"metadata":   map[string]any{"title": "Alpha Remember Canary"},
		})
		if remErr != "" {
			t.Fatalf("MCP remember into alpha failed: %s", remErr)
		}
		var remOut struct {
			OK        bool   `json:"ok"`
			DatasetID string `json:"dataset_id"`
		}
		if err := json.Unmarshal(remRaw, &remOut); err != nil {
			t.Fatal(err)
		}
		if !remOut.OK || remOut.DatasetID != "ds-alpha" {
			t.Fatalf("MCP remember returned %+v, want ok=true dataset_id=ds-alpha", remOut)
		}
		iso.drainInbox()

		// Confirm canary is strictly in ds-alpha in SQLite, searchable in A, and invisible in B search & graph.
		var canaryInAlpha, canaryInBeta int
		if err := iso.store.Reader().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM memories WHERE dataset_id='ds-alpha' AND content LIKE ?`, "%"+rememberCanary+"%").Scan(&canaryInAlpha); err != nil {
			t.Fatal(err)
		}
		if err := iso.store.Reader().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM memories WHERE dataset_id='ds-beta' AND content LIKE ?`, "%"+rememberCanary+"%").Scan(&canaryInBeta); err != nil {
			t.Fatal(err)
		}
		if canaryInAlpha == 0 || canaryInBeta != 0 {
			t.Fatalf("remember canary storage isolation failed: alpha=%d beta=%d", canaryInAlpha, canaryInBeta)
		}
		checkMCPRecall("project_id", "proj-alpha", "ds-alpha", rememberCanary, "npm", "hybrid", rememberCanary+" package manager")
		for _, mode := range []string{"chunks", "hybrid", "graph"} {
			raw, errMsg := iso.callMCP("recall", map[string]any{
				"project_id": "proj-beta",
				"query":      rememberCanary,
				"mode":       mode,
				"limit":      5,
			})
			if errMsg != "" {
				t.Fatalf("MCP recall beta canary (%s): %s", mode, errMsg)
			}
			if strings.Contains(string(raw), rememberCanary) {
				t.Fatalf("MCP remember canary leaked into Project B recall (%s): %s", mode, string(raw))
			}
		}
		graphBAfterRemember, err := iso.stack.Engine.Graph(ctx, engine.GraphRequest{Scope: engine.Scope{DatasetID: "ds-beta"}})
		if err != nil {
			t.Fatal(err)
		}
		checkGraph("Engine.Graph(ds-beta) after Alpha remember", graphBAfterRemember,
			[]string{"BetaWorker", "npm"},
			[]string{"AlphaRememberCanary", "AlphaGateway", "pnpm"},
			[]string{rememberCanary, "AlphaRememberCanary", "pnpm"})

		// --- Step 8: SQLite Physical Invariant Checks on the live v30 DB ---
		if err := iso.stack.Engine.VerifySearchIndexIntegrity(ctx); err != nil {
			t.Fatalf("VerifySearchIndexIntegrity failed: %v", err)
		}
		inv := checkIsoPhysicalInvariants(t, iso.store.Reader())
		if inv != (isoPhysicalInvariants{}) {
			t.Fatalf("physical invariant violation(s) detected: %+v", inv)
		}
	})

	t.Run("SameSessionIDAcrossProjects", func(t *testing.T) {
		ctx := t.Context()
		iso := newIsoStack(t)
		const sharedSession = "sess-shared-collision"

		// Single agent ingests the EXACT SAME session_id into Project A and Project B via explicit workspaces.
		iso.postAgent("/ingest", map[string]any{
			"workspace":  iso.alphaDir,
			"session_id": sharedSession,
			"message_id": "shared-alpha-1",
			"kind":       "capture_qa",
			"content": map[string]any{
				"question":    "What package manager is configured here?",
				"answer":      "Alpha shared-session answer: pnpm on kubernetes port 8080.",
				"prompt_time": "2026-12-07T10:00:00Z",
				"time":        "2026-12-07T10:01:00Z",
			},
			"source_meta": map[string]any{"context_date": "2026-12-07"},
		}, http.StatusAccepted)
		iso.completer.enqueueSession(map[string]any{
			"lessons": []map[string]any{
				{
					"title":          "Shared-session alpha package manager",
					"statement":      "Alpha uses pnpm package manager in shared session test.",
					"why_learned":    "Shared session test A",
					"lesson_type":    "state",
					"state_key":      "pkg_manager",
					"source_indices": []int{1},
					"search_terms":   []string{"package manager", "pnpm"},
				},
			},
			"entities": []map[string]any{},
			"edges":    []map[string]any{},
		})
		iso.postAgent("/session-end", map[string]any{
			"workspace":  iso.alphaDir,
			"session_id": sharedSession,
		}, http.StatusAccepted)
		iso.drainInbox()

		iso.postAgent("/ingest", map[string]any{
			"workspace":  iso.betaDir,
			"session_id": sharedSession,
			"message_id": "shared-beta-1",
			"kind":       "capture_qa",
			"content": map[string]any{
				"question":    "What package manager is configured here?",
				"answer":      "Beta shared-session answer: npm on docker-compose port 9090.",
				"prompt_time": "2026-12-07T10:05:00Z",
				"time":        "2026-12-07T10:06:00Z",
			},
			"source_meta": map[string]any{"context_date": "2026-12-07"},
		}, http.StatusAccepted)
		iso.completer.enqueueSession(map[string]any{
			"lessons": []map[string]any{
				{
					"title":          "Shared-session beta package manager",
					"statement":      "Beta uses npm package manager in shared session test.",
					"why_learned":    "Shared session test B",
					"lesson_type":    "state",
					"state_key":      "pkg_manager",
					"source_indices": []int{1},
					"search_terms":   []string{"package manager", "npm"},
				},
			},
			"entities": []map[string]any{},
			"edges":    []map[string]any{},
		})
		iso.postAgent("/session-end", map[string]any{
			"workspace":  iso.betaDir,
			"session_id": sharedSession,
		}, http.StatusAccepted)
		iso.drainInbox()

		// 1) Ordinary first-turn hook /recall with a fresh shared session_id across A and B:
		//    cache key is (agent_id, session_id, dataset_id), so recalling A neither leaks into B nor consumes B's slot.
		const freshSharedRecallSession = "sess-fresh-shared-hook"
		for _, tc := range []struct {
			workspace, wantDS, wantTok, forbidTok string
		}{
			{iso.alphaDir, "ds-alpha", "pnpm", "npm"},
			{iso.betaDir, "ds-beta", "npm", "pnpm"},
		} {
			resp := iso.postAgent("/recall", map[string]any{
				"workspace":  tc.workspace,
				"session_id": freshSharedRecallSession,
				"query":      "package manager",
				"mode":       "chunks",
				"limit":      5,
			}, http.StatusOK)
			raw, _ := json.Marshal(resp["hits"])
			var hits []engine.SearchHit
			if err := json.Unmarshal(raw, &hits); err != nil {
				t.Fatal(err)
			}
			if len(hits) == 0 {
				t.Fatalf("fresh-shared hook /recall(%s) returned 0 hits", tc.wantDS)
			}
			for _, h := range hits {
				if h.DatasetID != tc.wantDS {
					t.Fatalf("fresh-shared hook /recall(%s) leaked hit from %q", tc.wantDS, h.DatasetID)
				}
				if strings.Contains(strings.ToLower(h.Title+" "+h.Snippet), " "+tc.forbidTok+" ") {
					t.Fatalf("fresh-shared hook /recall(%s) leaked token %q: %+v", tc.wantDS, tc.forbidTok, h)
				}
			}
		}

		// 2) Compaction / explicit hook /recall on the ALREADY-COLLIDED archived session_id across A and B:
		//    must return strictly the scoped project's hits and context, with 0 cross-project leakage.
		for _, tc := range []struct {
			workspace, wantDS, wantTok, forbidAns string
		}{
			{iso.alphaDir, "ds-alpha", "pnpm", "Beta shared-session"},
			{iso.betaDir, "ds-beta", "npm", "Alpha shared-session"},
		} {
			resp := iso.postAgent("/recall", map[string]any{
				"workspace":               tc.workspace,
				"session_id":              sharedSession,
				"purpose":                 "compact_restore",
				"include_session_context": true,
				"query":                   "package manager",
				"mode":                    "chunks",
				"limit":                   5,
			}, http.StatusOK)
			raw, _ := json.Marshal(resp["hits"])
			var hits []engine.SearchHit
			if err := json.Unmarshal(raw, &hits); err != nil {
				t.Fatal(err)
			}
			if len(hits) == 0 {
				t.Fatalf("collided-session compact_restore /recall(%s) returned 0 hits", tc.wantDS)
			}
			for _, h := range hits {
				if h.DatasetID != tc.wantDS {
					t.Fatalf("collided-session compact_restore /recall(%s) leaked hit from %q", tc.wantDS, h.DatasetID)
				}
			}
			if ctxStr, _ := resp["context"].(string); strings.Contains(ctxStr, tc.forbidAns) {
				t.Fatalf("collided-session compact_restore /recall(%s) leaked foreign context: %s", tc.wantDS, ctxStr)
			}
		}

		// MCP read_archive with SAME session_id scoped to A vs B returns strictly that project's archived messages.
		for _, tc := range []struct {
			projectID, wantDS, wantAns, forbidAns string
		}{
			{"proj-alpha", "ds-alpha", "Alpha shared-session answer", "Beta shared-session answer"},
			{"proj-beta", "ds-beta", "Beta shared-session answer", "Alpha shared-session answer"},
		} {
			raw, errMsg := iso.callMCP("read_archive", map[string]any{
				"project_id": tc.projectID,
				"session_id": sharedSession,
			})
			if errMsg != "" {
				t.Fatalf("same-session read_archive(%s) failed: %s", tc.projectID, errMsg)
			}
			body := string(raw)
			if !strings.Contains(body, tc.wantDS) || !strings.Contains(body, tc.wantAns) || strings.Contains(body, tc.forbidAns) {
				t.Fatalf("same-session read_archive(%s) isolation failure: %s", tc.projectID, body)
			}
		}

		if err := iso.stack.Engine.VerifySearchIndexIntegrity(ctx); err != nil {
			t.Fatalf("VerifySearchIndexIntegrity failed: %v", err)
		}
		inv := checkIsoPhysicalInvariants(t, iso.store.Reader())
		// Only SessionsMultiDataset is intentionally 1 here because this subtest deliberately collides one session_id across A and B.
		inv.SessionsMultiDataset = 0
		if inv != (isoPhysicalInvariants{}) {
			t.Fatalf("physical invariant violation(s) in same-session subtest: %+v", inv)
		}
	})

	t.Run("CrossModuleBoundaries", func(t *testing.T) {
		ctx := t.Context()
		iso := newIsoStack(t)

		// Add unauthorized Project C (proj-gamma): agent-dual keeps effective AccessNone (DefaultAccess=none).
		gammaDir := filepath.Join(filepath.Dir(iso.alphaDir), "gamma")
		if err := os.MkdirAll(gammaDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := iso.store.UpsertProject(ctx, domain.Project{
			ID:            "proj-gamma",
			Name:          "gamma",
			DatasetID:     "ds-gamma",
			AutoCapture:   true,
			Aliases:       []string{gammaDir},
			ToolGraphJSON: `{"enabled":true}`,
		}); err != nil {
			t.Fatal(err)
		}

		// Seed one distinctive active memory into each of A (authorized), B (authorized), and C (will be AccessNone).
		const (
			sharedProbeToken = "isolation_boundary_probe"
			gammaSecret      = "GAMMA_SECRET_CANARY_7741"
		)
		seedProject := func(workspace, sessionID, msgID, title, statement, token string) {
			t.Helper()
			iso.postAgent("/ingest", map[string]any{
				"workspace":  workspace,
				"session_id": sessionID,
				"message_id": msgID,
				"kind":       "capture_qa",
				"content": map[string]any{
					"question":    "What runtime policy applies for " + sharedProbeToken + "?",
					"answer":      statement,
					"prompt_time": "2026-12-07T11:00:00Z",
					"time":        "2026-12-07T11:01:00Z",
				},
				"source_meta": map[string]any{"context_date": "2026-12-07"},
			}, http.StatusAccepted)
			iso.completer.enqueueSession(map[string]any{
				"lessons": []map[string]any{
					{
						"title":          title,
						"statement":      statement,
						"why_learned":    "Cross-module boundary verification",
						"lesson_type":    "state",
						"state_key":      "boundary_probe",
						"source_indices": []int{1},
						"search_terms":   []string{sharedProbeToken, token},
					},
				},
				"entities": []map[string]any{},
				"edges":    []map[string]any{},
			})
			iso.postAgent("/session-end", map[string]any{
				"workspace":  workspace,
				"session_id": sessionID,
			}, http.StatusAccepted)
			iso.drainInbox()
		}

		seedProject(iso.alphaDir, "sess-bound-seed-a", "msg-bound-a", "Alpha boundary probe", "Alpha policy for "+sharedProbeToken+" uses pnpm.", "pnpm")
		seedProject(iso.betaDir, "sess-bound-seed-b", "msg-bound-b", "Beta boundary probe", "Beta policy for "+sharedProbeToken+" uses npm.", "npm")

		// Temporarily grant maintain on proj-gamma solely to seed its memory through the real pipeline, then revoke back to AccessNone.
		testGatewayRequest(t, iso.stack.Gateway.Handler(), http.MethodPut, "/api/projects/proj-gamma/acl/agent-dual", iso.mgmtToken, `{"access":"maintain"}`, http.StatusOK)
		seedProject(gammaDir, "sess-bound-seed-c", "msg-bound-c", "Gamma secret probe", "Gamma restricted policy for "+sharedProbeToken+" uses bun and "+gammaSecret+".", gammaSecret)
		testGatewayRequest(t, iso.stack.Gateway.Handler(), http.MethodPut, "/api/projects/proj-gamma/acl/agent-dual", iso.mgmtToken, `{"access":"none"}`, http.StatusOK)

		// --- Boundary 1: Unscoped MCP recall fails closed (-32602); all_authorized=true returns A+B and excludes C (AccessNone) ---
		for _, tc := range []struct {
			label string
			args  map[string]any
		}{
			{"omitted selector", map[string]any{"query": sharedProbeToken}},
			{"explicit all_authorized=false", map[string]any{"query": sharedProbeToken, "all_authorized": false}},
			{"conflicting project_id + all_authorized=true", map[string]any{"project_id": "proj-alpha", "all_authorized": true, "query": sharedProbeToken}},
			{"conflicting project_path + all_authorized=true", map[string]any{"project_path": iso.alphaDir, "all_authorized": true, "query": sharedProbeToken}},
		} {
			raw, errMsg := iso.callMCP("recall", tc.args)
			if !strings.HasPrefix(errMsg, "rpc -32602:") {
				t.Fatalf("MCP recall(%s): err=%q raw=%s, want JSON-RPC -32602", tc.label, errMsg, string(raw))
			}
		}

		// Explicit all_authorized=true returns BOTH authorized projects A and B while strictly excluding unauthorized C.
		allRaw, allErr := iso.callMCP("recall", map[string]any{
			"all_authorized": true,
			"query":          sharedProbeToken,
			"mode":           "chunks",
			"limit":          10,
		})
		if allErr != "" {
			t.Fatalf("MCP recall(all_authorized=true) failed: %s", allErr)
		}
		var allOut struct {
			Hits []engine.SearchHit `json:"hits"`
		}
		if err := json.Unmarshal(allRaw, &allOut); err != nil {
			t.Fatalf("decode all_authorized recall: %v (%s)", err, string(allRaw))
		}
		seenDS := map[string]bool{}
		for _, h := range allOut.Hits {
			seenDS[h.DatasetID] = true
			if h.DatasetID == "ds-gamma" || strings.Contains(h.Title+" "+h.Snippet, gammaSecret) {
				t.Fatalf("SECURITY VIOLATION: all_authorized=true leaked unauthorized Project C hit: %+v", h)
			}
		}
		if !seenDS["ds-alpha"] || !seenDS["ds-beta"] {
			t.Fatalf("MCP recall(all_authorized=true) datasets=%v, want both ds-alpha and ds-beta (hits=%+v)", seenDS, allOut.Hits)
		}

		// Direct recall targeting unauthorized Project C fails closed with no leak.
		if raw, errMsg := iso.callMCP("recall", map[string]any{
			"project_id": "proj-gamma",
			"query":      sharedProbeToken,
		}); errMsg == "" || strings.Contains(string(raw), gammaSecret) {
			t.Fatalf("MCP recall(proj-gamma) should fail closed: err=%q raw=%s", errMsg, string(raw))
		}

		// --- Boundary 2: Duplicate active project path binding fails (HTTP 409 / domain.ErrConflict), while symlinks match canonically ---
		alphaSym := filepath.Join(t.TempDir(), "alpha-canonical-link")
		if err := os.Symlink(iso.alphaDir, alphaSym); err != nil {
			t.Fatal(err)
		}
		// HTTP POST /api/projects with exact path or symlink to active proj-alpha -> 409 Conflict.
		for _, dupPath := range []string{iso.alphaDir, alphaSym} {
			body, err := json.Marshal(map[string]any{
				"id":        "proj-dup-conflict",
				"name":      "Duplicate Alpha",
				"workspace": dupPath,
			})
			if err != nil {
				t.Fatal(err)
			}
			testGatewayRequest(t, iso.stack.Gateway.Handler(), http.MethodPost, "/api/projects", iso.mgmtToken, string(body), http.StatusConflict)
		}
		// HTTP POST /api/projects/proj-beta/aliases with symlink to active proj-alpha -> 409 Conflict.
		aliasBody, err := json.Marshal(map[string]any{"path": alphaSym})
		if err != nil {
			t.Fatal(err)
		}
		testGatewayRequest(t, iso.stack.Gateway.Handler(), http.MethodPost, "/api/projects/proj-beta/aliases", iso.mgmtToken, string(aliasBody), http.StatusConflict)

		// Store-level UpsertProject with colliding symlink path -> domain.ErrConflict.
		if err := iso.store.UpsertProject(ctx, domain.Project{
			ID:        "proj-dup-store",
			Name:      "Duplicate Store",
			DatasetID: "ds-dup-store",
			Aliases:   []string{alphaSym},
		}); !errors.Is(err, domain.ErrConflict) {
			t.Fatalf("store.UpsertProject duplicate symlink err = %v, want domain.ErrConflict", err)
		}

		// Canonical symlink matching works across both Hook /recall and MCP recall.
		symHookResp := iso.postAgent("/recall", map[string]any{
			"workspace":  alphaSym,
			"session_id": "sess-symlink-hook-recall",
			"query":      sharedProbeToken,
			"mode":       "chunks",
			"limit":      5,
		}, http.StatusOK)
		symHookHitsRaw, err := json.Marshal(symHookResp["hits"])
		if err != nil {
			t.Fatal(err)
		}
		var symHookHits []engine.SearchHit
		if err := json.Unmarshal(symHookHitsRaw, &symHookHits); err != nil {
			t.Fatal(err)
		}
		if len(symHookHits) == 0 {
			t.Fatal("symlink Hook /recall returned 0 hits")
		}
		for _, h := range symHookHits {
			if h.DatasetID != "ds-alpha" {
				t.Fatalf("symlink Hook /recall returned dataset %q, want ds-alpha", h.DatasetID)
			}
		}

		symMCPRaw, symMCPErr := iso.callMCP("recall", map[string]any{
			"project_path": alphaSym,
			"query":        sharedProbeToken,
			"mode":         "chunks",
			"limit":        5,
		})
		if symMCPErr != "" {
			t.Fatalf("symlink MCP recall failed: %s", symMCPErr)
		}
		var symMCPOut struct {
			Hits []engine.SearchHit `json:"hits"`
		}
		if err := json.Unmarshal(symMCPRaw, &symMCPOut); err != nil {
			t.Fatal(err)
		}
		if len(symMCPOut.Hits) == 0 {
			t.Fatal("symlink MCP recall returned 0 hits")
		}
		for _, h := range symMCPOut.Hits {
			if h.DatasetID != "ds-alpha" {
				t.Fatalf("symlink MCP recall returned dataset %q, want ds-alpha", h.DatasetID)
			}
		}

		// --- Boundary 3: Non-empty unmatched workspace MUST NOT fall back to session_binding (returns 403) ---
		const boundSession = "sess-bound-alpha-no-fallback"
		// Bind session to proj-alpha via canonical symlink workspace.
		iso.postAgent("/ingest", map[string]any{
			"workspace":  alphaSym,
			"session_id": boundSession,
			"message_id": "bound-alpha-init",
			"kind":       "capture_qa",
			"content": map[string]any{
				"question":    "Bind this session to alpha",
				"answer":      "Session bound to alpha via symlink.",
				"prompt_time": "2026-12-07T11:10:00Z",
				"time":        "2026-12-07T11:10:10Z",
			},
		}, http.StatusAccepted)

		var alphaMsgBefore int
		if err := iso.store.Reader().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM messages WHERE dataset_id='ds-alpha'`).Scan(&alphaMsgBefore); err != nil {
			t.Fatal(err)
		}

		unmatchedDir := t.TempDir()
		iso.postAgent("/ingest", map[string]any{
			"workspace":  unmatchedDir,
			"session_id": boundSession,
			"message_id": "unmatched-leak-attempt",
			"kind":       "capture_qa",
			"content": map[string]any{
				"question": "Should never ingest into proj-alpha",
				"answer":   "UNMATCHED_WORKSPACE_LEAK_CANARY",
			},
		}, http.StatusForbidden)
		iso.postAgent("/recall", map[string]any{
			"workspace":  unmatchedDir,
			"session_id": boundSession,
			"query":      sharedProbeToken,
		}, http.StatusForbidden)
		iso.postAgent("/session-end", map[string]any{
			"workspace":  unmatchedDir,
			"session_id": boundSession,
		}, http.StatusForbidden)

		var alphaMsgAfter int
		if err := iso.store.Reader().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM messages WHERE dataset_id='ds-alpha'`).Scan(&alphaMsgAfter); err != nil {
			t.Fatal(err)
		}
		if alphaMsgAfter != alphaMsgBefore {
			t.Fatalf("unmatched workspace leaked message into ds-alpha: before=%d after=%d", alphaMsgBefore, alphaMsgAfter)
		}

		// Physical invariants remain clean across all 3 projects.
		if err := iso.stack.Engine.VerifySearchIndexIntegrity(ctx); err != nil {
			t.Fatalf("VerifySearchIndexIntegrity failed: %v", err)
		}
		inv := checkIsoPhysicalInvariants(t, iso.store.Reader())
		if inv != (isoPhysicalInvariants{}) {
			t.Fatalf("physical invariant violation(s) in cross-module subtest: %+v", inv)
		}
	})
}

// --- Deliverable 2: Controlled Offline A/B Evaluation (Isolated vs Merged Global Pool + BM25 IDF Coupling) ---
//
// Strictly read-only against the source SQLite DB (MEMLANE_PROJECT_ISOLATION_EVAL_DB).
// Skipped during normal CI (`go test ./...`) so unit/E2E runs remain 100% hermetic.
// Run with:
//   MEMLANE_PROJECT_ISOLATION_EVAL_DB="$HOME/.memlane/library-native/memlane.sqlite3" \
//     sh scripts/go.sh test -v -run TestProjectIsolationOfflineABEval ./cmd/memlane/...

const isoEvalSourceDBEnv = "MEMLANE_PROJECT_ISOLATION_EVAL_DB"

type isoEvalMemoryRow struct {
	ID                   string
	DatasetID            string
	Kind                 string
	IdempotencyKey       string
	FileKey              string
	LifecycleState       string
	Category             string
	LessonType           string
	StateKey             string
	Title                string
	Content              string
	ContentHash          string
	SessionID            string
	AgentID              string
	EffectiveDate        string
	SortTSDescKey        int64
	SourceMessageIDsJSON string
	SourcePhrasesJSON    string
	SearchTermsJSON      string
	CodeAnchorsJSON      string
	MetaJSON             string
	RecallTotal          int64
	CreatedAt            string
	UpdatedAt            string
}

type isoEvalEntityRow struct {
	ID           string
	DatasetID    string
	Name         string
	NormName     string
	EntityType   string
	Summary      string
	AliasesJSON  string
	MetaJSON     string
	MentionCount int64
	CreatedAt    string
	UpdatedAt    string
}

type isoEvalEdgeRow struct {
	ID          string
	DatasetID   string
	SrcID       string
	DstID       string
	Rel         string
	NormRel     string
	FactText    string
	SourceDate  string
	SourcesJSON string
	Confidence  float64
	MetaJSON    string
	CreatedAt   string
	UpdatedAt   string
}

type isoEvalChunkRow struct {
	DatasetID         string
	SourceKind        string
	MemoryID          sql.NullString
	EntityID          sql.NullString
	EdgeID            sql.NullString
	Ordinal           int
	LifecycleState    string
	Title             string
	HeadingPath       string
	Content           string
	ExactTokens       string
	FTSTokens         string
	PhraseExactTokens string
	PhraseFTSTokens   string
	SynonymTokens     string
	ContentHash       string
	UpdatedAt         string
}

type isoEvalProjectSnapshot struct {
	Memories []isoEvalMemoryRow
	Entities []isoEvalEntityRow
	Edges    []isoEvalEdgeRow
	Chunks   []isoEvalChunkRow
}

type isoEvalAtlasSpec struct {
	Key           string
	Title         string
	Statement     string
	WhyLearned    string
	LessonType    string
	StateKey      string
	SearchTerms   []string
	SourcePhrase  string
	Entities      [][3]string // name, type, summary
	Edges         [][5]string // srcName, srcType, dstName, dstType, rel|fact
}

func atlasMeshSpecs() []isoEvalAtlasSpec {
	return []isoEvalAtlasSpec{
		{
			Key:          "atlas_test_gate",
			Title:        "CI 测试门禁与 race 验证命令",
			Statement:    "后端与前端改动的门禁验证统一执行 `pnpm turbo test` 加 `go test -race ./services/...`，由 `scripts/ci-gate.sh` 汇总检查结果与静态规则。",
			WhyLearned:   "双语 monorepo CI 门禁约定",
			LessonType:   "convention",
			SearchTerms:  []string{"ci-gate.sh", "go test -race", "pnpm turbo test", "门禁"},
			SourcePhrase: "统一执行 pnpm turbo test 加 go test -race ./services/...",
			Entities:     [][3]string{{"AtlasCI", "tool", "Atlas CI gate script"}, {"GoRaceTest", "tool", "Go race test suite"}},
			Edges:        [][5]string{{"AtlasCI", "tool", "GoRaceTest", "tool", "runs|AtlasCI runs go test -race ./services/... and pnpm turbo test"}},
		},
		{
			Key:          "atlas_sqlite_fk",
			Title:        "SQLite 本地缓存开启复合外键校验与 Goose 迁移",
			Statement:    "主库为 Postgres 16，本地离线缓存 `~/.atlas/cache.db` 使用 SQLite 且启动期执行 `PRAGMA foreign_key_check` 核验租户隔离外键，表结构变更统一走 Goose 迁移脚本。",
			WhyLearned:   "存储分层与外键隔离约定",
			LessonType:   "convention",
			SearchTerms:  []string{"cache.db", "foreign_key_check", "Goose", "租户隔离"},
			SourcePhrase: "本地离线缓存 ~/.atlas/cache.db 使用 SQLite 且启动期执行 PRAGMA foreign_key_check",
			Entities:     [][3]string{{"AtlasCacheDB", "storage", "Local SQLite cache"}, {"GooseMigrator", "tool", "Schema migration tool"}},
			Edges:        [][5]string{{"AtlasCacheDB", "storage", "GooseMigrator", "tool", "migrated_by|AtlasCacheDB runs foreign_key_check and Goose migrations"}},
		},
		{
			Key:          "atlas_hook_mode",
			Title:        "普通 Hook 自动召回固定使用 hybrid 图谱扩展",
			Statement:    "IDE 普通 Hook 的自动召回固定请求 `mode=hybrid` 并带一跳服务依赖图谱上下文，确保前端改动时同步拉出上游 RPC 契约变更。",
			WhyLearned:   "微服务依赖图召回策略",
			LessonType:   "convention",
			SearchTerms:  []string{"mode=hybrid", "自动召回", "图谱扩展", "RPC 契约"},
			SourcePhrase: "IDE 普通 Hook 的自动召回固定请求 mode=hybrid",
			Entities:     [][3]string{{"AtlasHook", "component", "Atlas IDE hook client"}, {"HybridSearch", "feature", "Hybrid graph search"}},
			Edges:        [][5]string{{"AtlasHook", "component", "HybridSearch", "feature", "uses|AtlasHook uses mode=hybrid with one-hop graph context"}},
		},
		{
			Key:          "atlas_hook_limit",
			Title:        "普通 Hook 快查每次最多注入 12 条上下文",
			Statement:    "自动 Hook 快查每次最多注入 12 条记忆片段（总预算 4000 tokens），按服务命名空间配额截断，避免长会话上下文膨胀。",
			WhyLearned:   "上下文注入预算配置",
			LessonType:   "constraint",
			SearchTerms:  []string{"快查", "12 条", "4000 tokens", "注入上限"},
			SourcePhrase: "自动 Hook 快查每次最多注入 12 条记忆片段",
			Entities:     [][3]string{{"AtlasHook", "component", "Atlas IDE hook client"}},
		},
		{
			Key:          "atlas_read_archive",
			Title:        "read_archive 按 cursor_id 分页，单次上限 25 条 / 64 KiB",
			Statement:    "MCP `read_archive` 工具使用 `cursor_id` + `include_traces` 参数向前或向后翻页，单次最多返回 25 条归档记录，响应体预算上限为 64 KiB。",
			WhyLearned:   "MCP 归档分页契约",
			LessonType:   "state",
			StateKey:     "atlas:read-archive-budget",
			SearchTerms:  []string{"read_archive", "cursor_id", "64 KiB", "25 条"},
			SourcePhrase: "单次最多返回 25 条归档记录，响应体预算上限为 64 KiB",
			Entities:     [][3]string{{"AtlasMCP", "component", "Atlas MCP server on port 9440"}},
		},
		{
			Key:          "atlas_recall_rrf",
			Title:        "recall 排序契约：RRF k=30 与原始日志 0.5 权重先验",
			Statement:    "MCP `recall` 多路查询采用 RRF（k=30）融合并归一化到 `(0,1]`，同时对原始日志记录施加 `0.5` 权重先验，避免构建日志压过人工决策。",
			WhyLearned:   "recall 排序与权重先验",
			LessonType:   "state",
			StateKey:     "atlas:recall-rrf",
			SearchTerms:  []string{"RRF", "k=30", "0.5 权重", "recall 排序"},
			SourcePhrase: "采用 RRF（k=30）融合并对原始日志施加 0.5 权重先验",
		},
		{
			Key:          "atlas_acl_default",
			Title:        "网关 ACL 默认授予 staging 只读并校验 mTLS 会话",
			Statement:    "网关 ACL 对新接入服务 Agent 默认授予 staging 命名空间 `read` 权限，生产命名空间需人工审批；会话防伪造通过 mTLS 客户端证书与 JWT `tenant_id` 双重绑定校验。",
			WhyLearned:   "多租户权限与防伪造模型",
			LessonType:   "state",
			StateKey:     "atlas:gateway-acl",
			SearchTerms:  []string{"网关 ACL", "mTLS", "JWT", "会话防伪造"},
			SourcePhrase: "默认授予 staging 命名空间 read 权限并通过 mTLS 与 JWT 校验",
			Entities:     [][3]string{{"AtlasGateway", "component", "Atlas API gateway"}, {"MTLSAuth", "security", "mTLS + JWT session verifier"}},
			Edges:        [][5]string{{"AtlasGateway", "component", "MTLSAuth", "security", "enforces|AtlasGateway enforces mTLS and JWT ACL"}},
		},
		{
			Key:          "atlas_debounce",
			Title:        "静默防抖阈值 5 分钟，由 worker_ready_at 控制调度",
			Statement:    "后台提炼静默防抖阈值固定为 5 分钟（300 秒），通过 `worker_ready_at` 调度列推迟就绪时间，单会话累计 50 条事件即提前触发批量落盘。",
			WhyLearned:   "低延迟事件聚合调度",
			LessonType:   "state",
			StateKey:     "atlas:debounce-threshold",
			SearchTerms:  []string{"静默防抖", "5 分钟", "worker_ready_at", "批量阈值"},
			SourcePhrase: "静默防抖阈值固定为 5 分钟，通过 worker_ready_at 推迟就绪时间",
		},
		{
			Key:          "atlas_retry_backoff",
			Title:        "retry_backoff 失败退避任务允许手动或收口提前释放",
			Statement:    "处于 `retry_backoff` 状态的瞬态失败任务采用 2s–60s 抖动指数退避；运维在服务恢复后的收口脚本或 CLI 中可以主动清空退避时间提前重跑。",
			WhyLearned:   "退避队列运维恢复策略",
			LessonType:   "convention",
			SearchTerms:  []string{"retry_backoff", "指数退避", "提前重跑", "收口脚本"},
			SourcePhrase: "收口脚本或 CLI 中可以主动清空退避时间提前重跑",
		},
		{
			Key:          "atlas_delete_api",
			Title:        "删除记录接口落点：DELETE /v2/records/{tenant}/{record_id}",
			Statement:    "删除单条记忆/知识记录的 HTTP 接口为 `DELETE /v2/records/{tenant}/{record_id}`，服务端写入 30 天软删除墓碑并异步从检索索引剔除。",
			WhyLearned:   "REST API 删除契约",
			LessonType:   "location",
			SearchTerms:  []string{"DELETE", "/v2/records", "软删除墓碑", "删除接口"},
			SourcePhrase: "HTTP 接口为 DELETE /v2/records/{tenant}/{record_id}",
		},
		{
			Key:          "atlas_sse_refresh",
			Title:        "SSE 流 /v2/stream/events 断线重连未带 Last-Event-ID 会重置 Tab",
			Statement:    "Web 控制台的实时刷新事件全部来自 `/v2/stream/events` 单一 SSE 通道；重连若漏传 `Last-Event-ID`，前端状态机将把当前筛选 Tab 重置回默认总览页。",
			WhyLearned:   "SSE 重连状态排查",
			LessonType:   "pitfall",
			StateKey:     "atlas:sse-tab-reset",
			SearchTerms:  []string{"/v2/stream/events", "Last-Event-ID", "SSE 重连", "Tab 重置"},
			SourcePhrase: "重连若漏传 Last-Event-ID 会把筛选 Tab 重置回总览页",
		},
		{
			Key:          "atlas_release_gate",
			Title:        "最终验收门禁 = make release-canary + Playwright 8 屏截图",
			Statement:    "每次发版前的最终验收门禁包含 `make release-canary`、Docker Compose 冒烟与 Playwright 8 屏 Web 截图比对，并在 staging 持续观察 15 分钟错误率。",
			WhyLearned:   "发版验收流水线约定",
			LessonType:   "convention",
			SearchTerms:  []string{"release-canary", "Playwright", "8 屏截图", "发版门禁"},
			SourcePhrase: "包含 make release-canary、Docker Compose 冒烟与 Playwright 8 屏截图",
		},
		// Realistic extra overlapping & domain memories for atlas-mesh (20 more -> 32 total active memories)
		{
			Key:          "atlas_ports",
			Title:        "Atlas 本地开发端口约定：API 9440 与管理面 9441",
			Statement:    "atlas-mesh 本地开发网关默认监听 `API_PORT=9440`，管理面与指标监听 `ADMIN_PORT=9441`，配置位于 `~/.atlas/config.yaml`。",
			WhyLearned:   "避免与本机其他 8080 服务端口冲突",
			LessonType:   "state",
			StateKey:     "atlas:local-ports",
			SearchTerms:  []string{"API_PORT", "9440", "9441", "config.yaml", "端口"},
			SourcePhrase: "本地开发网关默认监听 API_PORT=9440 与 ADMIN_PORT=9441",
		},
		{
			Key:          "atlas_pkg_manager",
			Title:        "Atlas 前端工作区包管理器强制使用 pnpm 9 + Corepack",
			Statement:    "atlas-mesh 的 TypeScript 工作区强制使用 `pnpm@9`（通过 Corepack 锁定），禁止运行 `npm install` 生成 `package-lock.json`。",
			WhyLearned:   "Monorepo lockfile 一致性",
			LessonType:   "constraint",
			SearchTerms:  []string{"pnpm", "npm", "Corepack", "package-lock.json", "包管理器"},
			SourcePhrase: "工作区强制使用 pnpm@9 禁止 npm install",
		},
		{
			Key:          "atlas_session_end_hook",
			Title:        "Atlas IDE Hook 依赖 SessionEnd Webhook 刷盘",
			Statement:    "atlas-mesh 宿主插件注册 `SessionStart / PreTool / PostTool / SessionEnd` 四个回调，短会话依赖 `SessionEnd` Webhook 立即刷盘提炼。",
			WhyLearned:   "Atlas 宿主事件生命周期",
			LessonType:   "convention",
			SearchTerms:  []string{"SessionEnd", "Hook", "Webhook", "短会话", "提炼"},
			SourcePhrase: "短会话依赖 SessionEnd Webhook 立即刷盘",
		},
		{
			Key:          "atlas_dedup_cosine",
			Title:        "Atlas 写入去重采用 pgvector Cosine > 0.88 合并策略",
			Statement:    "atlas-mesh 记忆写后去重不走词法裁决，而是计算嵌入向量余弦相似度，Cosine > 0.88 时自动合并并保留新时间戳。",
			WhyLearned:   "Atlas 向量去重阈值基线",
			LessonType:   "state",
			StateKey:     "atlas:vector-dedup",
			SearchTerms:  []string{"写后裁决", "去重", "pgvector", "Cosine", "合并"},
			SourcePhrase: "嵌入向量余弦相似度 Cosine > 0.88 自动合并",
		},
		{
			Key:          "atlas_mcp_config",
			Title:        "Atlas MCP 客户端配置位于 .atlas/mcp-servers.json 支持热重载",
			Statement:    "atlas-mesh CLI 读取仓库内 `.atlas/mcp-servers.json`，修改后发送 `SIGHUP` 即可热重载新注册的 MCP Server，无需重启会话。",
			WhyLearned:   "Atlas CLI MCP 热加载机制",
			LessonType:   "convention",
			SearchTerms:  []string{"MCP", "mcp_config", "热加载", "SIGHUP", "重启会话"},
			SourcePhrase: "发送 SIGHUP 即可热重载 .atlas/mcp-servers.json",
		},
		{
			Key:          "atlas_billing_webhook",
			Title:        "Stripe 计费 Webhook 必须先校验原始 Body HMAC 再 JSON 解码",
			Statement:    "atlas-mesh 的 `services/billing/webhook.go` 必须使用原始请求字节校验 Stripe-Signature HMAC，先反序列化会破坏签名一致性。",
			WhyLearned:   "线上签名验签失败复盘",
			LessonType:   "pitfall",
			StateKey:     "atlas:stripe-hmac",
			SearchTerms:  []string{"Stripe", "Webhook", "HMAC", "billing", "签名"},
			SourcePhrase: "必须使用原始请求字节校验 Stripe-Signature HMAC",
		},
		{
			Key:          "atlas_redis_streams",
			Title:        "Redis Streams 消费组 XAUTOCLAIM 超时设为 45s",
			Statement:    "atlas-mesh 异步任务队列采用 Redis Streams，Worker 崩溃接管 `XAUTOCLAIM` 空闲阈值设为 45 秒，避免长耗时导出被双倍消费。",
			WhyLearned:   "任务重复执行排查结论",
			LessonType:   "state",
			StateKey:     "atlas:redis-xautoclaim",
			SearchTerms:  []string{"Redis Streams", "XAUTOCLAIM", "消费组", "45s", "重复消费"},
			SourcePhrase: "XAUTOCLAIM 空闲阈值设为 45 秒",
		},
		{
			Key:          "atlas_grpc_keepalive",
			Title:        "内部 gRPC Keepalive PermitWithoutStream 必须设为 false",
			Statement:    "atlas-mesh 内部 Envoy 代理会因空闲 ping 触发 ENHANCE_YOUR_CALM 断流，所有 Go gRPC 客户端的 `PermitWithoutStream` 必须设为 `false`。",
			WhyLearned:   "Envoy GOAWAY 断连排障",
			LessonType:   "pitfall",
			StateKey:     "atlas:grpc-keepalive",
			SearchTerms:  []string{"gRPC", "Keepalive", "Envoy", "ENHANCE_YOUR_CALM", "PermitWithoutStream"},
			SourcePhrase: "gRPC 客户端 PermitWithoutStream 必须设为 false",
		},
		{
			Key:          "atlas_otel_sampling",
			Title:        "OpenTelemetry 生产链路采样率 5%，错误链路 100% 尾采样",
			Statement:    "atlas-mesh 在 OTel Collector 配置 Head 采样 5% 正常请求、Tail 采样 100% 5xx 与 P99>1s 慢请求。",
			WhyLearned:   "可观测性成本控制",
			LessonType:   "state",
			StateKey:     "atlas:otel-sampling",
			SearchTerms:  []string{"OpenTelemetry", "OTel", "采样率", "Tail 采样", "慢请求"},
			SourcePhrase: "Head 采样 5% 正常请求、Tail 采样 100% 错误链路",
		},
		{
			Key:          "atlas_rate_limiter",
			Title:        "租户限流采用令牌桶 Lua 脚本并按 X-Tenant-ID 分片",
			Statement:    "atlas-mesh API 网关限流在 Redis 内通过原子 Lua 令牌桶执行，单租户默认 300 req/s、突发 600。",
			WhyLearned:   "大租户突发流量隔离",
			LessonType:   "convention",
			SearchTerms:  []string{"限流", "令牌桶", "Lua", "X-Tenant-ID", "300 req/s"},
			SourcePhrase: "原子 Lua 令牌桶单租户默认 300 req/s",
		},
		{
			Key:          "atlas_pg_pool",
			Title:        "PgBouncer 事务池模式下禁止使用服务端 Prepared Statement",
			Statement:    "atlas-mesh 连接 PgBouncer transaction pooling 时必须在 pgx 配置 `QueryExecModeSimpleProtocol`，否则报 prepared statement already exists。",
			WhyLearned:   "PgBouncer 池化连接报错修复",
			LessonType:   "pitfall",
			StateKey:     "atlas:pgbouncer-prepared",
			SearchTerms:  []string{"PgBouncer", "pgx", "Prepared Statement", "SimpleProtocol", "Postgres"},
			SourcePhrase: "必须配置 QueryExecModeSimpleProtocol",
		},
		{
			Key:          "atlas_s3_presign",
			Title:        "导出大文件统一走 S3 Presigned URL，TTL 固定 15 分钟",
			Statement:    "atlas-mesh 报表导出禁止经网关中转字节流，改为生成 15 分钟有效的 S3 Presigned GET URL 返回前端直下。",
			WhyLearned:   "避免网关内存 OOM",
			LessonType:   "convention",
			SearchTerms:  []string{"S3", "Presigned URL", "导出", "15 分钟", "OOM"},
			SourcePhrase: "生成 15 分钟有效的 S3 Presigned GET URL",
		},
		{
			Key:          "atlas_jwt_jwks",
			Title:        "JWKS 公钥缓存 TTL 10 分钟并在 kid 未命中时触发单飞刷新",
			Statement:    "atlas-mesh 鉴权中间件使用 `singleflight.Group` 在未知 `kid` 出现时限频刷新 JWKS，防止密钥轮换期间打爆 IdP。",
			WhyLearned:   "密钥轮换防雪崩设计",
			LessonType:   "convention",
			SearchTerms:  []string{"JWKS", "kid", "singleflight", "密钥轮换", "鉴权"},
			SourcePhrase: "未知 kid 出现时通过 singleflight 限频刷新 JWKS",
		},
		{
			Key:          "atlas_docker_multiarch",
			Title:        "Docker 镜像使用 buildx 输出 linux/amd64 与 linux/arm64 双架构",
			Statement:    "atlas-mesh 镜像构建统一走 `docker buildx build --platform linux/amd64,linux/arm64`，基镜像锁定 `distroless/static:nonroot`。",
			WhyLearned:   "Graviton ARM 节点部署要求",
			LessonType:   "convention",
			SearchTerms:  []string{"Docker", "buildx", "arm64", "distroless", "镜像构建"},
			SourcePhrase: "docker buildx build 输出 amd64 与 arm64 双架构",
		},
		{
			Key:          "atlas_graphql_depth",
			Title:        "GraphQL 门面强制查询深度上限 7 与复杂度上限 500",
			Statement:    "atlas-mesh 对外 GraphQL API 在解析阶段拦截深度超过 7 层或估算复杂度超过 500 的查询，防止嵌套循环 DoS。",
			WhyLearned:   "API 安全加固要求",
			LessonType:   "constraint",
			SearchTerms:  []string{"GraphQL", "查询深度", "复杂度", "DoS", "500"},
			SourcePhrase: "拦截深度超过 7 层或复杂度超过 500 的查询",
		},
		{
			Key:          "atlas_feature_flags",
			Title:        "特性开关经 OpenFeature SDK 读取并在本地内存缓存 30 秒",
			Statement:    "atlas-mesh 业务代码禁止直接读环境变量做灰度，统一通过 OpenFeature Go/TS SDK 拉取旗标，本地缓存 30 秒并在不可用时回退安全默认值。",
			WhyLearned:   "灰度发布一致性",
			LessonType:   "convention",
			SearchTerms:  []string{"OpenFeature", "特性开关", "灰度发布", "30 秒", "feature flag"},
			SourcePhrase: "通过 OpenFeature SDK 读取并在本地缓存 30 秒",
		},
		{
			Key:          "atlas_audit_worm",
			Title:        "审计日志写入 S3 Object Lock Compliance 模式保留 180 天",
			Statement:    "atlas-mesh 管理操作审计流经 Kinesis Firehose 落盘至启用了 Object Lock 的只追加 S3 桶，最小保留期 180 天。",
			WhyLearned:   "SOC2 合规要求",
			LessonType:   "constraint",
			SearchTerms:  []string{"审计日志", "Object Lock", "Kinesis", "180 天", "SOC2"},
			SourcePhrase: "审计日志写入 S3 Object Lock 保留 180 天",
		},
		{
			Key:          "atlas_clickhouse_ttl",
			Title:        "ClickHouse 指标明细表按日分区并设置 90 天 TTL 自动淘汰",
			Statement:    "atlas-mesh 的 `metrics_raw` ClickHouse 表采用 `PARTITION BY toYYYYMMDD(ts)` 与 `TTL ts + INTERVAL 90 DAY`，聚合视图保留 1 年。",
			WhyLearned:   "存储容量治理",
			LessonType:   "state",
			StateKey:     "atlas:clickhouse-ttl",
			SearchTerms:  []string{"ClickHouse", "分区", "TTL", "90 天", "metrics_raw"},
			SourcePhrase: "metrics_raw 按日分区并设置 90 天 TTL",
		},
		{
			Key:          "atlas_k8s_pdb",
			Title:        "核心 Deployment 必须配置 PodDisruptionBudget minAvailable 75%",
			Statement:    "atlas-mesh 生产集群滚动升级或节点驱逐期间，网关与计费服务必须具备 `minAvailable: 75%` 的 PDB 与 `preStop` 10s 优雅摘流。",
			WhyLearned:   "零停机节点维护基线",
			LessonType:   "constraint",
			SearchTerms:  []string{"Kubernetes", "PodDisruptionBudget", "PDB", "preStop", "优雅摘流"},
			SourcePhrase: "配置 minAvailable 75% 的 PDB 与 preStop 10s 摘流",
		},
		{
			Key:          "atlas_openapi_gen",
			Title:        "OpenAPI 3.1 契约文件是前后端 DTO 唯一源头，禁止手改生成代码",
			Statement:    "atlas-mesh 所有 REST DTO 均由 `api/openapi.yaml` 经 `oapi-codegen` 与 `openapi-typescript` 生成，CI 校验 `git diff` 零漂移。",
			WhyLearned:   "消除前后端字段漂移",
			LessonType:   "convention",
			SearchTerms:  []string{"OpenAPI", "oapi-codegen", "DTO", "openapi-typescript", "契约"},
			SourcePhrase: "由 api/openapi.yaml 经 oapi-codegen 与 openapi-typescript 生成",
		},
	}
}

type isoEvalQuery struct {
	ID              string
	TargetProject   string // "memlane" or "atlas"
	Query           string
	ExpectedIDs     []string // for memlane: real memory UUIDs; for atlas: resolved by spec key
	ExpectedAtlas   []string // spec keys for atlas
	Topic           string
}

func isoEvalQueries() []isoEvalQuery {
	// 12 natural developer queries covering shared engineering topics.
	// Each query is evaluated once as a developer working in Project 1 (memlane)
	// and once as a developer working in Project 2 (atlas-mesh) — mirroring real
	// multi-project workflows where prompts omit the repository name because the
	// user is already inside that workspace.
	return []isoEvalQuery{
		// --- 12 Queries Asked Inside Project 1 (real memlane live DB) ---
		{
			ID:            "Q-M01",
			TargetProject: "memlane",
			Topic:         "Test/CI Gate",
			Query:         "测试门禁和 race 验证命令怎么跑",
			ExpectedIDs:   []string{"9d456939-f6c2-4c0a-8e4f-87471e819d4b", "6fa65a8d-c248-4a9e-b484-5cdbec7ec9b0", "20629ca3-4e1e-4144-af91-7d844c0aadc6"},
		},
		{
			ID:            "Q-M02",
			TargetProject: "memlane",
			Topic:         "SQLite Schema & FK",
			Query:         "SQLite 复合外键和 foreign_key_check 如何保证隔离",
			ExpectedIDs:   []string{"6f602acd-3e3e-4cf9-a228-960cbbfa05a3", "28aa07ef-4806-416a-8cbf-b00a669a6c57"},
		},
		{
			ID:            "Q-M03",
			TargetProject: "memlane",
			Topic:         "Hook Recall Mode",
			Query:         "普通 Hook 自动召回用什么检索模式 chunks 还是 hybrid",
			ExpectedIDs:   []string{"5f81ae8f-4393-443f-9f4d-17a13eed3931", "6e3332c0-d810-47df-99be-06af98567e65"},
		},
		{
			ID:            "Q-M04",
			TargetProject: "memlane",
			Topic:         "Hook Injection Limit",
			Query:         "普通 Hook 快查每次最多注入几条",
			ExpectedIDs:   []string{"399f30df-e009-44e1-b10c-a1810b2dd0dc", "6e3332c0-d810-47df-99be-06af98567e65"},
		},
		{
			ID:            "Q-M05",
			TargetProject: "memlane",
			Topic:         "MCP read_archive Budget",
			Query:         "read_archive 分页和单次条数与 KiB 上限是多少",
			ExpectedIDs:   []string{"21f3e0d5-2e63-4b0f-bb00-dc6d63e48292"},
		},
		{
			ID:            "Q-M06",
			TargetProject: "memlane",
			Topic:         "MCP recall Ranking",
			Query:         "MCP recall 排序和 RRF 归一化权重先验规则",
			ExpectedIDs:   []string{"d77fec6c-5049-42d0-8d52-44443475ea2c"},
		},
		{
			ID:            "Q-M07",
			TargetProject: "memlane",
			Topic:         "Gateway ACL & Anti-Spoof",
			Query:         "网关 ACL 默认权限和会话防伪造怎么隔离",
			ExpectedIDs:   []string{"3090ba29-bd55-4e59-b8b2-fa94cd291e7b", "0089dec5-0fb4-4f1b-a435-a9c1aee5b279"},
		},
		{
			ID:            "Q-M08",
			TargetProject: "memlane",
			Topic:         "Idle Debounce & Schedule",
			Query:         "后台提炼静默防抖阈值和调度参数怎么配置",
			ExpectedIDs:   []string{"364e7b5d-a792-431b-972e-04dc1a2b4d94", "fc752506-149c-4f7a-93ea-36b545345186", "483eeaba-d2c5-4946-a5f1-03b9978a6331", "6c3e10ea-5f9b-49c1-9f63-eb86b93619c0"},
		},
		{
			ID:            "Q-M09",
			TargetProject: "memlane",
			Topic:         "Retry Backoff Policy",
			Query:         "retry_backoff 失败退避任务在收口时怎么处理",
			ExpectedIDs:   []string{"e0480939-2e5f-42d9-a10e-a5260e08f0b1", "491fbedd-054f-407c-bc4c-a68ece148798", "03636220-0263-401f-83c1-f47311d59065"},
		},
		{
			ID:            "Q-M10",
			TargetProject: "memlane",
			Topic:         "Delete Memory HTTP API",
			Query:         "删除单条记忆的 HTTP DELETE 接口路径是什么",
			ExpectedIDs:   []string{"81def457-1a3b-414c-b2ce-3ade754d7f6b"},
		},
		{
			ID:            "Q-M11",
			TargetProject: "memlane",
			Topic:         "SSE Refresh & Tab Reset",
			Query:         "SSE 实时刷新和 Tab 状态重置问题",
			ExpectedIDs:   []string{"543c7455-37b8-40ef-b932-37b5a4a79c09", "276eb4d5-51b9-4dda-b637-4344f3041c74", "6a1e8d05-121d-409d-acbe-04f765cd4b0e"},
		},
		{
			ID:            "Q-M12",
			TargetProject: "memlane",
			Topic:         "Release Acceptance Gate",
			Query:         "最终验收门禁和截图验收流程是什么",
			ExpectedIDs:   []string{"30022df8-d54a-4f70-b2e9-ef5c04bfbc3b", "f15f5732-c1ec-47a8-8e53-f151b398ffb7", "037783ff-53ba-4975-82ad-74fc292dcb4b"},
		},

		// --- 12 Queries Asked Inside Project 2 (atlas-mesh) ---
		{
			ID:            "Q-A01",
			TargetProject: "atlas",
			Topic:         "Test/CI Gate",
			Query:         "测试门禁和 race 验证命令怎么跑",
			ExpectedAtlas: []string{"atlas_test_gate"},
		},
		{
			ID:            "Q-A02",
			TargetProject: "atlas",
			Topic:         "SQLite Schema & FK",
			Query:         "SQLite 复合外键和 foreign_key_check 如何保证隔离",
			ExpectedAtlas: []string{"atlas_sqlite_fk"},
		},
		{
			ID:            "Q-A03",
			TargetProject: "atlas",
			Topic:         "Hook Recall Mode",
			Query:         "普通 Hook 自动召回用什么检索模式 chunks 还是 hybrid",
			ExpectedAtlas: []string{"atlas_hook_mode"},
		},
		{
			ID:            "Q-A04",
			TargetProject: "atlas",
			Topic:         "Hook Injection Limit",
			Query:         "普通 Hook 快查每次最多注入几条",
			ExpectedAtlas: []string{"atlas_hook_limit"},
		},
		{
			ID:            "Q-A05",
			TargetProject: "atlas",
			Topic:         "MCP read_archive Budget",
			Query:         "read_archive 分页和单次条数与 KiB 上限是多少",
			ExpectedAtlas: []string{"atlas_read_archive"},
		},
		{
			ID:            "Q-A06",
			TargetProject: "atlas",
			Topic:         "MCP recall Ranking",
			Query:         "MCP recall 排序和 RRF 归一化权重先验规则",
			ExpectedAtlas: []string{"atlas_recall_rrf"},
		},
		{
			ID:            "Q-A07",
			TargetProject: "atlas",
			Topic:         "Gateway ACL & Anti-Spoof",
			Query:         "网关 ACL 默认权限和会话防伪造怎么隔离",
			ExpectedAtlas: []string{"atlas_acl_default"},
		},
		{
			ID:            "Q-A08",
			TargetProject: "atlas",
			Topic:         "Idle Debounce & Schedule",
			Query:         "后台提炼静默防抖阈值和调度参数怎么配置",
			ExpectedAtlas: []string{"atlas_debounce"},
		},
		{
			ID:            "Q-A09",
			TargetProject: "atlas",
			Topic:         "Retry Backoff Policy",
			Query:         "retry_backoff 失败退避任务在收口时怎么处理",
			ExpectedAtlas: []string{"atlas_retry_backoff"},
		},
		{
			ID:            "Q-A10",
			TargetProject: "atlas",
			Topic:         "Delete Record HTTP API",
			Query:         "删除单条记忆的 HTTP DELETE 接口路径是什么",
			ExpectedAtlas: []string{"atlas_delete_api"},
		},
		{
			ID:            "Q-A11",
			TargetProject: "atlas",
			Topic:         "SSE Refresh & Tab Reset",
			Query:         "SSE 实时刷新和 Tab 状态重置问题",
			ExpectedAtlas: []string{"atlas_sse_refresh"},
		},
		{
			ID:            "Q-A12",
			TargetProject: "atlas",
			Topic:         "Release Acceptance Gate",
			Query:         "最终验收门禁和截图验收流程是什么",
			ExpectedAtlas: []string{"atlas_release_gate"},
		},
	}
}

func loadReadOnlyActiveSnapshot(t *testing.T, dbPath, datasetID string) isoEvalProjectSnapshot {
	t.Helper()
	ctx := t.Context()
	// Open strictly read-only so the live user DB is NEVER written or modified.
	dsn := "file:" + url.PathEscape(dbPath) + "?mode=ro&_pragma=query_only(1)"
	dsn = strings.ReplaceAll(dsn, "%2F", "/")
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("open read-only source db %s: %v", dbPath, err)
	}
	defer func() { _ = db.Close() }()

	var snap isoEvalProjectSnapshot
	activeMemIDs := map[string]bool{}
	mRows, err := db.QueryContext(ctx, `
		SELECT id,dataset_id,kind,idempotency_key,file_key,lifecycle_state,category,lesson_type,state_key,
		       title,content,content_hash,session_id,agent_id,effective_date,sort_ts_desc_key,
		       source_message_ids_json,source_phrases_json,search_terms_json,code_anchors_json,meta_json,
		       recall_total,created_at,updated_at
		FROM memories
		WHERE dataset_id=? AND lifecycle_state='active' AND kind IN ('memory','direct')
		ORDER BY id`, datasetID)
	if err != nil {
		t.Fatalf("read active memories from %s: %v", dbPath, err)
	}
	defer mRows.Close()
	for mRows.Next() {
		var r isoEvalMemoryRow
		if err := mRows.Scan(
			&r.ID, &r.DatasetID, &r.Kind, &r.IdempotencyKey, &r.FileKey, &r.LifecycleState,
			&r.Category, &r.LessonType, &r.StateKey, &r.Title, &r.Content, &r.ContentHash,
			&r.SessionID, &r.AgentID, &r.EffectiveDate, &r.SortTSDescKey,
			&r.SourceMessageIDsJSON, &r.SourcePhrasesJSON, &r.SearchTermsJSON, &r.CodeAnchorsJSON,
			&r.MetaJSON, &r.RecallTotal, &r.CreatedAt, &r.UpdatedAt,
		); err != nil {
			t.Fatal(err)
		}
		activeMemIDs[r.ID] = true
		snap.Memories = append(snap.Memories, r)
	}
	if err := mRows.Err(); err != nil {
		t.Fatal(err)
	}

	entityIDs := map[string]bool{}
	eRows, err := db.QueryContext(ctx, `
		SELECT id,dataset_id,name,norm_name,entity_type,summary,aliases_json,meta_json,mention_count,created_at,updated_at
		FROM graph_entities WHERE dataset_id=? ORDER BY id`, datasetID)
	if err != nil {
		t.Fatalf("read graph_entities: %v", err)
	}
	defer eRows.Close()
	for eRows.Next() {
		var r isoEvalEntityRow
		if err := eRows.Scan(&r.ID, &r.DatasetID, &r.Name, &r.NormName, &r.EntityType, &r.Summary,
			&r.AliasesJSON, &r.MetaJSON, &r.MentionCount, &r.CreatedAt, &r.UpdatedAt); err != nil {
			t.Fatal(err)
		}
		entityIDs[r.ID] = true
		snap.Entities = append(snap.Entities, r)
	}
	if err := eRows.Err(); err != nil {
		t.Fatal(err)
	}

	edgeIDs := map[string]bool{}
	gRows, err := db.QueryContext(ctx, `
		SELECT id,dataset_id,src_id,dst_id,rel,norm_rel,fact_text,source_date,sources_json,confidence,meta_json,created_at,updated_at
		FROM graph_edges WHERE dataset_id=? AND superseded_by IS NULL ORDER BY id`, datasetID)
	if err != nil {
		t.Fatalf("read graph_edges: %v", err)
	}
	defer gRows.Close()
	for gRows.Next() {
		var r isoEvalEdgeRow
		if err := gRows.Scan(&r.ID, &r.DatasetID, &r.SrcID, &r.DstID, &r.Rel, &r.NormRel,
			&r.FactText, &r.SourceDate, &r.SourcesJSON, &r.Confidence, &r.MetaJSON, &r.CreatedAt, &r.UpdatedAt); err != nil {
			t.Fatal(err)
		}
		// Keep only edges whose endpoints and at least one source document are active memories.
		if !entityIDs[r.SrcID] || !entityIDs[r.DstID] {
			continue
		}
		var srcs []struct {
			DocumentID  string `json:"document_id"`
			ContentHash string `json:"content_hash"`
		}
		if json.Unmarshal([]byte(r.SourcesJSON), &srcs) != nil {
			continue
		}
		var keptSrcs []map[string]string
		for _, s := range srcs {
			if activeMemIDs[s.DocumentID] {
				keptSrcs = append(keptSrcs, map[string]string{"document_id": s.DocumentID, "content_hash": s.ContentHash})
			}
		}
		if len(keptSrcs) == 0 {
			continue
		}
		rawSrcs, _ := json.Marshal(keptSrcs)
		r.SourcesJSON = string(rawSrcs)
		edgeIDs[r.ID] = true
		snap.Edges = append(snap.Edges, r)
	}
	if err := gRows.Err(); err != nil {
		t.Fatal(err)
	}

	cRows, err := db.QueryContext(ctx, `
		SELECT dataset_id,source_kind,memory_id,entity_id,edge_id,ordinal,lifecycle_state,
		       title,heading_path,content,exact_tokens,fts_tokens,phrase_exact_tokens,phrase_fts_tokens,
		       synonym_tokens,content_hash,updated_at
		FROM search_chunks
		WHERE dataset_id=? AND lifecycle_state='active' AND source_kind IN ('memory','direct','entity','edge')
		ORDER BY chunk_rowid`, datasetID)
	if err != nil {
		t.Fatalf("read search_chunks: %v", err)
	}
	defer cRows.Close()
	for cRows.Next() {
		var r isoEvalChunkRow
		if err := cRows.Scan(&r.DatasetID, &r.SourceKind, &r.MemoryID, &r.EntityID, &r.EdgeID, &r.Ordinal,
			&r.LifecycleState, &r.Title, &r.HeadingPath, &r.Content, &r.ExactTokens, &r.FTSTokens,
			&r.PhraseExactTokens, &r.PhraseFTSTokens, &r.SynonymTokens, &r.ContentHash, &r.UpdatedAt); err != nil {
			t.Fatal(err)
		}
		switch r.SourceKind {
		case "memory", "direct":
			if !r.MemoryID.Valid || !activeMemIDs[r.MemoryID.String] {
				continue
			}
		case "entity":
			if !r.EntityID.Valid || !entityIDs[r.EntityID.String] {
				continue
			}
		case "edge":
			if !r.EdgeID.Valid || !edgeIDs[r.EdgeID.String] {
				continue
			}
		}
		snap.Chunks = append(snap.Chunks, r)
	}
	if err := cRows.Err(); err != nil {
		t.Fatal(err)
	}
	return snap
}

func seedAtlasSnapshotViaNativeEngine(t *testing.T, specs []isoEvalAtlasSpec) (isoEvalProjectSnapshot, map[string]string) {
	t.Helper()
	ctx := t.Context()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "atlas-seed.sqlite3")
	store, err := domain.OpenStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	if err := store.UpsertProject(ctx, domain.Project{
		ID: "proj-atlas", Name: "atlas-mesh", DatasetID: "ds-atlas", AutoCapture: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.ConnectAgent(ctx, domain.Agent{ID: "agent-eval", Name: "Eval", Kind: "codex"}); err != nil {
		t.Fatal(err)
	}

	completer := &isoCompleter{}
	eng, err := native.OpenWithHandles(ctx, native.Config{StorePath: tmpDir, Completer: completer}, store.SQLiteHandles())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close() }()

	keyToMemID := make(map[string]string, len(specs))
	for i, sp := range specs {
		sid := fmt.Sprintf("atlas-sess-%02d", i+1)
		if _, err := eng.Ingest(ctx, engine.IngestRequest{
			Scope:          engine.Scope{DatasetID: "ds-atlas"},
			Kind:           engine.IngestKindCaptureQA,
			IdempotencyKey: "atlas-qa-" + sp.Key,
			Content: map[string]any{
				"question":    "请说明 atlas-mesh 关于 " + sp.Title + " 的约定",
				"answer":      sp.Statement + " (" + sp.SourcePhrase + ")",
				"agent_id":    "agent-eval",
				"session_id":  sid,
				"prompt_time": "2026-12-07T08:00:00Z",
				"time":        "2026-12-07T08:01:00Z",
			},
			SourceMeta: engine.SourceMeta{
				SessionID:        sid,
				ContextDate:      "2026-12-07",
				ExternalMetadata: map[string]any{"agent_id": "agent-eval"},
			},
		}); err != nil {
			t.Fatalf("ingest atlas %s: %v", sp.Key, err)
		}
		lesson := map[string]any{
			"title":          sp.Title,
			"statement":      sp.Statement,
			"why_learned":    sp.WhyLearned,
			"lesson_type":    sp.LessonType,
			"source_indices": []int{1},
			"search_terms":   sp.SearchTerms,
		}
		if sp.StateKey != "" {
			lesson["state_key"] = sp.StateKey
		}
		if sp.SourcePhrase != "" {
			lesson["source_phrases"] = []map[string]any{{"source_index": 1, "role": "assistant", "phrase": sp.SourcePhrase}}
		}
		entities := make([]map[string]any, 0, len(sp.Entities))
		for _, ent := range sp.Entities {
			entities = append(entities, map[string]any{
				"name": ent[0], "entity_type": ent[1], "summary": ent[2], "aliases": []string{},
			})
		}
		edges := make([]map[string]any, 0, len(sp.Edges))
		for _, ed := range sp.Edges {
			rel, fact, _ := strings.Cut(ed[4], "|")
			edges = append(edges, map[string]any{
				"lesson_index": 0, "src_name": ed[0], "src_type": ed[1],
				"dst_name": ed[2], "dst_type": ed[3], "rel": rel, "fact_text": fact,
			})
		}
		completer.enqueueSession(map[string]any{
			"lessons":  []map[string]any{lesson},
			"entities": entities,
			"edges":    edges,
		})
		out, err := eng.Extract(ctx, engine.ExtractRequest{
			Scope:      engine.Scope{DatasetID: "ds-atlas"},
			Mode:       engine.ExtractModeSessions,
			SessionIDs: []string{sid},
			AttemptID:  "atlas-seed-" + sp.Key,
		})
		if err != nil {
			t.Fatalf("extract atlas %s: %v", sp.Key, err)
		}
		if len(out.TouchedDocIDs) != 1 {
			t.Fatalf("extract atlas %s produced %d docs, want 1; diagnostics=%+v", sp.Key, len(out.TouchedDocIDs), out.Diagnostics)
		}
		keyToMemID[sp.Key] = out.TouchedDocIDs[0]
	}
	if err := eng.VerifySearchIndexIntegrity(ctx); err != nil {
		t.Fatalf("atlas seed search integrity: %v", err)
	}
	snap := loadReadOnlyActiveSnapshot(t, dbPath, "ds-atlas")
	return snap, keyToMemID
}

func materializeEvalDB(t *testing.T, datasets map[string][]isoEvalProjectSnapshot) (*domain.Store, *native.Engine) {
	t.Helper()
	ctx := t.Context()
	dir := t.TempDir()
	store, err := domain.OpenStore(filepath.Join(dir, "eval.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	dsKeys := make([]string, 0, len(datasets))
	for ds := range datasets {
		dsKeys = append(dsKeys, ds)
	}
	slices.Sort(dsKeys)

	for _, ds := range dsKeys {
		if err := store.UpsertProject(ctx, domain.Project{
			ID: "p-" + ds, Name: ds, DatasetID: ds, AutoCapture: true,
		}); err != nil {
			t.Fatal(err)
		}
	}

	err = store.WriteTx(ctx, func(tx *sql.Tx) error {
		for _, ds := range dsKeys {
			// Track merged entities by (entity_type, norm_name) within ds (needed when merging two projects into ds-global).
			entCanon := map[[2]string]string{}
			entRemap := map[string]string{}
			seenEdgeFact := map[string]bool{}
			seenEdgeID := map[string]bool{}

			for _, snap := range datasets[ds] {
				for _, m := range snap.Memories {
					if _, err := tx.ExecContext(ctx, `
						INSERT INTO memories(
							id,dataset_id,kind,idempotency_key,file_key,lifecycle_state,superseded_by_id,
							category,lesson_type,state_key,title,content,content_hash,session_id,agent_id,
							effective_date,sort_ts_desc_key,source_message_ids_json,source_phrases_json,
							search_terms_json,code_anchors_json,meta_json,recall_total,created_at,updated_at
						) VALUES(?,?,?,?,?,?,NULL,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
						m.ID, ds, m.Kind, m.IdempotencyKey, m.FileKey, m.LifecycleState,
						m.Category, m.LessonType, m.StateKey, m.Title, m.Content, m.ContentHash,
						m.SessionID, m.AgentID, m.EffectiveDate, m.SortTSDescKey,
						m.SourceMessageIDsJSON, m.SourcePhrasesJSON, m.SearchTermsJSON, m.CodeAnchorsJSON,
						m.MetaJSON, m.RecallTotal, m.CreatedAt, m.UpdatedAt,
					); err != nil {
						return fmt.Errorf("insert memory %s into %s: %w", m.ID, ds, err)
					}
				}
				for _, e := range snap.Entities {
					key := [2]string{e.EntityType, e.NormName}
					if existingID, exists := entCanon[key]; exists {
						entRemap[e.ID] = existingID
						continue
					}
					entCanon[key] = e.ID
					entRemap[e.ID] = e.ID
					if _, err := tx.ExecContext(ctx, `
						INSERT INTO graph_entities(
							id,dataset_id,name,norm_name,entity_type,summary,aliases_json,meta_json,mention_count,created_at,updated_at
						) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
						e.ID, ds, e.Name, e.NormName, e.EntityType, e.Summary, e.AliasesJSON, e.MetaJSON, e.MentionCount, e.CreatedAt, e.UpdatedAt,
					); err != nil {
						return fmt.Errorf("insert entity %s into %s: %w", e.ID, ds, err)
					}
				}
				for _, ed := range snap.Edges {
					srcID, dstID := entRemap[ed.SrcID], entRemap[ed.DstID]
					if srcID == "" || dstID == "" || srcID == dstID {
						continue
					}
					factKey := fmt.Sprintf("%s|%s|%s|%s", srcID, dstID, ed.Rel, ed.FactText)
					if seenEdgeFact[factKey] {
						continue
					}
					seenEdgeFact[factKey] = true
					seenEdgeID[ed.ID] = true
					if _, err := tx.ExecContext(ctx, `
						INSERT INTO graph_edges(
							id,dataset_id,src_id,dst_id,rel,norm_rel,fact_text,source_date,superseded_by,superseded_at,
							sources_json,confidence,meta_json,created_at,updated_at
						) VALUES(?,?,?,?,?,?,?,?,NULL,'',?,?,?,?,?)`,
						ed.ID, ds, srcID, dstID, ed.Rel, ed.NormRel, ed.FactText, ed.SourceDate,
						ed.SourcesJSON, ed.Confidence, ed.MetaJSON, ed.CreatedAt, ed.UpdatedAt,
					); err != nil {
						return fmt.Errorf("insert edge %s into %s: %w", ed.ID, ds, err)
					}
				}
				for _, ch := range snap.Chunks {
					entID := ch.EntityID
					if entID.Valid {
						if mapped := entRemap[entID.String]; mapped != "" {
							entID.String = mapped
						}
					}
					edgeID := ch.EdgeID
					if edgeID.Valid && !seenEdgeID[edgeID.String] {
						continue
					}
					if _, err := tx.ExecContext(ctx, `
						INSERT INTO search_chunks(
							dataset_id,source_kind,memory_id,message_row_id,entity_id,edge_id,ordinal,lifecycle_state,
							title,heading_path,content,exact_tokens,fts_tokens,phrase_exact_tokens,phrase_fts_tokens,
							synonym_tokens,content_hash,updated_at
						) VALUES(?,?,?,NULL,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
						ds, ch.SourceKind, ch.MemoryID, entID, edgeID, ch.Ordinal, ch.LifecycleState,
						ch.Title, ch.HeadingPath, ch.Content, ch.ExactTokens, ch.FTSTokens,
						ch.PhraseExactTokens, ch.PhraseFTSTokens, ch.SynonymTokens, ch.ContentHash, ch.UpdatedAt,
					); err != nil {
						return fmt.Errorf("insert chunk (%s) into %s: %w", ch.SourceKind, ds, err)
					}
				}
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO search_fts(search_fts) VALUES('rebuild')`); err != nil {
			return fmt.Errorf("rebuild search_fts: %w", err)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("materializeEvalDB: %v", err)
	}

	eng, err := native.OpenWithHandles(ctx, native.Config{StorePath: dir}, store.SQLiteHandles())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	if err := eng.VerifySearchIndexIntegrity(ctx); err != nil {
		t.Fatalf("materialized eval DB search integrity: %v", err)
	}
	return store, eng
}

func TestProjectIsolationOfflineABEval(t *testing.T) {
	sourceDB := strings.TrimSpace(os.Getenv(isoEvalSourceDBEnv))
	if sourceDB == "" {
		t.Skipf("set %s=/path/to/memlane.sqlite3 (opened strictly read-only) to run offline A/B isolation evaluation", isoEvalSourceDBEnv)
	}
	ctx := t.Context()

	// Discover the primary real memlane dataset_id strictly read-only.
	dsn := "file:" + strings.ReplaceAll(url.PathEscape(sourceDB), "%2F", "/") + "?mode=ro&_pragma=query_only(1)"
	roDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("open source DB read-only: %v", err)
	}
	var memlaneDS string
	err = roDB.QueryRowContext(ctx, `SELECT dataset_id FROM projects WHERE kind='project' AND status='active' ORDER BY created_at LIMIT 1`).Scan(&memlaneDS)
	_ = roDB.Close()
	if err != nil {
		t.Fatalf("discover active project dataset_id in %s: %v", sourceDB, err)
	}

	memlaneSnap := loadReadOnlyActiveSnapshot(t, sourceDB, memlaneDS)
	atlasSnap, atlasKeyToID := seedAtlasSnapshotViaNativeEngine(t, atlasMeshSpecs())
	logCorpusStats := func(name string, snap isoEvalProjectSnapshot) {
		var sumTitle, sumContent, sumTerms int
		for _, m := range snap.Memories {
			sumTitle += len([]rune(m.Title))
			sumContent += len([]rune(m.Content))
			var terms []string
			_ = json.Unmarshal([]byte(m.SearchTermsJSON), &terms)
			sumTerms += len(terms)
		}
		n := max(len(snap.Memories), 1)
		t.Logf("Corpus stats [%s]: active_memories=%d, avg_title_runes=%.1f, avg_content_runes=%.1f, avg_search_terms=%.2f, entities=%d, edges=%d, chunks=%d",
			name, len(snap.Memories), float64(sumTitle)/float64(n), float64(sumContent)/float64(n), float64(sumTerms)/float64(n),
			len(snap.Entities), len(snap.Edges), len(snap.Chunks))
	}
	logCorpusStats("Project 1: memlane (live read-only)", memlaneSnap)
	logCorpusStats("Project 2: atlas-mesh (seeded)", atlasSnap)

	memOwner := make(map[string]string, len(memlaneSnap.Memories)+len(atlasSnap.Memories))
	memTitle := make(map[string]string, len(memlaneSnap.Memories)+len(atlasSnap.Memories))
	for _, m := range memlaneSnap.Memories {
		memOwner[m.ID] = "memlane"
		memTitle[m.ID] = m.Title
	}
	for _, m := range atlasSnap.Memories {
		memOwner[m.ID] = "atlas"
		memTitle[m.ID] = m.Title
	}

	// Build 3 controlled temporary v30 DBs:
	// 1. single-memlane: Project 1 alone (IDF coupling baseline)
	// 2. isolated-dual (Condition A): Project 1 (ds-memlane) + Project 2 (ds-atlas) in separate datasets
	// 3. global-merged (Condition B): Project 1 + Project 2 merged into one dataset (ds-global)
	_, singleEng := materializeEvalDB(t, map[string][]isoEvalProjectSnapshot{
		"ds-memlane": {memlaneSnap},
	})
	isoStore, isoEng := materializeEvalDB(t, map[string][]isoEvalProjectSnapshot{
		"ds-memlane": {memlaneSnap},
		"ds-atlas":   {atlasSnap},
	})
	globalStore, globalEng := materializeEvalDB(t, map[string][]isoEvalProjectSnapshot{
		"ds-global": {memlaneSnap, atlasSnap},
	})
	if inv := checkIsoPhysicalInvariants(t, isoStore.Reader()); inv != (isoPhysicalInvariants{}) {
		t.Fatalf("isolated eval DB invariant failure: %+v", inv)
	}
	if inv := checkIsoPhysicalInvariants(t, globalStore.Reader()); inv != (isoPhysicalInvariants{}) {
		t.Fatalf("global eval DB invariant failure: %+v", inv)
	}

	queries := isoEvalQueries()
	for i := range queries {
		for _, k := range queries[i].ExpectedAtlas {
			id, ok := atlasKeyToID[k]
			if !ok {
				t.Fatalf("unknown atlas key %q", k)
			}
			queries[i].ExpectedIDs = append(queries[i].ExpectedIDs, id)
		}
		for _, id := range queries[i].ExpectedIDs {
			if _, ok := memOwner[id]; !ok {
				t.Fatalf("query %s expected ID %s not present in loaded active corpus", queries[i].ID, id)
			}
		}
	}

	type searchModeSpec struct {
		Name   string
		Mode   engine.SearchMode
		Strict bool
	}
	modes := []searchModeSpec{
		{Name: "chunks (standard)", Mode: engine.SearchModeChunks, Strict: false},
		{Name: "chunks + StrictHookRelevance", Mode: engine.SearchModeChunks, Strict: true},
		{Name: "hybrid (MCP default)", Mode: engine.SearchModeHybrid, Strict: false},
	}

	type evalAgg struct {
		TotalQueries        int
		NonEmptyQueries     int
		TotalReturnedSlots  int
		WrongProjectSlots   int
		Top1RightProject    int
		Top1ExactAnswer     int
		Top5ExactAnswer     int
		SumMRR5             float64
	}
	runEval := func(eng *native.Engine, q isoEvalQuery, ds string, m searchModeSpec) []engine.SearchHit {
		res, err := eng.Search(ctx, engine.SearchRequest{
			Scopes: []engine.Scope{{DatasetID: ds}},
			Query:  q.Query,
			Mode:   m.Mode,
			Limit:  5,
			Filters: engine.SearchFilters{
				Kind:                "distilled",
				StrictHookRelevance: m.Strict,
			},
		})
		if err != nil {
			t.Fatalf("search %s (%s): %v", q.ID, m.Name, err)
		}
		return res.Hits
	}

	scoreHits := func(agg *evalAgg, q isoEvalQuery, hits []engine.SearchHit) (top1ProjectOK, top1Exact bool, mrr float64) {
		agg.TotalQueries++
		if len(hits) > 0 {
			agg.NonEmptyQueries++
			if memOwner[hits[0].DocumentID] == q.TargetProject {
				agg.Top1RightProject++
				top1ProjectOK = true
			}
			if slices.Contains(q.ExpectedIDs, hits[0].DocumentID) {
				agg.Top1ExactAnswer++
				top1Exact = true
			}
		}
		foundRank := 0
		for idx, h := range hits {
			agg.TotalReturnedSlots++
			if memOwner[h.DocumentID] != q.TargetProject {
				agg.WrongProjectSlots++
			}
			if foundRank == 0 && slices.Contains(q.ExpectedIDs, h.DocumentID) {
				foundRank = idx + 1
			}
		}
		if foundRank > 0 {
			agg.Top5ExactAnswer++
			mrr = 1.0 / float64(foundRank)
			agg.SumMRR5 += mrr
		}
		return top1ProjectOK, top1Exact, mrr
	}

	for _, m := range modes {
		var isoAll, globAll, isoMem, globMem, isoAtl, globAtl evalAgg
		var failures []string

		for _, q := range queries {
			targetDS := "ds-memlane"
			if q.TargetProject == "atlas" {
				targetDS = "ds-atlas"
			}
			isoHits := runEval(isoEng, q, targetDS, m)
			globHits := runEval(globalEng, q, "ds-global", m)

			isoTop1Proj, isoTop1Exact, _ := scoreHits(&isoAll, q, isoHits)
			globTop1Proj, globTop1Exact, _ := scoreHits(&globAll, q, globHits)
			if q.TargetProject == "memlane" {
				scoreHits(&isoMem, q, isoHits)
				scoreHits(&globMem, q, globHits)
			} else {
				scoreHits(&isoAtl, q, isoHits)
				scoreHits(&globAtl, q, globHits)
			}

			if isoTop1Proj && !globTop1Proj && len(isoHits) > 0 && len(globHits) > 0 {
				failures = append(failures, fmt.Sprintf(
					"  - %s [%s | target=%s] q=%q\n    * Isolated #1 (exact=%t): [%s] %q (score=%.4f)\n    * Global   #1 (exact=%t): [%s] %q (score=%.4f)",
					q.ID, q.Topic, q.TargetProject, q.Query,
					isoTop1Exact, memOwner[isoHits[0].DocumentID], memTitle[isoHits[0].DocumentID], isoHits[0].Score,
					globTop1Exact, memOwner[globHits[0].DocumentID], memTitle[globHits[0].DocumentID], globHits[0].Score,
				))
			}
		}

		pct := func(num, den int) float64 {
			if den == 0 {
				return 0
			}
			return 100.0 * float64(num) / float64(den)
		}
		fmtAgg := func(label string, a evalAgg) string {
			return fmt.Sprintf("%-22s | contam=%2d/%3d (%5.1f%%) | top1_proj=%2d/%2d (%5.1f%%) | top1_exact=%2d/%2d (%5.1f%%) | recall@5=%2d/%2d (%5.1f%%) | MRR@5=%.4f",
				label,
				a.WrongProjectSlots, a.TotalReturnedSlots, pct(a.WrongProjectSlots, a.TotalReturnedSlots),
				a.Top1RightProject, a.TotalQueries, pct(a.Top1RightProject, a.TotalQueries),
				a.Top1ExactAnswer, a.TotalQueries, pct(a.Top1ExactAnswer, a.TotalQueries),
				a.Top5ExactAnswer, a.TotalQueries, pct(a.Top5ExactAnswer, a.TotalQueries),
				a.SumMRR5/float64(a.TotalQueries))
		}
		t.Logf("\n=== MODE: %s ===", m.Name)
		t.Log(fmtAgg("Isolated (All 24)", isoAll))
		t.Log(fmtAgg("Global   (All 24)", globAll))
		t.Log(fmtAgg("Isolated (memlane 12)", isoMem))
		t.Log(fmtAgg("Global   (memlane 12)", globMem))
		t.Log(fmtAgg("Isolated (atlas   12)", isoAtl))
		t.Log(fmtAgg("Global   (atlas   12)", globAtl))
		t.Logf("Global #1 wrong-project hijacks (where Isolated #1 was right): %d", len(failures))
		for _, f := range failures {
			t.Log(f)
		}

		// --- BM25 IDF Coupling Check: isolated-dual(ds-memlane) vs single-memlane(ds-memlane) ---
		top1Same, orderSame, setSame := 0, 0, 0
		var maxScoreDelta, sumScoreDelta float64
		var scorePairs int
		var couplingDiffs []string

		for _, q := range queries {
			if q.TargetProject != "memlane" {
				continue
			}
			singleHits := runEval(singleEng, q, "ds-memlane", m)
			dualHits := runEval(isoEng, q, "ds-memlane", m)

			singleIDs := make([]string, len(singleHits))
			dualIDs := make([]string, len(dualHits))
			singleScore := map[string]float64{}
			for i, h := range singleHits {
				singleIDs[i] = h.DocumentID
				singleScore[h.DocumentID] = h.Score
			}
			for i, h := range dualHits {
				dualIDs[i] = h.DocumentID
				if s0, ok := singleScore[h.DocumentID]; ok {
					d := math.Abs(h.Score - s0)
					sumScoreDelta += d
					scorePairs++
					if d > maxScoreDelta {
						maxScoreDelta = d
					}
				}
			}
			if (len(singleIDs) == 0 && len(dualIDs) == 0) || (len(singleIDs) > 0 && len(dualIDs) > 0 && singleIDs[0] == dualIDs[0]) {
				top1Same++
			}
			if slices.Equal(singleIDs, dualIDs) {
				orderSame++
				setSame++
			} else {
				sSorted := slices.Clone(singleIDs)
				dSorted := slices.Clone(dualIDs)
				slices.Sort(sSorted)
				slices.Sort(dSorted)
				if slices.Equal(sSorted, dSorted) {
					setSame++
				}
				couplingDiffs = append(couplingDiffs, fmt.Sprintf("  - %s (%s): single=%v vs dual=%v", q.ID, q.Topic, singleIDs, dualIDs))
			}
		}
		meanDelta := 0.0
		if scorePairs > 0 {
			meanDelta = sumScoreDelta / float64(scorePairs)
		}
		t.Logf("BM25 IDF Coupling (12 memlane queries, shared search_fts dual vs single-DB): top1_identical=%d/12, top5_order_identical=%d/12, top5_set_identical=%d/12, mean_abs_score_delta=%.5f, max_abs_score_delta=%.5f",
			top1Same, orderSame, setSame, meanDelta, maxScoreDelta)
		for _, d := range couplingDiffs {
			t.Log(d)
		}
	}
}
