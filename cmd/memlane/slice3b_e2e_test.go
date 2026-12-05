package main

import (
	"database/sql"
	"encoding/json"
	"math"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/engine/native"
	"github.com/zwhu/memlane/core/gateway"
)

func TestAnchorForgottenRestoreEndToEnd(t *testing.T) {
	for _, crossKey := range []bool{false, true} {
		name := "same_key"
		if crossKey {
			name = "cross_key"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			root := t.TempDir()
			git := func(args ...string) string {
				t.Helper()
				cmd := exec.CommandContext(ctx, "git", append([]string{"-C", root, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false"}, args...)...)
				raw, err := cmd.Output()
				check(err)
				return string(raw)
			}
			git("init")
			check(os.WriteFile(filepath.Join(root, "anchor.go"), []byte("initial"), 0600))
			git("add", "anchor.go")
			git("commit", "-m", "initial")
			store, err := domain.OpenUnifiedStore(filepath.Join(t.TempDir(), "memlane.sqlite3"))
			check(err)
			defer store.Close()
			check(store.UpsertProject(ctx, domain.Project{ID: "p", DatasetID: "ds", Name: "Project", Aliases: []string{root}}, 0))
			check(store.WriteTx(ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `INSERT INTO agents(id,kind,name,created_at,updated_at) VALUES('agent','codex','Agent','','')`)
				return err
			}))
			eng, err := native.OpenWithHandles(ctx, native.Config{}, store.SQLiteHandles())
			check(err)
			defer eng.Close()
			scope := engine.Scope{DatasetID: "ds"}
			old, err := eng.Ingest(ctx, engine.IngestRequest{Scope: scope, Kind: engine.IngestKindDocument, Content: "anchorproof old"})
			check(err)
			newer, err := eng.Ingest(ctx, engine.IngestRequest{Scope: scope, Kind: engine.IngestKindDocument, Content: "anchorproof new anchor.go"})
			check(err)
			check(store.WriteTx(ctx, func(tx *sql.Tx) error {
				key := "same"
				if crossKey {
					key = "new"
				}
				if _, err := tx.ExecContext(ctx, "UPDATE memories SET lesson_type='state',state_key=? WHERE id=?", key, newer.DocumentID); err != nil {
					return err
				}
				predecessorLink := any(newer.DocumentID)
				if crossKey {
					predecessorLink = nil
					if _, err := tx.ExecContext(ctx, `INSERT INTO ops_records(id,kind,scope_id,subject_id,ref_id,status,payload_json,created_at,updated_at)
 VALUES('link','doc_redirect','ds',?,'redirect','active',json_object('target_dataset_id','ds','target_doc_id',?),'','')`, old.DocumentID, newer.DocumentID); err != nil {
						return err
					}
				}
				if _, err := tx.ExecContext(ctx, "UPDATE memories SET lesson_type='state',state_key='same',superseded_by_id=? WHERE id=?", predecessorLink, old.DocumentID); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO graph_entities(id,dataset_id,name,norm_name,entity_type,created_at,updated_at) VALUES
 ('one','ds','One','one','service','',''),('two','ds','Two','two','module','','')`); err != nil {
					return err
				}
				repo := native.GraphEdgeRepo{}
				if err := repo.UpsertEdgeSourcesTx(ctx, tx, native.GraphEdgeRecord{ID: "edge", DatasetID: "ds",
					SourceID: "one", TargetID: "two", Relation: "documents", Fact: "shared evidence",
					Sources: []native.GraphSource{{DocumentID: old.DocumentID, ContentHash: old.ContentHash},
						{DocumentID: newer.DocumentID, ContentHash: newer.ContentHash}}}); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, "UPDATE memories SET lifecycle_state='superseded' WHERE id=?", old.DocumentID); err != nil {
					return err
				}
				return eng.SyncForgottenIndex(ctx, tx, "ds", newer.DocumentID, []string{old.DocumentID})
			}))
			const management = "test-management-token-only"
			const agent = "test-agent-token-only"
			newServer := func() *gateway.Server {
				srv, err := gateway.NewServer(gateway.Config{Unified: store, Engine: eng, ManagementToken: management, AgentTokens: map[string]string{"agent": agent}})
				check(err)
				return srv
			}
			check(newServer().CheckProjectAnchors(ctx, "p"))
			search := func() engine.SearchHit {
				res, err := eng.Search(ctx, engine.SearchRequest{Scopes: []engine.Scope{scope}, Query: "anchorproof", Mode: engine.SearchModeChunks, Limit: 5})
				check(err)
				if len(res.Hits) != 1 {
					t.Fatalf("expected one search hit, got %d", len(res.Hits))
				}
				return res.Hits[0]
			}
			active := search()
			check(os.WriteFile(filepath.Join(root, "anchor.go"), []byte("updated"), 0600))
			git("add", "anchor.go")
			git("commit", "-m", "update anchor")
			srv := newServer()
			check(srv.CheckProjectAnchors(ctx, "p"))
			stale := search()
			if active.DocumentID != newer.DocumentID || stale.DocumentID != newer.DocumentID || active.Score == 0 || math.Abs(stale.Score-active.Score*0.75) > 1e-12 {
				t.Fatalf("expected active successor score to be multiplied by 0.75, got %g -> %g", active.Score, stale.Score)
			}
			check(eng.VerifySearchIndexIntegrity(ctx))
			var state string
			readState := func(id string) string {
				check(store.Reader().QueryRowContext(ctx, "SELECT lifecycle_state FROM memories WHERE id=?", id).Scan(&state))
				return state
			}
			if readState(newer.DocumentID) != "stale" {
				t.Fatal("successor was not marked stale")
			}
			request := func(method, path, token string, want int) *httptest.ResponseRecorder {
				t.Helper()
				r := httptest.NewRequestWithContext(ctx, method, path, nil)
				r.Header.Set("Authorization", "Bearer "+token)
				w := httptest.NewRecorder()
				srv.Handler().ServeHTTP(w, r)
				if w.Code != want {
					t.Fatalf("%s returned %d, want %d", method, w.Code, want)
				}
				return w
			}
			const list = "/api/projects/p/forgotten"
			restore := list + "/" + old.DocumentID + "/restore"
			request("GET", list, agent, 403)
			request("POST", restore, agent, 403)
			response := request("GET", list, management, 200)
			var listing struct{ Items []domain.ForgottenMemory }
			check(json.Unmarshal(response.Body.Bytes(), &listing))
			if len(listing.Items) != 1 || listing.Items[0].ID != old.DocumentID || listing.Items[0].SupersededBy != newer.DocumentID {
				t.Fatal("forgotten list did not return the predecessor and its replacement")
			}
			request("POST", restore, management, 200)
			if readState(old.DocumentID) != "active" || readState(newer.DocumentID) != "superseded" || search().DocumentID != old.DocumentID {
				t.Fatal("restored predecessor was not the only searchable memory")
			}
			var evidenceID, sourceType, targetType string
			check(store.Reader().QueryRowContext(ctx, `SELECT json_extract(e.sources_json,'$[0].document_id'),src.entity_type,dst.entity_type
 FROM graph_edges e JOIN graph_entities src ON src.dataset_id=e.dataset_id AND src.id=e.src_id
 JOIN graph_entities dst ON dst.dataset_id=e.dataset_id AND dst.id=e.dst_id
 WHERE e.dataset_id='ds' AND json_array_length(e.sources_json)=1 AND e.superseded_by IS NULL`).Scan(&evidenceID, &sourceType, &targetType))
			if evidenceID != old.DocumentID {
				t.Fatal("graph evidence did not follow the restored predecessor")
			}
			var entityCount int
			check(store.Reader().QueryRowContext(ctx, "SELECT count(*) FROM graph_entities WHERE dataset_id='ds'").Scan(&entityCount))
			if sourceType != "service" || targetType != "module" || entityCount != 2 {
				t.Fatalf("restored graph has source type %q, target type %q and %d entities", sourceType, targetType, entityCount)
			}
			check(eng.VerifySearchIndexIntegrity(ctx))
		})
	}
}
