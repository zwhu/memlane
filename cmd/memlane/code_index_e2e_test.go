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

func newCodeIndexGateway(t *testing.T, agent, agentToken string) (*domain.Store, *native.Engine, http.Handler) {
	t.Helper()
	root := t.TempDir()
	store, err := domain.OpenStore(filepath.Join(root, "memlane.sqlite3"))
	require(t, err)
	t.Cleanup(func() { require(t, store.Close()) })
	eng, err := native.Open(t.Context(), native.Config{DBPath: filepath.Join(root, "memory.sqlite3")})
	require(t, err)
	t.Cleanup(func() { require(t, eng.Close()) })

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
	return store, eng, server.Handler()
}

func codeIndexGatewayRequest(t *testing.T, handler http.Handler, method, path, body, token string, want int, out any) {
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

func TestNativeCodeIndexGatewayEndToEnd(t *testing.T) {
	ctx := t.Context()
	const agent, agentToken = "code-e2e", "native-code-index-e2e-agent-key"
	store, eng, handler := newCodeIndexGateway(t, agent, agentToken)
	call := func(method, path, body, token string, want int, out any) {
		t.Helper()
		codeIndexGatewayRequest(t, handler, method, path, body, token, want, out)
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
	recall := func(mode, kind string, datasets ...string) recallResult {
		t.Helper()
		body, err := json.Marshal(map[string]any{
			"project_id": project.ID, "query": "SharedProtocol", "mode": mode, "kind": kind, "channel": "explicit", "dataset_ids": datasets,
		})
		require(t, err)
		var out recallResult
		call("POST", "/recall", string(body), agentToken, http.StatusOK, &out)
		return out
	}
	code := recall("code", "")
	if code.DegradedToChunks == nil || *code.DegradedToChunks || len(code.Hits) != 1 || code.Hits[0].DatasetID != codeDS ||
		code.Hits[0].Metadata["kind"] != "code" || !strings.Contains(code.Hits[0].Snippet, "SharedProtocol") ||
		!strings.Contains(code.Context, "func SharedProtocol()") || strings.Contains(code.Context, "## Project Transcripts") ||
		code.GraphContext == nil || len(code.GraphContext.CodeFacts) != 1 || code.GraphContext.CodeFacts[0].Name != "SharedProtocol" {
		t.Fatalf("code recall = %+v", code)
	}
	for _, datasets := range [][]string{nil, {project.DatasetID, codeDS}} {
		hybrid := recall("hybrid", "", datasets...)
		if len(hybrid.Hits) != 1 || hybrid.Hits[0].DocumentID != memory.DocumentID {
			t.Fatalf("hybrid recall for %v = %+v", datasets, hybrid)
		}
	}
	explicitCode := recall("code", "", codeDS)
	if len(explicitCode.Hits) != 1 || explicitCode.Hits[0].DatasetID != codeDS || explicitCode.Hits[0].Metadata["kind"] != "code" {
		t.Fatalf("code mode with explicit dataset = %+v", explicitCode)
	}
	for _, kind := range []string{"", "code"} {
		if hybrid := recall("hybrid", kind, codeDS); len(hybrid.Hits) != 0 {
			t.Fatalf("hybrid mode with explicit dataset and kind %q = %+v", kind, hybrid)
		}
	}
}

func TestNativeCodeIndexGatewayChildProjectACL(t *testing.T) {
	for _, tc := range []struct {
		name        string
		preexisting bool
		addAlias    bool
		moveChild   bool
		rebind      string
	}{
		{name: "excluded on first index"},
		{name: "revoked after child registration", preexisting: true},
		{name: "revoked after child alias addition", preexisting: true, addAlias: true},
		{name: "revoked while child directory is missing", preexisting: true, moveChild: true},
		{name: "revoked when patch rebinds the parent dataset", preexisting: true, rebind: "patch"},
		{name: "revoked when provisioning rebinds the parent dataset", preexisting: true, rebind: "provision"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			const agent, agentToken = "parent-reader", "parent-code-index-reader-key"
			store, _, handler := newCodeIndexGateway(t, agent, agentToken)
			repo := t.TempDir()
			child := filepath.Join(repo, "nested")
			require(t, os.Mkdir(child, 0700))
			require(t, os.WriteFile(filepath.Join(repo, "parent.go"), []byte("func ParentSundial() {}"), 0600))
			require(t, os.WriteFile(filepath.Join(child, "secret.go"), []byte("func ChildCompass() {}"), 0600))
			register := func(id, alias string) {
				t.Helper()
				body, err := json.Marshal(map[string]any{"id": id, "name": id, "aliases": []string{alias}, "code_enabled": true})
				require(t, err)
				nativeHandlerRequest(t, handler, "POST", "/api/projects", string(body), http.StatusCreated)
			}
			register("parent", repo)
			require(t, store.ConnectAgent(ctx, domain.Agent{ID: agent, Name: agent, Kind: "codex", DefaultAccess: domain.AccessNone}))
			access := domain.AccessRead
			require(t, store.SetACLOverride(ctx, domain.ACLOverride{TargetKind: "project", TargetID: "parent", AgentID: agent, Access: &access}))
			dataset := nativeHandlerRequest(t, handler, "POST", "/api/projects/parent/code-dataset", "{}", http.StatusOK)
			codeDS, ok := dataset["id"].(string)
			if !ok || codeDS == "" {
				t.Fatal(dataset)
			}
			index := func(count int) {
				t.Helper()
				var out engine.CodeIndexResult
				codeIndexGatewayRequest(t, handler, "POST", "/api/projects/parent/code-index", "{}", nativeTestManagement, http.StatusOK, &out)
				if out.Status != "completed" || out.ItemsProcessed != count || out.DatasetID != codeDS {
					t.Fatalf("index = %+v, want %d processed", out, count)
				}
			}
			recall := func(symbol string) []engine.SearchHit {
				t.Helper()
				body, err := json.Marshal(map[string]any{
					"project_id": "parent", "query": symbol, "mode": "code", "channel": "explicit", "dataset_ids": []string{codeDS},
				})
				require(t, err)
				var out engine.SearchResult
				codeIndexGatewayRequest(t, handler, "POST", "/recall", string(body), agentToken, http.StatusOK, &out)
				return out.Hits
			}
			if tc.preexisting {
				index(2)
				if hits := recall("ChildCompass"); len(hits) != 1 || hits[0].DatasetID != codeDS {
					t.Fatalf("child symbol before registration = %+v", hits)
				}
			}
			moved := filepath.Join(t.TempDir(), "moved")
			if tc.moveChild {
				require(t, os.Rename(child, moved))
			}
			if tc.rebind != "" {
				nativeHandlerRequest(t, handler, "PATCH", "/api/projects/parent", `{"code_dataset_id":""}`, http.StatusOK)
			}
			if tc.addAlias {
				register("child", t.TempDir())
				body, err := json.Marshal(map[string]string{"path": child})
				require(t, err)
				nativeHandlerRequest(t, handler, "POST", "/api/projects/child/aliases", string(body), http.StatusOK)
			} else {
				register("child", child)
			}
			switch tc.rebind {
			case "patch":
				nativeHandlerRequest(t, handler, "PATCH", "/api/projects/parent", `{"code_dataset_id":"`+codeDS+`"}`, http.StatusOK)
			case "provision":
				rebound := nativeHandlerRequest(t, handler, "POST", "/api/projects/parent/code-dataset", "{}", http.StatusOK)
				if rebound["id"] != codeDS {
					t.Fatalf("expected provisioning to rebind the original dataset %s, got %v", codeDS, rebound)
				}
			}
			var denied map[string]any
			codeIndexGatewayRequest(t, handler, "POST", "/recall",
				`{"project_id":"child","query":"ChildCompass","mode":"code","channel":"explicit"}`, agentToken, http.StatusForbidden, &denied)
			assertParentScope := func() {
				t.Helper()
				if hits := recall("ChildCompass"); len(hits) != 0 {
					t.Fatalf("child symbol in parent code dataset = %+v", hits)
				}
				if hits := recall("ParentSundial"); len(hits) != 1 || hits[0].DatasetID != codeDS {
					t.Fatalf("parent symbol = %+v", hits)
				}
			}
			if tc.preexisting {
				assertParentScope()
			}
			index(1)
			if tc.moveChild {
				require(t, os.Rename(moved, child))
				assertParentScope()
				index(1)
			}
			assertParentScope()
		})
	}
}

func TestNativeCodeIndexGatewayPreboundDataset(t *testing.T) {
	for _, codeDS := range []string{"aabbccdd-aaaa-4bbb-8ccc-ddeeff001122", "custom-code-ds-1"} {
		t.Run(codeDS, func(t *testing.T) { testNativeCodeIndexGatewayPreboundDataset(t, codeDS) })
	}
}

func testNativeCodeIndexGatewayPreboundDataset(t *testing.T, codeDS string) {
	t.Helper()
	_, _, handler := newCodeIndexGateway(t, "prebound-reader", "prebound-code-index-reader-key")
	repo := t.TempDir()
	require(t, os.WriteFile(filepath.Join(repo, "main.go"), []byte("func PreboundEntry() {}"), 0600))
	body, err := json.Marshal(map[string]any{"id": "prebound", "name": "Prebound", "aliases": []string{repo}})
	require(t, err)
	nativeHandlerRequest(t, handler, "POST", "/api/projects", string(body), http.StatusCreated)
	const projectRoute = "/api/projects/prebound"
	project := nativeHandlerRequest(t, handler, "PATCH", projectRoute, `{"code_dataset_id":"`+codeDS+`","code_enabled":true}`, http.StatusOK)
	if project["code_dataset_id"] != codeDS || project["code_enabled"] != true {
		t.Fatal(project)
	}
	missing := nativeHandlerRequest(t, handler, "GET", projectRoute+"/code-activity", "", http.StatusNotFound)
	if missing["error"] != "code_dataset_not_found" {
		t.Fatal(missing)
	}
	dataset := nativeHandlerRequest(t, handler, "POST", projectRoute+"/code-dataset", "{}", http.StatusOK)
	if dataset["id"] != codeDS || dataset["name"] != "prebound-code" {
		t.Fatal(dataset)
	}
	var activity engine.CodeActivitySnapshot
	codeIndexGatewayRequest(t, handler, "GET", projectRoute+"/code-activity", "", nativeTestManagement, http.StatusOK, &activity)
	if activity.CodeDatasetID != codeDS {
		t.Fatal(activity)
	}
	var indexed engine.CodeIndexResult
	codeIndexGatewayRequest(t, handler, "POST", projectRoute+"/code-index", "{}", nativeTestManagement, http.StatusOK, &indexed)
	if indexed.Status != "completed" || indexed.DatasetID != codeDS || indexed.ItemsProcessed != 1 || indexed.PipelineRunID == "" {
		t.Fatal(indexed)
	}
}
