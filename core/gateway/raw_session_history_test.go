package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
)

type fakeSessionHistoryEngine struct {
	*fakeEngine
	cache      map[engine.SessionRef]engine.SessionCacheInfo
	history    engine.SessionHistoryResult
	historyErr map[string]error
	histories  map[string]engine.SessionHistoryResult
	readCalls  []string
}

func (f *fakeSessionHistoryEngine) HydrateSessionsFromCache(_ context.Context, refs []engine.SessionRef) (map[engine.SessionRef]engine.SessionCacheInfo, error) {
	out := make(map[engine.SessionRef]engine.SessionCacheInfo, len(refs))
	for _, ref := range refs {
		ref.DatasetID = "" // Match Cognee cache keys.
		if info, ok := f.cache[ref]; ok {
			out[ref] = info
		}
	}
	return out, nil
}

func (f *fakeSessionHistoryEngine) ReadSessionHistory(_ context.Context, req engine.SessionHistoryRequest) (engine.SessionHistoryResult, error) {
	f.readCalls = append(f.readCalls, req.SessionID)
	if err, ok := f.historyErr[req.SessionID]; ok {
		return engine.SessionHistoryResult{}, err
	}
	out := f.history
	if h, ok := f.histories[req.SessionID]; ok {
		out = h
	}
	qaEnd := min(len(out.QAs), req.QAOffset+req.Limit)
	traceEnd := min(len(out.Traces), req.TraceOffset+req.Limit)
	if req.QAOffset < len(out.QAs) {
		out.QAs = out.QAs[req.QAOffset:qaEnd]
	} else {
		out.QAs = []engine.SessionQA{}
	}
	if req.TraceOffset < len(out.Traces) {
		out.Traces = out.Traces[req.TraceOffset:traceEnd]
	} else {
		out.Traces = []engine.SessionTrace{}
	}
	return out, nil
}

func TestRawRecordsHydratesCacheAndServesSessionHistory(t *testing.T) {
	ctx := context.Background()
	var histEng *fakeSessionHistoryEngine
	s, store, _ := testServer(t, func(c *Config) {
		base := c.Engine.(*fakeEngine)
		histEng = &fakeSessionHistoryEngine{
			fakeEngine: base,
			cache: map[engine.SessionRef]engine.SessionCacheInfo{
				{UserID: "u1", SessionID: "antigravity-s1"}: {Label: "重构目标与边界", MsgCount: 4, ToolCalls: 26},
			},
			history: engine.SessionHistoryResult{
				Label:     "重构目标与边界",
				MsgCount:  2,
				ToolCalls: 1,
				QAs: []engine.SessionQA{
					{ID: "q1", Question: "重构目标与边界", Answer: "高内聚低耦合"},
					{ID: "q2", Question: "如何验证", Answer: "实机验收"},
				},
				Traces: []engine.SessionTrace{
					{ID: "t1", Name: "Bash", Status: "success", Params: json.RawMessage(`{"command":"go test"}`), Result: json.RawMessage(`"ok"`)},
				},
			},
		}
		c.Engine = histEng
	})

	must(t, store.UpsertCatalogSession(ctx, domain.CatalogSession{
		DatasetID: "ds", SessionID: "antigravity-s1", UserID: "u1",
		LastActivityAt: "2026-11-26T03:00:00Z", IsTopLevel: true, SortTSDescKey: -100,
	}))
	must(t, store.UpsertCatalogSession(ctx, domain.CatalogSession{
		DatasetID: "ds", SessionID: "antigravity-empty", UserID: "u1",
		LastActivityAt: "2026-11-26T02:00:00Z", IsTopLevel: true, SortTSDescKey: -50,
	}))

	rawRec := manage(t, s, "GET", "/v1/projects/p/raw-records?kind=session&limit=10", "", 200)
	var raw map[string]any
	must(t, json.Unmarshal(rawRec.Body.Bytes(), &raw))
	if raw["cache_ready"] != true {
		t.Fatalf("expected cache_ready=true, got %+v", raw)
	}
	items, _ := raw["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("expected 2 sessions, got %+v", raw)
	}
	first := items[0].(map[string]any)["session"].(map[string]any)
	if first["label"] != "重构目标与边界" || first["msg_count"] != float64(4) || first["tool_calls"] != float64(26) {
		t.Fatalf("expected hydrated session metadata, got %+v", first)
	}
	second := items[1].(map[string]any)["session"].(map[string]any)
	if label, _ := second["label"].(string); label != "" {
		t.Fatalf("expected empty label when cache has no question (not raw session_id), got %q", label)
	}

	histRec := manage(t, s, "GET", "/v1/raw-records/session-history?dataset_id=ds&session_id=antigravity-s1&user_id=u1&qa_offset=0&trace_offset=0&limit=20", "", 200)
	var hist map[string]any
	must(t, json.Unmarshal(histRec.Body.Bytes(), &hist))
	if hist["history_paging"] != true || hist["page_limit"] != float64(20) || hist["msg_count"] != float64(2) || hist["tool_calls"] != float64(1) {
		t.Fatalf("unexpected history envelope: %+v", hist)
	}
	if hist["label"] != "重构目标与边界" || hist["qa_more"] != false || hist["trace_more"] != false {
		t.Fatalf("unexpected history fields: %+v", hist)
	}
	qas, _ := hist["qas"].([]any)
	traces, _ := hist["traces"].([]any)
	if len(qas) != 2 || len(traces) != 1 {
		t.Fatalf("expected 2 qas and 1 trace, got qas=%d traces=%d", len(qas), len(traces))
	}
}

func TestRawRecordsChildrenPreviewAndSubagentHistory(t *testing.T) {
	ctx := context.Background()
	s, store, _ := testServer(t, func(c *Config) {
		base := c.Engine.(*fakeEngine)
		c.Engine = &fakeSessionHistoryEngine{
			fakeEngine: base,
			cache: map[engine.SessionRef]engine.SessionCacheInfo{
				{UserID: "u1", SessionID: "parent-many"}: {Label: "主会话规划", MsgCount: 3, ToolCalls: 5},
				{UserID: "u1", SessionID: "child-1"}:     {Label: "子任务 1", MsgCount: 1, ToolCalls: 4},
				{UserID: "u2", SessionID: "child-2"}:     {Label: "跨用户子任务", MsgCount: 0, ToolCalls: 8},
				{UserID: "u1", SessionID: "child-3"}:     {Label: "子任务 3", MsgCount: 1, ToolCalls: 1},
				{UserID: "u1", SessionID: "child-4"}:     {Label: "子任务 4", MsgCount: 0, ToolCalls: 2},
				{UserID: "u1", SessionID: "child-5"}:     {Label: "子任务 5", MsgCount: 0, ToolCalls: 3},
				{UserID: "u1", SessionID: "child-6"}:     {Label: "子任务 6", MsgCount: 0, ToolCalls: 1},
				{UserID: "u1", SessionID: "parent-few"}:  {Label: "小主会话", MsgCount: 1, ToolCalls: 0},
				{UserID: "u1", SessionID: "few-child-1"}: {Label: "唯一子会话", MsgCount: 1, ToolCalls: 2},
				{UserID: "u1", SessionID: "orphan-1"}:    {Label: "孤立子会话", MsgCount: 0, ToolCalls: 6},
			},
			history: engine.SessionHistoryResult{Label: "主会话规划", MsgCount: 1, ToolCalls: 1},
		}
	})

	// Parent with 6 children (exceeds preview limit of 5).
	must(t, store.UpsertCatalogSession(ctx, domain.CatalogSession{
		DatasetID: "ds", SessionID: "parent-many", UserID: "u1",
		LastActivityAt: "2026-11-26T05:00:00Z", IsTopLevel: true, ChildCount: 6, SortTSDescKey: -500,
	}))
	for i, child := range []struct {
		id, user, role string
		sortKey        int64
	}{
		{"child-1", "u1", "research", -490},
		{"child-2", "u2", "worker", -480},
		{"child-3", "u1", "reviewer", -470},
		{"child-4", "u1", "worker", -460},
		{"child-5", "u1", "worker", -450},
		{"child-6", "u1", "worker", -440},
	} {
		_ = i
		must(t, store.UpsertCatalogSession(ctx, domain.CatalogSession{
			DatasetID: "ds", SessionID: child.id, UserID: child.user,
			ParentSessionID: "parent-many", RootSessionID: "parent-many", SubagentRole: child.role,
			NestingDepth: 1, IsTopLevel: false, SortTSDescKey: child.sortKey,
		}))
	}
	// Parent with 1 child (within preview limit -> children_has_more=false).
	must(t, store.UpsertCatalogSession(ctx, domain.CatalogSession{
		DatasetID: "ds", SessionID: "parent-few", UserID: "u1",
		LastActivityAt: "2026-11-26T04:00:00Z", IsTopLevel: true, ChildCount: 1, SortTSDescKey: -300,
	}))
	must(t, store.UpsertCatalogSession(ctx, domain.CatalogSession{
		DatasetID: "ds", SessionID: "few-child-1", UserID: "u1",
		ParentSessionID: "parent-few", RootSessionID: "parent-few", SubagentRole: "helper",
		NestingDepth: 1, IsTopLevel: false, SortTSDescKey: -290,
	}))
	// Orphan subagent stays top-level and is still marked is_subagent=true.
	must(t, store.UpsertCatalogSession(ctx, domain.CatalogSession{
		DatasetID: "ds", SessionID: "orphan-1", UserID: "u1",
		ParentSessionID: "missing-parent", SubagentRole: "explorer",
		NestingDepth: 1, IsTopLevel: true, SortTSDescKey: -100,
	}))

	rawRec := manage(t, s, "GET", "/v1/projects/p/raw-records?kind=session&limit=10", "", 200)
	var raw map[string]any
	must(t, json.Unmarshal(rawRec.Body.Bytes(), &raw))
	items, _ := raw["items"].([]any)
	if len(items) != 3 {
		t.Fatalf("expected 3 top-level items (parent-many, parent-few, orphan-1), got %d: %+v", len(items), items)
	}

	parentMany := items[0].(map[string]any)["session"].(map[string]any)
	previewMany, _ := parentMany["children_preview"].([]any)
	if parentMany["child_count"] != float64(6) || parentMany["children_has_more"] != true || len(previewMany) != 5 {
		t.Fatalf("parent-many preview mismatch: %+v", parentMany)
	}
	firstChild := previewMany[0].(map[string]any)
	secondChild := previewMany[1].(map[string]any)
	if firstChild["session_id"] != "child-1" || firstChild["label"] != "子任务 1" || firstChild["tool_calls"] != float64(4) || firstChild["is_subagent"] != true {
		t.Fatalf("first preview child = %+v", firstChild)
	}
	if secondChild["session_id"] != "child-2" || secondChild["label"] != "跨用户子任务" || secondChild["tool_calls"] != float64(8) {
		t.Fatalf("second preview child = %+v", secondChild)
	}

	parentFew := items[1].(map[string]any)["session"].(map[string]any)
	previewFew, _ := parentFew["children_preview"].([]any)
	if parentFew["child_count"] != float64(1) || parentFew["children_has_more"] != false || len(previewFew) != 1 {
		t.Fatalf("parent-few preview mismatch: %+v", parentFew)
	}

	orphan := items[2].(map[string]any)["session"].(map[string]any)
	if orphan["session_id"] != "orphan-1" || orphan["is_subagent"] != true || orphan["subagent_role"] != "explorer" {
		t.Fatalf("orphan = %+v", orphan)
	}

	// Session history for parent returns all 6 hydrated subagents.
	histParent := decodeResponse[map[string]any](t, manage(t, s, "GET",
		"/v1/raw-records/session-history?dataset_id=ds&session_id=parent-many&user_id=u1", "", 200))
	subagents, _ := histParent["subagents"].([]any)
	if len(subagents) != 6 {
		t.Fatalf("expected 6 subagents in parent history, got %d: %+v", len(subagents), subagents)
	}

	// Session history for cross-user child resolves parent_label cleanly.
	histChild := decodeResponse[map[string]any](t, manage(t, s, "GET",
		"/v1/raw-records/session-history?dataset_id=ds&session_id=child-2&user_id=u2", "", 200))
	if histChild["parent_label"] != "主会话规划" || histChild["parent_session_id"] != "parent-many" || histChild["is_subagent"] != true {
		t.Fatalf("child history = %+v", histChild)
	}

	// /children with parent's user_id=u1 returns all 6 children (including cross-user child-2) when parent ID is unique in dataset.
	childrenCross := decodeResponse[pageResult[rawItem]](t, manage(t, s, "GET",
		"/v1/projects/p/raw-records/sessions/parent-many/children?user_id=u1&limit=10", "", 200))
	if len(childrenCross.Items) != 6 {
		t.Fatalf("expected 6 children across users, got %d: %+v", len(childrenCross.Items), childrenCross.Items)
	}

	// Top-level rows (is_top_level=1) must not appear in child queries even if parent_session_id matches.
	must(t, store.UpsertCatalogSession(ctx, domain.CatalogSession{
		DatasetID: "ds", SessionID: "stale-top-level", UserID: "u1",
		ParentSessionID: "parent-many", IsTopLevel: true, SortTSDescKey: -430,
	}))
	childrenFiltered := decodeResponse[pageResult[rawItem]](t, manage(t, s, "GET",
		"/v1/projects/p/raw-records/sessions/parent-many/children?limit=10", "", 200))
	if len(childrenFiltered.Items) != 6 {
		t.Fatalf("top-level row leaked into /children: %d", len(childrenFiltered.Items))
	}

	// When two distinct users share the same parent session_id in one dataset, ?user_id= disambiguates cleanly.
	must(t, store.UpsertCatalogSession(ctx, domain.CatalogSession{
		DatasetID: "ds", SessionID: "shared-parent", UserID: "u1", IsTopLevel: true, ChildCount: 1, SortTSDescKey: -200,
	}))
	must(t, store.UpsertCatalogSession(ctx, domain.CatalogSession{
		DatasetID: "ds", SessionID: "shared-parent", UserID: "u2", IsTopLevel: true, ChildCount: 1, SortTSDescKey: -199,
	}))
	must(t, store.UpsertCatalogSession(ctx, domain.CatalogSession{
		DatasetID: "ds", SessionID: "shared-child-u1", UserID: "u1", ParentSessionID: "shared-parent", IsTopLevel: false, SortTSDescKey: -198,
	}))
	must(t, store.UpsertCatalogSession(ctx, domain.CatalogSession{
		DatasetID: "ds", SessionID: "shared-child-u2", UserID: "u2", ParentSessionID: "shared-parent", IsTopLevel: false, SortTSDescKey: -197,
	}))
	disambiguated := decodeResponse[pageResult[rawItem]](t, manage(t, s, "GET",
		"/v1/projects/p/raw-records/sessions/shared-parent/children?user_id=u1&limit=10", "", 200))
	if len(disambiguated.Items) != 1 || disambiguated.Items[0].SessionID != "shared-child-u1" {
		t.Fatalf("shared-parent disambiguation failed: %+v", disambiguated.Items)
	}
}

func TestRawSessionHistoryMissingExpiredVsRealReadError(t *testing.T) {
	ctx := context.Background()
	var histEng *fakeSessionHistoryEngine
	s, store, _ := testServer(t, func(c *Config) {
		base := c.Engine.(*fakeEngine)
		histEng = &fakeSessionHistoryEngine{
			fakeEngine: base,
			histories: map[string]engine.SessionHistoryResult{
				"codex_expired-rows": {QAs: []engine.SessionQA{}, Traces: []engine.SessionTrace{}},
			},
			historyErr: map[string]error{
				"codex_missing-cache":  os.ErrNotExist,
				"codex_pruned-catalog": errors.New("must never call unscoped ReadSessionHistory"),
				"codex_io-failure":     errors.New("sqlite disk I/O error"),
			},
		}
		c.Engine = histEng
	})

	for _, row := range []domain.CatalogSession{
		{DatasetID: "ds", SessionID: "codex_missing-cache", UserID: "u1", AgentID: "codex-1", IsTopLevel: true, SortTSDescKey: -30},
		{DatasetID: "ds", SessionID: "codex_expired-rows", UserID: "u1", AgentID: "codex-1", IsTopLevel: true, SortTSDescKey: -20},
		{DatasetID: "ds", SessionID: "codex_io-failure", UserID: "u1", AgentID: "codex-1", IsTopLevel: true, SortTSDescKey: -10},
	} {
		must(t, store.UpsertCatalogSession(ctx, row))
	}
	// Pruned session is absent from catalog_sessions, but inbox still remembers its agent_id.
	_, err := store.EnqueueInboxItem(ctx, domain.CaptureInboxItem{
		ID: "pruned-inbox-1", ProjectID: "p", DatasetID: "ds", AgentID: "codex-1",
		SessionID: "codex_pruned-catalog", MessageID: "m1", Kind: "capture_qa", PayloadJSON: `{"content":"x"}`,
	})
	must(t, err)

	// 1. Missing cache file (os.ErrNotExist) -> 200 degraded with history_available=false.
	missingCache := decodeResponse[map[string]any](t, manage(t, s, "GET",
		"/v1/raw-records/session-history?dataset_id=ds&session_id=codex_missing-cache&user_id=u1", "", 200))
	if missingCache["history_available"] != false || missingCache["history_missing_reason"] != "expired_or_missing" ||
		missingCache["session_id"] != "codex_missing-cache" || missingCache["agent_id"] != "codex-1" {
		t.Fatalf("missing cache response mismatch: %+v", missingCache)
	}

	// 2. Cache present but 0 QAs and 0 Traces (expired rows) -> 200 degraded with history_available=false.
	expiredRows := decodeResponse[map[string]any](t, manage(t, s, "GET",
		"/v1/raw-records/session-history?dataset_id=ds&session_id=codex_expired-rows&user_id=u1", "", 200))
	if expiredRows["history_available"] != false || expiredRows["history_missing_reason"] != "expired_or_missing" ||
		expiredRows["session_id"] != "codex_expired-rows" || expiredRows["agent_id"] != "codex-1" {
		t.Fatalf("expired rows response mismatch: %+v", expiredRows)
	}

	// 3. Session absent from catalog_sessions -> 200 degraded with session_id and fallback agent_id, WITHOUT calling ReadSessionHistory.
	pruned := decodeResponse[map[string]any](t, manage(t, s, "GET",
		"/api/raw-records/session-history?dataset_id=ds&session_id=codex_pruned-catalog", "", 200))
	if pruned["history_available"] != false || pruned["history_missing_reason"] != "expired_or_missing" ||
		pruned["session_id"] != "codex_pruned-catalog" || pruned["agent_id"] != "codex-1" {
		t.Fatalf("pruned catalog session mismatch: %+v", pruned)
	}
	for _, called := range histEng.readCalls {
		if called == "codex_pruned-catalog" {
			t.Fatal("ReadSessionHistory must not be called when catalog_sessions row is missing")
		}
	}

	// 4. Real I/O or DB read failure -> 502 error, NOT silently masked as 0 rows.
	ioFail := manage(t, s, "GET",
		"/v1/raw-records/session-history?dataset_id=ds&session_id=codex_io-failure&user_id=u1", "", 502)
	if !strings.Contains(ioFail.Body.String(), "engine_error") {
		t.Fatalf("expected engine_error 502 body, got %s", ioFail.Body.String())
	}
}

func TestRawRecordsAndKnowledgeBackfillBareUUIDAgentID(t *testing.T) {
	ctx := context.Background()
	s, store, _ := testServer(t, func(c *Config) {
		base := c.Engine.(*fakeEngine)
		base.documents["doc-from-trae"] = engine.Item{
			ID: "doc-from-trae", DatasetID: "ds", Content: "TRAE CLI lesson body", MimeType: "text/markdown",
		}
		c.Engine = &fakeSessionHistoryEngine{
			fakeEngine: base,
			cache: map[engine.SessionRef]engine.SessionCacheInfo{
				{UserID: "u-shared", SessionID: "01a2201c-ff97-7430-8035-dd1c06201848"}: {Label: "TRAE CLI 原生会话", MsgCount: 3, ToolCalls: 5},
				{UserID: "u-shared", SessionID: "01a2201c-ff97-7430-8035-dd1c06201849"}: {Label: "TRAE CLI 子会话", MsgCount: 1, ToolCalls: 2},
				{UserID: "u-codex", SessionID: "01a2201c-ff97-7430-8035-dd1c06202222"}:  {Label: "Codex 原生会话", MsgCount: 2, ToolCalls: 1},
			},
			histories: map[string]engine.SessionHistoryResult{
				"01a2201c-ff97-7430-8035-dd1c06201848": {
					Label:     "TRAE CLI 原生会话",
					MsgCount:  1,
					ToolCalls: 0,
					QAs:       []engine.SessionQA{{ID: "qa-1", Question: "修复图标", Answer: "已定位根因"}},
				},
			},
		}
	})

	const (
		traeAgentID  = "traex-7859e85d2cf88d393366e77e"
		codexAgentID = "codex-2564787a1122334455667788"
		traeSID      = "01a2201c-ff97-7430-8035-dd1c06201848"
		traeChildSID = "01a2201c-ff97-7430-8035-dd1c06201849"
		codexSID     = "01a2201c-ff97-7430-8035-dd1c06202222"
	)

	must(t, store.UpsertAgent(ctx, domain.Agent{ID: traeAgentID, Kind: "traex", Name: "TRAE CLI"}))
	must(t, store.UpsertAgent(ctx, domain.Agent{ID: codexAgentID, Kind: "codex", Name: "Codex", PrincipalID: "u-codex"}))

	// Seed catalog_sessions with EMPTY agent_id (simulating Cognee projection before backfill).
	must(t, store.UpsertCatalogSession(ctx, domain.CatalogSession{
		DatasetID: "ds", UserID: "u-shared", SessionID: traeSID, AgentID: "",
		LastActivityAt: "2026-11-28T03:00:00Z", IsTopLevel: true, ChildCount: 1, SortTSDescKey: -300,
	}))
	must(t, store.UpsertCatalogSession(ctx, domain.CatalogSession{
		DatasetID: "ds", UserID: "u-shared", SessionID: traeChildSID, AgentID: "",
		ParentSessionID: traeSID, RootSessionID: traeSID, SubagentRole: "worker",
		LastActivityAt: "2026-11-28T02:59:00Z", IsTopLevel: false, NestingDepth: 1, SortTSDescKey: -290,
	}))
	// Codex session has NO capture_inbox row, only unique agents.principal_id == u-codex.
	must(t, store.UpsertCatalogSession(ctx, domain.CatalogSession{
		DatasetID: "ds", UserID: "u-codex", SessionID: codexSID, AgentID: "",
		LastActivityAt: "2026-11-28T02:00:00Z", IsTopLevel: true, SortTSDescKey: -200,
	}))

	// Seed capture_inbox for TRAE CLI parent and child.
	for _, row := range []domain.CaptureInboxItem{
		{ID: "ib-trae-parent", ProjectID: "p", DatasetID: "ds", AgentID: traeAgentID, SessionID: traeSID, MessageID: "m1", Kind: "capture_qa", PayloadJSON: `{"question":"q","answer":"a"}`},
		{ID: "ib-trae-child", ProjectID: "p", DatasetID: "ds", AgentID: traeAgentID, SessionID: traeChildSID, MessageID: "m2", Kind: "capture_qa", PayloadJSON: `{"question":"cq","answer":"ca"}`},
	} {
		_, err := store.EnqueueInboxItem(ctx, row)
		must(t, err)
	}

	// Seed knowledge doc linked to the bare-UUID TRAE CLI session.
	now := time.Now().UTC()
	must(t, store.UpsertCatalogDoc(ctx, domain.CatalogDoc{
		DatasetID: "ds", DocID: "doc-from-trae", Kind: "knowledge", IsKnowledge: true,
		Category: "踩坑经验", SessionID: traeSID, DocName: "trae-lesson", DocLabel: "TRAE CLI UUID 会话提炼记忆",
		EffectiveDate: now.Format(time.DateOnly), DayDescKey: -20261128, SortTSDescKey: -100,
		CreatedAtRaw: domain.FormatUTCNS(now), CreatedAtNS: domain.FormatUTCNS(now),
	}))

	// 1. GET /api/projects/p/raw-records -> top-level & children_preview both backfilled.
	apiRaw := decodeResponse[pageResult[rawItem]](t, manage(t, s, "GET", "/api/projects/p/raw-records?kind=session&limit=10", "", 200))
	if len(apiRaw.Items) != 2 {
		t.Fatalf("/api raw-records count = %d, want 2", len(apiRaw.Items))
	}
	if apiRaw.Items[0].SessionID != traeSID || apiRaw.Items[0].AgentID != traeAgentID {
		t.Fatalf("TRAE session = %+v, want agent_id=%q", apiRaw.Items[0], traeAgentID)
	}
	if len(apiRaw.Items[0].ChildrenPreview) != 1 || apiRaw.Items[0].ChildrenPreview[0].AgentID != traeAgentID {
		t.Fatalf("TRAE children_preview = %+v, want agent_id=%q", apiRaw.Items[0].ChildrenPreview, traeAgentID)
	}
	if apiRaw.Items[1].SessionID != codexSID || apiRaw.Items[1].AgentID != codexAgentID {
		t.Fatalf("Codex session = %+v, want agent_id=%q", apiRaw.Items[1], codexAgentID)
	}

	// 2. GET /v1/projects/p/raw-records -> nested session.agent_id & children_preview backfilled.
	v1Raw := decodeResponse[map[string]any](t, manage(t, s, "GET", "/v1/projects/p/raw-records?kind=session&limit=10", "", 200))
	v1Items, _ := v1Raw["items"].([]any)
	firstEntry := v1Items[0].(map[string]any)
	firstSess := firstEntry["session"].(map[string]any)
	if firstSess["agent_id"] != traeAgentID {
		t.Fatalf("/v1 session.agent_id = %v, want %q", firstSess["agent_id"], traeAgentID)
	}
	preview := firstSess["children_preview"].([]any)
	if preview[0].(map[string]any)["agent_id"] != traeAgentID {
		t.Fatalf("/v1 children_preview[0].agent_id = %v, want %q", preview[0].(map[string]any)["agent_id"], traeAgentID)
	}

	// 3. GET /api/projects/p/raw-records/sessions/{sid}/children -> child agent_id backfilled.
	children := decodeResponse[pageResult[rawItem]](t, manage(t, s, "GET", "/api/projects/p/raw-records/sessions/"+traeSID+"/children?limit=10", "", 200))
	if len(children.Items) != 1 || children.Items[0].AgentID != traeAgentID {
		t.Fatalf("/children = %+v, want agent_id=%q", children.Items, traeAgentID)
	}

	// 4. GET /v1/raw-records/session-history when catalog_sessions row EXISTS with agent_id="" -> backfilled for session & subagents.
	hist := decodeResponse[map[string]any](t, manage(t, s, "GET", "/v1/raw-records/session-history?dataset_id=ds&session_id="+traeSID+"&user_id=u-shared", "", 200))
	if hist["agent_id"] != traeAgentID {
		t.Fatalf("session-history agent_id = %v, want %q", hist["agent_id"], traeAgentID)
	}
	subs, _ := hist["subagents"].([]any)
	if len(subs) != 1 || subs[0].(map[string]any)["agent_id"] != traeAgentID {
		t.Fatalf("session-history subagents = %+v, want agent_id=%q", subs, traeAgentID)
	}

	// 5. GET /api/datasets/ds/sessions/{sid} -> source session jump backfilled.
	sessLookup := decodeResponse[rawItem](t, manage(t, s, "GET", "/api/datasets/ds/sessions/"+traeSID, "", 200))
	if sessLookup.AgentID != traeAgentID {
		t.Fatalf("/api/datasets/ds/sessions agent_id = %q, want %q", sessLookup.AgentID, traeAgentID)
	}

	// 6. GET /api/projects/p/knowledge, /v1/overview/bootstrap, /api/datasets/ds/documents/{doc} -> knowledge items include source session agent_id.
	knowledgePage := decodeResponse[pageResult[catalogItem]](t, manage(t, s, "GET", "/api/projects/p/knowledge?limit=10", "", 200))
	if len(knowledgePage.Items) != 1 || knowledgePage.Items[0].AgentID != traeAgentID {
		t.Fatalf("/api/projects/p/knowledge items = %+v, want agent_id=%q", knowledgePage.Items, traeAgentID)
	}
	ov := decodeResponse[overviewSnapshot](t, manage(t, s, "GET", "/v1/overview/bootstrap?recent_limit=10", "", 200))
	if len(ov.RecentItems) != 1 || ov.RecentItems[0].AgentID != traeAgentID {
		t.Fatalf("/v1/overview/bootstrap recent_items = %+v, want agent_id=%q", ov.RecentItems, traeAgentID)
	}
	docDetail := decodeResponse[map[string]any](t, manage(t, s, "GET", "/api/datasets/ds/documents/doc-from-trae", "", 200))
	if docDetail["agent_id"] != traeAgentID {
		t.Fatalf("/api/datasets/ds/documents agent_id = %v, want %q", docDetail["agent_id"], traeAgentID)
	}

	// 7. GET /api/search & /v1/search/recent -> both session and knowledge items carry agent_id.
	searchRes := decodeResponse[struct {
		Items []json.RawMessage `json:"items"`
	}](t, manage(t, s, "GET", "/api/search?q="+traeSID+"&filter=all", "", 200))
	if len(searchRes.Items) < 2 {
		t.Fatalf("/api/search expected doc + session items, got %d", len(searchRes.Items))
	}
	for _, raw := range searchRes.Items {
		var m map[string]any
		must(t, json.Unmarshal(raw, &m))
		if m["agent_id"] != traeAgentID {
			t.Fatalf("/api/search item missing agent_id=%q: %+v", traeAgentID, m)
		}
	}
	recentRes := decodeResponse[struct {
		KnowledgeItems []catalogItem `json:"knowledge_items"`
		SessionItems   []rawItem     `json:"session_items"`
	}](t, manage(t, s, "GET", "/v1/search/recent?limit=10", "", 200))
	if len(recentRes.KnowledgeItems) != 1 || recentRes.KnowledgeItems[0].AgentID != traeAgentID {
		t.Fatalf("/v1/search/recent knowledge_items = %+v", recentRes.KnowledgeItems)
	}
	if len(recentRes.SessionItems) != 2 || recentRes.SessionItems[0].AgentID != traeAgentID || recentRes.SessionItems[1].AgentID != codexAgentID {
		t.Fatalf("/v1/search/recent session_items = %+v", recentRes.SessionItems)
	}
}

func TestSyncCatalogAndSessionsPersistBackfilledAgentIDs(t *testing.T) {
	ctx := context.Background()
	const (
		traeAgentID = "traex-7859e85d2cf88d393366e77e"
		traeSID     = "01a2201c-ff97-7430-8035-dd1c06201848"
	)
	proj := &wave3aRecordingProjector{
		onCall: func(targets []engine.CatalogDatasetTarget, _ engine.CatalogSnapshotOptions) (*engine.CatalogSnapshot, error) {
			ds := targets[0].DatasetID
			return &engine.CatalogSnapshot{
				Datasets: []engine.CatalogDatasetSnapshot{{
					DatasetID: ds,
					Exists:    true,
					Sessions: []engine.CatalogSnapshotSession{{
						DatasetID: ds, UserID: "u1", SessionID: traeSID, AgentID: "", Status: "active", SortTSDescKey: -100,
					}},
				}},
			}, nil
		},
	}
	s, store, _ := testServer(t, func(cfg *Config) {
		cfg.Projector = proj
	})
	_, err := store.EnqueueInboxItem(ctx, domain.CaptureInboxItem{
		ID: "ib-sync-1", ProjectID: "p", DatasetID: "ds", AgentID: traeAgentID,
		SessionID: traeSID, MessageID: "m1", Kind: "capture_qa", PayloadJSON: `{}`,
	})
	must(t, err)

	// Startup full SyncCatalog persists backfilled agent_id into catalog_sessions.
	_, err = s.SyncCatalog(ctx)
	must(t, err)
	sessions, err := store.ListCatalogSessions(ctx, "ds", 10)
	must(t, err)
	if len(sessions) != 1 || sessions[0].AgentID != traeAgentID {
		t.Fatalf("SyncCatalog catalog_sessions = %+v, want agent_id=%q", sessions, traeAgentID)
	}

	// Incremental SyncDatasetCatalog preserves backfilled agent_id.
	_, err = s.SyncDatasetCatalog(ctx, "ds")
	must(t, err)
	sessions, err = store.ListCatalogSessions(ctx, "ds", 10)
	must(t, err)
	if len(sessions) != 1 || sessions[0].AgentID != traeAgentID {
		t.Fatalf("SyncDatasetCatalog catalog_sessions = %+v, want agent_id=%q", sessions, traeAgentID)
	}

	// Session-only SyncDatasetSessions preserves backfilled agent_id.
	_, err = s.SyncDatasetSessions(ctx, "ds")
	must(t, err)
	sessions, err = store.ListCatalogSessions(ctx, "ds", 10)
	must(t, err)
	if len(sessions) != 1 || sessions[0].AgentID != traeAgentID {
		t.Fatalf("SyncDatasetSessions catalog_sessions = %+v, want agent_id=%q", sessions, traeAgentID)
	}

	// Searching by agent_id ("traex") now matches the persisted catalog_sessions row!
	searchRes := decodeResponse[struct {
		Items []rawItem `json:"items"`
	}](t, manage(t, s, "GET", "/api/search?q=traex&filter=raw", "", 200))
	if len(searchRes.Items) != 1 || searchRes.Items[0].SessionID != traeSID || searchRes.Items[0].AgentID != traeAgentID {
		t.Fatalf("/api/search?q=traex = %+v, want session %q with agent_id %q", searchRes.Items, traeSID, traeAgentID)
	}
}

func TestPrincipalFallbackSkipsAmbiguousRetiredOrArchivedPlusActiveAgents(t *testing.T) {
	ctx := context.Background()
	s, store, _ := testServer(t, nil)

	const (
		principalRetiredPair  = "11111111-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
		principalArchivedPair = "22222222-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
		principalSoleRetired  = "33333333-cccc-4ccc-8ccc-cccccccccccc"
		sidRetiredPair        = "01a2201c-ff97-7430-8035-dd1c06200001"
		sidArchivedPair       = "01a2201c-ff97-7430-8035-dd1c06200002"
		sidSoleRetired        = "01a2201c-ff97-7430-8035-dd1c06200003"
	)

	for _, a := range []domain.Agent{
		{ID: "codex-old-retired", Kind: "codex", Name: "Old Codex", PrincipalID: principalRetiredPair, RetiredAt: "2026-10-01T00:00:00Z"},
		{ID: "traex-new-active", Kind: "traex", Name: "New TRAE", PrincipalID: principalRetiredPair},
		{ID: "codex-old-archived", Kind: "codex", Name: "Archived Codex", PrincipalID: principalArchivedPair, Archived: true},
		{ID: "pi-new-active", Kind: "pi", Name: "New Pi", PrincipalID: principalArchivedPair},
		{ID: "codex-sole-retired", Kind: "codex", Name: "Sole Retired Codex", PrincipalID: principalSoleRetired, RetiredAt: "2026-10-01T00:00:00Z"},
	} {
		must(t, store.UpsertAgent(ctx, a))
	}

	now := time.Now().UTC()
	for _, sess := range []domain.CatalogSession{
		{DatasetID: "ds", UserID: principalRetiredPair, SessionID: sidRetiredPair, AgentID: "", LastActivityAt: "2026-11-28T03:00:00Z", IsTopLevel: true, SortTSDescKey: -300},
		{DatasetID: "ds", UserID: principalArchivedPair, SessionID: sidArchivedPair, AgentID: "", LastActivityAt: "2026-11-28T02:00:00Z", IsTopLevel: true, SortTSDescKey: -200},
		{DatasetID: "ds", UserID: principalSoleRetired, SessionID: sidSoleRetired, AgentID: "", LastActivityAt: "2026-11-28T01:00:00Z", IsTopLevel: true, SortTSDescKey: -100},
	} {
		must(t, store.UpsertCatalogSession(ctx, sess))
	}
	for _, doc := range []domain.CatalogDoc{
		{DatasetID: "ds", DocID: "doc-retired-pair", Kind: "knowledge", IsKnowledge: true, Category: "踩坑经验", SessionID: sidRetiredPair, DocLabel: "Retired Pair Lesson", EffectiveDate: now.Format(time.DateOnly), DayDescKey: -20261128, SortTSDescKey: -300, CreatedAtRaw: domain.FormatUTCNS(now), CreatedAtNS: domain.FormatUTCNS(now)},
		{DatasetID: "ds", DocID: "doc-archived-pair", Kind: "knowledge", IsKnowledge: true, Category: "踩坑经验", SessionID: sidArchivedPair, DocLabel: "Archived Pair Lesson", EffectiveDate: now.Format(time.DateOnly), DayDescKey: -20261128, SortTSDescKey: -200, CreatedAtRaw: domain.FormatUTCNS(now), CreatedAtNS: domain.FormatUTCNS(now)},
		{DatasetID: "ds", DocID: "doc-sole-retired", Kind: "knowledge", IsKnowledge: true, Category: "踩坑经验", SessionID: sidSoleRetired, DocLabel: "Sole Retired Lesson", EffectiveDate: now.Format(time.DateOnly), DayDescKey: -20261128, SortTSDescKey: -100, CreatedAtRaw: domain.FormatUTCNS(now), CreatedAtNS: domain.FormatUTCNS(now)},
	} {
		must(t, store.UpsertCatalogDoc(ctx, doc))
	}

	rawPage := decodeResponse[pageResult[rawItem]](t, manage(t, s, "GET", "/api/projects/p/raw-records?kind=session&limit=10", "", 200))
	gotSess := map[string]string{}
	for _, it := range rawPage.Items {
		gotSess[it.SessionID] = it.AgentID
	}
	if gotSess[sidRetiredPair] != "" {
		t.Fatalf("retired+active shared principal misattributed session to %q, want empty", gotSess[sidRetiredPair])
	}
	if gotSess[sidArchivedPair] != "" {
		t.Fatalf("archived+active shared principal misattributed session to %q, want empty", gotSess[sidArchivedPair])
	}
	if gotSess[sidSoleRetired] != "codex-sole-retired" {
		t.Fatalf("sole retired principal session agent_id = %q, want codex-sole-retired", gotSess[sidSoleRetired])
	}

	knowledgePage := decodeResponse[pageResult[catalogItem]](t, manage(t, s, "GET", "/api/projects/p/knowledge?limit=10", "", 200))
	gotDoc := map[string]string{}
	for _, it := range knowledgePage.Items {
		gotDoc[it.DocID] = it.AgentID
	}
	if gotDoc["doc-retired-pair"] != "" {
		t.Fatalf("retired+active shared principal misattributed doc to %q, want empty", gotDoc["doc-retired-pair"])
	}
	if gotDoc["doc-archived-pair"] != "" {
		t.Fatalf("archived+active shared principal misattributed doc to %q, want empty", gotDoc["doc-archived-pair"])
	}
	if gotDoc["doc-sole-retired"] != "codex-sole-retired" {
		t.Fatalf("sole retired principal doc agent_id = %q, want codex-sole-retired", gotDoc["doc-sole-retired"])
	}
}
