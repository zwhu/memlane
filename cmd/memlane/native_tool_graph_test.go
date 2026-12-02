package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/engine/native"
	"github.com/zwhu/memlane/core/gateway"
	"github.com/zwhu/memlane/kit/agents"
)

const (
	toolGraphTestAgent   = "tool-graph-agent"
	toolGraphTestToken   = "native-tool-graph-agent-token"
	toolGraphTestProject = "tool-graph-project"
	toolGraphTestDataset = "tool-graph-dataset"
)

type nativeToolGraphCompleter struct{}

func (nativeToolGraphCompleter) Probe(context.Context, engine.ProbeRequest) (engine.ProbeResult, error) {
	return engine.ProbeResult{Status: "passed"}, nil
}

func (nativeToolGraphCompleter) Complete(_ context.Context, req native.CompletionRequest) (native.CompletionResponse, error) {
	if req.SchemaName == "ConflictReview" {
		return native.CompletionResponse{Content: `{"reviewed_entity_ids":[],"supersessions":[]}`, ModelDigest: req.ExpectedModelDigest}, nil
	}
	if req.SchemaName != "GraphExtraction" || !strings.Contains(req.Messages[1].Content, "storage.go") {
		return native.CompletionResponse{}, fmt.Errorf("unexpected ToolGraph model input: %s", req.SchemaName)
	}
	return (nativeFileTestCompleter{}).Complete(context.Background(), req)
}

func newNativeToolGraphServer(t *testing.T) (*gateway.Server, *domain.Store, *native.Engine) {
	t.Helper()
	ctx := t.Context()
	dir := t.TempDir()
	store, err := domain.OpenStore(filepath.Join(dir, "memlane.sqlite3"))
	require(t, err)
	t.Cleanup(func() { require(t, store.Close()) })
	eng, err := native.Open(ctx, native.Config{DBPath: filepath.Join(dir, "memory.sqlite3"), Completer: nativeToolGraphCompleter{}})
	require(t, err)
	t.Cleanup(func() { require(t, eng.Close()) })
	require(t, store.UpsertProject(ctx, domain.Project{ID: toolGraphTestProject, Name: "Tool Graph", DatasetID: toolGraphTestDataset}))
	require(t, store.ConnectAgent(ctx, domain.Agent{ID: toolGraphTestAgent, Name: "Tool Graph Agent", Kind: "pi"}))
	maintain := domain.AccessMaintain
	require(t, store.SetACLOverride(ctx, domain.ACLOverride{TargetKind: "project", TargetID: toolGraphTestProject, AgentID: toolGraphTestAgent, Access: &maintain}))
	profile, err := store.SaveGenerationProfile(ctx, domain.GenerationProfile{
		ProfileID: "tool-graph-model", Revision: 1, Mode: "agent_bridge", BridgeKind: agents.HostTraeX, Model: "tool-graph-test",
	}, "")
	require(t, err)
	require(t, store.SetActiveGeneration(ctx, profile.ProfileID, profile.Revision))
	server, err := gateway.NewServer(gateway.Config{Store: store, Engine: eng, Models: eng, Projector: eng,
		ManagementToken: nativeTestManagement, AgentTokens: map[string]string{toolGraphTestAgent: toolGraphTestToken}})
	require(t, err)
	t.Cleanup(func() { require(t, server.Shutdown(context.Background())) })
	require(t, server.ApplyActiveGeneration(ctx))
	nativeHandlerRequest(t, server.Handler(), "PUT", "/api/tool-graph/settings", `{"enabled":true}`, 200)
	return server, store, eng
}

func postNativeToolGraphTrace(t *testing.T, h http.Handler, session, message, extractMode string) string {
	t.Helper()
	body := fmt.Sprintf(`{"project_id":%q,"mode":"manual","kind":"capture_trace","session_id":%q,"message_id":%q,"extract_mode":%q,
 "content":{"origin_function":"Read","method_params":{"path":"storage.go"}}}`, toolGraphTestProject, session, message, extractMode)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/ingest", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+toolGraphTestToken)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("ingest = %d %s", rec.Code, rec.Body)
	}
	var accepted struct {
		CaptureKey string `json:"capture_key"`
	}
	require(t, json.Unmarshal(rec.Body.Bytes(), &accepted))
	if accepted.CaptureKey == "" {
		t.Fatalf("ingest missing capture key: %s", rec.Body)
	}
	return accepted.CaptureKey
}

func TestNativeToolGraphReviewedGatewayJob(t *testing.T) {
	server, _, eng := newNativeToolGraphServer(t)
	ctx := t.Context()
	h := server.Handler()
	const traces = 3
	for i := range traces {
		postNativeToolGraphTrace(t, h, "reviewed-session", fmt.Sprintf("trace-%d", i), "")
		worked, err := server.Inbox().ProcessOnce(ctx)
		require(t, err)
		if !worked {
			t.Fatalf("trace %d was not ingested", i)
		}
	}

	path := "/api/projects/" + toolGraphTestProject + "/tool-graph"
	preview := nativeHandlerRequest(t, h, "GET", path+"/preview", "", 200)
	token, _ := preview["review_token"].(string)
	if preview["supported"] != true || preview["session_count"] != float64(1) ||
		preview["tool_steps"] != float64(traces) || token == "" {
		t.Fatalf("preview = %v", preview)
	}
	const opID = "reviewed-tool-graph"
	nativeHandlerRequest(t, h, "POST", path, fmt.Sprintf(`{"operation_id":%q,"review_token":%q}`, opID, token), 200)
	deadline := time.Now().Add(5 * time.Second)
	for {
		job := nativeHandlerRequest(t, h, "GET", path+"/"+opID, "", 200)
		if job["status"] == "completed" {
			break
		}
		if job["status"] != "running" && job["status"] != "queued" || time.Now().After(deadline) {
			t.Fatalf("tool graph job did not complete: %v", job)
		}
		time.Sleep(10 * time.Millisecond)
	}
	after := nativeHandlerRequest(t, h, "GET", path+"/preview", "", 200)
	if after["session_count"] != float64(0) || after["tool_steps"] != float64(0) {
		t.Fatalf("completed preview = %v", after)
	}
	graph, err := eng.Graph(ctx, engine.GraphRequest{Scope: engine.Scope{DatasetID: toolGraphTestDataset}})
	require(t, err)
	if !slices.ContainsFunc(graph.Nodes, func(n engine.GraphNode) bool { return n.Label == "SQLite" }) ||
		!slices.ContainsFunc(graph.Nodes, func(n engine.GraphNode) bool { return n.Label == "Store" }) ||
		!slices.ContainsFunc(graph.Edges, func(e engine.GraphEdge) bool { return e.Relationship == "uses" }) {
		t.Fatalf("gateway job graph = %+v", graph)
	}
}

func TestNativeToolGraphHistoricalInbox(t *testing.T) {
	server, store, eng := newNativeToolGraphServer(t)
	ctx := t.Context()
	const session = "historical-session"
	key := postNativeToolGraphTrace(t, server.Handler(), session, "queued-tool-graph", "tool_graph")
	// Today's ingress normalizes this mode to ordinary capture. Restore the
	// historical mode and phase on the accepted row before the worker claims it.
	changed, err := store.DB().ExecContext(ctx, `UPDATE conversation SET payload_json=json_set(payload_json,'$.extract_mode','tool_graph'),
 extract_work_phase='awaiting_capture'
 WHERE record_kind='message' AND capture_key=? AND status='pending'`, key)
	require(t, err)
	count, err := changed.RowsAffected()
	require(t, err)
	if count != 1 {
		t.Fatalf("historical queue setup updated %d rows", count)
	}

	worked, err := server.Inbox().ProcessOnce(ctx)
	require(t, err)
	receipt, err := store.GetCaptureReceipt(ctx, key)
	require(t, err)
	var status, phase, lastError string
	require(t, store.DB().QueryRowContext(ctx, `SELECT status,extract_work_phase,last_error FROM conversation
 WHERE record_kind='message' AND capture_key=?`, key).Scan(&status, &phase, &lastError))
	if !worked || status != "succeeded" || phase != "succeeded" || receipt.EntryID == "" {
		t.Fatalf("historical queue: worked=%v status=%s phase=%s error=%q receipt=%+v", worked, status, phase, lastError, receipt)
	}
	scope := engine.Scope{DatasetID: toolGraphTestDataset}
	preview, err := eng.PreviewToolGraph(ctx, engine.ToolGraphPreviewRequest{Scope: scope, SessionIDs: []string{session},
		ExpectedEntryIDs: []string{receipt.EntryID}, RequireSources: true})
	require(t, err)
	if !preview.OK || !preview.EntryCoverage[receipt.EntryID] || len(preview.Sessions) != 1 ||
		preview.Sessions[0].Persisted != 1 || preview.Sessions[0].Pending != 0 {
		t.Fatalf("historical trace watermark = %+v", preview)
	}
}
