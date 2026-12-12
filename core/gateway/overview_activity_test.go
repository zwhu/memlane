package gateway

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/wire"
)

// The overview activity feed must surface captures and honest extraction
// states from the native store; it previously returned no pipeline runs at all.
func TestOverviewActivityRunsProjectCaptureAndExtraction(t *testing.T) {
	s, _, fake := testServer(t, func(cfg *Config) { cfg.SessionExtractFallback = 24 * time.Hour })
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, http.StatusOK)
	capture := func(session string) {
		t.Helper()
		agentRequest(t, s, "/ingest", fmt.Sprintf(`{"project_id":"p","session_id":%q,"message_id":"m","user_id":"u",
			"kind":"capture_qa","content":{"question":"q %s","answer":"a"}}`, session, session), http.StatusAccepted)
		processExpectedInboxWork(t, s)
	}
	end := func(session string) {
		t.Helper()
		agentRequest(t, s, "/session-end", fmt.Sprintf(`{"project_id":"p","session_id":%q}`, session), http.StatusAccepted)
		processExpectedInboxWork(t, s)
	}
	capture("waiting")
	fake.extractErr = errors.New("extract rejected")
	capture("broken")
	end("broken")
	fake.extractErr = nil
	capture("done")
	end("done")

	type feed struct {
		Runs []activityRun `json:"pipeline_runs"`
		More bool          `json:"pipeline_runs_more"`
	}
	check := func(t *testing.T, got feed) {
		t.Helper()
		runs := map[string]activityRun{}
		for _, run := range got.Runs {
			if run.ID == "" || run.RunID != run.ID || run.DatasetID != "ds" || run.Origin != "agent" || run.CreatedAt == "" {
				t.Fatalf("malformed run: %+v", run)
			}
			session := strings.Split(strings.TrimPrefix(strings.TrimPrefix(run.ID, "capture:"), "extraction:"), `"`)[3]
			runs[run.Kind+"/"+session] = run
		}
		for _, session := range []string{"waiting", "broken", "done"} {
			if run := runs["capture/"+session]; run.Operation != "add" || run.Outcome != "succeeded" {
				t.Fatalf("capture run for %s = %+v (all %+v)", session, run, got.Runs)
			}
		}
		if _, ok := runs["extraction/waiting"]; ok {
			t.Fatalf("queued QA must not report an extraction run: %+v", got.Runs)
		}
		if run := runs["extraction/broken"]; run.Operation != "cognify" || run.Outcome != "failed" || run.Status != "failed" ||
			run.ErrorClass != "processing_failed" || run.EndedAt == "" {
			t.Fatalf("failed extraction run = %+v", run)
		}
		if run := runs["extraction/done"]; run.Operation != "cognify" || run.Outcome != "succeeded" || run.EndedAt == "" {
			t.Fatalf("succeeded extraction run = %+v", run)
		}
		if len(got.Runs) != 5 || got.More {
			t.Fatalf("unexpected runs: %+v", got)
		}
	}
	t.Run("bootstrap", func(t *testing.T) {
		check(t, manageJSON[feed](t, s, "GET", "/api/overview/bootstrap?activity_limit=50", "", http.StatusOK))
	})
	t.Run("recall-events", func(t *testing.T) {
		check(t, manageJSON[feed](t, s, "GET", "/api/knowledge/recall-events?limit=50", "", http.StatusOK))
	})
	t.Run("limit", func(t *testing.T) {
		got := manageJSON[feed](t, s, "GET", "/api/overview/bootstrap?activity_limit=1", "", http.StatusOK)
		if !got.More || len(got.Runs) != 2 || !strings.Contains(got.Runs[0].ID, `"done"`) {
			t.Fatalf("limited feed must keep the newest session and report more: %+v", got)
		}
	})
}

func TestOverviewActivityFailedRunBindsLatestFailureTimestampStartAndErrorCode(t *testing.T) {
	s, store, _ := testServer(t, func(cfg *Config) { cfg.SessionExtractFallback = 24 * time.Hour })
	ctx := t.Context()
	_, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions(dataset_id,session_id,agent_id,user_id,title,status,is_top_level,qa_count,trace_count,archive_msg_count,started_at,last_activity_at,sort_ts_desc_key,updated_at)
		VALUES('ds','mixed-sess','antigravity','u1','Mixed','active',1,3,0,3,'2026-12-07T13:30:00Z','2026-12-07T17:56:07Z',memlane_v30_sort('2026-12-07T17:56:07Z'),'2026-12-07T17:56:07Z');
		INSERT INTO messages(task_id,entry_id,dataset_id,project_id,session_id,agent_id,user_id,kind,archive_state,capture_phase,extract_phase,event_at,payload_json,meta_json,updated_at)
		VALUES
		('t1','e1','ds','p','mixed-sess','antigravity','u1','capture_qa','available','saved','failed_permanent','2026-12-07T13:36:00Z','{}','{"extract_dispatched_at":"2026-12-07T14:41:41Z","extract_error_code":"processing_failed"}','2026-12-07T14:42:29Z'),
		('t2','e2','ds','p','mixed-sess','antigravity','u1','capture_qa','available','saved','failed_permanent','2026-12-07T16:14:00Z','{}','{"extract_dispatched_at":"2026-12-07T16:59:05Z","extract_error_code":"pi_connection_failed"}','2026-12-07T16:59:16Z'),
		('t3','e3','ds','p','mixed-sess','antigravity','u1','capture_qa','available','saved','succeeded','2026-12-07T17:24:00Z','{}','{"extract_dispatched_at":"2026-12-07T17:54:57Z"}','2026-12-07T17:56:07Z');
	`)
	if err != nil {
		t.Fatalf("seed mixed session: %v", err)
	}
	type feed struct {
		Runs []activityRun `json:"pipeline_runs"`
	}
	got := manageJSON[feed](t, s, "GET", "/api/overview/bootstrap?activity_limit=10", "", http.StatusOK)
	var ext *activityRun
	for i := range got.Runs {
		if got.Runs[i].Kind == "extraction" {
			ext = &got.Runs[i]
			break
		}
	}
	if ext == nil {
		t.Fatalf("missing extraction run in feed: %+v", got.Runs)
	}
	if ext.Status != "failed" || ext.Outcome != "failed" {
		t.Fatalf("status/outcome = %s/%s, want failed/failed", ext.Status, ext.Outcome)
	}
	if ext.ErrorClass != "pi_connection_failed" {
		t.Fatalf("error_class = %q, want latest failure pi_connection_failed (not alphabetical max processing_failed)", ext.ErrorClass)
	}
	if ext.CreatedAt != "2026-12-07T16:59:16Z" || ext.EndedAt != "2026-12-07T16:59:16Z" {
		t.Fatalf("created/ended = %q/%q, want 2026-12-07T16:59:16Z (must not borrow later succeeded timestamp)", ext.CreatedAt, ext.EndedAt)
	}
	if ext.StartedAt != "2026-12-07T16:59:05Z" {
		t.Fatalf("started_at = %q, want 2026-12-07T16:59:05Z", ext.StartedAt)
	}
}

func TestOverviewActivityAndInboxFailuresPersistAndProjectExtractionTarget(t *testing.T) {
	s, store, fake := testServer(t, func(cfg *Config) { cfg.SessionExtractFallback = 24 * time.Hour })
	ctx := t.Context()
	// Seed an active TRAE CLI generation profile.
	_, err := store.Writer().ExecContext(ctx, `
		UPDATE model_profiles SET is_active=0 WHERE is_active=1;
		INSERT INTO model_profiles(profile_id,revision,digest,name,mode,provider,endpoint,model,credential_ref,credential_version,bridge_kind,bridge_provider,agent_model_mode,reasoning_effort,is_active,is_next,removed,created_at)
		VALUES('agent-traex',1,'d1','TRAE CLI','agent_bridge','','','DeepSeek-V4.1-Flash','',0,'traex','','custom','low',1,0,0,'2026-12-12T00:00:00Z');
	`)
	if err != nil {
		t.Fatalf("seed active model profile: %v", err)
	}
	// Seed a legacy failed message WITHOUT extract_bridge_kind/extract_model.
	_, err = store.Writer().ExecContext(ctx, `
		INSERT INTO sessions(dataset_id,session_id,agent_id,user_id,title,status,is_top_level,qa_count,trace_count,archive_msg_count,started_at,last_activity_at,sort_ts_desc_key,updated_at)
		VALUES('ds','legacy-sess','antigravity','u1','Legacy','active',1,1,0,1,'2026-12-11T08:00:00Z','2026-12-11T08:08:00Z',memlane_v30_sort('2026-12-11T08:08:00Z'),'2026-12-11T08:08:00Z');
		INSERT INTO messages(task_id,entry_id,dataset_id,project_id,session_id,agent_id,user_id,kind,archive_state,capture_phase,extract_phase,event_at,payload_json,meta_json,updated_at)
		VALUES('legacy-task','legacy-e1','ds','p','legacy-sess','antigravity','u1','capture_qa','available','saved','failed_permanent','2026-12-11T08:00:00Z','{}','{"extract_error_code":"codex_timeout"}','2026-12-11T08:08:00Z');
	`)
	if err != nil {
		t.Fatalf("seed legacy failure: %v", err)
	}
	// Trigger a brand-new extraction failure while active profile is traex / DeepSeek-V4.1-Flash.
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, http.StatusOK)
	fake.extractErr = errors.New("extract failed")
	agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"new-fail","message_id":"m1","user_id":"u1","kind":"capture_qa","content":{"question":"q","answer":"a"}}`, http.StatusAccepted)
	processExpectedInboxWork(t, s)
	agentRequest(t, s, "/session-end", `{"project_id":"p","session_id":"new-fail"}`, http.StatusAccepted)
	processExpectedInboxWork(t, s)

	type bootstrapResp struct {
		Runs             []activityRun           `json:"pipeline_runs"`
		Inbox            InboxSummary            `json:"inbox"`
		ActiveExtraction *wire.ExtractionSummary `json:"active_extraction"`
	}
	got := manageJSON[bootstrapResp](t, s, "GET", "/api/overview/bootstrap?activity_limit=20", "", http.StatusOK)
	if got.ActiveExtraction == nil || got.ActiveExtraction.BridgeKind != "traex" || got.ActiveExtraction.Model != "DeepSeek-V4.1-Flash" {
		t.Fatalf("active_extraction = %+v, want traex/DeepSeek-V4.1-Flash", got.ActiveExtraction)
	}
	var legacyRun, newRun *activityRun
	for i := range got.Runs {
		r := &got.Runs[i]
		if r.Kind != "extraction" {
			continue
		}
		if strings.Contains(r.ID, `"legacy-sess"`) {
			legacyRun = r
		} else if strings.Contains(r.ID, `"new-fail"`) {
			newRun = r
		}
	}
	if legacyRun == nil || newRun == nil {
		t.Fatalf("expected both legacy and new extraction runs, got %+v", got.Runs)
	}
	if legacyRun.ExtractBridgeKind != "" || legacyRun.ExtractProvider != "" || legacyRun.ExtractModel != "" {
		t.Fatalf("legacy failure must NOT fabricate extraction target: %+v", legacyRun)
	}
	if newRun.ExtractBridgeKind != "traex" || newRun.ExtractModel != "DeepSeek-V4.1-Flash" {
		t.Fatalf("new failure must persist and project extraction target, got %+v", newRun)
	}
	var foundNewFailure, foundLegacyFailure bool
	for _, f := range got.Inbox.RecentFailures {
		if f.ID == "legacy-task" {
			foundLegacyFailure = true
			if f.ExtractBridgeKind != "" || f.ExtractModel != "" {
				t.Fatalf("legacy inbox failure must not fabricate extraction target: %+v", f)
			}
		} else if f.ExtractBridgeKind == "traex" && f.ExtractModel == "DeepSeek-V4.1-Flash" {
			foundNewFailure = true
		}
	}
	if !foundLegacyFailure || !foundNewFailure {
		t.Fatalf("inbox recent_failures missing expected legacy/new target records: %+v", got.Inbox.RecentFailures)
	}
}
