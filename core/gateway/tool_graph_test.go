package gateway

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
)

type toolGraphTestEngine struct {
	fakeEngine
	mu          sync.Mutex
	previewRes  engine.ToolGraphPreviewResult
	previewErr  error
	previewReqs []engine.ToolGraphPreviewRequest
	extractGate chan struct{}
	extractDone chan engine.ExtractRequest
	graphRes    engine.GraphPayload
}

func (e *toolGraphTestEngine) PreviewToolGraph(_ context.Context, req engine.ToolGraphPreviewRequest) (engine.ToolGraphPreviewResult, error) {
	e.mu.Lock()
	e.previewReqs = append(e.previewReqs, req)
	res, err := e.previewRes, e.previewErr
	e.mu.Unlock()
	return res, err
}

func (e *toolGraphTestEngine) Extract(ctx context.Context, req engine.ExtractRequest) (engine.ExtractResult, error) {
	if e.extractGate != nil {
		select {
		case <-e.extractGate:
		case <-ctx.Done():
			return engine.ExtractResult{}, ctx.Err()
		}
	}
	res, err := e.fakeEngine.Extract(ctx, req)
	if e.extractDone != nil {
		select {
		case e.extractDone <- req:
		default:
		}
	}
	return res, err
}

func (e *toolGraphTestEngine) Graph(_ context.Context, req engine.GraphRequest) (engine.GraphPayload, error) {
	if e.graphRes.OK {
		return e.graphRes, nil
	}
	return e.fakeEngine.Graph(context.Background(), req)
}

func TestToolGraphSettingsPreviewStartCancelAndGraphColorMaps(t *testing.T) {
	ctx := context.Background()
	eng := &toolGraphTestEngine{
		previewRes: engine.ToolGraphPreviewResult{
			OK:           true,
			SessionCount: 2,
			ToolSteps:    7,
			Sessions: []engine.ToolGraphSessionPreview{
				{SessionID: "sess-a", Total: 4, Persisted: 0, Pending: 4},
				{SessionID: "sess-b", Total: 5, Persisted: 2, Pending: 3},
			},
		},
		extractDone: make(chan engine.ExtractRequest, 4),
		graphRes: engine.GraphPayload{
			OK: true,
			Nodes: []engine.GraphNode{
				{ID: "n1", Label: "Auth", Type: "Entity", Properties: map[string]any{"stage": "entity", "importance": 0.9}},
			},
			Edges:     []engine.GraphEdge{},
			ColorMaps: map[string]map[string]string{"node_set": {"auth": "#7C86E8"}},
		},
	}
	s, store, _ := testServer(t, func(c *Config) { c.Engine = eng })
	must(t, store.UpsertProject(ctx, domain.Project{ID: "p", Name: "Memlane", DatasetID: "ds-1", AutoCapture: true}))
	// Seed a session in catalog_sessions and a configured active generation profile.
	_, err := store.DB().ExecContext(ctx, `INSERT INTO catalog_sessions(dataset_id,user_id,session_id,agent_id,status) VALUES('ds-1','','sess-a','codex','active'),('ds-1','','sess-b','codex','active')`)
	must(t, err)
	prof, err := store.PutGenerationProfile(ctx, domain.GenerationProfile{
		ProfileID: "prof-1", Mode: "agent_bridge", BridgeKind: "codex", Model: "gpt-4o",
	})
	must(t, err)
	must(t, store.SetActiveGeneration(ctx, prof.ProfileID, prof.Revision))
	s.freezeActiveDigest(prof.ProfileID, prof.Revision, "digest-tool-graph")

	// 1. /v1/graph forwards color_maps and node properties cleanly.
	graphResp := decodeResponse[map[string]any](t, manage(t, s, http.MethodGet, "/v1/graph?project_id=p&dataset_id=ds-1", "", http.StatusOK))
	cm, _ := graphResp["color_maps"].(map[string]any)
	ns, _ := cm["node_set"].(map[string]any)
	if ns["auth"] != "#7C86E8" {
		t.Fatalf("expected color_maps.node_set.auth=#7C86E8, got %+v", graphResp)
	}

	// 2. /v1/projects includes global & project tool_graph settings (default disabled).
	dir := decodeResponse[map[string]any](t, manage(t, s, http.MethodGet, "/v1/projects", "", http.StatusOK))
	topTG, _ := dir["tool_graph"].(map[string]any)
	if topTG["global_enabled"] != false || topTG["effective"] != false || topTG["source"] != "global" {
		t.Fatalf("unexpected default global tool_graph: %+v", topTG)
	}
	rev := int(dir["revision"].(float64))

	// 3. PUT /v1/tool-graph/settings updates global setting & bumps revision; stale revision -> 409.
	manage(t, s, http.MethodPut, "/v1/tool-graph/settings", `{"expected_revision":999,"enabled":true}`, http.StatusConflict)
	dir = decodeResponse[map[string]any](t, manage(t, s, http.MethodPut, "/v1/tool-graph/settings", `{"expected_revision":`+itoa(rev)+`,"enabled":true}`, http.StatusOK))
	topTG = dir["tool_graph"].(map[string]any)
	if topTG["global_enabled"] != true || topTG["effective"] != true {
		t.Fatalf("expected global tool_graph enabled=true, got %+v", topTG)
	}
	rev = int(dir["revision"].(float64))

	// 4. PUT /v1/projects/p/tool-graph/settings overrides per project to false, then resets to null (follow global).
	dir = decodeResponse[map[string]any](t, manage(t, s, http.MethodPut, "/v1/projects/p/tool-graph/settings", `{"expected_revision":`+itoa(rev)+`,"enabled":false}`, http.StatusOK))
	projTG := dir["projects"].([]any)[0].(map[string]any)["tool_graph"].(map[string]any)
	if projTG["effective"] != false || projTG["source"] != "project" || projTG["override"] != false {
		t.Fatalf("expected project override=false, got %+v", projTG)
	}
	rev = int(dir["revision"].(float64))
	dir = decodeResponse[map[string]any](t, manage(t, s, http.MethodPut, "/v1/projects/p/tool-graph/settings", `{"expected_revision":`+itoa(rev)+`,"enabled":null}`, http.StatusOK))
	projTG = dir["projects"].([]any)[0].(map[string]any)["tool_graph"].(map[string]any)
	if projTG["effective"] != true || projTG["source"] != "global" || projTG["override"] != nil {
		t.Fatalf("expected project reset to global effective=true, got %+v", projTG)
	}

	// 5. GET /v1/projects/p/tool-graph/preview reads pending steps & issues review_token.
	prev := decodeResponse[map[string]any](t, manage(t, s, http.MethodGet, "/v1/projects/p/tool-graph/preview", "", http.StatusOK))
	token, _ := prev["review_token"].(string)
	if prev["session_count"] != float64(2) || prev["tool_steps"] != float64(7) || token == "" {
		t.Fatalf("unexpected tool-graph preview: %+v", prev)
	}

	// 6. POST /v1/projects/p/tool-graph rejects stale review_token (409) and starts valid job.
	manage(t, s, http.MethodPost, "/v1/projects/p/tool-graph", `{"operation_id":"op-bad","review_token":"stale"}`, http.StatusConflict)
	started := decodeResponse[map[string]any](t, manage(t, s, http.MethodPost, "/v1/projects/p/tool-graph",
		`{"operation_id":"op-1","review_token":"`+token+`"}`, http.StatusOK))
	if started["operation_id"] != "op-1" || started["status"] != "running" {
		t.Fatalf("unexpected started job: %+v", started)
	}
	// Idempotent replay with same operation_id returns existing job.
	replay := decodeResponse[map[string]any](t, manage(t, s, http.MethodPost, "/v1/projects/p/tool-graph",
		`{"operation_id":"op-1","review_token":"`+token+`"}`, http.StatusOK))
	if replay["operation_id"] != "op-1" {
		t.Fatalf("unexpected idempotent replay: %+v", replay)
	}

	// Wait for background Extract(ModeToolGraph) to finish and check GET status == completed.
	select {
	case req := <-eng.extractDone:
		if req.Mode != engine.ExtractModeToolGraph || req.ExpectedModelDigest != "digest-tool-graph" || len(req.SessionIDs) != 2 {
			t.Fatalf("unexpected tool_graph extract request: %+v", req)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for tool_graph Extract call")
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		st := decodeResponse[map[string]any](t, manage(t, s, http.MethodGet, "/v1/projects/p/tool-graph/op-1", "", http.StatusOK))
		if st["status"] == "completed" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	st := decodeResponse[map[string]any](t, manage(t, s, http.MethodGet, "/v1/projects/p/tool-graph/op-1", "", http.StatusOK))
	if st["status"] != "completed" {
		t.Fatalf("expected completed job, got %+v", st)
	}

	// 7. DELETE /v1/projects/p/tool-graph/{op} cancels an in-flight job cleanly.
	eng.extractGate = make(chan struct{})
	prev2 := decodeResponse[map[string]any](t, manage(t, s, http.MethodGet, "/v1/projects/p/tool-graph/preview", "", http.StatusOK))
	tok2 := prev2["review_token"].(string)
	manage(t, s, http.MethodPost, "/v1/projects/p/tool-graph", `{"operation_id":"op-cancel","review_token":"`+tok2+`"}`, http.StatusOK)
	cancelled := decodeResponse[map[string]any](t, manage(t, s, http.MethodDelete, "/v1/projects/p/tool-graph/op-cancel", "", http.StatusOK))
	if cancelled["status"] != "cancelled" || !strings.EqualFold(cancelled["operation_id"].(string), "op-cancel") {
		t.Fatalf("expected cancelled job, got %+v", cancelled)
	}
	close(eng.extractGate)
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	var digits []byte
	for v > 0 {
		digits = append([]byte{byte('0' + v%10)}, digits...)
		v /= 10
	}
	return string(digits)
}
