package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
)

func TestFirstMemoryCrossAgentRecallDetection(t *testing.T) {
	ctx := context.Background()
	s, store, _ := testServer(t, nil)
	since := time.Now().UTC().Add(-2 * time.Minute)

	// testServer already creates project "p" (dataset "ds") and agent "agent" (kind "codex").
	// Register a second distinct agent "pi-agent" (kind "pi").
	must(t, store.ConnectAgent(ctx, domain.Agent{ID: "pi-agent", Name: "pi", Kind: "pi"}))

	// Record a captured QA turn from codex ("agent")
	now := time.Now().UTC()
	_, err := store.DB().ExecContext(ctx, `INSERT INTO messages(
		dataset_id,project_id,session_id,agent_id,user_id,kind,entry_id,
		archive_state,capture_phase,extract_phase,payload_json,meta_json,event_at,updated_at
	) VALUES('ds','p','sess-1','agent','owner','capture_qa','entry-1','available','saved','succeeded','{}',?,?,?)`,
		`{"capture_created_at":"`+now.Add(-30*time.Second).Format(time.RFC3339Nano)+`"}`,
		now.Add(-30*time.Second).Format(time.RFC3339Nano),
		now.Add(-30*time.Second).Format(time.RFC3339Nano),
	)
	must(t, err)

	// Publish a memory derived from entry-1
	memTime := now.Add(-20 * time.Second).Format(time.RFC3339Nano)
	_, err = store.DB().ExecContext(ctx, `INSERT INTO memories(
		id,dataset_id,kind,lifecycle_state,category,title,content,content_hash,
		session_id,agent_id,source_message_ids_json,created_at,updated_at
	) VALUES('mem-1','ds','memory','active','convention','预览服务统一使用 4317 端口',
		'本地预览服务固定用 4317 端口启动，不再使用 3000。','hash-1',
		'sess-1','agent','["entry-1"]',?,?)`,
		memTime, memTime,
	)
	must(t, err)

	route := "/api/overview/first-memory?since=" + url.QueryEscape(since.Format(time.RFC3339Nano))
	readProgress := func() firstMemoryProgress {
		t.Helper()
		rec := manage(t, s, http.MethodGet, route, "", http.StatusOK)
		var out firstMemoryProgress
		must(t, json.Unmarshal(rec.Body.Bytes(), &out))
		return out
	}

	// 1. Before any recall: state=ready, Recalled=false, DocTitle populated
	got := readProgress()
	if got.State != "ready" || got.DocID != "mem-1" || got.DocTitle != "预览服务统一使用 4317 端口" || got.AgentKind != "codex" {
		t.Fatalf("unexpected initial ready progress: %+v", got)
	}
	if got.Recalled || got.CrossAgentRecalled || got.RecallCount != 0 {
		t.Fatalf("expected no recall yet: %+v", got)
	}

	// 2. Same-agent recall by codex ("agent"): Recalled=true, CrossAgentRecalled=false
	_, err = store.RecordRecallQuery(ctx, domain.RecallEventInput{
		AgentID:    "agent",
		EventID:    "rec-same",
		Channel:    "explicit",
		Queries:    []string{"预览服务端口"},
		Hits:       []domain.RecallHit{{DatasetID: "ds", DocumentID: "mem-1"}},
		ReceivedAt: now.Add(-10 * time.Second).Format(time.RFC3339Nano),
	})
	must(t, err)
	got = readProgress()
	if !got.Recalled || got.CrossAgentRecalled || got.RecallCount != 1 || got.RecallAgentID != "agent" {
		t.Fatalf("expected same-agent recall only: %+v", got)
	}

	// 3. Cross-agent recall by pi ("pi-agent"): CrossAgentRecalled=true, RecallAgentKind=pi
	_, err = store.RecordRecallQuery(ctx, domain.RecallEventInput{
		AgentID:    "pi-agent",
		EventID:    "rec-cross",
		Channel:    "explicit",
		Queries:    []string{"预览服务应该用哪个端口启动？"},
		Hits:       []domain.RecallHit{{DatasetID: "ds", DocumentID: "mem-1"}},
		ReceivedAt: now.Add(-5 * time.Second).Format(time.RFC3339Nano),
	})
	must(t, err)
	got = readProgress()
	if !got.Recalled || !got.CrossAgentRecalled || got.RecallCount != 2 || got.RecallAgentID != "pi-agent" || got.RecallAgentKind != "pi" || got.RecallQuery != "预览服务应该用哪个端口启动？" {
		t.Fatalf("expected cross-agent recall telemetry: %+v", got)
	}
}
