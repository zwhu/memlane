package main

import (
	"context"
	"encoding/json"
	"errors"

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

type nativeToolGraphCompleter struct {
	emptyGraph bool
}

func (nativeToolGraphCompleter) Probe(context.Context, engine.ProbeRequest) (engine.ProbeResult, error) {
	return engine.ProbeResult{Status: "passed"}, nil
}

func (c nativeToolGraphCompleter) Complete(_ context.Context, req native.CompletionRequest) (native.CompletionResponse, error) {
	if req.SchemaName == "ConflictReview" {
		return native.CompletionResponse{Content: `{"reviewed_entity_ids":[],"supersessions":[]}`, ModelDigest: req.ExpectedModelDigest}, nil
	}
	if req.SchemaName != "GraphExtraction" || !strings.Contains(req.Messages[1].Content, "storage.go") {
		return native.CompletionResponse{}, fmt.Errorf("unexpected ToolGraph model input: %s", req.SchemaName)
	}
	if c.emptyGraph {
		return native.CompletionResponse{Content: `{"entities":[],"edges":[]}`, ModelDigest: req.ExpectedModelDigest}, nil
	}
	return (nativeGraphTestCompleter{}).Complete(context.Background(), req)
}

func newNativeToolGraphServer(t *testing.T, completer nativeToolGraphCompleter) (*gateway.Server, *domain.Store, *native.Engine) {
	t.Helper()
	ctx := t.Context()
	dir := t.TempDir()
	store, err := domain.OpenStore(filepath.Join(dir, "memlane.sqlite3"))
	require(t, err)
	t.Cleanup(func() { require(t, store.Close()) })
	eng, err := native.OpenWithHandles(ctx, native.Config{Completer: completer}, store.SQLiteHandles())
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
	server, err := gateway.NewServer(gateway.Config{Store: store, Engine: eng, Models: eng,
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
	server, _, eng := newNativeToolGraphServer(t, nativeToolGraphCompleter{})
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

	runNativeReviewedToolGraphJob(t, h, "reviewed-tool-graph", traces)
	after := nativeHandlerRequest(t, h, "GET", "/api/projects/"+toolGraphTestProject+"/tool-graph/preview", "", 200)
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

func runNativeReviewedToolGraphJob(t *testing.T, handler http.Handler, opID string, traces int) {
	t.Helper()
	path := "/api/projects/" + toolGraphTestProject + "/tool-graph"
	preview := nativeHandlerRequest(t, handler, "GET", path+"/preview", "", 200)
	token, _ := preview["review_token"].(string)
	if preview["supported"] != true || preview["session_count"] != float64(1) ||
		preview["tool_steps"] != float64(traces) || token == "" {
		t.Fatalf("preview = %v", preview)
	}
	nativeHandlerRequest(t, handler, "POST", path, fmt.Sprintf(`{"operation_id":%q,"review_token":%q}`, opID, token), 200)
	deadline := time.Now().Add(5 * time.Second)
	for {
		job := nativeHandlerRequest(t, handler, "GET", path+"/"+opID, "", 200)
		if job["status"] == "completed" {
			return
		}
		if job["status"] != "running" && job["status"] != "queued" || time.Now().After(deadline) {
			t.Fatalf("tool graph job did not complete: %v", job)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestNativeToolGraphHistoricalInbox(t *testing.T) {
	server, store, eng := newNativeToolGraphServer(t, nativeToolGraphCompleter{})
	ctx := t.Context()
	const session = "historical-session"
	key := postNativeToolGraphTrace(t, server.Handler(), session, "queued-tool-graph", "tool_graph")
	// Today's ingress normalizes this mode to ordinary capture. Restore the
	// historical mode and phase on the accepted row before the worker claims it.
	changed, err := store.DB().ExecContext(ctx, `UPDATE messages SET payload_json=json_set(payload_json,'$.extract_mode','tool_graph'),
 meta_json=json_set(meta_json,'$.extract_mode','tool_graph'),extract_phase='awaiting_capture'
 WHERE capture_key=? AND capture_phase='pending'`, key)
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
	require(t, store.DB().QueryRowContext(ctx, `SELECT CASE WHEN capture_phase='saved' THEN 'succeeded' ELSE capture_phase END,
 extract_phase,coalesce(json_extract(meta_json,'$.extract_error'),'') FROM messages WHERE capture_key=?`, key).Scan(&status, &phase, &lastError))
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

func TestNativeToolGraphRestartLegacyEmptyGraphReceipt(t *testing.T) {
	server, store, eng := newNativeToolGraphServer(t, nativeToolGraphCompleter{emptyGraph: true})
	ctx := t.Context()
	const session, opID = "empty-session", "legacy-empty-tool-graph"
	key := postNativeToolGraphTrace(t, server.Handler(), session, "trace", "")
	worked, err := server.Inbox().ProcessOnce(ctx)
	require(t, err)
	if !worked {
		t.Fatal("trace was not ingested")
	}
	receipt, err := store.GetCaptureReceipt(ctx, key)
	require(t, err)
	runNativeReviewedToolGraphJob(t, server.Handler(), opID, 1)
	require(t, server.Shutdown(ctx))

	// Simulate a restart while a job is still marked running after traces committed.
	job, err := store.GetToolGraphJob(ctx, "control", opID)
	require(t, err)
	job.Status, job.EndedAt = "running", ""
	require(t, store.UpsertToolGraphJob(ctx, job))
	restarted, err := gateway.NewServer(gateway.Config{Store: store, Engine: eng, ManagementToken: nativeTestManagement})
	require(t, err)
	t.Cleanup(func() { require(t, restarted.Shutdown(context.Background())) })

	// Preview reconciles result_unknown jobs whose reviewed trace prefix is already covered.
	nativeHandlerRequest(t, restarted.Handler(), "GET", "/api/projects/"+toolGraphTestProject+"/tool-graph/preview", "", 200)
	after, err := store.GetToolGraphJob(ctx, "control", opID)
	require(t, err)
	if after.Status != "completed" {
		t.Fatalf("empty graph recovery: job=%s", after.Status)
	}
	preview, err := eng.PreviewToolGraph(ctx, engine.ToolGraphPreviewRequest{Scope: engine.Scope{DatasetID: toolGraphTestDataset},
		SessionIDs: []string{session}, ExpectedEntryIDs: []string{receipt.EntryID}, RequireSources: true})
	require(t, err)
	if !preview.OK || !preview.EntryCoverage[receipt.EntryID] || preview.ToolSteps != 0 {
		t.Fatalf("recovered trace watermark = %+v", preview)
	}
}

type nativeGraphTestCompleter struct{}

func (nativeGraphTestCompleter) Complete(_ context.Context, req native.CompletionRequest) (native.CompletionResponse, error) {
	if req.SchemaName != "GraphExtraction" {
		return native.CompletionResponse{}, fmt.Errorf("unexpected completion schema: %s", req.SchemaName)
	}
	return native.CompletionResponse{
		Content:     `{"entities":[{"name":"Store","entity_type":"component","summary":"","aliases":[]},{"name":"SQLite","entity_type":"technology","summary":"","aliases":[]}],"edges":[{"src_name":"Store","src_type":"component","dst_name":"SQLite","dst_type":"technology","rel":"uses","fact_text":"Store uses SQLite."}]}`,
		ModelDigest: req.ExpectedModelDigest,
	}, nil
}

func (nativeGraphTestCompleter) Probe(context.Context, engine.ProbeRequest) (engine.ProbeResult, error) {
	return engine.ProbeResult{}, errors.New("unexpected probe")
}
