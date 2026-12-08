package app

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/app/shell"
	kitui "github.com/zwhu/memlane/kit/ui"
)

func TestGraphPayloadFormatsAndLimits(t *testing.T) {
	pinned := `{"nodes":[{"id":"a"},{"id":"b"}],"links":[{"source":"a","target":"b"}],"color_maps":{"node_set":{}}}`
	standard := `{"nodes":[{"id":"a","label":"Alpha"},{"id":"b"}],"edges":[{"source":"a","target":"b","relationship":"calls"}]}`
	for _, raw := range []string{pinned, standard} {
		payload, err := decodeGraphPayload(json.RawMessage(raw))
		requiref(t, !(err != nil || len(payload.nodes) != 2 || !strings.Contains(string(payload.raw), `"color_maps"`) || !strings.Contains(string(payload.raw), `"links"`)), "decode %s: %+v %v", raw, payload, err)
	}
	for _, raw := range []string{
		`null`, `{"nodes":`, `{"nodes":[]}`,
		`{"nodes":[{"id":" " }],"edges":[]}`,
		`{"nodes":[{"id":"a"},{"id":"a"}],"edges":[]}`,
		`{"nodes":[{"id":"a"}],"edges":[{"source":"a","target":"missing"}]}`,
		`{"nodes":[{"id":"a"},{"id":"a"}],"links":[],"color_maps":{}}`,
		`{"nodes":[{"id":"x"}],"links":[{"source":"x","target":"y"}],"color_maps":{}}`,
		`{"nodes":[],"links":[],"edges":[],"color_maps":{}}`,
	} {
		if _, err := decodeGraphPayload(json.RawMessage(raw)); err == nil {
			t.Errorf("accepted invalid payload %s", raw)
		}
	}
	if _, err := NormalizeGraphResponse(api.GraphResponse{Nodes: make([]api.GraphNode, maxNodes+1)}); err == nil {
		t.Error("accepted oversized graph")
	}
	if _, err := NormalizeGraphResponse(api.GraphResponse{Edges: make([]api.GraphEdge, maxEdges+1)}); err == nil {
		t.Error("accepted oversized edge list")
	}
	raw := `{"nodes":[` + strings.Repeat(`{"id":"x"},`, maxNodes) + `{"id":"y"}],"links":[],"color_maps":{}}`
	if _, err := decodeGraphPayload(json.RawMessage(raw)); err == nil {
		t.Error("accepted oversized pinned graph")
	}
	resp := api.GraphResponse{
		Nodes:     []api.GraphNode{{ID: "a", Label: "Alpha", Properties: map[string]any{"stage": "entity"}}, {ID: "b"}},
		Edges:     []api.GraphEdge{{Source: "a", Target: "b", Relationship: "calls", Properties: map[string]any{"edge_class": "semantic"}}},
		ColorMaps: map[string]map[string]string{"node_set": {"auth": "#7C86E8"}},
	}
	payload, err := NormalizeGraphResponse(resp)
	if err != nil || !strings.Contains(string(payload.nodes["a"]), `"name":"Alpha"`) ||
		!strings.Contains(string(payload.nodes["a"]), `"stage":"entity"`) ||
		!strings.Contains(string(payload.raw), `"relation":"calls"`) ||
		!strings.Contains(string(payload.raw), `"edge_class":"semantic"`) ||
		!strings.Contains(string(payload.raw), `"#7C86E8"`) {
		t.Fatalf("lost visualizer labels/metadata: %s %v", payload.raw, err)
	}
}

func assetFixture() fstest.MapFS {
	files := fstest.MapFS{}
	digests := map[string]string{}
	for _, name := range []string{"index.html", "app.js", "app.css", "host.css"} {
		files[name] = &fstest.MapFile{Data: []byte(name)}
		digests[name] = fmt.Sprintf("%x", sha256.Sum256(files[name].Data))
	}
	raw, _ := json.Marshal(map[string]any{"protocol": 1, "upstream": "8853378eae5366addb064e758e560a456146ae1a", "files": digests})
	files["assets.json"] = &fstest.MapFile{Data: raw}
	return files
}

func TestValidateAssets(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(fstest.MapFS)
	}{
		{"valid", nil},
		{"hash mismatch", func(f fstest.MapFS) { f["app.js"].Data = []byte("tampered") }},
		{"missing required file", func(f fstest.MapFS) { delete(f, "host.css") }},
		{"disallowed filename", func(f fstest.MapFS) {
			f["assets.json"].Data = []byte(strings.ReplaceAll(string(f["assets.json"].Data), "app.js", "../app.js"))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := assetFixture()
			if tc.change != nil {
				tc.change(files)
			}
			assets, err := validateGraphAssets(func(name string) ([]byte, error) { return fs.ReadFile(files, name) })
			requiref(t, !((err == nil) != (tc.change == nil) || err == nil && len(assets) != 4), "unexpected asset result: %v %v", assets, err)
		})
	}
	var bridge officialGraphBridge
	host := &GraphHost{assets: map[string][]byte{"app.js": []byte("script")}, pageReady: make(chan struct{})}
	bridge.host.Store(host)
	reply := httptest.NewRecorder()
	bridge.serveProtocol(reply, httptest.NewRequest(http.MethodGet, "memlanegraph://graph/app.js", nil))
	require(t, reply.Code == http.StatusNotFound, "protocol served assets before publishing a sandboxed page")
}

func awaitGraph[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(2 * time.Second):
		t.Fatal("graph callback stalled")
		var zero T
		return zero
	}
}

func TestHostCoalescesAndFencesSelection(t *testing.T) {
	ctx := context.Background()
	updates, scripts, canceled := make(chan func(), 8), make(chan string, 8), make(chan struct{}, 8)
	release := make(chan struct{})
	host := newTestGraphHost(func(fn func()) { updates <- fn }, func(ctx context.Context, js string) (any, error) {
		scripts <- js
		<-ctx.Done()
		canceled <- struct{}{}
		<-release
		return nil, ctx.Err()
	})
	t.Cleanup(host.Close)
	project := shell.ProjectRef{ID: "p"}
	raw := json.RawMessage(`{"nodes":[{"id":"a"}],"links":[],"color_maps":{}}`)
	if err := host.ApplyRaw(ctx, project, "old", raw, nil); err != nil {
		t.Fatal(err)
	}
	awaitGraph(t, scripts)
	epoch := host.Epoch()
	if err := host.ApplyRaw(ctx, project, "old", raw, &epoch); err != nil || host.Epoch() != epoch {
		t.Fatalf("identical payload replaced canvas: %v", err)
	}
	host.Clear()
	awaitGraph(t, canceled)
	if err := host.ApplyRaw(ctx, project, "new", raw, &epoch); err == nil {
		t.Fatal("superseded ticket restored a graph")
	}
	if err := host.ApplyRaw(ctx, project, "new", raw, nil); err != nil {
		t.Fatal(err)
	}
	require(t, !(!host.IsRendering() || !host.HasPending() || len(scripts) != 0), "updates did not coalesce")
	close(release)
	awaitGraph(t, updates)()
	if script := awaitGraph(t, scripts); !strings.Contains(script, `"dataset":"new"`) {
		t.Fatalf("wrong pending render: %s", script)
	}
	got := ""
	host.SetOnSelect(func(raw json.RawMessage) { got = string(raw) })
	for _, selection := range []graphSelectRequest{
		{epoch, "p", "new", "a"}, {host.Epoch(), "other", "new", "a"},
		{host.Epoch(), "p", "old", "a"}, {host.Epoch(), "p", "new", "missing"},
		{host.Epoch(), "p", "new", "a"},
	} {
		errs := make(chan error, 1)
		go func() { errs <- host.Select(ctx, selection) }()
		awaitGraph(t, updates)()
		if err := awaitGraph(t, errs); (err == nil) != (selection == (graphSelectRequest{host.Epoch(), "p", "new", "a"})) {
			t.Fatalf("unexpected selection result: %+v %v", selection, err)
		}
	}
	require(t, strings.Contains(got, `"id":"a"`), "valid selection did not reach inspector")
	host.Close()
	awaitGraph(t, canceled)
	awaitGraph(t, updates)()
	require(t, !(host.IsRendering() || host.HasPending()), "closed graph retained work")
}

type graphFence struct{ epoch uint64 }

func (f *graphFence) Epoch() uint64         { return f.epoch }
func (*graphFence) AuthEpoch() uint64       { return 1 }
func (*graphFence) ReadingIdentity() string { return "test-reader" }
func (f *graphFence) InvalidateReading()    { f.epoch++ }

type graphTheme struct{ dark bool }

func (t graphTheme) Tokens() *kitui.Tokens { return kitui.TokensFor(t.dark) }
func (graphTheme) ReduceMotion() bool      { return true }

type graphTransport func(*http.Request) (*http.Response, error)

func (f graphTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func graphAPI(t *testing.T, handler http.Handler) *api.Client {
	t.Helper()
	cfg := api.Config{BaseURL: "http://127.0.0.1"}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err == nil {
		_ = listener.Close()
		server := httptest.NewServer(handler)
		t.Cleanup(server.Close)
		cfg.BaseURL, cfg.HTTPClient = server.URL, server.Client()
	} else {
		t.Logf("loopback listener unavailable, using recorder transport: %v", err)
		cfg.HTTPClient = &http.Client{Transport: graphTransport(func(req *http.Request) (*http.Response, error) {
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			return w.Result(), nil
		})}
	}
	client, err := api.NewClient(cfg)
	require(t, err == nil, err)
	return client
}

func TestControllerLoadsAPIAndDropsStaleEpoch(t *testing.T) {
	requests := make(chan string, 4)
	client := graphAPI(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dataset := r.URL.Query().Get("dataset_id")
		requests <- dataset
		if r.URL.Path != "/api/graph" || r.URL.Query().Get("project_id") != "p" {
			t.Errorf("unexpected graph request: %s %v", r.URL, r.Header)
		}
		fmt.Fprintf(w, `{"ok":true,"dataset_id":%q,"nodes":[{"id":"node"}],"edges":[]}`, dataset)
	}))
	updates := make(chan func(), 4)
	fence := &graphFence{}
	p := shell.ProjectRef{ID: "p", DatasetID: "entity"}
	g := newGraphController(graphDeps{Client: client, Shell: shell.Context{
		Fence:          fence,
		Dispatcher:     shell.DispatchFunc(func(fn func()) { updates <- fn }),
		CurrentProject: func() (shell.ProjectRef, bool) { return p, true },
	}})
	g.Host = &GraphHost{}
	g.Load()
	if got := awaitGraph(t, requests); got != "entity" {
		t.Fatalf("entity mode requested %q", got)
	}
	fence.epoch++
	awaitGraph(t, updates)()
	require(t, !(g.Host.HasFrame() || g.Loading), "stale graph crossed the session fence")
	g.ResetView(graphModeEntity)
	g.Load()
	if got := awaitGraph(t, requests); got != "entity" {
		t.Fatalf("entity mode requested %q", got)
	}
	awaitGraph(t, updates)()
	requiref(t, !(g.Host.Dataset() != "entity" || g.Host.Node("node") == nil || g.Loading || g.Error != ""), "graph response not applied: %+v", g)
	g.InvalidateReading("other")
	require(t, g.Host.HasFrame(), "unrelated dataset invalidation cleared entity graph")
	g.InvalidateReading("entity")
	require(t, !(g.Host.HasFrame()), "invalidated entity graph remained visible")
}

func TestGraphViewRendersBothAppearances(t *testing.T) {
	for _, dark := range []bool{false, true} {
		g := newGraphController(graphDeps{Shell: shell.Context{
			Theme: graphTheme{dark},
			CurrentProject: func() (shell.ProjectRef, bool) {
				return shell.ProjectRef{ID: "p", DatasetID: "ds"}, true
			},
		}})
		g.Mode = graphModeEntity
		tt := ui.NewTester(g.RenderView, 1200, 820)
		if !tt.HasText("实体关系") {
			t.Errorf("dark=%v missing %q", dark, "实体关系")
		}
		for _, retired := range []string{"代码图谱", "代码图谱尚未开启", "开启代码图谱"} {
			if tt.HasText(retired) {
				t.Errorf("dark=%v unexpectedly rendered retired %q", dark, retired)
			}
		}

		// Entity graph loading, error, and empty states render clean V4 feedback.
		g.Mode = graphModeEntity
		g.Loading = true
		g.Error = ""
		tt.Frame()
		if !tt.HasText("正在加载图谱…") {
			t.Errorf("dark=%v missing loading state: %v", dark, tt.Texts())
		}

		g.Loading = false
		g.Error = "engine unavailable"
		tt.Frame()
		if !tt.HasText("图谱加载失败") || !tt.HasText("记忆引擎暂不可用或返回数据异常，请稍后重试。") || !tt.HasText("重新加载") {
			t.Errorf("dark=%v missing humanized error state: %v", dark, tt.Texts())
		}

		g.Error = ""
		tt.Frame()
		if !tt.HasText("当前项目还没有可展示的图谱") {
			t.Errorf("dark=%v missing empty state: %v", dark, tt.Texts())
		}

		// Entity node selection renders clean V4 node bar (no raw JSON dump, no broken source button).
		g.OnOpenNodeSource = func() {}
		g.Selection = `{"belongs_to_set":["agent_trace_feedbacks","project-memlane"],"description":"Test helper for drain","entity_type":"function","id":"ent-1","name":"drainreading","stage":"entity","type":"Entity"}`
		tt.Frame()
		for _, want := range []string{"drainreading", "function", "来源：工具轨迹", "Test helper for drain", "概念节点 · 无直接文档出处", "收起"} {
			if !tt.HasText(want) {
				t.Errorf("dark=%v entity selection missing %q: %v", dark, want, tt.Texts())
			}
		}
		if tt.HasText("查看来源记忆") || tt.HasText("belongs_to_set") {
			t.Errorf("dark=%v entity selection leaked raw JSON or broken source CTA: %v", dark, tt.Texts())
		}

		// Chunk node with document_id offers 查看来源记忆 and isolates SourceError to bottom bar.
		g.Selection = `{"id":"chunk-1","name":"认证设计笔记","stage":"chunk","type":"DocumentChunk","document_id":"doc-99"}`
		g.SourceError = "未能读取该节点的来源记忆文档"
		tt.Frame()
		if !tt.HasText("认证设计笔记") || !tt.HasText("查看来源记忆") || !tt.HasText("未能读取该节点的来源记忆文档") || tt.HasText("重试") {
			t.Errorf("dark=%v chunk selection / source error unexpected: %v", dark, tt.Texts())
		}
	}

	// graphSourceDocumentID contract: entity has none; chunk/data/document resolve accurately.
	if got := graphSourceDocumentID(`{"id":"ent-1","stage":"entity","type":"Entity"}`); got != "" {
		t.Fatalf("entity node unexpectedly resolved source doc %q", got)
	}
	if got := graphSourceDocumentID(`{"id":"chunk-1","stage":"chunk","document_id":"doc-1"}`); got != "doc-1" {
		t.Fatalf("chunk document_id got %q", got)
	}
	if got := graphSourceDocumentID(`{"id":"ctx-1","stage":"context","data_id":"data-2"}`); got != "data-2" {
		t.Fatalf("context data_id got %q", got)
	}
	if got := graphSourceDocumentID(`{"id":"doc-3","stage":"document","type":"TextDocument"}`); got != "doc-3" {
		t.Fatalf("document node id got %q", got)
	}
}

func TestHostReadyRecoveryRejectedApplyAndRetryFlush(t *testing.T) {
	ctx := context.Background()
	updates := make(chan func(), 16)
	scripts := make(chan string, 16)
	var evalResult any = true
	var evalErr error
	host := newTestGraphHost(func(fn func()) { updates <- fn }, func(_ context.Context, js string) (any, error) {
		scripts <- js
		return evalResult, evalErr
	})
	host.ready = false // Simulate missed OfficialGraph.Ready bridge call.
	t.Cleanup(host.Close)

	var renderErrors []error
	host.SetOnRenderError(func(err error) { renderErrors = append(renderErrors, err) })

	project := shell.ProjectRef{ID: "p"}
	raw := json.RawMessage(`{"nodes":[{"id":"a","stage":"entity"}],"links":[],"color_maps":{"node_set":{}}}`)
	require(t, host.ApplyRaw(ctx, project, "ds", raw, nil) == nil, "ApplyRaw failed before ready")
	require(t, len(scripts) == 0, "flushed before ready")

	// scheduleReadyRecovery probes Boolean(window.memlaneOfficialGraph) and flushes the queued frame.
	host.scheduleReadyRecovery()
	awaitGraph(t, updates)()
	probe := awaitGraph(t, scripts)
	requiref(t, probe == "Boolean(window.memlaneOfficialGraph)", "unexpected ready probe: %s", probe)
	awaitGraph(t, updates)()
	applied := awaitGraph(t, scripts)
	requiref(t, strings.Contains(applied, "window.memlaneOfficialGraph.apply("), "recovery did not flush frame: %s", applied)
	awaitGraph(t, updates)()
	require(t, host.ready && host.renderedEpoch == host.Epoch() && len(renderErrors) == 0, "recovery did not record rendered epoch")

	// Rejected apply (JS returns false) surfaces an error and allows identical-payload retry to re-flush.
	evalResult = false
	changed := json.RawMessage(`{"nodes":[{"id":"a","stage":"entity"},{"id":"b","stage":"entity"}],"links":[],"color_maps":{"node_set":{}}}`)
	require(t, host.ApplyRaw(ctx, project, "ds", changed, nil) == nil, "ApplyRaw changed failed")
	awaitGraph(t, scripts)
	awaitGraph(t, updates)()
	requiref(t, len(renderErrors) == 1 && host.renderedEpoch != host.Epoch(), "rejected apply was not reported: errs=%v rendered=%d epoch=%d", renderErrors, host.renderedEpoch, host.Epoch())

	// Retrying with the same payload now re-flushes because renderedEpoch != epoch, without bumping epoch.
	evalResult = true
	prevEpoch := host.Epoch()
	require(t, host.ApplyRaw(ctx, project, "ds", changed, nil) == nil, "retry ApplyRaw failed")
	requiref(t, host.Epoch() == prevEpoch, "retry unexpectedly bumped epoch")
	retryScript := awaitGraph(t, scripts)
	requiref(t, strings.Contains(retryScript, "window.memlaneOfficialGraph.apply("), "retry did not re-flush: %s", retryScript)
	awaitGraph(t, updates)()
	requiref(t, host.renderedEpoch == prevEpoch, "retry did not mark renderedEpoch")

	// Process termination resets ready/renderedEpoch so reload re-handshakes cleanly.
	host.handleRenderProcessGone()
	awaitGraph(t, updates)()
	require(t, !host.ready && host.renderedEpoch == 0, "render process gone did not reset ready state")

	// Async load errors report while open and are dropped after Close.
	host.reportAsyncError(fmt.Errorf("load failed"))
	awaitGraph(t, updates)()
	requiref(t, len(renderErrors) == 2, "async error not reported: %v", renderErrors)
	host.Close()
	host.reportAsyncError(fmt.Errorf("after close"))
	awaitGraph(t, updates)()
	requiref(t, len(renderErrors) == 2, "closed host reported error: %v", renderErrors)
}
