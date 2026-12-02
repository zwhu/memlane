package gateway

import (
	"database/sql"
	"github.com/zwhu/memlane/core/domain"
	"net/url"
	"path/filepath"
	"testing"
)

func TestRawRecordsUseCurrentCodexThreadName(t *testing.T) {
	s, store, _ := testServer(t, nil)
	profile := t.TempDir()
	project, err := store.GetProject(t.Context(), "p")
	must(t, err)
	_, err = store.DB().Exec("UPDATE registry SET host_profile=? WHERE record_kind='agent' AND id='agent'", profile)
	must(t, err)
	db, err := sql.Open("sqlite", filepath.Join(profile, "state_5.sqlite"))
	must(t, err)
	t.Cleanup(func() { db.Close() })
	_, err = db.Exec("CREATE TABLE threads(id TEXT PRIMARY KEY, name TEXT,title TEXT,cwd TEXT)")
	must(t, err)
	_, err = db.Exec("INSERT INTO threads VALUES ('main','识别 agy 的 /btw 会话','pasted-image.png',?), ('foreign','private-title','preview',?)", project.Aliases[0], t.TempDir())
	must(t, err)
	_, err = store.DB().Exec(`INSERT INTO conversation(id,dataset_id,session_id,agent_id,user_id,kind,archive_state,archive_title,archive_auxiliary_kind,event_at,payload_json)
		VALUES ('main','ds','codex_main','agent','user','capture_qa','available','pasted-image.png','','2026-12-01T13:10:00Z','{"content":{"question":"pasted-image.png","answer":"ok"}}'),
		       ('aux','ds','title-helper','agent','user','capture_qa','available','Generate a concise title','codex_title','2026-12-01T13:11:01Z','{"content":{"question":"Generate a concise title"}}'),
		       ('foreign','ds','foreign','agent','user','capture_qa','available','ordinary question','','2026-12-01T13:12:02Z','{"content":{}}')`)
	must(t, err)
	getList := func(path string) []rawItem {
		return decodeResponse[pageResult[rawItem]](t, manage(t, s, "GET", path, "", 200)).Items
	}
	want := "识别 agy 的 /btw 会话"
	for _, kind := range []string{"all", "session"} {
		items := getList("/api/projects/p/raw-records?kind=" + kind)
		if len(items) != 2 {
			t.Fatalf("list %s: %+v", kind, items)
		}
		for _, v := range items {
			if v.SessionID == "codex_main" && v.Title == want && v.Label == want {
				continue
			}
			if v.SessionID == "foreign" && v.Title == "ordinary question" {
				continue
			}
			t.Errorf("unexpected title in %s: %+v", kind, v)
		}
	}
	checkSearch := func(title string, n int) {
		t.Helper()
		items := getList("/v1/search/metadata?filter=raw&q=" + url.QueryEscape(title))
		if len(items) != n || (n > 0 && (items[0].Title != title || items[0].SessionID != "codex_main")) {
			t.Fatalf("search %q: %+v", title, items)
		}
	}
	checkSearch(want, 1)
	checkSearch("private-title", 0)
	checkSearch("Generate a concise title", 0)
	_, err = db.Exec("UPDATE threads SET name='用户？重命名' WHERE id='main'")
	must(t, err)
	h := decodeResponse[rawItem](t, manage(t, s, "GET", "/api/raw-records/session-history?dataset_id=ds&session_id=codex_main&agent_id=agent&user_id=user", "", 200))
	if h.Label != "用户？重命名" || !h.HostNamed {
		t.Fatalf("history title: %q", h.Label)
	}
	checkSearch(want, 0)
	checkSearch("用户？重命名", 1)

	_, err = db.Exec("INSERT INTO threads VALUES ('tools','工具会话？已命名','preview',?), ('absent','不可见标题','preview',?)", project.Aliases[0], project.Aliases[0])
	must(t, err)
	_, err = store.DB().Exec(`INSERT INTO conversation(id,dataset_id,session_id,agent_id,user_id,kind,archive_state,event_at,archive_parent_id,payload_json)
		VALUES ('tools','ds','tools','agent','user','capture_trace','available','2026-12-01T14:00:00Z','','{"content":{}}'),
		       ('child','ds','child','agent','user','capture_qa','available','2026-12-01T14:01:00Z','tools','{"content":{}}'),
		       ('other-child','ds','other-child','agent','other','capture_qa','available','2026-12-01T14:02:00Z','tools','{"content":{}}'),
		       ('orphan','ds','orphan','agent','user','capture_qa','available','2026-12-01T14:03:00Z','absent','{"content":{}}')`)
	must(t, err)
	for _, tc := range []struct{ sid, user, name string }{{"child", "user", "工具会话？已命名"}, {"other-child", "other", ""}, {"orphan", "user", ""}} {
		h := decodeResponse[struct {
			Parent string `json:"parent_label"`
			Named  bool   `json:"parent_host_named"`
		}](t, manage(t, s, "GET", "/api/raw-records/session-history?dataset_id=ds&session_id="+tc.sid+"&agent_id=agent&user_id="+tc.user, "", 200))
		if h.Parent != tc.name || h.Named != (tc.name != "") {
			t.Errorf("%s parent: %+v", tc.sid, h)
		}
	}
}

func TestRawSearchResolvesLegacyCodexNameWithListIdentity(t *testing.T) {
	const canonical = "11111111-aaaa-4bbb-8ccc-000000000001"
	const compact = "11111111AAAA4BBB8CCC000000000001"
	const owner = "22222222-aaaa-4bbb-8ccc-000000000001"
	s, store, _ := testServer(t, nil)
	ctx := t.Context()
	p, err := store.GetProject(ctx, "p")
	must(t, err)
	p.DatasetID = canonical
	must(t, store.UpsertProject(ctx, p))
	profile := t.TempDir()
	_, err = store.DB().Exec("UPDATE registry SET host_profile=?,principal_id=? WHERE record_kind='agent' AND id='agent'", profile, owner)
	must(t, err)
	db, err := sql.Open("sqlite", filepath.Join(profile, "state_5.sqlite"))
	must(t, err)
	t.Cleanup(func() { db.Close() })
	_, err = db.Exec("CREATE TABLE threads(id TEXT PRIMARY KEY,name TEXT,cwd TEXT)")
	must(t, err)
	_, err = db.Exec("INSERT INTO threads VALUES('old','Legacy resolved title',?)", p.Aliases[0])
	must(t, err)
	must(t, store.UpsertCatalogSession(ctx, domain.CatalogSession{DatasetID: compact, SessionID: "codex_old", UserID: owner, IsTopLevel: true}))
	check := func(want bool) {
		t.Helper()
		items := decodeResponse[pageResult[rawItem]](t, manage(t, s, "GET", "/v1/search/metadata?filter=raw&dataset_id="+compact+"&q=resolved+title", "", 200)).Items
		if want {
			if len(items) != 1 || items[0].SessionID != "codex_old" || items[0].Title != "Legacy resolved title" || items[0].AgentID != "agent" {
				t.Fatalf("legacy search: %+v", items)
			}
		} else if len(items) != 0 {
			t.Fatalf("unproven legacy identity exposed: %+v", items)
		}
	}
	check(true)
	must(t, store.UpsertAgent(ctx, domain.Agent{ID: "second", Name: "second", Kind: "codex", PrincipalID: owner}))
	check(false)
	// A capture receipt under another spelling supplies stronger evidence than the shared principal.
	_, err = store.DB().Exec(`INSERT INTO conversation(id,record_kind,dataset_id,session_id,user_id,agent_id,updated_at)
		VALUES('receipt','message',?,'codex_old',?,'agent','2026-12-01T13:00:00Z')`, canonical, owner)
	must(t, err)
	check(true)
	_, err = store.DB().Exec("UPDATE conversation SET agent_id='second' WHERE id='receipt'")
	must(t, err)
	check(false)
}
