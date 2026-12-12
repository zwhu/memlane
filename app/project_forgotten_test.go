package app

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
)

func TestProjectForgottenBoxLegacy404DegradesCalmly(t *testing.T) {
	a := New(Config{
		Projects:       []Project{{ID: "p", Name: "Memlane", Dataset: "ds"}},
		ProjectControl: readingControlConfig(t, "http://127.0.0.1:16541"),
	}, nil)
	a.Client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	})}
	updates := make(chan func(), 32)
	a.Update = func(fn func()) { updates <- fn }
	a.page, a.kind, a.project = "知识", "遗忘盒子", 0

	s := a.state()
	a.loadForgottenMemories(s, false)
	drainReading(t, updates, func() bool { return s.Loaded && !s.Loading })

	requiref(t, !(s.Error != "" || !s.ForgottenUnsupported || len(s.Items) != 0), "legacy 404 did not degrade cleanly: err=%q unsupported=%v items=%d", s.Error, s.ForgottenUnsupported, len(s.Items))

	tt := ui.NewTester(a.View, 1200, 820)
	tt.Frame()
	requiref(t, !(!tt.HasText("遗忘盒子") || !tt.HasText("暂无已遗忘记忆")), "expected calm empty state for 404 legacy backend, texts=%v", tt.Texts())
	requiref(t, !(tt.HasText("读取未完成")), "404 legacy backend must not show an error banner")
	requiref(t, tt.HasText("只读查看 · 已停止参与自动召回"), "expected read-only empty footer, texts=%v", tt.Texts())
	requiref(t, tt.HasText("被新结论完整替代的旧记忆会收纳在这里，供只读查阅，不再参与自动召回。"), "expected read-only empty hint, texts=%v", tt.Texts())
	for _, txt := range tt.Texts() {
		requiref(t, !strings.Contains(txt, "恢复"), "empty forgotten box UI must not contain restore copy: %q", txt)
	}
}

func TestProjectForgottenBoxReadOnlyBrowseSwitchCopyAndRefresh(t *testing.T) {
	var (
		listCalls         atomic.Int32
		detailOldCalls    atomic.Int32
		detailSecondCalls atomic.Int32
		legacyBodyCalls   atomic.Int32
		bodyRev           atomic.Int32
	)
	bodyRev.Store(1)

	a := New(Config{
		Projects:       []Project{{ID: "p", Name: "Memlane", Dataset: "ds"}},
		ProjectControl: readingControlConfig(t, "http://127.0.0.1:16542"),
	}, nil)
	a.Client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/projects":
			_ = json.NewEncoder(w).Encode(AccessDirectory{
				Revision: 1,
				Projects: []AccessProject{{ID: "p", Name: "Memlane", Dataset: "ds", Status: "verified"}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/projects/p/forgotten":
			listCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{"sort_key": 200, "id": "mem-old", "title": "旧结论：默认使用模型 A", "superseded_by_id": "mem-new"},
					{"sort_key": 150, "id": "mem-port", "title": "旧版网关端口 18080", "superseded_by_id": "mem-port-new"},
					{"sort_key": 100, "id": "mem-empty", "title": "空正文遗忘记忆"},
				},
				"next_cursor": "",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/projects/p/forgotten/mem-old":
			detailOldCalls.Add(1)
			content := "项目默认提炼模型曾设置为 A，后续已被 B 替代。"
			if bodyRev.Load() >= 2 {
				content = "人工刷新重验后的正文：模型 A 已被 B 替代。"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sort_key":            200,
				"id":                  "mem-old",
				"dataset_id":          "ds",
				"title":               "旧结论：默认使用模型 A",
				"content":             content,
				"mime_type":           "text/markdown",
				"effective_date":      "2026-11-18",
				"superseded_by_id":    "mem-new",
				"superseded_by_title": "新结论：默认使用模型 B",
				"bytes_total":         len(content),
				"truncated":           false,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/projects/p/forgotten/mem-port":
			detailSecondCalls.Add(1)
			content := "旧版本监听固定端口 18080，现已切换动态端口。"
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sort_key":            150,
				"id":                  "mem-port",
				"dataset_id":          "ds",
				"title":               "旧版网关端口 18080",
				"content":             content,
				"mime_type":           "text/markdown",
				"effective_date":      "2026-11-10",
				"superseded_by_id":    "mem-port-new",
				"superseded_by_title": "动态本地端口分配",
				"bytes_total":         len(content),
				"truncated":           false,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/projects/p/forgotten/mem-empty":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sort_key":    100,
				"id":          "mem-empty",
				"dataset_id":  "ds",
				"title":       "空正文遗忘记忆",
				"content":     "",
				"mime_type":   "text/markdown",
				"bytes_total": 0,
				"truncated":   false,
			})
		case strings.HasPrefix(r.URL.Path, "/api/knowledge/"):
			legacyBodyCalls.Add(1)
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	})}
	updates := make(chan func(), 64)
	a.Update = func(fn func()) { updates <- fn }
	a.RefreshProjectDirectory()
	drainReading(t, updates, func() bool { return a.access.Loaded && !a.access.Loading })

	// 1. Switch to 「遗忘盒子」 -> auto-loads list and auto-selects first item via GET /api/projects/{id}/forgotten/{memory_id}.
	a.page, a.kind, a.project = "知识", "知识", 0
	a.switchProjectKind("遗忘盒子")
	fp := a.state()
	drainReading(t, updates, func() bool { return fp.Loaded && !fp.Loading && fp.Selected != nil && fp.Selected.BodyLoaded && !fp.Reading })

	requiref(t, legacyBodyCalls.Load() == 0, "forgotten box must never call /api/knowledge/.../body, got %d calls", legacyBodyCalls.Load())
	requiref(t, len(fp.Items) == 3 && fp.Selected.ID == "mem-old" && fp.Selected.ReadingState == "ready", "unexpected initial selection: items=%d selected=%+v", len(fp.Items), fp.Selected)
	requiref(t, fp.Selected.Date == "2026-11-18" && fp.Selected.ParentTitle == "新结论：默认使用模型 B", "expected detail metadata populated: %+v", fp.Selected)

	tt := ui.NewTester(a.View, 1200, 820)
	tt.Frame()
	assertHasText(t, tt, "旧结论：默认使用模型 A", "项目默认提炼模型曾设置为 A", "2026-11-18", "新结论：默认使用模型 B", "复制正文", "只读 · 已停止参与自动召回")
	for _, txt := range tt.Texts() {
		requiref(t, !strings.Contains(txt, "恢复"), "forgotten box UI must not contain any restore action or copy: %q", txt)
	}

	// 2. Copy body via footer button.
	clickProjectUI(t, tt, "复制正文")
	tt.Frame()
	requiref(t, a.projectUI.Copied == "正文", "expected copy feedback after clicking 复制正文, got %q", a.projectUI.Copied)

	// 3. Switch to second item -> fetches its detail via dedicated forgotten detail route.
	a.selectForgottenMemory(fp, fp.Items[1])
	drainReading(t, updates, func() bool { return fp.Selected != nil && fp.Selected.ID == "mem-port" && fp.Selected.BodyLoaded && !fp.Reading })
	tt.Frame()
	assertHasText(t, tt, "旧版网关端口 18080", "旧版本监听固定端口 18080", "2026-11-10", "动态本地端口分配")
	requiref(t, detailSecondCalls.Load() == 1, "expected 1 detail call for mem-port, got %d", detailSecondCalls.Load())

	// 4. Switch to empty-body item -> shows empty-body message and hides copy button.
	a.selectForgottenMemory(fp, fp.Items[2])
	drainReading(t, updates, func() bool { return fp.Selected != nil && fp.Selected.ID == "mem-empty" && fp.Selected.BodyLoaded && !fp.Reading })
	tt.Frame()
	assertHasText(t, tt, "该已遗忘记忆暂无正文内容。")
	requiref(t, !tt.HasText("复制正文"), "empty forgotten body must hide 复制正文 button")

	// 5. Switch back to cached mem-old -> short-circuits without extra request.
	a.selectForgottenMemory(fp, fp.Items[0])
	requiref(t, fp.Selected != nil && fp.Selected.ID == "mem-old" && fp.Selected.BodyLoaded && !fp.Reading, "expected cached ready item short-circuit")
	requiref(t, detailOldCalls.Load() == 1, "cached ready item should not re-fetch, got %d calls", detailOldCalls.Load())

	// 6. Silent SSE refresh preserves already-verified ready body without extra detail fetch.
	beforeList := listCalls.Load()
	a.loadForgottenMemories(fp, true)
	drainReading(t, updates, func() bool { return listCalls.Load() > beforeList && !fp.Loading })
	requiref(t, detailOldCalls.Load() == 1, "silent SSE refresh should reuse verified ready body, got %d detail calls", detailOldCalls.Load())

	// 7. Manual refresh (silent=false) re-verifies list and current selected item's body from server.
	bodyRev.Store(2)
	beforeList = listCalls.Load()
	a.loadForgottenMemories(fp, false)
	drainReading(t, updates, func() bool {
		return listCalls.Load() > beforeList && detailOldCalls.Load() >= 2 && !fp.Loading && !fp.Reading &&
			fp.Selected != nil && strings.Contains(fp.Selected.Body, "人工刷新重验后的正文")
	})
}

func TestProjectForgottenBoxErrorMatrixAndCrossTabIsolation(t *testing.T) {
	var (
		listCalls    atomic.Int32
		retrySucceed atomic.Bool
		detailMode   atomic.Value
	)
	detailMode.Store("not_found")

	a := New(Config{
		Projects: []Project{
			{ID: "p1", Name: "ProjectA", Dataset: "ds1"},
			{ID: "p2", Name: "ProjectB", Dataset: "ds2"},
		},
		ProjectControl: readingControlConfig(t, "http://127.0.0.1:16543"),
	}, nil)
	a.Client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/projects":
			_ = json.NewEncoder(w).Encode(AccessDirectory{
				Revision: 1,
				Projects: []AccessProject{
					{ID: "p1", Name: "ProjectA", Dataset: "ds1", Status: "verified"},
					{ID: "p2", Name: "ProjectB", Dataset: "ds2", Status: "verified"},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/projects/p1/forgotten":
			listCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{"sort_key": 100, "id": "mem-1", "title": "条目一", "superseded_by_id": "mem-new"},
				},
				"next_cursor": "",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/projects/p1/forgotten/mem-1":
			mode, _ := detailMode.Load().(string)
			switch mode {
			case "not_found":
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "not_found", "message": "not found"})
			case "legacy_404":
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				http.NotFound(w, r)
			case "too_large":
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "content_too_large", "message": "too large"})
			case "server_error":
				if retrySucceed.Load() {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"sort_key": 100, "id": "mem-1", "dataset_id": "ds1", "title": "条目一",
						"content": "重试后成功加载的正文", "mime_type": "text/markdown",
						"bytes_total": 30, "truncated": false,
					})
					return
				}
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "internal_error", "message": "temporary failure"})
			case "forbidden":
				w.WriteHeader(http.StatusForbidden)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "forbidden", "message": "access denied"})
			case "unauthorized":
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "unauthorized", "message": "token invalid"})
			}
		default:
			http.NotFound(w, r)
		}
	})}
	updates := make(chan func(), 64)
	a.Update = func(fn func()) { updates <- fn }
	a.RefreshProjectDirectory()
	drainReading(t, updates, func() bool { return a.access.Loaded && !a.access.Loading })
	a.syncReadingIdentity()

	// Seed Project A's 「记忆」tab and Project B's 「记忆」tab with loaded content.
	seedSiblingPanes := func() (*pane, *pane) {
		a.page, a.kind, a.project = "知识", "知识", 0
		kpA := a.state()
		kpA.Loaded = true
		itemA := Item{ID: "doc-a", Dataset: "ds1", Kind: "知识", Title: "项目A活跃记忆", Body: "活跃正文A", BodyLoaded: true, ReadingState: "ready"}
		kpA.Items = []Item{itemA}
		kpA.Selected = &kpA.Items[0]

		a.project = 1
		kpB := a.state()
		kpB.Loaded = true
		itemB := Item{ID: "doc-b", Dataset: "ds2", Kind: "知识", Title: "项目B活跃记忆", Body: "活跃正文B", BodyLoaded: true, ReadingState: "ready"}
		kpB.Items = []Item{itemB}
		kpB.Selected = &kpB.Items[0]

		a.project = 0
		a.kind = "遗忘盒子"
		return kpA, kpB
	}

	kpA, kpB := seedSiblingPanes()
	fp := a.state()

	// 1. 404 (not_found): single-item unavailable, NO InvalidateReading, NO s.Error, NO auto-loop, copy hidden.
	a.loadForgottenMemories(fp, false)
	drainReading(t, updates, func() bool { return fp.Loaded && !fp.Loading && !fp.Reading && fp.Selected != nil && fp.Selected.ReadingState == "unavailable" })
	requiref(t, fp.Error == "", "404 detail must not set list-level s.Error, got %q", fp.Error)
	requiref(t, listCalls.Load() == 1, "404 detail must not auto-loop list reload, got %d calls", listCalls.Load())
	requiref(t, fp.Selected.Body == "" && !fp.Selected.BodyLoaded && fp.Selected.ReadingError == "该记忆已不在遗忘盒子中，请刷新列表", "unexpected 404 state: %+v", fp.Selected)
	requiref(t, kpA.Selected != nil && kpA.Selected.BodyLoaded && kpA.Selected.Body == "活跃正文A", "404 in forgotten box must not invalidate sibling 记忆 tab")
	tt := ui.NewTester(a.View, 1200, 820)
	tt.Frame()
	assertHasText(t, tt, "该记忆已不在遗忘盒子中，请刷新列表", "刷新列表")
	requiref(t, !tt.HasText("复制正文"), "unavailable item must withdraw 复制正文 button")

	// 2. Bare 404 (legacy backend without detail route): distinguishes upgrade hint, still no loop or invalidation.
	detailMode.Store("legacy_404")
	a.selectForgottenMemory(fp, fp.Items[0])
	drainReading(t, updates, func() bool { return !fp.Reading && fp.Selected != nil && strings.Contains(fp.Selected.ReadingError, "当前后台暂不支持读取已遗忘记忆正文") })
	requiref(t, listCalls.Load() == 1 && fp.Error == "" && kpA.Selected != nil && kpA.Selected.BodyLoaded, "bare 404 must stay isolated")

	// 3. 413 Content Too Large: single-item unavailable, copy hidden, sibling intact.
	detailMode.Store("too_large")
	a.selectForgottenMemory(fp, fp.Items[0])
	drainReading(t, updates, func() bool { return !fp.Reading && fp.Selected != nil && fp.Selected.ReadingError == "该记忆正文超过读取大小上限，无法展示" })
	requiref(t, fp.Selected.ReadingState == "unavailable" && !fp.Selected.BodyLoaded && fp.Selected.Body == "", "unexpected 413 state: %+v", fp.Selected)
	requiref(t, fp.Error == "" && kpA.Selected != nil && kpA.Selected.BodyLoaded, "413 must not invalidate sibling tab")

	// 4. 5xx transient error: single-item error + 「重试读取」 recovers cleanly to ready!
	detailMode.Store("server_error")
	retrySucceed.Store(false)
	a.selectForgottenMemory(fp, fp.Items[0])
	drainReading(t, updates, func() bool { return !fp.Reading && fp.Selected != nil && fp.Selected.ReadingState == "error" })
	requiref(t, !fp.Selected.BodyLoaded && fp.Selected.Body == "" && fp.Selected.ReadingError != "", "unexpected 5xx state: %+v", fp.Selected)
	requiref(t, fp.Error == "" && kpA.Selected != nil && kpA.Selected.BodyLoaded, "5xx must not invalidate sibling tab")
	tt.Frame()
	assertHasText(t, tt, "正文读取失败", "重试读取")
	requiref(t, !tt.HasText("复制正文"), "5xx error state must hide 复制正文")

	retrySucceed.Store(true)
	clickProjectUI(t, tt, "重试读取")
	drainReading(t, updates, func() bool { return !fp.Reading && fp.Selected != nil && fp.Selected.BodyLoaded && fp.Selected.ReadingState == "ready" })
	requiref(t, fp.Selected.Body == "重试后成功加载的正文", "unexpected retried body: %q", fp.Selected.Body)
	tt.Frame()
	assertHasText(t, tt, "重试后成功加载的正文", "复制正文")

	// 5. 403 Forbidden: invalidates ds1 (fp + kpA), keeps ds2 (kpB) intact.
	detailMode.Store("forbidden")
	fp.Items[0].BodyLoaded, fp.Items[0].Body = false, ""
	a.selectForgottenMemory(fp, fp.Items[0])
	drainReading(t, updates, func() bool { return fp.Selected == nil && kpA.Selected == nil })
	requiref(t, kpA.Items[0].Body == "" && !kpA.Items[0].BodyLoaded, "403 must withdraw same-dataset sibling body")
	requiref(t, kpB.Selected != nil && kpB.Selected.BodyLoaded && kpB.Selected.Body == "活跃正文B", "403 on ds1 must not withdraw unrelated ds2")

	// 6. 401 Unauthorized: invalidates ALL datasets (including ds2).
	kpA, kpB = seedSiblingPanes()
	fp = a.state()
	fp.Loaded = true
	fp.Items = []Item{{ID: "mem-1", Dataset: "ds1", Kind: "遗忘盒子", Title: "条目一", ReadingState: "ready"}}
	detailMode.Store("unauthorized")
	a.selectForgottenMemory(fp, fp.Items[0])
	drainReading(t, updates, func() bool { return fp.Selected == nil && kpA.Selected == nil && kpB.Selected == nil })
	requiref(t, kpB.Items[0].Body == "" && !kpB.Items[0].BodyLoaded, "401 must withdraw cached bodies across all datasets")
}

func TestProjectForgottenBoxAppendPaginationErrorPolicy(t *testing.T) {
	var (
		appendStatus atomic.Int32
		appendCalls  atomic.Int32
		appendCode   atomic.Value
	)
	appendStatus.Store(http.StatusBadRequest)
	appendCode.Store("invalid_cursor")

	a := New(Config{
		Projects:       []Project{{ID: "p1", Name: "ProjectA", Dataset: "ds1"}},
		ProjectControl: readingControlConfig(t, "http://127.0.0.1:16544"),
	}, nil)
	a.Client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/projects":
			_ = json.NewEncoder(w).Encode(AccessDirectory{
				Revision: 1,
				Projects: []AccessProject{{ID: "p1", Name: "ProjectA", Dataset: "ds1", Status: "verified"}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/projects/p1/forgotten":
			if r.URL.Query().Get("cursor") == "" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items":       []map[string]any{{"sort_key": 100, "id": "mem-1", "title": "第一页"}},
					"next_cursor": "cur-2",
				})
				return
			}
			appendCalls.Add(1)
			code := int(appendStatus.Load())
			errCode, _ := appendCode.Load().(string)
			w.WriteHeader(code)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": errCode, "message": errCode})
		case r.Method == http.MethodGet && r.URL.Path == "/api/projects/p1/forgotten/mem-1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sort_key": 100, "id": "mem-1", "dataset_id": "ds1", "title": "第一页",
				"content": "已加载正文", "mime_type": "text/markdown", "bytes_total": 15, "truncated": false,
			})
		default:
			http.NotFound(w, r)
		}
	})}
	updates := make(chan func(), 64)
	a.Update = func(fn func()) { updates <- fn }
	a.RefreshProjectDirectory()
	drainReading(t, updates, func() bool { return a.access.Loaded && !a.access.Loading })
	a.page, a.kind, a.project = "知识", "遗忘盒子", 0
	fp := a.state()

	a.loadForgottenMemories(fp, false)
	drainReading(t, updates, func() bool { return fp.Loaded && fp.Selected != nil && fp.Selected.BodyLoaded && fp.More })

	// 400 invalid_cursor on pagination append sets s.Error, keeps loaded body, and stops render-time retry storm.
	a.appendForgottenMemories(fp)
	drainReading(t, updates, func() bool { return !fp.ForgottenAppending && fp.Error != "" })
	requiref(t, fp.Selected != nil && fp.Selected.BodyLoaded && fp.Selected.Body == "已加载正文", "400 on pagination append must not invalidate reading")
	requiref(t, strings.Contains(fp.Error, "分页游标已失效"), "expected humanized invalid_cursor error, got %q", fp.Error)

	// Simulate user scrolled to bottom across multiple frames: s.Error guard MUST prevent repeat append requests.
	callsBeforeFrames := appendCalls.Load()
	fp.ListScroll.MaxY, fp.ListScroll.Y = 400, 400
	tt := ui.NewTester(a.View, 1200, 820)
	tt.Frame()
	tt.Frame()
	requiref(t, appendCalls.Load() == callsBeforeFrames, "render frames retried failed append in tight loop: before=%d after=%d", callsBeforeFrames, appendCalls.Load())
	assertHasText(t, tt, "读取未完成", "重试读取")

	// 500 on pagination append also sets s.Error without withdrawing loaded body or looping.
	fp.Error = ""
	appendStatus.Store(http.StatusInternalServerError)
	appendCode.Store("internal_error")
	a.appendForgottenMemories(fp)
	drainReading(t, updates, func() bool { return !fp.ForgottenAppending && fp.Error != "" })
	requiref(t, fp.Selected != nil && fp.Selected.BodyLoaded && fp.Selected.Body == "已加载正文", "500 on pagination append must not invalidate reading")
	callsBeforeFrames = appendCalls.Load()
	fp.ListScroll.MaxY, fp.ListScroll.Y = 400, 400
	tt.Frame()
	tt.Frame()
	requiref(t, appendCalls.Load() == callsBeforeFrames, "500 append error retried in tight loop: before=%d after=%d", callsBeforeFrames, appendCalls.Load())

	// 403 on pagination append MUST invalidate dataset reading.
	fp.Error = ""
	appendStatus.Store(http.StatusForbidden)
	appendCode.Store("forbidden")
	a.appendForgottenMemories(fp)
	drainReading(t, updates, func() bool { return !fp.ForgottenAppending && fp.Selected == nil })
	requiref(t, fp.Items[0].Body == "" && !fp.Items[0].BodyLoaded, "403 on pagination append must withdraw dataset body")
}

func TestProjectForgottenBoxList401GlobalInvalidationNoLoop(t *testing.T) {
	var listCalls atomic.Int32
	a := New(Config{
		Projects: []Project{
			{ID: "p1", Name: "ProjectA", Dataset: "ds1"},
			{ID: "p2", Name: "ProjectB", Dataset: "ds2"},
		},
		ProjectControl: readingControlConfig(t, "http://127.0.0.1:16546"),
	}, nil)
	a.Client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/api/projects" {
			_ = json.NewEncoder(w).Encode(AccessDirectory{
				Revision: 1,
				Projects: []AccessProject{
					{ID: "p1", Name: "ProjectA", Dataset: "ds1", Status: "verified"},
					{ID: "p2", Name: "ProjectB", Dataset: "ds2", Status: "verified"},
				},
			})
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/api/projects/p1/forgotten" {
			listCalls.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "unauthorized", "message": "token revoked"})
			return
		}
		http.NotFound(w, r)
	})}
	updates := make(chan func(), 64)
	a.Update = func(fn func()) { updates <- fn }
	a.RefreshProjectDirectory()
	drainReading(t, updates, func() bool { return a.access.Loaded && !a.access.Loading })
	a.syncReadingIdentity()

	// Seed Project B's knowledge tab with cached body before Project A hits 401.
	a.page, a.kind, a.project = "知识", "知识", 1
	kpB := a.state()
	kpB.Loaded = true
	kpB.Items = []Item{{ID: "doc-b", Dataset: "ds2", Kind: "知识", Title: "项目B记忆", Body: "敏感正文B", BodyLoaded: true, ReadingState: "ready"}}
	kpB.Selected = &kpB.Items[0]

	// Switch to Project A's forgotten box (initial load, !Loaded, Selected==nil) -> 401 must withdraw Project B globally.
	a.page, a.kind, a.project = "知识", "遗忘盒子", 0
	fpA := a.state()
	a.loadForgottenMemories(fpA, false)
	drainReading(t, updates, func() bool { return listCalls.Load() == 1 && !fpA.Loading && fpA.Error != "" })

	requiref(t, kpB.Selected == nil && kpB.Items[0].Body == "" && !kpB.Items[0].BodyLoaded, "list 401 on Project A must globally withdraw Project B body: selected=%+v item=%+v", kpB.Selected, kpB.Items[0])

	// Rendering frames must NOT re-trigger list fetch in a loop when !Loaded && Selected == nil.
	tt := ui.NewTester(a.View, 1200, 820)
	tt.Frame()
	tt.Frame()
	requiref(t, listCalls.Load() == 1, "list 401 must not trigger render-time retry loop, got %d calls", listCalls.Load())
}

func TestProjectForgottenBoxLegacy404CancelsInFlightDetailRead(t *testing.T) {
	detailStarted := make(chan struct{}, 1)
	releaseDetail := make(chan struct{}, 1)
	var returnLegacy404 atomic.Bool

	a := New(Config{
		Projects:       []Project{{ID: "p1", Name: "ProjectA", Dataset: "ds1"}},
		ProjectControl: readingControlConfig(t, "http://127.0.0.1:16547"),
	}, nil)
	a.Client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/projects":
			_ = json.NewEncoder(w).Encode(AccessDirectory{
				Revision: 1,
				Projects: []AccessProject{{ID: "p1", Name: "ProjectA", Dataset: "ds1", Status: "verified"}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/projects/p1/forgotten":
			if returnLegacy404.Load() {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items":       []map[string]any{{"sort_key": 100, "id": "mem-1", "title": "旧记忆"}},
				"next_cursor": "",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/projects/p1/forgotten/mem-1":
			select {
			case detailStarted <- struct{}{}:
			default:
			}
			<-releaseDetail
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sort_key": 100, "id": "mem-1", "dataset_id": "ds1", "title": "旧记忆",
				"content": "延迟到达的详情正文", "mime_type": "text/markdown", "bytes_total": 27, "truncated": false,
			})
		default:
			http.NotFound(w, r)
		}
	})}
	updates := make(chan func(), 64)
	a.Update = func(fn func()) { updates <- fn }
	a.access.Loaded = true
	a.syncReadingIdentity()
	a.page, a.kind, a.project = "知识", "遗忘盒子", 0
	fp := a.state()

	// Load list -> auto-selects mem-1 and blocks in detail fetch (fp.Reading == true).
	a.loadForgottenMemories(fp, false)
	drainReading(t, updates, func() bool { return fp.Loaded && fp.Reading && fp.Selected != nil })
	<-detailStarted

	// Concurrent list refresh returns bare 404 (legacy backend) while detail read is in flight.
	returnLegacy404.Store(true)
	a.loadForgottenMemories(fp, false)
	drainReading(t, updates, func() bool { return !fp.Loading && fp.ForgottenUnsupported })
	requiref(t, !fp.Reading && fp.Selected == nil && len(fp.Items) == 0, "legacy 404 must cancel in-flight detail read and clear selection: reading=%v selected=%+v items=%d", fp.Reading, fp.Selected, len(fp.Items))

	// Release the stale in-flight detail response and verify it is fenced out cleanly.
	releaseDetail <- struct{}{}
	for len(updates) > 0 {
		(<-updates)()
	}
	requiref(t, !fp.Reading && fp.Selected == nil && len(fp.Items) == 0, "stale detail callback bypassed fence after legacy 404: reading=%v selected=%+v", fp.Reading, fp.Selected)
}

func TestProjectForgottenBoxCrossProjectSwitchFence(t *testing.T) {
	detailStarted := make(chan struct{}, 1)
	releaseDetail := make(chan struct{}, 1)

	a := New(Config{
		Projects: []Project{
			{ID: "p1", Name: "ProjectA", Dataset: "ds1"},
			{ID: "p2", Name: "ProjectB", Dataset: "ds2"},
		},
		ProjectControl: readingControlConfig(t, "http://127.0.0.1:16545"),
	}, nil)
	a.Client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/projects":
			_ = json.NewEncoder(w).Encode(AccessDirectory{
				Revision: 1,
				Projects: []AccessProject{
					{ID: "p1", Name: "ProjectA", Dataset: "ds1", Status: "verified"},
					{ID: "p2", Name: "ProjectB", Dataset: "ds2", Status: "verified"},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/projects/p1/forgotten/mem-a":
			select {
			case detailStarted <- struct{}{}:
			default:
			}
			<-releaseDetail
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sort_key": 100, "id": "mem-a", "dataset_id": "ds1", "title": "项目A旧记忆",
				"content": "来自项目A的延迟正文", "mime_type": "text/markdown", "bytes_total": 30, "truncated": false,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/projects/p2/forgotten":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items":       []map[string]any{{"sort_key": 200, "id": "mem-b", "title": "项目B旧记忆"}},
				"next_cursor": "",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/projects/p2/forgotten/mem-b":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sort_key": 200, "id": "mem-b", "dataset_id": "ds2", "title": "项目B旧记忆",
				"content": "项目B专属正文", "mime_type": "text/markdown", "bytes_total": 21, "truncated": false,
			})
		default:
			http.NotFound(w, r)
		}
	})}
	updates := make(chan func(), 64)
	a.Update = func(fn func()) { updates <- fn }
	a.RefreshProjectDirectory()
	drainReading(t, updates, func() bool { return a.access.Loaded && !a.access.Loading })
	a.syncReadingIdentity()

	// Start detail read on Project A.
	a.page, a.kind, a.project = "知识", "遗忘盒子", 0
	fpA := a.state()
	fpA.Loaded = true
	fpA.Items = []Item{{ID: "mem-a", Dataset: "ds1", Kind: "遗忘盒子", Title: "项目A旧记忆", ReadingState: "ready"}}
	a.selectForgottenMemory(fpA, fpA.Items[0])
	<-detailStarted

	// Switch to Project B while Project A detail is still in flight.
	a.navigateKind("知识", 1, "遗忘盒子")
	fpB := a.state()
	a.loadForgottenMemories(fpB, false)
	releaseDetail <- struct{}{}

	drainReading(t, updates, func() bool { return fpB.Loaded && fpB.Selected != nil && fpB.Selected.BodyLoaded && !fpB.Reading })
	for len(updates) > 0 {
		(<-updates)()
	}

	// Project A's stale response must be fenced out, and Project B must show only Project B's content.
	requiref(t, !fpA.Items[0].BodyLoaded && fpA.Items[0].Body == "", "stale Project A response bypassed fence: %+v", fpA.Items[0])
	requiref(t, fpB.Selected != nil && fpB.Selected.ID == "mem-b" && fpB.Selected.Body == "项目B专属正文", "Project B pane polluted: %+v", fpB.Selected)
}

func TestProjectForgottenReplacementHoverPreviewAndNavigation(t *testing.T) {
	var anchorQueried atomic.Value
	a := New(Config{
		Projects:       []Project{{ID: "p", Name: "Memlane", Dataset: "ds"}},
		ProjectControl: readingControlConfig(t, "http://127.0.0.1:16549"),
	}, nil)
	a.Client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/projects":
			_ = json.NewEncoder(w).Encode(AccessDirectory{
				Revision: 1,
				Projects: []AccessProject{{ID: "p", Name: "Memlane", Dataset: "ds", Status: "verified"}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/projects/p/forgotten":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{"sort_key": 300, "id": "mem-v1", "title": "v1 旧结论", "superseded_by_id": "mem-v2"},
					{"sort_key": 200, "id": "mem-v2", "title": "v2 中间结论", "superseded_by_id": "mem-v3"},
				},
				"next_cursor": "",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/projects/p/forgotten/mem-v1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sort_key":              300,
				"id":                    "mem-v1",
				"dataset_id":            "ds",
				"title":                 "v1 旧结论",
				"content":               "第一版结论正文。",
				"mime_type":             "text/markdown",
				"effective_date":        "2026-12-01",
				"superseded_by_id":      "mem-v2",
				"superseded_by_title":   "v2 中间结论",
				"superseded_by_content": "第二版中间结论完整正文。",
				"superseded_by_state":   "superseded",
				"superseded_by_date":    "2026-12-05",
				"bytes_total":           21,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/projects/p/forgotten/mem-v2":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sort_key":              200,
				"id":                    "mem-v2",
				"dataset_id":            "ds",
				"title":                 "v2 中间结论",
				"content":               "第二版中间结论完整正文。",
				"mime_type":             "text/markdown",
				"effective_date":        "2026-12-05",
				"superseded_by_id":      "mem-v3",
				"superseded_by_title":   "v3 当前生效结论",
				"superseded_by_content": "第三版最终生效的完整新记忆内容（IdleTimeout 放宽至 25s）。",
				"superseded_by_state":   "active",
				"superseded_by_date":    "2026-12-11",
				"bytes_total":           36,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/knowledge":
			if anchor := r.URL.Query().Get("anchor_doc_id"); anchor != "" {
				anchorQueried.Store(anchor)
			}
			_ = json.NewEncoder(w).Encode(api.KnowledgePage{
				Items: []api.CatalogItem{{
					DocID:         "mem-v3",
					DocumentID:    "mem-v3",
					DatasetID:     "ds",
					Title:         "v3 当前生效结论",
					DocLabel:      "v3 当前生效结论",
					EffectiveDate: "2026-12-11",
					Kind:          "knowledge",
					MemoryKind:    "memory",
				}},
				TotalFiltered: 1,
				TotalCount:    1,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/knowledge/ds/mem-v3/body":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"document_id": "mem-v3",
				"dataset_id":  "ds",
				"content":     "第三版最终生效的完整新记忆内容（IdleTimeout 放宽至 25s）。",
			})
		default:
			http.NotFound(w, r)
		}
	})}
	updates := make(chan func(), 64)
	a.Update = func(fn func()) { updates <- fn }
	a.RefreshProjectDirectory()
	drainReading(t, updates, func() bool { return a.access.Loaded && !a.access.Loading })

	a.page, a.kind, a.project = "知识", "遗忘盒子", 0
	fp := a.state()
	a.loadForgottenMemories(fp, false)
	drainReading(t, updates, func() bool { return fp.Loaded && fp.Selected != nil && fp.Selected.BodyLoaded && !fp.Reading })

	tt := ui.NewTester(a.View, 1200, 820)
	tt.Frame()
	assertHasText(t, tt, "v1 旧结论", "v2 中间结论", "（后续已更新）")

	// 1. Hovering over 替代记忆 opens floating preview after 300ms HoverIntent delay.
	linkRect, ok := tt.Find("查看替代记忆")
	require(t, ok, "missing 查看替代记忆 button")
	tt.Move(linkRect.X+linkRect.W/2, linkRect.Y+linkRect.H/2)
	tt.Frame()
	require(t, !a.forgottenPopover.PopoverOpen, "popover opened before 300ms hover intent delay")
	drainReading(t, updates, func() bool { return a.forgottenPopover.PopoverOpen })
	tt.Frame()
	assertHasText(t, tt, "已遗忘 · 后续已更新", "第二版中间结论完整正文。", "在遗忘盒子中查看")

	// 2. Clicking replacement whose state is superseded navigates in-place inside 遗忘盒子 to mem-v2.
	clickProjectUI(t, tt, "查看替代记忆")
	drainReading(t, updates, func() bool {
		return fp.Selected != nil && fp.Selected.ID == "mem-v2" && fp.Selected.BodyLoaded && !fp.Reading
	})
	tt.Frame()
	require(t, a.kind == "遗忘盒子" && !a.forgottenPopover.PopoverOpen, "expected in-place forgotten navigation and closed popover")
	assertHasText(t, tt, "v2 中间结论", "v3 当前生效结论")

	// 3. Hovering on mem-v2's active replacement previews full active memory body, and clicking jumps to 记忆 tab.
	linkRect2, ok := tt.Find("查看替代记忆")
	require(t, ok, "missing 查看替代记忆 button on mem-v2")
	tt.Move(linkRect2.X+linkRect2.W/2, linkRect2.Y+linkRect2.H/2)
	tt.Frame()
	drainReading(t, updates, func() bool { return a.forgottenPopover.PopoverOpen })
	tt.Frame()
	assertHasText(t, tt, "新记忆", "2026-12-11", "第三版最终生效的完整新记忆内容（IdleTimeout 放宽至 25s）。", "在「记忆」中打开")

	clickProjectUI(t, tt, "在「记忆」中打开")
	kp := a.state()
	drainReading(t, updates, func() bool { return a.kind == "知识" && kp.Loaded && !kp.Loading && kp.Selected != nil })
	tt.Frame()
	requiref(t, a.kind == "知识" && kp.Selected.ID == "mem-v3" && anchorQueried.Load() == "mem-v3",
		"expected jump to active memory mem-v3 in 记忆 tab, got kind=%q selected=%+v anchor=%v", a.kind, kp.Selected, anchorQueried.Load())
}
