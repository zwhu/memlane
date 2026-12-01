package gateway

import (
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
)

func TestFirstMemoryTracksOneArchivedSession(t *testing.T) {
	s, store, _ := testServer(t, nil)
	ctx := t.Context()
	start := time.Now().UTC().Add(-time.Minute)
	endpoint := "/api/overview/first-memory?since=" + url.QueryEscape(start.Format(time.RFC3339Nano))
	read := func(state string) firstMemoryProgress {
		t.Helper()
		got := decodeResponse[firstMemoryProgress](t, manage(t, s, "GET", endpoint, "", 200))
		if got.State != state {
			t.Fatalf("progress = %+v, want %s", got, state)
		}
		return got
	}
	exec := func(stmt string, args ...any) {
		t.Helper()
		_, err := store.DB().ExecContext(ctx, stmt, args...)
		must(t, err)
	}
	msg := func(id, session, user string, created time.Time, phase string) {
		t.Helper()
		exec(`INSERT INTO conversation(record_kind,id,project_id,dataset_id,session_id,agent_id,user_id,kind,
			status,capture_phase,receipt_status,entry_id,archive_state,created_at,extract_work_phase) VALUES ('message',?,'p','ds',?,'agent',?,
			'capture_qa','succeeded','saved','saved',?,'available',?,?)`, id, session, user, id+"-entry", domain.FormatUTCMicro(created), phase)
	}
	doc := func(id, sid string, when time.Time) {
		t.Helper()
		must(t, store.UpsertCatalogDoc(ctx, domain.CatalogDoc{DatasetID: "ds", DocID: id, Kind: "knowledge",
			IsKnowledge: true, SessionID: sid, CreatedAtNS: domain.FormatUTCNS(when), SortTSDescKey: -when.UnixNano()}))
	}

	manage(t, s, "GET", "/api/overview/first-memory?since=no", "", 400)
	request(t, s, "GET", endpoint, "", nil, 401)
	request(t, s, "GET", endpoint, "", map[string]string{"X-Api-Key": testAgent}, http.StatusForbidden)

	msg("old", "older", "u", start.Add(-time.Hour), "succeeded")
	msg("aux", "aux-session", "u", start, "succeeded")
	exec("UPDATE conversation SET archive_auxiliary_kind='codex_title' WHERE id='aux'")
	msg("tool", "tool-session", "u", start, "succeeded")
	exec("UPDATE conversation SET kind='capture_trace' WHERE id='tool'")
	msg("moved", "unregistered", "u", start, "queued")
	exec("UPDATE conversation SET dataset_id='former-project-dataset' WHERE id='moved'")
	read("waiting_session")

	msg("main", "first", "user", start.Add(time.Second), "not_required")
	msg("later", "second", "user", start.Add(time.Minute), "queued")
	doc("unrelated", "untracked-session", start.Add(time.Minute))
	doc("existing", "first", start.Add(-time.Minute))
	doc("other-qa", "first", start.Add(time.Minute))
	exec("UPDATE catalog SET source_qa_ids_json='[\"other-qa-entry\"]' WHERE record_kind='document' AND doc_id='other-qa'")
	got := read("captured")
	if got.ProjectID != "p" || got.DatasetID != "ds" || got.SessionID != "first" || got.UserID != "user" || got.AgentID != "agent" || got.DocID != "" {
		t.Fatal(got)
	}
	for _, trial := range []struct{ phase, want string }{
		{"debouncing", "queued"}, {"engine_started", "processing"}, {"failed", "failed"}, {"succeeded", "publishing"},
	} {
		exec("UPDATE conversation SET extract_work_phase=? WHERE id='main'", trial.phase)
		read(trial.want)
	}
	exec("UPDATE conversation SET extract_result_unknown=1 WHERE id='main'")
	read("unknown")
	exec("UPDATE conversation SET extract_result_unknown=0 WHERE id='main'")
	exec("INSERT INTO catalog(record_kind,dataset_id,publish_phase) VALUES('dataset','ds','ok')")
	read("no_memory")
	exec("UPDATE catalog SET publish_phase='failed' WHERE dataset_id='ds' AND record_kind='dataset'")
	read("publish_failed")
	exec("UPDATE catalog SET publish_phase='ok' WHERE dataset_id='ds' AND record_kind='dataset'")
	doc("second-lesson", "first", start.Add(3*time.Minute))
	doc("first-lesson", "first", start.Add(2*time.Minute))
	if got := read("ready"); got.DocID != "first-lesson" {
		t.Fatal(got)
	}
	msg("collision", "first", "another-user", start.Add(time.Minute), "queued")
	if got := read("no_memory"); got.DocID != "" {
		t.Fatal(got)
	}
	// The first published memory may belong to a later session when the
	// earliest session did not produce a readable result.
	doc("next-session-lesson", "second", start.Add(4*time.Minute))
	if got := read("ready"); got.DocID != "next-session-lesson" || got.SessionID != "second" {
		t.Fatal(got)
	}
	exec("DELETE FROM registry WHERE record_kind='project' AND id='p'")
	read("waiting_session")
}

func TestFirstMemoryReadsMixedDatasetUUIDs(t *testing.T) {
	const canonical = "f81d4fae-7dec-11d0-a765-00a0c91e6bf6"
	const registered = "{F81D4FAE-7DEC-11D0-A765-00A0C91E6BF6}"
	const archived = "F81D4FAE7DEC11D0A76500A0C91E6BF6"
	for _, projected := range []string{canonical, "urn:uuid:" + canonical} {
		t.Run(projected, func(t *testing.T) {
			s, store, fake := testServer(t, nil)
			ctx := t.Context()
			start := time.Now().UTC().Add(-time.Minute)
			endpoint := "/api/overview/first-memory?since=" + url.QueryEscape(start.Format(time.RFC3339Nano))
			must(t, store.UpsertProject(ctx, domain.Project{ID: "p", Name: "Project", DatasetID: registered}))
			_, err := store.DB().ExecContext(ctx, `INSERT INTO conversation(record_kind,id,project_id,dataset_id,session_id,agent_id,user_id,kind,
				status,capture_phase,receipt_status,entry_id,archive_state,event_at,created_at,extract_work_phase,message_id,payload_json)
				VALUES ('message','m','p',?1,'session','agent','user','capture_qa','succeeded','saved','saved','entry','available',
				?2,?2,'succeeded','qa','{"content":{"question":"A question","answer":"The answer"}}')`, archived, domain.FormatUTCMicro(start.Add(time.Second)))
			must(t, err)
			must(t, store.MarkCatalogPublishFailed(ctx, registered, "p", "test publish failure"))
			phase := decodeResponse[firstMemoryProgress](t, manage(t, s, "GET", endpoint, "", 200))
			if phase.State != "publish_failed" {
				t.Fatalf("failed publication = %+v", phase)
			}
			at := start.Add(time.Second * 2)
			doc := domain.CatalogDoc{DocID: "lesson", Kind: "knowledge", IsKnowledge: true,
				SessionID: "session", CreatedAtNS: domain.FormatUTCNS(at), SortTSDescKey: -at.UnixNano()}
			_, err = store.PublishDatasetCatalog(ctx, domain.CatalogPublishInput{DatasetID: projected, Exists: true,
				Docs: []domain.CatalogPublishDoc{{CatalogDoc: doc}}})
			must(t, err)
			fake.documents[doc.DocID] = engine.Item{DatasetID: projected, ID: doc.DocID, Content: "The lesson"}
			ready := decodeResponse[firstMemoryProgress](t, manage(t, s, "GET", endpoint, "", 200))
			if ready.State != "ready" || ready.ProjectID != "p" || ready.DatasetID != projected || ready.DocID != doc.DocID {
				t.Fatalf("published memory = %+v", ready)
			}
			path := "/api/knowledge/" + url.PathEscape(ready.DatasetID) + "/" + url.PathEscape(ready.DocID)
			body := decodeResponse[map[string]any](t, manage(t, s, "GET", path+"/body", "", 200))
			if body["content"] != "The lesson" || body["dataset_id"] != projected || body["document_id"] != doc.DocID {
				t.Fatalf("document body = %+v", body)
			}
			params := url.Values{"dataset_id": {ready.DatasetID}, "session_id": {ready.SessionID}, "agent_id": {ready.AgentID}, "user_id": {ready.UserID}}
			history := decodeResponse[struct{ QAs []engine.SessionQA }](t, manage(t, s, "GET", "/api/raw-records/session-history?"+params.Encode(), "", 200))
			if len(history.QAs) != 1 || history.QAs[0].ID != "qa" || history.QAs[0].Answer != "The answer" {
				t.Fatalf("source Q&A = %+v", history.QAs)
			}
		})
	}
}
