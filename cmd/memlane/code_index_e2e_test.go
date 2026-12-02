package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/engine/native"
	"github.com/zwhu/memlane/core/gateway"
)

func TestNativeCodeIndexGatewayEndToEnd(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	store, err := domain.OpenStore(filepath.Join(root, "memlane.sqlite3"))
	require(t, err)
	t.Cleanup(func() { require(t, store.Close()) })
	eng, err := native.Open(ctx, native.Config{DBPath: filepath.Join(root, "memory.sqlite3")})
	require(t, err)
	t.Cleanup(func() { require(t, eng.Close()) })

	const agent, agentToken = "code-e2e", "native-code-index-e2e-agent-key"
	server, err := gateway.NewServer(gateway.Config{
		Store: store, Engine: eng, ManagementToken: nativeTestManagement,
		AgentTokens: map[string]string{agent: agentToken},
	})
	require(t, err)
	t.Cleanup(func() {
		stop, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require(t, server.Shutdown(stop))
	})
	handler := server.Handler()
	call := func(method, path, body, token string, want int, out any) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s %s = %d %s, want %d", method, path, rec.Code, rec.Body, want)
		}
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			t.Fatalf("%s %s: %v (%s)", method, path, err, rec.Body)
		}
	}

	repo := t.TempDir()
	require(t, os.WriteFile(filepath.Join(repo, "response.go"), []byte("package response\n// Session ID: protocol correlation field.\nfunc SharedProtocol() {}"), 0600))
	project := domain.Project{ID: "p", Name: "Project", DatasetID: "memory", Aliases: []string{repo}}
	require(t, store.UpsertProject(ctx, project))
	require(t, store.ConnectAgent(ctx, domain.Agent{ID: agent, Name: agent, Kind: "codex"}))
	access := domain.AccessRead
	require(t, store.SetACLOverride(ctx, domain.ACLOverride{TargetKind: "project", TargetID: project.ID, AgentID: agent, Access: &access}))
	memory, err := eng.Ingest(ctx, engine.IngestRequest{
		Scope: engine.Scope{DatasetID: project.DatasetID}, Kind: engine.IngestKindDocument, Content: "SharedProtocol is a project migration decision.",
	})
	require(t, err)
	if !memory.OK || memory.DocumentID == "" {
		t.Fatal(memory)
	}

	caps := asObject(t, nativeHandlerRequest(t, handler, "GET", "/api/capabilities", "", 200)["capabilities"])
	modes, ok := caps["search_modes"].([]any)
	if caps["code_search"] != true || !ok || !slices.Contains(modes, any("code")) {
		t.Fatal(caps)
	}
	const activityRoute = "/api/projects/p/code-activity"
	const datasetRoute = "/api/projects/p/code-dataset"
	const indexRoute = "/api/projects/p/code-index"
	unconfigured := nativeHandlerRequest(t, handler, "GET", activityRoute, "", http.StatusConflict)
	if unconfigured["error"] != "code_dataset_not_configured" {
		t.Fatal(unconfigured)
	}
	dataset := nativeHandlerRequest(t, handler, "POST", datasetRoute, "{}", http.StatusOK)
	codeDS, ok := dataset["id"].(string)
	if !ok || codeDS == "" || dataset["name"] != "p-code" {
		t.Fatal(dataset)
	}
	again := nativeHandlerRequest(t, handler, "POST", datasetRoute, "{}", http.StatusOK)
	if again["id"] != codeDS {
		t.Fatal(again)
	}
	var activity engine.CodeActivitySnapshot
	call("GET", activityRoute, "", nativeTestManagement, http.StatusOK, &activity)
	if activity.CodeDatasetID != codeDS || activity.Active || activity.Status != "" || activity.DatasetCreatedAt == "" {
		t.Fatal(activity)
	}
	disabled := nativeHandlerRequest(t, handler, "POST", indexRoute, "{}", http.StatusConflict)
	if disabled["error"] != "code_indexing_disabled" {
		t.Fatal(disabled)
	}

	project, err = store.GetProject(ctx, project.ID)
	require(t, err)
	project.CodeEnabled = true
	require(t, store.UpsertProject(ctx, project))
	var indexed engine.CodeIndexResult
	call("POST", indexRoute, "{}", nativeTestManagement, http.StatusOK, &indexed)
	if indexed.DatasetID != codeDS || indexed.Status != "completed" || indexed.ItemsProcessed < 1 || indexed.PipelineRunID == "" {
		t.Fatal(indexed)
	}
	call("GET", activityRoute, "", nativeTestManagement, http.StatusOK, &activity)
	if activity.Active || activity.Status != "completed" || activity.RunID != indexed.PipelineRunID {
		t.Fatal(activity)
	}
	for _, timestamp := range []string{activity.DatasetCreatedAt, activity.LatestCreatedAt, activity.LatestStartedAt, activity.LatestEndedAt} {
		_, err := time.Parse(time.RFC3339Nano, timestamp)
		require(t, err)
	}
	var runs []engine.PipelineRun
	call("GET", "/api/activity/pipeline-runs?dataset_id="+codeDS, "", nativeTestManagement, http.StatusOK, &runs)
	if len(runs) != 1 || runs[0].Kind != "code_index" || runs[0].PipelineRunID != indexed.PipelineRunID {
		t.Fatal(runs)
	}

	type recallResult struct {
		Hits             []engine.SearchHit         `json:"hits"`
		GraphContext     *engine.GraphSearchContext `json:"graph_context"`
		DegradedToChunks *bool                      `json:"degraded_to_chunks"`
		Context          string                     `json:"context"`
	}
	recall := func(mode string, datasets ...string) recallResult {
		t.Helper()
		body, err := json.Marshal(map[string]any{"project_id": project.ID, "query": "SharedProtocol", "mode": mode, "channel": "explicit", "dataset_ids": datasets})
		require(t, err)
		var out recallResult
		call("POST", "/recall", string(body), agentToken, http.StatusOK, &out)
		return out
	}
	code := recall("code")
	if code.DegradedToChunks == nil || *code.DegradedToChunks || len(code.Hits) != 1 || code.Hits[0].DatasetID != codeDS ||
		code.Hits[0].Metadata["kind"] != "code" || !strings.Contains(code.Hits[0].Snippet, "SharedProtocol") ||
		!strings.Contains(code.Context, "func SharedProtocol()") || strings.Contains(code.Context, "## Project Transcripts") ||
		code.GraphContext == nil || len(code.GraphContext.CodeFacts) != 1 || code.GraphContext.CodeFacts[0].Name != "SharedProtocol" {
		t.Fatalf("code recall = %+v", code)
	}
	for _, datasets := range [][]string{nil, {project.DatasetID, codeDS}} {
		hybrid := recall("hybrid", datasets...)
		if len(hybrid.Hits) != 1 || hybrid.Hits[0].DocumentID != memory.DocumentID {
			t.Fatalf("hybrid recall for %v = %+v", datasets, hybrid)
		}
	}
	explicit := recall("hybrid", codeDS)
	if len(explicit.Hits) != 1 || explicit.Hits[0].DatasetID != codeDS || explicit.Hits[0].Metadata["kind"] != "code" {
		t.Fatalf("explicit code dataset recall = %+v", explicit)
	}
}
