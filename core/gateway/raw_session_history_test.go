package gateway

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
)

func seedArchivedSessionMsg(t *testing.T, store *domain.Store, key, dataset, sid, user, agent, kind, payload, eventAt, title, parent, role string) {
	t.Helper()
	_, err := store.ReserveAndEnqueueCapture(t.Context(), domain.EnqueueCaptureInput{
		Receipt: domain.CaptureReceipt{
			CaptureKey: key, UserID: user, DatasetID: dataset, SessionID: sid,
			MessageID: key, PayloadSHA256: key, EntryType: kind, Status: "pending",
		},
		Inbox: domain.CaptureInboxItem{
			ID: key, ProjectID: "p", DatasetID: dataset, AgentID: agent,
			SessionID: sid, MessageID: key, CaptureKey: key, Kind: kind, PayloadJSON: payload,
		},
		Archive: &domain.CaptureArchiveInput{
			EventAt: eventAt, Title: title, DeliveryPurpose: "qa",
			ParentSessionID: parent, SubagentRole: role,
		},
	})
	must(t, err)
}

func TestRawRecordsHydratesCacheAndServesSessionHistory(t *testing.T) {
	ctx := context.Background()
	s, store, _ := testServer(t, nil)

	seedArchivedSessionMsg(t, store, "k-qa-1", "ds", "antigravity-s1", "u1", "agent", "capture_qa",
		`{"question":"重构目标与边界","answer":"高内聚低耦合"}`, "2026-11-26T03:00:00Z", "重构目标与边界", "", "")
	seedArchivedSessionMsg(t, store, "k-qa-2", "ds", "antigravity-s1", "u1", "agent", "capture_qa",
		`{"question":"如何验证","answer":"实机验收"}`, "2026-11-26T03:01:00Z", "", "", "")
	seedArchivedSessionMsg(t, store, "k-tr-1", "ds", "antigravity-s1", "u1", "agent", "capture_trace",
		`{"origin_function":"Bash","status":"success","method_params":{"command":"go test"},"method_return_value":"ok"}`, "2026-11-26T03:02:00Z", "", "", "")
	must(t, store.UpsertCatalogSession(ctx, domain.CatalogSession{
		DatasetID: "ds", SessionID: "antigravity-empty", UserID: "u1",
		LastActivityAt: "2026-11-26T02:00:00Z", IsTopLevel: true, SortTSDescKey: -50,
	}))

	rawRec := manage(t, s, "GET", "/api/projects/p/raw-records?kind=session&limit=10", "", 200)
	raw := decodeTestJSON[map[string]any](t, rawRec.Body.Bytes())
	items, _ := raw["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("expected 2 sessions, got %+v", raw)
	}
	first := items[0].(map[string]any)
	if first["label"] != "重构目标与边界" || first["msg_count"] != float64(2) || first["tool_calls"] != float64(1) {
		t.Fatalf("expected archived session metadata, got %+v", first)
	}
	second := items[1].(map[string]any)
	if label, _ := second["label"].(string); label != "" {
		t.Fatalf("expected empty label when session has no title (not raw session_id), got %q", label)
	}

	histRec := manage(t, s, "GET", "/api/raw-records/session-history?dataset_id=ds&session_id=antigravity-s1&user_id=u1&agent_id=agent&qa_offset=0&trace_offset=0&limit=20", "", 200)
	hist := decodeTestJSON[map[string]any](t, histRec.Body.Bytes())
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
	s, store, _ := testServer(t, nil)

	// Parent with 6 children (exceeds preview limit of 5).
	seedArchivedSessionMsg(t, store, "k-pm", "ds", "parent-many", "u1", "agent", "capture_qa",
		`{"question":"主会话规划","answer":"开始"}`, "2026-11-26T05:00:00Z", "主会话规划", "", "")
	for _, child := range []struct {
		id, role, at, title string
	}{
		{"child-1", "research", "2026-11-26T04:59:00Z", "子任务 1"},
		{"child-2", "worker", "2026-11-26T04:58:00Z", "子任务 2"},
		{"child-3", "reviewer", "2026-11-26T04:57:00Z", "子任务 3"},
		{"child-4", "worker", "2026-11-26T04:56:00Z", "子任务 4"},
		{"child-5", "worker", "2026-11-26T04:55:00Z", "子任务 5"},
		{"child-6", "worker", "2026-11-26T04:54:00Z", "子任务 6"},
	} {
		seedArchivedSessionMsg(t, store, "k-"+child.id, "ds", child.id, "u1", "agent", "capture_qa",
			`{"question":"`+child.title+`","answer":"ok"}`, child.at, child.title, "parent-many", child.role)
	}
	// Parent with 1 child (within preview limit -> children_has_more=false).
	seedArchivedSessionMsg(t, store, "k-pf", "ds", "parent-few", "u1", "agent", "capture_qa",
		`{"question":"小主会话","answer":"ok"}`, "2026-11-26T04:00:00Z", "小主会话", "", "")
	seedArchivedSessionMsg(t, store, "k-fc1", "ds", "few-child-1", "u1", "agent", "capture_qa",
		`{"question":"唯一子会话","answer":"ok"}`, "2026-11-26T03:59:00Z", "唯一子会话", "parent-few", "helper")
	// Orphan subagent stays top-level and is still marked is_subagent=true.
	must(t, store.UpsertCatalogSession(ctx, domain.CatalogSession{
		DatasetID: "ds", SessionID: "orphan-1", UserID: "u1",
		ParentSessionID: "missing-parent", SubagentRole: "explorer",
		NestingDepth: 1, IsTopLevel: true, SortTSDescKey: -100,
	}))

	rawRec := manage(t, s, "GET", "/api/projects/p/raw-records?kind=session&limit=10", "", 200)
	raw := decodeTestJSON[map[string]any](t, rawRec.Body.Bytes())
	items, _ := raw["items"].([]any)
	if len(items) != 3 {
		t.Fatalf("expected 3 top-level items (parent-many, parent-few, orphan-1), got %d: %+v", len(items), items)
	}

	parentMany := items[0].(map[string]any)
	previewMany, _ := parentMany["children_preview"].([]any)
	if parentMany["child_count"] != float64(6) || parentMany["children_has_more"] != true || len(previewMany) != 5 {
		t.Fatalf("parent-many preview mismatch: %+v", parentMany)
	}
	firstChild := previewMany[0].(map[string]any)
	if firstChild["session_id"] != "child-1" || firstChild["label"] != "子任务 1" || firstChild["is_subagent"] != true {
		t.Fatalf("first preview child = %+v", firstChild)
	}

	parentFew := items[1].(map[string]any)
	previewFew, _ := parentFew["children_preview"].([]any)
	if parentFew["child_count"] != float64(1) || parentFew["children_has_more"] != false || len(previewFew) != 1 {
		t.Fatalf("parent-few preview mismatch: %+v", parentFew)
	}

	orphan := items[2].(map[string]any)
	if orphan["session_id"] != "orphan-1" || orphan["is_subagent"] != true || orphan["subagent_role"] != "explorer" {
		t.Fatalf("orphan = %+v", orphan)
	}

	// Session history for parent returns all 6 subagents.
	histParent := decodeResponse[map[string]any](t, manage(t, s, "GET",
		"/api/raw-records/session-history?dataset_id=ds&session_id=parent-many&user_id=u1&agent_id=agent", "", 200))
	subagents, _ := histParent["subagents"].([]any)
	if len(subagents) != 6 {
		t.Fatalf("expected 6 subagents in parent history, got %d: %+v", len(subagents), subagents)
	}

	// Session history for child resolves parent_label cleanly.
	histChild := decodeResponse[map[string]any](t, manage(t, s, "GET",
		"/api/raw-records/session-history?dataset_id=ds&session_id=child-2&user_id=u1&agent_id=agent", "", 200))
	if histChild["parent_label"] != "主会话规划" || histChild["parent_session_id"] != "parent-many" || histChild["is_subagent"] != true {
		t.Fatalf("child history = %+v", histChild)
	}

	// Top-level rows (is_top_level=1) must not appear in child queries even if parent_session_id matches.
	must(t, store.UpsertCatalogSession(ctx, domain.CatalogSession{
		DatasetID: "ds", SessionID: "stale-top-level", UserID: "u1",
		ParentSessionID: "parent-many", IsTopLevel: true, SortTSDescKey: -430,
	}))
	childrenFiltered := decodeResponse[pageResult[rawItem]](t, manage(t, s, "GET",
		"/api/projects/p/raw-records/sessions/parent-many/children?limit=10", "", 200))
	if len(childrenFiltered.Items) != 6 {
		t.Fatalf("top-level row leaked into /children: %d", len(childrenFiltered.Items))
	}

	// When two distinct users share the same parent session_id in one dataset, ?user_id= disambiguates cleanly.
	for _, row := range []domain.CatalogSession{
		{DatasetID: "ds", SessionID: "shared-parent", UserID: "u1", IsTopLevel: true, ChildCount: 1, SortTSDescKey: -200},
		{DatasetID: "ds", SessionID: "shared-parent", UserID: "u2", IsTopLevel: true, ChildCount: 1, SortTSDescKey: -199},
		{DatasetID: "ds", SessionID: "shared-child-u1", UserID: "u1", ParentSessionID: "shared-parent", IsTopLevel: false, SortTSDescKey: -198},
		{DatasetID: "ds", SessionID: "shared-child-u2", UserID: "u2", ParentSessionID: "shared-parent", IsTopLevel: false, SortTSDescKey: -197},
	} {
		must(t, store.UpsertCatalogSession(ctx, row))
	}
	disambiguated := decodeResponse[pageResult[rawItem]](t, manage(t, s, "GET",
		"/api/projects/p/raw-records/sessions/shared-parent/children?user_id=u1&limit=10", "", 200))
	if len(disambiguated.Items) != 1 || disambiguated.Items[0].SessionID != "shared-child-u1" {
		t.Fatalf("shared-parent disambiguation failed: %+v", disambiguated.Items)
	}
}

func TestRawSessionHistoryMissingExpired(t *testing.T) {
	ctx := context.Background()
	s, store, _ := testServer(t, nil)

	for _, row := range []domain.CatalogSession{
		{DatasetID: "ds", SessionID: "codex_missing-cache", UserID: "u1", AgentID: "codex-1", IsTopLevel: true, SortTSDescKey: -30},
		{DatasetID: "ds", SessionID: "codex_expired-rows", UserID: "u1", AgentID: "codex-1", IsTopLevel: true, SortTSDescKey: -20},
	} {
		must(t, store.UpsertCatalogSession(ctx, row))
	}
	_, err := store.EnqueueInboxItem(ctx, domain.CaptureInboxItem{
		ID: "pruned-inbox-1", ProjectID: "p", DatasetID: "ds", AgentID: "codex-1",
		SessionID: "codex_pruned-catalog", MessageID: "m1", Kind: "capture_qa", PayloadJSON: `{"content":"x"}`,
	})
	must(t, err)

	for _, tc := range []struct{ session, user string }{
		{"codex_missing-cache", "&user_id=u1"},
		{"codex_expired-rows", "&user_id=u1"},
		{"codex_pruned-catalog", ""},
	} {
		t.Run(tc.session, func(t *testing.T) {
			path := "/api/raw-records/session-history?dataset_id=ds&session_id=" + tc.session + tc.user
			got := manageJSON[map[string]any](t, s, "GET", path, "", 200)
			requireJSONFields(t, got, map[string]any{"history_available": false, "history_missing_reason": "expired_or_missing",
				"session_id": tc.session, "agent_id": "codex-1"})
		})
	}
}

func TestRawRecordsAndKnowledgeBackfillBareUUIDAgentID(t *testing.T) {
	ctx := context.Background()
	s, store, _ := testServer(t, func(c *Config) {
		base := c.Engine.(*fakeEngine)
		base.documents["doc-from-trae"] = engine.Item{
			ID: "doc-from-trae", DatasetID: "ds", Content: "TRAE CLI lesson body", MimeType: "text/markdown",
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
	apiRaw := manageJSON[pageResult[rawItem]](t, s, "GET", "/api/projects/p/raw-records?kind=session&limit=10", "", 200)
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

	// 2. GET /api/projects/p/raw-records/sessions/{sid}/children -> child agent_id backfilled.
	children := manageJSON[pageResult[rawItem]](t, s, "GET", "/api/projects/p/raw-records/sessions/"+traeSID+"/children?limit=10", "", 200)
	if len(children.Items) != 1 || children.Items[0].AgentID != traeAgentID {
		t.Fatalf("/children = %+v, want agent_id=%q", children.Items, traeAgentID)
	}

	// 3. GET /api/raw-records/session-history when catalog_sessions row EXISTS with agent_id="" -> backfilled for session & subagents.
	hist := manageJSON[map[string]any](t, s, "GET", "/api/raw-records/session-history?dataset_id=ds&session_id="+traeSID+"&user_id=u-shared", "", 200)
	if hist["agent_id"] != traeAgentID {
		t.Fatalf("session-history agent_id = %v, want %q", hist["agent_id"], traeAgentID)
	}
	subs, _ := hist["subagents"].([]any)
	if len(subs) != 1 || subs[0].(map[string]any)["agent_id"] != traeAgentID {
		t.Fatalf("session-history subagents = %+v, want agent_id=%q", subs, traeAgentID)
	}

	// 4. GET /api/datasets/ds/sessions/{sid} -> source session jump backfilled.
	sessLookup := manageJSON[rawItem](t, s, "GET", "/api/datasets/ds/sessions/"+traeSID, "", 200)
	if sessLookup.AgentID != traeAgentID {
		t.Fatalf("/api/datasets/ds/sessions agent_id = %q, want %q", sessLookup.AgentID, traeAgentID)
	}

	// 5. GET /api/projects/p/knowledge, /api/overview/bootstrap, /api/datasets/ds/documents/{doc} -> knowledge items include source session agent_id.
	knowledgePage := manageJSON[pageResult[catalogItem]](t, s, "GET", "/api/projects/p/knowledge?limit=10", "", 200)
	if len(knowledgePage.Items) != 1 || knowledgePage.Items[0].AgentID != traeAgentID {
		t.Fatalf("/api/projects/p/knowledge items = %+v, want agent_id=%q", knowledgePage.Items, traeAgentID)
	}
	ov := manageJSON[overviewSnapshot](t, s, "GET", "/api/overview/bootstrap?recent_limit=10", "", 200)
	if len(ov.RecentItems) != 1 || ov.RecentItems[0].AgentID != traeAgentID {
		t.Fatalf("/api/overview/bootstrap recent_items = %+v, want agent_id=%q", ov.RecentItems, traeAgentID)
	}
	docDetail := manageJSON[map[string]any](t, s, "GET", "/api/datasets/ds/documents/doc-from-trae", "", 200)
	if docDetail["agent_id"] != traeAgentID {
		t.Fatalf("/api/datasets/ds/documents agent_id = %v, want %q", docDetail["agent_id"], traeAgentID)
	}

	// 6. GET /api/search & /api/search/recent -> both session and knowledge items carry agent_id.
	searchRes := decodeResponse[struct {
		Items []json.RawMessage `json:"items"`
	}](t, manage(t, s, "GET", "/api/search?q="+traeSID+"&filter=all", "", 200))
	if len(searchRes.Items) < 2 {
		t.Fatalf("/api/search expected doc + session items, got %d", len(searchRes.Items))
	}
	for _, raw := range searchRes.Items {
		m := decodeTestJSON[map[string]any](t, raw)
		if m["agent_id"] != traeAgentID {
			t.Fatalf("/api/search item missing agent_id=%q: %+v", traeAgentID, m)
		}
	}
	recentRes := decodeResponse[struct {
		KnowledgeItems []catalogItem `json:"knowledge_items"`
		SessionItems   []rawItem     `json:"session_items"`
	}](t, manage(t, s, "GET", "/api/search/recent?limit=10", "", 200))
	if len(recentRes.KnowledgeItems) != 1 || recentRes.KnowledgeItems[0].AgentID != traeAgentID {
		t.Fatalf("/api/search/recent knowledge_items = %+v", recentRes.KnowledgeItems)
	}
	if len(recentRes.SessionItems) != 2 || recentRes.SessionItems[0].AgentID != traeAgentID || recentRes.SessionItems[1].AgentID != codexAgentID {
		t.Fatalf("/api/search/recent session_items = %+v", recentRes.SessionItems)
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

	rawPage := manageJSON[pageResult[rawItem]](t, s, "GET", "/api/projects/p/raw-records?kind=session&limit=10", "", 200)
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

	knowledgePage := manageJSON[pageResult[catalogItem]](t, s, "GET", "/api/projects/p/knowledge?limit=10", "", 200)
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
