package gateway

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
)

func TestRegistryProjectRetryDoesNotReviveWorkFromPreviousDataset(t *testing.T) {
	s, store, _ := testServer(t, nil)
	ctx := t.Context()
	project, err := store.GetProject(ctx, "p")
	must(t, err)
	project.DatasetID = "old-scope"
	must(t, store.UpsertProject(ctx, project))
	item, err := store.EnqueueInboxItem(ctx, domain.CaptureInboxItem{ID: "old-task", ProjectID: "p", DatasetID: "old-scope",
		AgentID: "agent", SessionID: "session", MessageID: "message", Kind: "capture_qa", PayloadJSON: `{}`})
	must(t, err)
	_, err = store.ClaimNextInboxItem(ctx)
	must(t, err)
	must(t, store.MarkInboxFailed(ctx, item.ID, "retryable"))
	project.DatasetID = "oldscope"
	must(t, store.UpsertProject(ctx, project))
	summary, err := s.Inbox().Summary(ctx, "p")
	must(t, err)
	if summary.Pending != 0 || summary.Failed != 0 {
		t.Errorf("old dataset counted in current queue: %+v", summary)
	}
	result := decodeResponse[map[string]any](t, manage(t, s, "POST", "/api/projects/p/retry", "", 200))
	if result["retried_count"] != float64(0) {
		t.Errorf("project retry reported old-dataset work: %+v", result)
	}
	if _, err := store.RetryInboxItem(ctx, item.ID); !errors.Is(err, domain.ErrConflict) && !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("direct stale retry returned %v", err)
	}
	item, err = store.GetInboxItem(ctx, item.ID)
	must(t, err)
	if item.Status != "failed" {
		t.Fatalf("stale retry changed old task status: %q", item.Status)
	}
}

func TestRegistryArchiveReconnectKeepsUUIDHistoryAndCleanup(t *testing.T) {
	const canonical = "12345678-1234-1234-abcd-123456789abc"
	const compact = "1234567812341234ABCD123456789ABC"
	var cleanupDataset string
	s, store, _ := testServer(t, func(cfg *Config) {
		cfg.Engine = &archiveCleaningEngine{fakeEngine: cfg.Engine.(*fakeEngine), delete: func(_ context.Context, scope engine.Scope, session string) error {
			if session != "archived" {
				t.Errorf("cleanup selected session %s", session)
			}
			cleanupDataset = scope.DatasetID
			return nil
		}}
	})
	ctx := t.Context()
	project, err := store.GetProject(ctx, "p")
	must(t, err)
	project.DatasetID = canonical
	must(t, store.UpsertProject(ctx, project))
	_, err = store.DB().Exec(`INSERT INTO conversation(message_row_id,id,project_id,dataset_id,agent_id,session_id,user_id,message_id,
			kind,payload_json,attempts,archive_state,event_at,updated_at)
		VALUES(70001,'historical-message','old-project',?,'agent','archived','agent','old-message',
			'capture_qa','{"content":{"question":"retained marker","answer":"yes"}}',1,'available','2026-11-29T01:00:00Z',''),
			(70002,'other-subject','old-project',?,'other-agent','archived','other-subject','other-message',
			'capture_qa','{"content":{"question":"different subject","answer":"yes"}}',0,'available','2026-11-29T01:01:00Z','')`, compact, compact)
	must(t, err)
	t.Run("list and detail", func(t *testing.T) {
		list := decodeResponse[pageResult[rawItem]](t, manage(t, s, "GET", "/api/projects/p/raw-records?kind=session", "", 200))
		if len(list.Items) != 2 || !list.Items[0].Archived || !list.Items[1].Archived {
			t.Errorf("reconnected UUID session list: %+v", list.Items)
		}
		query := "dataset_id=" + canonical + "&session_id=archived&agent_id=agent&user_id=agent"
		history := manage(t, s, "GET", "/api/raw-records/session-history?"+query, "", 200)
		if got := history.Body.String(); !strings.Contains(got, "retained marker") || strings.Contains(got, "different subject") {
			t.Errorf("UUID alias history selected wrong identity: %s", got)
		}
		manage(t, s, "GET", "/api/raw-records/session-message?"+query+"&kind=capture_qa&archive_id=70001", "", 200)
		manage(t, s, "GET", "/api/raw-records/session-message?"+query+"&kind=capture_qa&archive_id=70002", "", 404)
	})
	t.Run("queued cleanup", func(t *testing.T) {
		path := "/api/projects/p/raw-records/sessions/archived?dataset_id=" + canonical + "&agent_id=agent&user_id=agent"
		manage(t, s, "DELETE", path, "", 202)
		stamp := domain.FormatUTCMicro(time.Now().Add(2 * time.Minute))
		_, _, err := store.ClaimDueCaptureArchiveCleanup(ctx, stamp, stamp, []string{"urn:uuid:" + canonical})
		if !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("cleanup should wait for an active equivalent dataset: %v", err)
		}
		ran, err := s.retryDueRawSessionCleanup(ctx, time.Now().Add(2*time.Minute))
		must(t, err)
		if !ran || cleanupDataset != canonical {
			t.Errorf("legacy compact cleanup was not claimed against the registered dataset: ran=%v dataset=%q", ran, cleanupDataset)
		}
		manage(t, s, "GET", path, "", 200)
		var state string
		must(t, store.DB().QueryRow(`SELECT archive_state FROM capture_messages WHERE message_row_id=70002`).Scan(&state))
		if state != "available" {
			t.Fatalf("cleanup changed another agent's archive: %s", state)
		}
	})
}

func TestArchiveListMergesDatasetSpellingsBeforeChoosingTitle(t *testing.T) {
	const canonical = "12345678-1234-1234-abcd-123456789abc"
	const compact = "1234567812341234ABCD123456789ABC"
	s, store, _ := testServer(t, nil)
	project, err := store.GetProject(t.Context(), "p")
	must(t, err)
	project.DatasetID = canonical
	must(t, store.UpsertProject(t.Context(), project))
	_, err = store.DB().Exec(`INSERT INTO conversation(id,dataset_id,session_id,agent_id,user_id,
		kind,archive_state,archive_auxiliary_kind,archive_title,event_at) VALUES
		('auxiliary',?1,'shared','agent','user','capture_qa','available','codex_title','Earlier auxiliary','2026-11-01'),
		('ordinary',?2,'shared','agent','user','capture_qa','available','','First ordinary','2026-11-02'),
		('tie',?1,'shared','agent','user','capture_qa','available','','Later row at the same time','2026-11-02'),
		('trace',?1,'shared','agent','user','capture_trace','available','','','2026-11-03'),
		('missing',?2,'shared','agent','user','capture_qa','legacy_missing','','Missing','2026-11-04'),
		('deleted',?1,'shared','agent','user','capture_qa','deleted','','Deleted','2026-11-05')`, compact, canonical)
	must(t, err)
	list := decodeResponse[pageResult[rawItem]](t, manage(t, s, "GET", "/api/projects/p/raw-records?kind=session", "", 200))
	if len(list.Items) != 1 {
		t.Fatalf("expected one merged session, got %+v", list.Items)
	}
	item := list.Items[0]
	if item.Title != "First ordinary" || item.AuxiliaryKind != "" || item.MsgCount != 3 || item.ToolCalls != 1 ||
		item.StartedAt != "2026-11-01" || item.LastActivityAt != "2026-11-04" {
		t.Fatalf("merged archive summary = %+v", item)
	}
}

func TestRegistryManualArchiveQueueKeepsAuthorizedSharedOwner(t *testing.T) {
	s, store, _ := testServer(t, nil)
	ctx := t.Context()
	must(t, store.UpsertProject(ctx, domain.Project{ID: "z-shared", Name: "Shared", DatasetID: "ds", AutoCapture: true}))
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"read"}`, 200)
	manage(t, s, "PUT", "/api/projects/z-shared/acl/agent", `{"access":"maintain","auto_process":false}`, 200)
	for i, session := range []string{"managed-manual", "agent-manual", "reconnected-manual"} {
		id := 71000 + i
		owner := "z-shared"
		if i == 2 {
			owner = "gone"
		}
		_, err := store.DB().Exec(`INSERT INTO conversation(message_row_id,id,project_id,dataset_id,agent_id,session_id,user_id,
			kind,payload_json,archive_state,delivery_purpose) VALUES(?,?,?,'ds','agent',?,'agent','capture_qa','{}','available','archive_only')`,
			id, session, owner, session)
		must(t, err)
		if i == 1 {
			agentRequest(t, s, "/session-end", fmt.Sprintf(`{"project_id":"z-shared","session_id":%q,"mode":"manual","archive_ids":["%d"]}`, session, id), 202)
		} else {
			path := "/api/projects/z-shared/raw-records/sessions/" + session + "/extract-qa"
			manage(t, s, "POST", path, fmt.Sprintf(`{"agent_id":"agent","user_id":"agent","archive_id":"%d"}`, id), 202)
		}
		var got string
		must(t, store.DB().QueryRow(`SELECT project_id FROM capture_messages WHERE message_row_id=?`, id).Scan(&got))
		if got != "z-shared" {
			t.Errorf("manual queue assigned %s to unauthorized owner %q", session, got)
		}
	}
	_, err := store.DB().Exec(`INSERT INTO conversation(message_row_id,id,project_id,dataset_id,agent_id,session_id,user_id,
		kind,payload_json,archive_state,delivery_purpose)
		VALUES(72000,'belongs-to-p','p','ds','agent','belongs-to-p','agent','capture_qa','{}','available','archive_only')`)
	must(t, err)
	manage(t, s, "POST", "/api/projects/z-shared/raw-records/sessions/belongs-to-p/extract-qa",
		`{"agent_id":"agent","user_id":"agent","archive_id":"72000"}`, 403)
	var unqueued bool
	must(t, store.DB().QueryRow(`SELECT project_id='p' AND archive_manual_requested_at='' FROM capture_messages WHERE message_row_id=72000`).Scan(&unqueued))
	if !unqueued {
		t.Fatal("authorization through the other shared project changed an archive owned by p")
	}

}

func TestRegistryReconnectedUUIDArchiveGuardsRecallAndLateCapture(t *testing.T) {
	const canonical = "12345678-1234-1234-abcd-123456789abc"
	const compact = "1234567812341234ABCD123456789ABC"
	s, store, fake := testServer(t, func(cfg *Config) {
		cfg.AgentTokens["other"] = "other-archive-test-token"
		cfg.Engine = &archiveCleaningEngine{fakeEngine: cfg.Engine.(*fakeEngine), err: engine.ErrUnavailable}
	})
	ctx := t.Context()
	project, err := store.GetProject(ctx, "p")
	must(t, err)
	project.DatasetID = canonical
	must(t, store.UpsertProject(ctx, project))
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	must(t, store.UpsertAgent(ctx, domain.Agent{ID: "other", Name: "Other Agent"}))
	manage(t, s, "PUT", "/api/projects/p/acl/other", `{"access":"maintain"}`, 200)
	_, err = store.DB().Exec(`INSERT INTO conversation(message_row_id,id,project_id,dataset_id,agent_id,session_id,user_id,message_id,
			kind,payload_json,attempts,archive_state,event_at,updated_at)
		VALUES(73000,'historical-archive','disconnected-project',?,'agent','releft','agent','previous',
			'capture_qa','{"content":{"question":"local reconnected archive","answer":"retained"}}',1,'available','2026-11-29T01:00:00Z','')`, compact)
	must(t, err)
	recall := func() map[string]any {
		return agentRequest(t, s, "/recall", `{"project_id":"p","session_id":"releft","query":"look back","purpose":"compact_restore","include_session_context":true}`, 200)
	}
	out := recall()
	if value, _ := out["context"].(string); !strings.Contains(value, "local reconnected archive") {
		t.Errorf("recall lost the compact archive body: %+v", out)
	}
	if len(fake.search) == 0 || fake.search[len(fake.search)-1].Filters.IncludeSessionContext {
		t.Error("recall used engine session context while local history was available")
	}
	path := "/api/projects/p/raw-records/sessions/releft?dataset_id=" + canonical + "&agent_id=agent&user_id=agent"
	manage(t, s, "DELETE", path, "", 202)
	out = recall()
	if value, _ := out["context"].(string); strings.Contains(value, "local reconnected archive") {
		t.Fatalf("recall returned a locally deleted body: %+v", out)
	}
	if len(fake.search) == 0 || fake.search[len(fake.search)-1].Filters.IncludeSessionContext {
		t.Error("recall used engine session context while local deletion awaited cleanup")
	}
	late := `{"project_id":"p","session_id":"releft","message_id":"new-late-id","kind":"capture_qa",
		"content":{"question":"late question","answer":"late answer"}}`
	agentRequest(t, s, "/ingest", late, 409)
	request(t, s, "POST", "/ingest", late, map[string]string{"X-Api-Key": "other-archive-test-token"}, 202)
	var available int
	must(t, store.DB().QueryRow(`SELECT count(*) FROM capture_messages WHERE agent_id='agent' AND user_id='agent' AND session_id='releft' AND archive_state='available'`).Scan(&available))
	if available != 0 {
		t.Errorf("original archive reappeared while another agent was allowed to store its own body: %d", available)
	}

	project.DatasetID = "scopea"
	must(t, store.UpsertProject(ctx, project))
	_, err = store.DB().Exec(`INSERT INTO conversation(id,project_id,dataset_id,agent_id,session_id,user_id,archive_state,archive_cleanup_state)
		VALUES('unrelated-tombstone','removed','scope-a','agent','unrelated','agent','deleted','pending')`)
	must(t, err)
	agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"unrelated","message_id":"allowed","kind":"capture_qa",
		"content":{"question":"independent","answer":"answer"}}`, 202)
}
