package app

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/egoist/mygo/ui"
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

	if s.Error != "" || !s.ForgottenUnsupported || len(s.Items) != 0 {
		t.Fatalf("legacy 404 did not degrade cleanly: err=%q unsupported=%v items=%d", s.Error, s.ForgottenUnsupported, len(s.Items))
	}

	tt := ui.NewTester(a.View, 1200, 820)
	tt.Frame()
	if !tt.HasText("遗忘盒子") || !tt.HasText("暂无已遗忘记忆") {
		t.Fatalf("expected calm empty state for 404 legacy backend, texts=%v", tt.Texts())
	}
	if tt.HasText("读取未完成") {
		t.Fatalf("404 legacy backend must not show an error banner")
	}
}

func TestProjectForgottenBoxViewAndRestoreConfirmation(t *testing.T) {
	var (
		restored       atomic.Bool
		knowledgeCalls atomic.Int32
		forgottenCalls atomic.Int32
		restoreCalls   atomic.Int32
	)
	a := New(Config{
		Projects:       []Project{{ID: "p", Name: "Memlane", Dataset: "ds"}},
		ProjectControl: readingControlConfig(t, "http://127.0.0.1:16542"),
	}, nil)
	a.Client.HTTP = &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/capabilities":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"reading_contract": "catalog-cursor-v1",
				"features":         map[string]bool{"async_capture": true},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/projects":
			_ = json.NewEncoder(w).Encode(AccessDirectory{
				Revision: 1,
				Projects: []AccessProject{{ID: "p", Name: "Memlane", Dataset: "ds", Status: "verified"}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/projects/p":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "p", "project_id": "p", "name": "Memlane", "dataset_id": "ds"})
		case r.Method == http.MethodGet && r.URL.Path == "/api/projects/p/forgotten":
			forgottenCalls.Add(1)
			if restored.Load() {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items":       []any{},
					"next_cursor": "",
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{"sort_key": 100, "id": "mem-old", "title": "旧结论：默认使用模型 A", "superseded_by_id": "mem-new"},
				},
				"next_cursor": "",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/knowledge/ds/mem-old/body":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"dataset_id":  "ds",
				"document_id": "mem-old",
				"content":     "项目默认提炼模型曾设置为 A，后续已被 B 替代。",
				"mime_type":   "text/markdown",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/projects/p/forgotten/mem-old/restore":
			restoreCalls.Add(1)
			restored.Store(true)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "memory_id": "mem-old"})
		case r.Method == http.MethodGet && (r.URL.Path == "/api/knowledge" || strings.HasSuffix(r.URL.Path, "/knowledge")):
			knowledgeCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"project_id":     "p",
				"dataset_id":     "ds",
				"total_filtered": 1,
				"items": []map[string]any{
					{"doc_id": "mem-old", "document_id": "mem-old", "dataset_id": "ds", "project_id": "p", "kind": "knowledge", "title": "旧结论：默认使用模型 A"},
				},
			})
		default:
			http.NotFound(w, r)
		}
	})}
	updates := make(chan func(), 64)
	a.Update = func(fn func()) { updates <- fn }
	a.RefreshProjectDirectory()
	drainReading(t, updates, func() bool { return a.access.Loaded && !a.access.Loading })
	a.page, a.kind, a.project = "知识", "知识", 0

	// Mark knowledge pane initialized so restore triggers its refresh immediately.
	kp := a.state()
	kp.Knowledge.Initialized = true
	kp.Loaded = true

	// Switch to 「遗忘盒子」 tab.
	a.switchProjectKind("遗忘盒子")
	fp := a.state()
	drainReading(t, updates, func() bool { return fp.Loaded && !fp.Loading && fp.Selected != nil && fp.Selected.BodyLoaded })

	if len(fp.Items) != 1 || fp.Selected.ID != "mem-old" || !strings.Contains(fp.Selected.Body, "模型曾设置为 A") {
		t.Fatalf("unexpected forgotten box state: items=%+v selected=%+v", fp.Items, fp.Selected)
	}

	tt := ui.NewTester(a.View, 1200, 820)
	tt.Frame()
	if !tt.HasText("旧结论：默认使用模型 A") || !tt.HasText("恢复记忆") || !tt.HasText("已被新结论替代") {
		t.Fatalf("forgotten box UI missing expected content: %v", tt.Texts())
	}

	// Click 「恢复记忆」 -> must open secondary confirmation dialog (does not restore immediately).
	clickProjectUI(t, tt, "恢复已遗忘记忆")
	tt.Frame()
	if restoreCalls.Load() != 0 {
		t.Fatal("restore executed before secondary confirmation")
	}
	if a.projectUI.RestoreTarget == nil || !tt.HasText("确认恢复") {
		t.Fatalf("secondary confirmation dialog did not open: target=%+v", a.projectUI.RestoreTarget)
	}

	// Confirm restore -> executes POST /restore and immediately refreshes both forgotten and knowledge lists.
	clickProjectUI(t, tt, "确认恢复已遗忘记忆")
	drainReading(t, updates, func() bool {
		return restoreCalls.Load() == 1 && !a.projectUI.RestoreBusy && a.projectUI.RestoreTarget == nil &&
			forgottenCalls.Load() >= 2 && knowledgeCalls.Load() >= 1 && len(fp.Items) == 0
	})
}

func TestProjectForgottenBoxRestoreCrossProjectSwitchNoPollution(t *testing.T) {
	restoreStarted := make(chan struct{}, 1)
	releaseRestore := make(chan struct{}, 1)

	var (
		p2ForgottenCalls atomic.Int32
		p2KnowledgeCalls atomic.Int32
	)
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
		case r.Method == http.MethodGet && r.URL.Path == "/v1/projects":
			_ = json.NewEncoder(w).Encode(AccessDirectory{
				Revision: 1,
				Projects: []AccessProject{
					{ID: "p1", Name: "ProjectA", Dataset: "ds1", Status: "verified"},
					{ID: "p2", Name: "ProjectB", Dataset: "ds2", Status: "verified"},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/projects/p1/forgotten/mem-a/restore":
			select {
			case restoreStarted <- struct{}{}:
			default:
			}
			<-releaseRestore
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "memory_id": "mem-a"})
		case r.Method == http.MethodGet && r.URL.Path == "/api/projects/p2/forgotten":
			p2ForgottenCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{"sort_key": 200, "id": "mem-b-leak", "title": "项目 B 遗忘记忆"},
				},
				"next_cursor": "",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/knowledge" && r.URL.Query().Get("project_id") == "p2":
			p2KnowledgeCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"project_id": "p2", "dataset_id": "ds2", "total_filtered": 1,
				"items": []map[string]any{
					{"doc_id": "doc-b-leak", "document_id": "doc-b-leak", "dataset_id": "ds2", "project_id": "p2", "kind": "knowledge", "title": "项目 B 记忆"},
				},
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

	// Seed Project A's knowledge and forgotten panes.
	a.page, a.kind, a.project = "知识", "知识", 0
	kpA := a.state()
	kpA.Loaded = true
	kpA.Knowledge.Initialized = true
	kpA.Knowledge.CheckedVersion = "v1"
	kpA.Items = []Item{{ID: "doc-a", Dataset: "ds1", Kind: "知识", Title: "项目 A 记忆"}}

	a.kind = "遗忘盒子"
	fpA := a.state()
	fpA.Loaded = true
	targetA := Item{ID: "mem-a", Dataset: "ds1", Kind: "遗忘盒子", Title: "项目 A 旧记忆"}
	fpA.Items = []Item{targetA}
	fpA.Selected = &fpA.Items[0]
	a.projectUI.RestoreTarget = &targetA

	// Trigger restore on Project A, then switch to Project B while POST /restore is in flight.
	a.restoreForgottenMemory(fpA, targetA)
	<-restoreStarted

	a.project = 1
	a.kind = "管理" // stay on Project B without auto-triggering p2 forgotten/knowledge reads
	releaseRestore <- struct{}{}

	drainReading(t, updates, func() bool { return !a.projectUI.RestoreBusy && a.projectUI.RestoreTarget == nil })

	// Drain any straggler callbacks to ensure zero cross-project fetches were launched.
	for len(updates) > 0 {
		(<-updates)()
	}
	if p2ForgottenCalls.Load() != 0 || p2KnowledgeCalls.Load() != 0 {
		t.Fatalf("cross-project restore triggered Project B loads into Project A panes: forgotten=%d knowledge=%d",
			p2ForgottenCalls.Load(), p2KnowledgeCalls.Load())
	}
	if fpA.Loaded || len(fpA.Items) != 0 || fpA.Selected != nil {
		t.Fatalf("Project A forgotten pane was not invalidated cleanly: loaded=%v items=%+v selected=%+v",
			fpA.Loaded, fpA.Items, fpA.Selected)
	}
	if kpA.Loaded || kpA.Knowledge.Initialized || kpA.Knowledge.CheckedVersion != "" {
		t.Fatalf("Project A knowledge pane was not invalidated for reload on return: loaded=%v init=%v ver=%q",
			kpA.Loaded, kpA.Knowledge.Initialized, kpA.Knowledge.CheckedVersion)
	}
	for _, row := range kpA.Items {
		if row.Dataset == "ds2" {
			t.Fatalf("Project A knowledge pane polluted with Project B item: %+v", row)
		}
	}
}
