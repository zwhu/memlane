package gateway

import (
	"net/url"
	"reflect"
	"testing"

	"github.com/zwhu/memlane/core/domain"
)

func TestRawDirectoryReadersAgreeOnHierarchyAndPagination(t *testing.T) {
	t.Setenv("MEMLANE_RAW_SESSIONS_FROM_MESSAGES", "")
	s, store, _ := testServer(t, nil)
	ctx := t.Context()
	cfg := s.cfg
	cfg.RawSessionsFromMessages = true
	cfg.CursorSecret = s.cursors.secret
	previous, err := NewServer(cfg)
	must(t, err)
	t.Cleanup(func() { must(t, previous.Shutdown(t.Context())) })
	for _, id := range []string{"root", "legacy", "deleted"} {
		must(t, store.UpsertCatalogSession(ctx, domain.CatalogSession{
			DatasetID: "ds", SessionID: id, UserID: "official", IsTopLevel: true,
		}))
	}
	// All timestamps tie, and the parent arrives after its grandchild.
	_, err = store.DB().ExecContext(ctx, `WITH messages(id,session,parent,owner,kind,state,aux) AS (VALUES
		('g','grandchild','child','u','capture_qa','available',''),
		('c','child','root','u','capture_qa','available',''),
		('r','root','','u','capture_qa','available',''),
		('t','root','','u','capture_trace','available',''),
		('u','child','root','another','capture_qa','available',''),
		('a','cycle-a','cycle-b','u','capture_qa','available',''),
		('b','cycle-b','cycle-a','u','capture_qa','available',''),
		('m','missing','','u','capture_qa','legacy_missing',''),
		('d','deleted','','u','capture_qa','deleted',''),
		('h','title','root','u','capture_qa','available','codex_title'))
		INSERT INTO conversation(id,session_id,archive_parent_id,user_id,agent_id,kind,archive_state,
			archive_auxiliary_kind,dataset_id,event_at,archive_title)
		SELECT id,session,parent,owner,'agent',kind,state,aux,'ds','2026-12-01T00:00:00.001Z',session FROM messages`)
	must(t, err)
	query := func(server *Server) []pageRow[rawItem] {
		rows, err := readRows(ctx, store.DB(), server.rawSessions()+
			" CROSS JOIN (SELECT 'p' AS project_id) ORDER BY k1,k3,k4", nil, scanRaw)
		must(t, err)
		return rows
	}
	want, got := query(previous), query(s)
	if len(got) != 9 || !reflect.DeepEqual(got, want) {
		t.Fatalf("directory rows differ: summary=%+v messages=%+v", got, want)
	}
	var seen []string
	path := "/api/raw-records?project_id=p&kind=session&limit=2"
	for {
		old := decodeResponse[pageResult[rawItem]](t, manage(t, previous, "GET", path, "", 200))
		page := decodeResponse[pageResult[rawItem]](t, manage(t, s, "GET", path, "", 200))
		if !reflect.DeepEqual(page, old) {
			t.Fatalf("page differs: summary=%+v messages=%+v", page, old)
		}
		for _, item := range page.Items {
			seen = append(seen, item.SessionID)
			if item.SessionID == "root" && (item.ChildCount != 1 || len(item.ChildrenPreview) != 1 ||
				item.ChildrenPreview[0].SessionID != "child" || item.ChildrenPreview[0].ChildCount != 1) {
				t.Fatalf("root preview included a hidden or unrelated child: %+v", item)
			}
		}
		if !page.HasMore {
			break
		}
		path = "/api/raw-records?project_id=p&kind=session&limit=2&cursor=" + url.QueryEscape(page.NextCursor)
	}
	if len(seen) != 4 {
		t.Fatalf("top-level sessions across pages: %v", seen)
	}
}
