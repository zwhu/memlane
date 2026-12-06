package gateway

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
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
