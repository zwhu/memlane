package gateway

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
)

func TestArchivedSessionSameHostIDKeepsIndependentEngineOwnership(t *testing.T) {
	s, store, fake := testServer(t, func(cfg *Config) {
		cfg.AgentTokens["other"] = "another-test-agent-token"
		cfg.SessionExtractFallback = time.Minute
	})
	ctx := t.Context()
	must(t, store.ConnectAgent(ctx, domain.Agent{ID: "other", Name: "Other", Kind: "codex"}))
	for _, id := range []string{"agent", "other"} {
		manage(t, s, "PUT", "/api/projects/p/acl/"+id, `{"access":"maintain"}`, 200)
	}
	capture := func(actor, token, id, question string) {
		body := fmt.Sprintf(`{"project_id":"p","session_id":"shared","message_id":%q,"user_id":"claimed-subject",
			"kind":"capture_qa","content":{"question":%q,"answer":"answer"}}`, id, question)
		request(t, s, "POST", "/ingest", body, map[string]string{"X-Api-Key": token}, 202)
		worked, err := s.Inbox().ProcessOnce(ctx)
		must(t, err)
		if !worked {
			t.Fatalf("did not handle item from %s", actor)
		}
	}
	capture("agent", testAgent, "one", "first agent")
	capture("other", "another-test-agent-token", "two", "second agent")
	capture("agent", testAgent, "three", "first agent again")
	if len(fake.ingest) != 2 {
		t.Fatalf("engine did not retain original assignment: ingested %d rows", len(fake.ingest))
	}
	agentRequest(t, s, "/session-end", `{"project_id":"p","session_id":"shared"}`, 202)
	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked || len(fake.extract) != 1 {
		t.Fatalf("conflicting archive blocked the original owner's extraction: worked=%t extracts=%d", worked, len(fake.extract))
	}
	history := manage(t, s, "GET", "/api/raw-records/session-history?dataset_id=ds&session_id=shared&user_id=claimed-subject&agent_id=other", "", 200)
	if strings.Contains(history.Body.String(), "first agent") || !strings.Contains(history.Body.String(), "second agent") {
		t.Fatalf("archived session contains the wrong subject: %s", history.Body)
	}
	manage(t, s, "GET", "/api/raw-records/session-history?dataset_id=ds&session_id=shared&user_id=claimed-subject", "", 409)
}

func TestArchivedSessionPersistsLocallyWhenAutoProcessingIsRevoked(t *testing.T) {
	s, _, fake := testServer(t, nil)
	ctx := t.Context()
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"revoked","message_id":"one",
		"kind":"capture_qa","content":{"question":"still archived","answer":"local"}}`, 202)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain","auto_process":false}`, 200)
	worked, err := s.Inbox().ProcessOnce(ctx)
	must(t, err)
	if !worked || len(fake.ingest) != 0 {
		t.Fatalf("revocation did not stop the pending engine write: worked=%t ingests=%d", worked, len(fake.ingest))
	}
	history := manage(t, s, "GET", "/api/raw-records/session-history?dataset_id=ds&session_id=revoked", "", 200)
	if !strings.Contains(history.Body.String(), "still archived") {
		t.Fatal("revocation destroyed the local archive")
	}
}

func TestArchivedToolEvidenceCoverageLeavesLaterTraceForNextTurn(t *testing.T) {
	s, store, fake := testServer(t, func(cfg *Config) { cfg.SessionExtractFallback = time.Minute })
	ctx := t.Context()
	enableToolEvidence(t, store)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, 200)
	capture := func(id, kind, content string) string {
		t.Helper()
		body := fmt.Sprintf(`{"project_id":"p","session_id":"evidence","message_id":%q,"kind":%q,"content":%s}`, id, kind, content)
		out := agentRequest(t, s, "/ingest", body, 202)
		worked, err := s.Inbox().ProcessOnce(ctx)
		must(t, err)
		if !worked {
			t.Fatalf("capture %s did not dispatch", id)
		}
		r, err := store.GetCaptureReceipt(ctx, out["capture_key"].(string))
		must(t, err)
		return r.EntryID
	}
	early := capture("early", "capture_trace", `{"origin_function":"apply_patch","time":"2026-11-01T00:00:00Z"}`)
	late := capture("late", "capture_trace", `{"origin_function":"apply_patch","time":"2026-11-08T00:00:00Z"}`)
	firstQA := capture("first", "capture_qa", `{"question":"first","answer":"done","time":"2026-11-07T00:00:00Z"}`)
	flush := func() {
		t.Helper()
		agentRequest(t, s, "/session-end", `{"project_id":"p","session_id":"evidence"}`, 202)
		worked, err := s.Inbox().ProcessOnce(ctx)
		must(t, err)
		if !worked {
			t.Fatal("session flush did not run")
		}
	}
	flush()
	if len(fake.extract) != 1 || !slices.Equal(fake.extract[0].ExpectedEntryIDs, []string{early, firstQA}) {
		t.Fatalf("wrong first cutoff: %+v", fake.extract)
	}
	secondQA := capture("second", "capture_qa", `{"question":"second","answer":"done","time":"2026-11-09T00:00:00Z"}`)
	flush()
	if len(fake.extract) != 2 || !slices.Equal(fake.extract[1].ExpectedEntryIDs, []string{late, secondQA}) {
		t.Fatalf("successful evidence was included again or late evidence was dropped: %+v", fake.extract)
	}
}

func TestArchivedRawRecordsChildPreviewsMatchParentIdentity(t *testing.T) {
	const otherToken = "another-test-agent-token"
	s, store, _ := testServer(t, func(cfg *Config) { cfg.AgentTokens["other"] = otherToken })
	must(t, store.ConnectAgent(t.Context(), domain.Agent{ID: "other", Name: "Other", Kind: "codex"}))
	for _, id := range []string{"agent", "other"} {
		manage(t, s, "PUT", "/api/projects/p/acl/"+id, `{"access":"maintain"}`, 200)
	}
	identities := []struct{ agent, user, token, title string }{
		{"agent", "one", testAgent, "First child"},
		{"agent", "two", testAgent, "Second child"},
		{"other", "one", otherToken, "Third child"},
	}
	for _, identity := range identities {
		for _, session := range []struct{ id, parent, question string }{
			{"parent", "", "Parent question"},
			{"child", "parent", identity.title},
		} {
			body := fmt.Sprintf(`{"project_id":"p","session_id":%q,"parent_session_id":%q,"user_id":%q,"message_id":%q,
				"kind":"capture_qa","content":{"question":%q,"answer":"Answer"}}`,
				session.id, session.parent, identity.user, identity.title+"-"+session.id, session.question)
			request(t, s, "POST", "/ingest", body, map[string]string{"X-Api-Key": identity.token}, http.StatusAccepted)
		}
	}
	checkChild := func(t *testing.T, list []rawItem, agent, user, title string) {
		t.Helper()
		if len(list) != 1 || !list[0].Archived || list[0].SessionID != "child" ||
			list[0].ParentSessionID != "parent" || list[0].AgentID != agent ||
			list[0].UserID != user || list[0].Title != title {
			t.Fatalf("child for %s/%s = %+v", agent, user, list)
		}
	}
	for _, kind := range []string{"all", "session"} {
		t.Run(kind, func(t *testing.T) {
			result := decodeResponse[pageResult[rawItem]](t, manage(t, s, "GET", "/api/raw-records?project_id=p&kind="+kind, "", http.StatusOK))
			if len(result.Items) != len(identities) {
				t.Fatalf("parents = %+v", result.Items)
			}
			for _, identity := range identities {
				index := slices.IndexFunc(result.Items, func(item rawItem) bool {
					return item.SessionID == "parent" && item.AgentID == identity.agent && item.UserID == identity.user
				})
				if index < 0 || result.Items[index].ChildCount != 1 || result.Items[index].ChildrenHasMore {
					t.Fatalf("unexpected parent for %s/%s: %+v", identity.agent, identity.user, result.Items)
				}
				checkChild(t, result.Items[index].ChildrenPreview, identity.agent, identity.user, identity.title)
			}
		})
	}
	t.Run("children", func(t *testing.T) {
		for _, identity := range identities {
			path := "/api/projects/p/raw-records/sessions/parent/children?agent_id=" + identity.agent + "&user_id=" + identity.user
			result := manageJSON[pageResult[rawItem]](t, s, "GET", path, "", http.StatusOK)
			checkChild(t, result.Items, identity.agent, identity.user, identity.title)
		}
		path := "/api/projects/p/raw-records/sessions/parent/children?user_id=two"
		result := decodeResponse[pageResult[rawItem]](t, manage(t, s, "GET", path, "", http.StatusOK))
		checkChild(t, result.Items, "agent", "two", "Second child")
	})
}

// Hosts without a SessionEnd hook (Antigravity) leave automatic QA queued behind
// the session fallback. The archive must offer manual extraction and release the
// QA in place so the worker can claim it immediately.
func TestArchivedDeferredQAManualExtractReleasesFallback(t *testing.T) {
	s, store, fake := testServer(t, func(cfg *Config) { cfg.SessionExtractFallback = 24 * time.Hour })
	ctx := t.Context()
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain"}`, http.StatusOK)
	agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"deferred","message_id":"one","user_id":"u",
		"kind":"capture_qa","content":{"question":"deferred question","answer":"answer"}}`, http.StatusAccepted)
	agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"deferred","message_id":"two","user_id":"u",
		"kind":"capture_qa","content":{"question":"other question","answer":"answer"}}`, http.StatusAccepted)
	for range 2 {
		processExpectedInboxWork(t, s)
	}
	if len(fake.extract) != 0 {
		t.Fatalf("fallback QA extracted before the window: %+v", fake.extract)
	}
	type history struct {
		QAs []sessionQA `json:"qas"`
	}
	const historyPath = "/api/raw-records/session-history?dataset_id=ds&session_id=deferred&agent_id=agent&user_id=u"
	states := func() map[string]sessionQA {
		t.Helper()
		out := map[string]sessionQA{}
		for _, qa := range manageJSON[history](t, s, "GET", historyPath, "", http.StatusOK).QAs {
			out[qa.Question] = qa
		}
		return out
	}
	before := states()
	target := before["deferred question"]
	if target.ManualExtractState != "available" || before["other question"].ManualExtractState != "available" || target.ArchiveID == "" {
		t.Fatalf("deferred QA must offer manual extraction: %+v", before)
	}
	if work, err := store.NextGatewayWork(ctx); err != nil || len(work) != 0 {
		t.Fatalf("deferred QA claimable before manual request: %+v %v", work, err)
	}
	body := fmt.Sprintf(`{"agent_id":"agent","user_id":"u","archive_id":%q}`, target.ArchiveID)
	got := manageJSON[map[string]any](t, s, "POST", "/api/projects/p/raw-records/sessions/deferred/extract-qa", body, http.StatusAccepted)
	if got["archive_qa_queued"] != float64(1) {
		t.Fatalf("manual extract response = %+v", got)
	}
	work, err := store.NextGatewayWork(ctx)
	must(t, err)
	if len(work) != 1 || strconv.FormatInt(work[0].RowID, 10) != target.ArchiveID || work[0].CapturePhase != "saved" || work[0].Automatic {
		t.Fatalf("manual request did not make only the selected QA claimable now as manual: %+v", work)
	}
	after := states()
	if after["deferred question"].ManualExtractState != "queued" || after["other question"].ManualExtractState != "available" {
		t.Fatalf("states after manual request = %+v", after)
	}
	again := manageJSON[map[string]any](t, s, "POST", "/api/projects/p/raw-records/sessions/deferred/extract-qa", body, http.StatusAccepted)
	if again["archive_qa_queued"] != float64(0) {
		t.Fatalf("repeated manual request = %+v", again)
	}
	processExpectedInboxWork(t, s)
	if len(fake.extract) != 1 || len(fake.extract[0].ExpectedEntryIDs) != 1 || !slices.Equal(fake.extract[0].SessionIDs, []string{"deferred"}) {
		t.Fatalf("manual extraction = %+v", fake.extract)
	}
	// Completed extraction clears manual_extract_state rather than staying "queued" or "available".
	if after := states(); after["deferred question"].ManualExtractState != "" || after["other question"].ManualExtractState != "available" {
		t.Fatalf("states after completed extraction = %+v", after)
	}
	// A failed extraction must also stay honest (neither "available" nor "queued").
	fake.extractErr = errors.New("extract failed")
	otherBody := fmt.Sprintf(`{"agent_id":"agent","user_id":"u","archive_id":%q}`, before["other question"].ArchiveID)
	manage(t, s, "POST", "/api/projects/p/raw-records/sessions/deferred/extract-qa", otherBody, http.StatusAccepted)
	processExpectedInboxWork(t, s)
	if after := states(); after["other question"].ManualExtractState != "" {
		t.Fatalf("state after failed extraction = %+v", after["other question"])
	}
}
