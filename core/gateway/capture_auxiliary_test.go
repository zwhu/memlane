package gateway

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

func codexCaptureBody(t *testing.T, fields map[string]any) string {
	t.Helper()
	encoded, err := json.Marshal(fields)
	must(t, err)
	return string(encoded)
}

func TestCodexAuxiliaryUsesOrdinarySessionArchive(t *testing.T) {
	s, store, fake := testServer(t, nil)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain","capture":true,"auto_process":true}`, 200)
	const session = "codex-ephemeral"
	const turn = "turn-1"
	head := codexTitleTemplate + strings.Repeat("甲", 15999-utf8.RuneCountInString(codexTitleTemplate)) + " "
	question := head + "完整末尾"
	recallBody := codexCaptureBody(t, map[string]any{"project_id": "p", "session_id": session, "turn_id": turn,
		"query": head, "capture_prompt": question, "capture_provenance": map[string]any{"transcript": "null"}})
	agentRequest(t, s, "/recall", recallBody, 200)
	stop := map[string]any{"project_id": "p", "session_id": session, "turn_id": turn, "message_id": turn, "host": "codex",
		"content": map[string]any{"answer": `{"title":"核对此轮"}`, "time": "2026-11-30T10:00:00Z"}, "capture_provenance": map[string]any{"transcript": "null"}}
	first := agentRequest(t, s, "/ingest", codexCaptureBody(t, stop), 202)
	if first["status"] != "archived_only" || first["queued"] != false || first["auxiliary_kind"] != "codex_title" || first["archived"] != true {
		t.Fatalf("first capture = %+v", first)
	}
	for _, kind := range []string{"all", "session"} {
		list := decodeResponse[struct{ Items []rawItem }](t, manage(t, s, "GET", "/api/projects/p/raw-records?kind="+kind, "", 200))
		if len(list.Items) != 1 || list.Items[0].SessionID != session || list.Items[0].AuxiliaryKind != "codex_title" ||
			list.Items[0].ParentSessionID != "" || !strings.HasPrefix(list.Items[0].Title, codexTitleTemplate[:50]) {
			t.Fatalf("original records list = %+v", list.Items)
		}
	}
	history := decodeResponse[struct {
		AuxiliaryKind string `json:"auxiliary_kind"`
		QAs           []struct {
			AuxiliaryKind string `json:"auxiliary_kind"`
		}
	}](t, manage(t, s, "GET", "/api/raw-records/session-history?dataset_id=ds&session_id="+session, "", 200))
	if history.AuxiliaryKind != "codex_title" || len(history.QAs) != 1 || history.QAs[0].AuxiliaryKind != "codex_title" {
		t.Fatalf("ordinary history marker = %+v", history)
	}
	detail := decodeResponse[struct{ Content map[string]string }](t, manage(t, s, "GET", "/api/raw-records/session-message?dataset_id=ds&session_id="+session+
		"&agent_id=agent&user_id=agent&kind=capture_qa&archive_id="+first["archive_id"].(string), "", 200))
	if detail.Content["question"] != question || detail.Content["answer"] != `{"title":"核对此轮"}` {
		t.Fatal("archive lost original question or answer")
	}
	manage(t, s, "GET", "/api/projects/p/capture-candidates", "", 404)
	end := agentRequest(t, s, "/session-end", `{"project_id":"p","session_id":"codex-ephemeral"}`, 202)
	if end["queued"] != false {
		t.Fatalf("session end scheduled extraction: %+v", end)
	}
	worked, err := s.Inbox().ProcessOnce(t.Context())
	must(t, err)
	if worked || len(fake.ingest) != 0 || len(fake.extract) != 0 {
		t.Fatal("auxiliary reached the worker")
	}
	fields := stop["content"].(map[string]any)
	fields["time"] = "2026-11-30T10:00:01Z"
	replay := agentRequest(t, s, "/ingest", codexCaptureBody(t, stop), 200)
	if replay["deduplicated"] != true || replay["archive_id"] != first["archive_id"] || countRows(t, store, "capture_messages") != 1 {
		t.Fatalf("Stop-only replay = %+v", replay)
	}
	fields["context"] = "changed"
	requireCode(t, request(t, s, "POST", "/ingest", codexCaptureBody(t, stop), map[string]string{"X-Api-Key": testAgent}, 409), "capture_conflict")
}

func TestCodexCapturePolicyConservative(t *testing.T) {
	title := codexTitleTemplate + "Write a Go test."
	summary := codexSummaryTemplate + "User: Fix a typo."
	for _, tc := range []struct{ question, answer, rule string }{
		{title, `{"title":"Check test"}`, "codex_title"},
		{summary, `{"summary":"Fixed a typo","next_action":null}`, "codex_summary"},
		{summary, `{"next_action":"","summary":"Fixed a typo"}`, "codex_summary"},
		{summary, `{"summary":"Fixed a typo"}`, ""},
		{title, `{"title":"Check test","title":"Check it again"}`, ""},
		{title, `{"title":"Check test","extra":true}`, ""},
		{title, `{"title":"Check test"} Explanation`, ""},
		{codexTitleTemplate, `{"title":"Check test"}`, ""},
		{"Review this prompt: " + title, `{"title":"Check test"}`, ""},
	} {
		if rule := codexAuxiliaryRule(tc.question, tc.answer); rule != tc.rule {
			t.Errorf("output %s classified as %q, want %q", tc.answer, rule, tc.rule)
		}
	}
}

func TestCodexCapturePairKeepsUncertainSources(t *testing.T) {
	s, store, _ := testServer(t, nil)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain","capture":true,"auto_process":true}`, 200)
	for _, tc := range []struct {
		session, promptTurn, stopTurn, submitTranscript, stopTranscript string
		explicitSource, manual                                          bool
	}{
		{"durable", "t1", "t1", "path", "path", false, false},
		{"missing-submit-fact", "t1", "t1", "", "null", false, false},
		{"missing-stop-fact", "t1", "t1", "null", "", false, false},
		{"known-subagent", "t1", "t1", "null", "null", true, false},
		{"manual", "t1", "t1", "null", "null", false, true},
		{"approximate-pair", "", "t1", "null", "null", false, false},
	} {
		t.Run(tc.session, func(t *testing.T) {
			agentRequest(t, s, "/recall", codexCaptureBody(t, map[string]any{"project_id": "p",
				"session_id": tc.session, "turn_id": tc.promptTurn, "query": codexTitleTemplate + "Same title and question.",
				"capture_provenance": map[string]any{"transcript": tc.submitTranscript}}), 200)
			stop := map[string]any{"project_id": "p", "session_id": tc.session, "turn_id": tc.stopTurn, "message_id": "t1", "host": "codex",
				"content":            map[string]any{"answer": `{"title":"Same title"}`},
				"capture_provenance": map[string]any{"transcript": tc.stopTranscript, "explicit_source": tc.explicitSource}}
			if tc.manual {
				stop["mode"] = "manual"
			}
			got := agentRequest(t, s, "/ingest", codexCaptureBody(t, stop), 202)
			if got["archived"] != true || got["auxiliary_kind"] != nil {
				t.Fatalf("ordinary capture receipt: %+v", got)
			}
		})
	}
	var marked int
	must(t, store.DB().QueryRow(`SELECT count(*) FROM capture_messages WHERE archive_auxiliary_kind<>''`).Scan(&marked))
	if marked != 0 {
		t.Fatal("uncertain source was labeled auxiliary")
	}
}

func TestMixedCodexSessionMarksOnlyAuxiliaryTurn(t *testing.T) {
	s, _, fake := testServer(t, nil)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain","capture":true,"auto_process":true}`, 200)
	agentRequest(t, s, "/ingest", `{"project_id":"p","session_id":"mixed","message_id":"ordinary","content":{"question":"ordinary question","answer":"ordinary answer"}}`, 202)
	agentRequest(t, s, "/recall", codexCaptureBody(t, map[string]any{"project_id": "p", "session_id": "mixed", "turn_id": "summary",
		"query": codexSummaryTemplate + "User: ordinary question.", "capture_provenance": map[string]any{"transcript": "null"}}), 200)
	response := agentRequest(t, s, "/ingest", codexCaptureBody(t, map[string]any{"project_id": "p", "session_id": "mixed", "turn_id": "summary", "message_id": "summary", "host": "codex",
		"content": map[string]any{"answer": `{"summary":"Task summary","next_action":null}`}, "capture_provenance": map[string]any{"transcript": "null"}}), 202)
	if response["auxiliary_kind"] != "codex_summary" || response["queued"] != false {
		t.Fatalf("summary capture = %+v", response)
	}
	list := decodeResponse[struct{ Items []rawItem }](t, manage(t, s, "GET", "/api/projects/p/raw-records?kind=session", "", 200))
	if len(list.Items) != 1 || list.Items[0].SessionID != "mixed" || list.Items[0].AuxiliaryKind != "" || list.Items[0].Title != "ordinary question" {
		t.Fatalf("mixed session list = %+v", list.Items)
	}
	history := decodeResponse[struct {
		AuxiliaryKind string `json:"auxiliary_kind"`
		QAs           []struct {
			ID            string `json:"qa_id"`
			AuxiliaryKind string `json:"auxiliary_kind"`
		}
	}](t, manage(t, s, "GET", "/api/raw-records/session-history?dataset_id=ds&session_id=mixed", "", 200))
	if history.AuxiliaryKind != "" || len(history.QAs) != 2 || history.QAs[0].ID != "ordinary" || history.QAs[0].AuxiliaryKind != "" ||
		history.QAs[1].ID != "summary" || history.QAs[1].AuxiliaryKind != "codex_summary" {
		t.Fatalf("mixed history = %+v", history)
	}
	worked, err := s.Inbox().ProcessOnce(t.Context())
	must(t, err)
	if !worked || len(fake.ingest) != 1 || !strings.Contains(string(fake.ingest[0].Content.(json.RawMessage)), "ordinary question") {
		t.Fatal("mixed session did not deliver exactly its ordinary content")
	}
}

func TestPreviouslyRestoredCodexStopReplayReportsExistingInboxState(t *testing.T) {
	s, store, _ := testServer(t, nil)
	manage(t, s, "PUT", "/api/projects/p/acl/agent", `{"access":"maintain","capture":true,"auto_process":true}`, 200)
	const question = "original question"
	const answer = `{"title":"Existing title"}`
	original := agentRequest(t, s, "/ingest", codexCaptureBody(t, map[string]any{"project_id": "p", "session_id": "previously-restored",
		"message_id": "turn", "content": map[string]any{"question": question, "answer": answer}}), 202)
	_, err := store.DB().Exec(`UPDATE capture_messages SET archive_auxiliary_kind='codex_title',auxiliary_turn_id='turn',
		auxiliary_question_hash=?,auxiliary_answer_hash=? WHERE capture_key=?`, digest([]byte(question)), digest([]byte(answer)), original["capture_key"])
	must(t, err)
	stop := codexCaptureBody(t, map[string]any{"project_id": "p", "session_id": "previously-restored", "turn_id": "turn", "message_id": "turn",
		"host": "codex", "content": map[string]any{"answer": answer}, "capture_provenance": map[string]any{"transcript": "null"}})
	for _, status := range []string{"pending", "succeeded"} {
		_, err := store.DB().Exec(`UPDATE capture_messages SET status=? WHERE capture_key=?`, status, original["capture_key"])
		must(t, err)
		got := agentRequest(t, s, "/ingest", stop, 200)
		if got["status"] != status || got["inbox_id"] != original["inbox_id"] || got["archive_id"] != original["archive_id"] ||
			got["delivery_purpose"] != "qa" || got["queued"] != false || got["deduplicated"] != true || countRows(t, store, "capture_messages") != 1 {
			t.Fatalf("replay for existing %s task: %+v", status, got)
		}
	}
}
