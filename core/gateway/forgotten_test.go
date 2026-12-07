package gateway

import (
	"database/sql"
	"net/http"
	"strings"
	"testing"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
)

func TestGetForgottenMemoryEndpoint(t *testing.T) {
	s, store, fake := testServer(t, nil)
	ctx := t.Context()

	// Seed a second active project, a protected ml-user-profiles project, and a disabled project.
	must(t, store.UpsertProject(ctx, domain.Project{ID: "p2", Name: "Project 2", DatasetID: "ds2", AutoCapture: true}))
	must(t, store.UpsertProject(ctx, domain.Project{ID: "prot", Name: "ml-user-profiles", DatasetName: "ml-user-profiles", DatasetID: "prot-ds"}))
	must(t, store.UpsertProject(ctx, domain.Project{ID: "disabled-p", Name: "Disabled", DatasetID: "disabled-ds", Status: "disabled"}))
	_, err := store.DB().ExecContext(ctx, `UPDATE projects SET is_protected=1 WHERE id='prot'`)
	must(t, err)
	_, err = store.DB().ExecContext(ctx, `UPDATE projects SET status='disabled' WHERE id='disabled-p'`)
	must(t, err)

	oversized := strings.Repeat("a", maxDocumentBody+1)
	wantBody := "## Superseded Rule\nUse the newer strategy."

	must(t, store.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO memories(
 id,dataset_id,kind,lifecycle_state,superseded_by_id,category,lesson_type,state_key,title,content,content_hash,effective_date,sort_ts_desc_key,created_at,updated_at
) VALUES
 ('mem-new','ds','memory','active',NULL,'architecture','state','s1','Current Rule','active body','hash-new','2026-12-07',10,'2026-12-07T01:00:00Z','2026-12-07T02:00:00Z'),
 ('mem-old','ds','memory','superseded','mem-new','architecture','state','s1','Old Rule',?,'hash-old','2026-12-01',20,'2026-12-01T01:00:00Z','2026-12-06T03:00:00Z'),
 ('mem-huge','ds','memory','superseded','mem-new','architecture','state','s2','Huge Rule',?,'hash-huge','2026-12-01',30,'2026-12-01T01:00:00Z','2026-12-06T03:00:00Z'),
 ('mem-other-old','ds2','memory','superseded',NULL,'ops','rule','','Other Old','other body','hash-other','2026-12-02',40,'2026-12-02T01:00:00Z','2026-12-02T01:00:00Z'),
 ('mem-prot-old','prot-ds','memory','superseded',NULL,'ops','rule','','Protected Old','secret body','hash-prot','2026-12-02',50,'2026-12-02T01:00:00Z','2026-12-02T01:00:00Z'),
 ('mem-dis-old','disabled-ds','memory','superseded',NULL,'ops','rule','','Disabled Old','disabled body','hash-dis','2026-12-02',60,'2026-12-02T01:00:00Z','2026-12-02T01:00:00Z')`,
			wantBody, oversized)
		return err
	}))
	// Active memory exists in engine; superseded memory does not (mirroring native engine readItem).
	fake.documents["mem-new"] = engine.Item{ID: "mem-new", DatasetID: "ds", Content: "active body", Label: "Current Rule", MimeType: "text/markdown"}

	// 200 OK: returns full ForgottenMemoryDetail including superseded_by_title.
	detail := manageJSON[domain.ForgottenMemoryDetail](t, s, http.MethodGet, "/api/projects/p/forgotten/mem-old", "", http.StatusOK)
	if detail.ID != "mem-old" || detail.DatasetID != "ds" || detail.SortKey != 20 ||
		detail.Title != "Old Rule" || detail.Content != wantBody || detail.MimeType != "text/markdown" ||
		detail.ContentHash != "hash-old" || detail.EffectiveDate != "2026-12-01" ||
		detail.CreatedAt != "2026-12-01T01:00:00Z" || detail.UpdatedAt != "2026-12-06T03:00:00Z" ||
		detail.Category != "architecture" || detail.LessonType != "state" ||
		detail.SupersededBy != "mem-new" || detail.SupersededByTitle != "Current Rule" ||
		detail.BytesTotal != len(wantBody) || detail.Truncated {
		t.Fatalf("unexpected forgotten detail: %+v", detail)
	}

	// Contract invariant: GET /api/knowledge/{ds}/{doc}/body still returns 404 for the same superseded memory.
	bodyDenied := manage(t, s, http.MethodGet, "/api/knowledge/ds/mem-old/body", "", http.StatusNotFound)
	requireCode(t, bodyDenied, "not_found")
	// Sanity check: active memory body still works on /api/knowledge/{ds}/{doc}/body.
	manage(t, s, http.MethodGet, "/api/knowledge/ds/mem-new/body", "", http.StatusOK)

	// 401 Unauthorized: missing token.
	unauth := request(t, s, http.MethodGet, "/api/projects/p/forgotten/mem-old", "", nil, http.StatusUnauthorized)
	requireCode(t, unauth, "unauthorized")

	// 403 Forbidden: agent token rejected on management API.
	agentDenied := request(t, s, http.MethodGet, "/api/projects/p/forgotten/mem-old", "", map[string]string{"Authorization": "Bearer " + testAgent}, http.StatusForbidden)
	requireCode(t, agentDenied, "management_required")

	// 403 Forbidden: protected project (ml-user-profiles) and non-active project.
	protDenied := manage(t, s, http.MethodGet, "/api/projects/prot/forgotten/mem-prot-old", "", http.StatusForbidden)
	requireCode(t, protDenied, "forbidden")
	disDenied := manage(t, s, http.MethodGet, "/api/projects/disabled-p/forgotten/mem-dis-old", "", http.StatusForbidden)
	requireCode(t, disDenied, "forbidden")

	// 400 Invalid Argument: whitespace-only memory_id.
	badID := manage(t, s, http.MethodGet, "/api/projects/p/forgotten/%20", "", http.StatusBadRequest)
	requireCode(t, badID, "invalid_argument")

	// 404 Not Found: missing project, active memory, cross-project memory.
	for _, tc := range []struct {
		name, path string
	}{
		{"missing-project", "/api/projects/no-such-project/forgotten/mem-old"},
		{"active-memory", "/api/projects/p/forgotten/mem-new"},
		{"cross-project-memory", "/api/projects/p/forgotten/mem-other-old"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := manage(t, s, http.MethodGet, tc.path, "", http.StatusNotFound)
			requireCode(t, resp, "not_found")
		})
	}

	// 413 Content Too Large: content exceeds maxDocumentBody.
	tooLarge := manage(t, s, http.MethodGet, "/api/projects/p/forgotten/mem-huge", "", http.StatusRequestEntityTooLarge)
	requireCode(t, tooLarge, "content_too_large")
}
