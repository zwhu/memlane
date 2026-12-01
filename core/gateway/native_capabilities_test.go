package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/engine/native"
)

type nativeCapabilityActivityStub struct {
	engine.MemoryEngine
}

func (nativeCapabilityActivityStub) ProjectCodeActivity(context.Context, string) (engine.CodeActivitySnapshot, error) {
	return engine.CodeActivitySnapshot{}, engine.ErrUnsupportedCapability
}

func (nativeCapabilityActivityStub) ListPipelineRuns(_ context.Context, q engine.PipelineRunsQuery) ([]engine.PipelineRun, error) {
	return []engine.PipelineRun{{ID: "extract-1", DatasetID: q.DatasetID, Outcome: "succeeded"}}, nil
}

type previewCapableFakeEngine struct {
	*fakeEngine
}

func (*previewCapableFakeEngine) PreviewToolGraph(context.Context, engine.ToolGraphPreviewRequest) (engine.ToolGraphPreviewResult, error) {
	return engine.ToolGraphPreviewResult{OK: true}, nil
}

func TestNativeCapabilityRoutes(t *testing.T) {
	s, _, _ := testServer(t, nil)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, http.StatusOK)
	for _, tc := range []struct{ method, path, body string }{
		{"GET", "/code-activity", ""},
		{"POST", "/code-dataset", ""},
		{"POST", "/code-index", ""},
		{"POST", "/tool-graph", `{"operation_id":"unsupported","review_token":"absent"}`},
	} {
		t.Run(tc.path, func(t *testing.T) {
			got := decodeRecMap(t, manage(t, s, tc.method, "/api/projects/p"+tc.path, tc.body, http.StatusNotImplemented))
			if got["error"] != "unsupported_capability" {
				t.Fatalf("error = %v", got)
			}
		})
	}
	got := agentRequest(t, s, "/ingest", `{"project_id":"p","kind":"capture_trace","extract_mode":"tool_graph","content":{"origin_function":"Read"}}`, http.StatusNotImplemented)
	if got["error"] != "unsupported_capability" {
		t.Fatalf("ingest error = %v", got)
	}
	summary, err := s.Inbox().Summary(t.Context(), "")
	must(t, err)
	jobs, err := s.projectToolGraphJobs(t.Context(), "p", "ds")
	must(t, err)
	if summary.Pending != 0 || summary.Processing != 0 || len(jobs) != 0 {
		t.Fatalf("unsupported requests created work: inbox=%+v jobs=%+v", summary, jobs)
	}

	preview := decodeRecMap(t, manage(t, s, "GET", "/api/projects/p/tool-graph/preview", "", http.StatusOK))
	wantPreview := map[string]any{"supported": false, "session_count": float64(0), "tool_steps": float64(0), "review_token": ""}
	if !reflect.DeepEqual(preview, wantPreview) || len(s.toolGraph.previews) != 0 {
		t.Fatalf("preview = %v, cached plans = %v", preview, s.toolGraph.previews)
	}
	directory := decodeRecMap(t, manage(t, s, "GET", "/api/projects", "", http.StatusOK))
	directory = decodeRecMap(t, manage(t, s, "PUT", "/api/tool-graph/settings",
		fmt.Sprintf(`{"expected_revision":%v,"enabled":false}`, directory["revision"]), http.StatusOK))
	manage(t, s, "PUT", "/api/projects/p/tool-graph/settings",
		fmt.Sprintf(`{"expected_revision":%v,"enabled":true}`, directory["revision"]), http.StatusOK)

	withPreview, _, _ := testServer(t, func(c *Config) {
		c.Engine = &previewCapableFakeEngine{fakeEngine: c.Engine.(*fakeEngine)}
	})
	preview = decodeRecMap(t, manage(t, withPreview, "GET", "/api/projects/p/tool-graph/preview", "", http.StatusOK))
	if preview["supported"] != true || preview["review_token"] == "" {
		t.Fatalf("supported preview = %v", preview)
	}
}

func TestNativeCapabilityPipelineRunsWithUnsupportedCodeActivity(t *testing.T) {
	s, store, _ := testServer(t, func(c *Config) { c.Engine = nativeCapabilityActivityStub{c.Engine} })
	unconfigured := decodeRecMap(t, manage(t, s, "GET", "/api/projects/p/code-activity", "", http.StatusNotImplemented))
	if unconfigured["error"] != "unsupported_capability" {
		t.Fatalf("code activity without a code dataset = %v", unconfigured)
	}
	project, err := store.GetProject(t.Context(), "p")
	must(t, err)
	project.CodeDatasetID = "code-ds"
	must(t, store.UpsertProject(t.Context(), project))
	got := decodeRecMap(t, manage(t, s, "GET", "/api/projects/p/code-activity", "", http.StatusNotImplemented))
	if got["error"] != "unsupported_capability" {
		t.Fatalf("code activity = %v", got)
	}
	runs := decodeResponse[[]engine.PipelineRun](t, manage(t, s, "GET", "/api/activity/pipeline-runs?dataset_id=ds", "", http.StatusOK))
	if len(runs) != 1 || runs[0].ID != "extract-1" || runs[0].DatasetID != "ds" {
		t.Fatalf("pipeline runs = %+v", runs)
	}
}

type unsupportedToolGraphWorkerStub struct {
	engine.MemoryEngine
	extractCalls int
}

func (e *unsupportedToolGraphWorkerStub) Extract(context.Context, engine.ExtractRequest) (engine.ExtractResult, error) {
	e.extractCalls++
	return engine.ExtractResult{}, errors.New("unexpected extraction")
}

func TestNativeCapabilityInboxToolGraphFailsWithoutRetry(t *testing.T) {
	var eng *unsupportedToolGraphWorkerStub
	s, store, _ := testServer(t, func(c *Config) {
		eng = &unsupportedToolGraphWorkerStub{MemoryEngine: c.Engine}
		c.Engine = eng
	})
	ctx := t.Context()
	row, err := store.EnqueueInboxItem(ctx, domain.CaptureInboxItem{
		ProjectID: "p", DatasetID: "ds", SessionID: "s", AgentID: "agent", MessageID: "old-tool-graph",
		Kind: "capture_trace", PayloadJSON: `{"content":{"origin_function":"Read"},"extract_mode":"tool_graph"}`,
	})
	must(t, err)
	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked {
		t.Fatal("worker did not process the queued item")
	}
	retried, err := s.Inbox().RetryFailed(ctx, "p")
	must(t, err)
	if len(retried) != 0 {
		t.Fatalf("retry picked a terminal failure: %v", retried)
	}
	worked, err = s.Inbox().ProcessOnce(ctx)
	must(t, err)
	item, err := store.GetInboxItem(ctx, row.ID)
	must(t, err)
	if worked || item.Status != "failed" || item.LastError != "unsupported_capability" ||
		item.Attempts != 1 || eng.extractCalls != 0 || s.Inbox().inExtractBackoff() {
		t.Fatalf("retried=%v, item=%+v, extract calls=%d", worked, item, eng.extractCalls)
	}
}

type nativeCapabilityCacheStub struct {
	engine.MemoryEngine
	legacy  bool
	refs    []engine.SessionRef
	history engine.SessionHistoryRequest
}

func (e *nativeCapabilityCacheStub) HydrateSessionsFromCache(_ context.Context, refs []engine.SessionRef) (map[engine.SessionRef]engine.SessionCacheInfo, error) {
	e.refs = append(e.refs, refs...)
	out := make(map[engine.SessionRef]engine.SessionCacheInfo)
	for _, ref := range refs {
		// Return both keys in the dataset-aware case to assert lookup precedence.
		legacy := ref
		legacy.DatasetID = ""
		out[legacy] = engine.SessionCacheInfo{Label: "legacy " + ref.SessionID}
		if !e.legacy {
			out[ref] = engine.SessionCacheInfo{Label: "scoped " + ref.SessionID}
		}
	}
	return out, nil
}

func (e *nativeCapabilityCacheStub) ReadSessionHistory(_ context.Context, req engine.SessionHistoryRequest) (engine.SessionHistoryResult, error) {
	e.history = req
	return engine.SessionHistoryResult{QAs: []engine.SessionQA{{Question: "question"}}}, nil
}

func TestNativeCapabilitySessionDatasetRefs(t *testing.T) {
	for _, labelPrefix := range []string{"scoped ", "legacy "} {
		t.Run(labelPrefix, func(t *testing.T) {
			var eng *nativeCapabilityCacheStub
			s, store, _ := testServer(t, func(c *Config) {
				eng = &nativeCapabilityCacheStub{MemoryEngine: c.Engine, legacy: labelPrefix == "legacy "}
				c.Engine = eng
			})
			ctx := t.Context()
			items := []rawItem{{DatasetID: "ds", UserID: "u", SessionID: "child", Kind: "session"}}
			attempted, ready := s.hydrateRawSessions(ctx, items)
			if !attempted || !ready || items[0].Label != labelPrefix+"child" {
				t.Fatalf("hydration = %+v, attempted=%v ready=%v", items, attempted, ready)
			}
			must(t, store.UpsertCatalogSession(ctx, domain.CatalogSession{
				DatasetID: "ds", UserID: "u", SessionID: "child", ParentSessionID: "parent",
			}))
			got := decodeRecMap(t, manage(t, s, "GET", "/api/raw-records/session-history?dataset_id=ds&session_id=child&user_id=u", "", http.StatusOK))
			if got["parent_label"] != labelPrefix+"parent" || eng.history.DatasetID != "ds" {
				t.Fatalf("session history = %+v, request = %+v", got, eng.history)
			}
			want := []engine.SessionRef{
				{DatasetID: "ds", UserID: "u", SessionID: "child"},
				{DatasetID: "ds", UserID: "u", SessionID: "parent"},
			}
			if !reflect.DeepEqual(eng.refs, want) {
				t.Fatalf("refs = %+v, want %+v", eng.refs, want)
			}
			query := s.resolveCompactQuery(ctx, domain.Agent{ID: "agent"}, "compact",
				[]engine.Scope{{DatasetID: "ds"}, {DatasetID: "common"}}, "common", sessionOwnershipAuthorized, "u", nil, false)
			if query != "question" || eng.history.DatasetID != "ds" {
				t.Fatalf("compact query = %q, request = %+v", query, eng.history)
			}
		})
	}
}

type nativeCapabilityFileSyncStub struct {
	*controllableHealthEngine
	engine.FileSyncer
}

func TestNativeCapabilityReadiness(t *testing.T) {
	for _, tc := range []struct {
		name, mode, status, healthError, monitorError, pause  string
		ok, fileSync, handoff, startupFailure, publishFailure bool
	}{
		{name: "setup", mode: engine.HealthModeSetupReady, status: "ready", ok: true, fileSync: true, pause: "no_active_profile"},
		{name: "active", mode: engine.HealthModeReady, status: "ready", ok: true},
		{name: "storage", status: "degraded", healthError: "storage failed", monitorError: "storage failed"},
		{name: "handoff", mode: engine.HealthModeSetupReady, status: "degraded", ok: true, handoff: true, startupFailure: true,
			healthError: "model_handoff_unknown", monitorError: "model_handoff_unknown", pause: "handoff_unconfirmed"},
		{name: "startup preparation", mode: engine.HealthModeSetupReady, status: "degraded", ok: true, startupFailure: true,
			healthError: "catalog_publish_failed", monitorError: "startup catalog failed", pause: "startup catalog failed"},
		{name: "catalog publication", mode: engine.HealthModeReady, status: "degraded", ok: true, publishFailure: true,
			healthError: "catalog_publish_failed", monitorError: "catalog write failed", pause: "catalog_publish_failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng := &controllableHealthEngine{status: engine.HealthStatus{
				OK: tc.ok, Mode: tc.mode, VectorMode: "fts_fallback", Capabilities: engine.Capabilities{FileSync: tc.fileSync},
			}}
			if !tc.ok {
				eng.err = errors.New(tc.healthError)
			}
			s, store, _ := testServer(t, func(c *Config) {
				c.Engine = eng
				if tc.fileSync {
					c.Engine = nativeCapabilityFileSyncStub{controllableHealthEngine: eng}
				}
			})
			ctx := t.Context()
			if tc.handoff {
				must(t, store.UpsertGenerationHandoff(ctx, domain.GenerationHandoff{OperationID: "pending", Status: "result_unknown"}))
			}
			if tc.startupFailure {
				s.RecordStartupPrepareFailure(ctx, errors.New("startup catalog failed"))
			}
			if tc.publishFailure {
				must(t, store.MarkCatalogPublishFailed(ctx, "ds", "p", "catalog write failed"))
			}
			for _, prefix := range []string{"/api", "/v1"} {
				health := decodeRecMap(t, manage(t, s, "GET", prefix+"/health", "", http.StatusOK))
				healthError, _ := health["engine_error"].(string)
				wantSetup := tc.status == "ready" && tc.mode == engine.HealthModeSetupReady
				setup, hasSetup := health["setup_required"]
				if health["status"] != tc.status || health["engine_ok"] != tc.ok || healthError != tc.healthError ||
					hasSetup != wantSetup || wantSetup && setup != true {
					t.Fatalf("%s health = %v", prefix, health)
				}
				rec := manage(t, s, "GET", prefix+"/capabilities", "", http.StatusOK)
				if tc.ok && !bytes.Contains(rec.Body.Bytes(), []byte(`"code_search":false`)) {
					t.Fatalf("%s capabilities omitted explicit false: %s", prefix, rec.Body)
				}
				capabilities := decodeRecMap(t, rec)
				if capabilities["features"].(map[string]any)["file_sync"] != tc.fileSync {
					t.Fatalf("%s capabilities = %v", prefix, capabilities)
				}
			}
			mon := decodeRecMap(t, manage(t, s, "GET", "/v1/runtime/monitor", "", http.StatusOK))
			inbox := mon["inbox"].(map[string]any)
			pause, _ := inbox["pause_reason"].(string)
			engineState := mon["engine"].(map[string]any)
			if mon["state"] != tc.status || mon["engine_ok"] != tc.ok || mon["last_error"] != tc.monitorError ||
				pause != tc.pause || inbox["extraction_paused"] != (tc.pause != "") ||
				mon["vector_mode"] != "fts_fallback" || engineState["vector_mode"] != "fts_fallback" ||
				!tc.ok && mon["engine_phase"] != "degraded" || tc.publishFailure && inbox["publish_failed"] != float64(1) {
				t.Fatalf("monitor = %v", mon)
			}
		})
	}
}

func TestNativeCapabilityInboxToolGraphWithoutActiveModel(t *testing.T) {
	s, store, _ := testServer(t, func(c *Config) {
		c.Engine = &controllableHealthEngine{status: engine.HealthStatus{OK: true, Mode: engine.HealthModeSetupReady}}
	})
	ctx := t.Context()
	_, err := store.DB().ExecContext(ctx, "UPDATE registry SET active_profile_id='',active_revision=0 WHERE record_kind='global'")
	must(t, err)
	const payload = `{"content":{"origin_function":"Read"},"extract_mode":"tool_graph"}`
	row, err := store.EnqueueInboxItem(ctx, domain.CaptureInboxItem{
		ProjectID: "p", DatasetID: "ds", SessionID: "s", AgentID: "agent", MessageID: "legacy", Kind: "capture_trace", PayloadJSON: payload,
	})
	must(t, err)
	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	item, err := store.GetInboxItem(ctx, row.ID)
	must(t, err)
	if !worked || item.Status != "failed" || item.LastError != "unsupported_capability" || item.PayloadJSON != payload {
		t.Fatalf("worked=%v item=%+v", worked, item)
	}
}

type splitSchemaInboxCompleter struct {
	mu      sync.Mutex
	schemas []string
}

func (*splitSchemaInboxCompleter) Probe(context.Context, engine.ProbeRequest) (engine.ProbeResult, error) {
	return engine.ProbeResult{Status: "passed"}, nil
}

func (c *splitSchemaInboxCompleter) recordedSchemas() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.schemas)
}

func (c *splitSchemaInboxCompleter) Complete(_ context.Context, req native.CompletionRequest) (native.CompletionResponse, error) {
	switch req.SchemaName {
	case "ConflictReview":
		return native.CompletionResponse{Content: `{"reviewed_entity_ids":[],"supersessions":[]}`}, nil
	}
	c.mu.Lock()
	c.schemas = append(c.schemas, req.SchemaName)
	c.mu.Unlock()
	switch req.SchemaName {
	case "CodingDistillAndGraph":
		return native.CompletionResponse{}, &engine.EngineError{Code: "codex_schema_unsupported"}
	case "CodingDistillOnly":
		_, claimed, ok := strings.Cut(req.Messages[1].Content, "\nCLAIMED ENTRY IDS\n")
		if !ok || !json.Valid([]byte(claimed)) {
			return native.CompletionResponse{}, fmt.Errorf("missing claimed entry IDs")
		}
		return native.CompletionResponse{Content: fmt.Sprintf(`{"lessons":[{"title":"Storage rule","statement":"Store uses SQLite.","why_learned":"Confirmed","lesson_type":"convention","state_key":"","source_entry_ids":%s}]}`, claimed)}, nil
	case "GraphExtraction":
		return native.CompletionResponse{Content: `{"entities":[{"name":"Store","entity_type":"component","summary":"","aliases":[]},{"name":"SQLite","entity_type":"technology","summary":"","aliases":[]}],"edges":[{"lesson_index":0,"src_name":"Store","src_type":"component","dst_name":"SQLite","dst_type":"technology","rel":"uses","fact_text":"Store uses SQLite."}]}`}, nil
	default:
		return native.CompletionResponse{}, fmt.Errorf("unexpected schema %q", req.SchemaName)
	}
}

func TestNativeInboxSplitSchemaDiscoverySucceedsWithoutFailedState(t *testing.T) {
	ctx := t.Context()
	store := openTestStore(t)
	must(t, store.UpsertProject(ctx, domain.Project{ID: "p", Name: "Project", DatasetID: "ds", AutoCapture: true, Aliases: []string{t.TempDir()}}))
	must(t, store.ConnectAgent(ctx, domain.Agent{ID: "agent", Name: "agent", Kind: "codex"}))
	maintain := domain.AccessMaintain
	must(t, store.SetACLOverride(ctx, domain.ACLOverride{TargetKind: "project", TargetID: "p", AgentID: "agent", Access: &maintain}))
	seedDefaultActiveGeneration(t, store)
	profile, err := store.GetGenerationProfile(ctx, "default-bridge", 1)
	must(t, err)
	path := t.TempDir()

	for i, want := range [][]string{
		{"CodingDistillAndGraph", "CodingDistillOnly", "GraphExtraction"},
		{"CodingDistillOnly", "GraphExtraction"},
	} {
		t.Run(fmt.Sprintf("capture-%d", i+1), func(t *testing.T) {
			ctx := t.Context()
			completer := &splitSchemaInboxCompleter{}
			e, err := native.Open(ctx, native.Config{StorePath: path, Completer: completer})
			must(t, err)
			t.Cleanup(func() { must(t, e.Close()) })
			s, err := NewServer(Config{Store: store, Engine: e, ManagementToken: testManagement, InProcessBridge: true})
			must(t, err)
			t.Cleanup(func() { must(t, s.Shutdown(context.Background())) })
			cfg, _, err := s.applyConfig(ctx, profile)
			must(t, err)
			applied, err := e.ApplyModel(ctx, engine.ApplyModelRequest{OperationID: "split-schema-model", GenerationConfig: cfg, OutputLanguage: s.cfg.OutputLanguage})
			must(t, err)
			if !applied.OK || !applied.Applied {
				t.Fatal(applied)
			}
			session := fmt.Sprintf("split-session-%d", i)
			row, err := store.EnqueueInboxItem(ctx, domain.CaptureInboxItem{
				ProjectID: "p", DatasetID: "ds", SessionID: session, AgentID: "agent", MessageID: session,
				Kind: "capture_qa", PayloadJSON: fmt.Sprintf(`{"content":{"qa_id":"qa","question":"What database does Store use?","answer":"Store uses SQLite."},"source_meta":{"session_id":%q}}`, session),
			})
			must(t, err)
			worked, err := s.Inbox().ProcessOnce(ctx)
			must(t, err)
			item, err := store.GetInboxItem(ctx, row.ID)
			must(t, err)
			schemas := completer.recordedSchemas()
			if !worked || item.Status != "succeeded" || !slices.Equal(schemas, want) {
				t.Fatalf("worked=%v item=%+v schemas=%v", worked, item, schemas)
			}
			snapshot, err := e.SnapshotCatalog(ctx, []engine.CatalogDatasetTarget{{DatasetID: "ds"}}, engine.CatalogSnapshotOptions{})
			must(t, err)
			if len(snapshot.Datasets) != 1 {
				t.Fatal(snapshot)
			}
			docs := snapshot.Datasets[0].Docs
			index := slices.IndexFunc(docs, func(doc engine.CatalogSnapshotDoc) bool {
				return doc.Kind == "knowledge" && doc.SessionID == session
			})
			if index < 0 {
				t.Fatal(snapshot)
			}
			graph, err := e.Graph(ctx, engine.GraphRequest{Scope: engine.Scope{DatasetID: "ds"}})
			must(t, err)
			if !slices.ContainsFunc(graph.Edges, func(edge engine.GraphEdge) bool {
				ids, _ := edge.Properties["document_ids"].([]string)
				return edge.Relationship == "uses" && slices.Contains(ids, docs[index].DocID)
			}) {
				t.Fatal(graph)
			}
		})
	}
}
