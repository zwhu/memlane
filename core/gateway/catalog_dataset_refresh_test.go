package gateway

import (
	"context"
	"net/http"
	"testing"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
)

func TestDatasetRefreshDistinguishesEmptySnapshotsFromAnOmittedDataset(t *testing.T) {
	modes := []struct {
		name         string
		refresh      func(*Server, context.Context, string) (*engine.SyncStats, error)
		publish      string
		omittedDoc   string
		sessionsOnly bool
	}{
		{name: "catalog", refresh: (*Server).SyncDatasetCatalog, publish: "ok"},
		{name: "sessions_only", refresh: (*Server).SyncDatasetSessions, publish: "pending", omittedDoc: "original-doc", sessionsOnly: true},
	}
	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			ctx := context.Background()
			projector := &wave3aRecordingProjector{}
			s, store, _ := testServer(t, func(cfg *Config) { cfg.Projector = projector })
			must(t, store.UpsertProject(ctx, domain.Project{ID: "other-project", Name: "Other", DatasetID: "other-dataset"}))
			snapshot := func(dataset, doc, session string) engine.CatalogDatasetSnapshot {
				return engine.CatalogDatasetSnapshot{DatasetID: dataset, Exists: true,
					Docs:     []engine.CatalogSnapshotDoc{{DatasetID: dataset, DocID: doc, DocLabel: doc, Kind: "knowledge", IsKnowledge: true}},
					Sessions: []engine.CatalogSnapshotSession{{DatasetID: dataset, UserID: "u1", SessionID: session, Status: "active"}},
				}
			}
			projector.onCall = func(_ []engine.CatalogDatasetTarget, _ engine.CatalogSnapshotOptions) (*engine.CatalogSnapshot, error) {
				return &engine.CatalogSnapshot{Datasets: []engine.CatalogDatasetSnapshot{
					snapshot("ds", "original-doc", "original-session"),
					snapshot("other-dataset", "other-doc", "other-session"),
				}}, nil
			}
			_, err := s.SyncCatalog(ctx)
			must(t, err)

			assertVisible := func(t *testing.T, project, doc, session string) {
				t.Helper()
				knowledge := decodeResponse[pageResult[catalogItem]](t, manage(t, s, "GET", "/api/knowledge?project_id="+project, "", http.StatusOK))
				if (doc == "" && len(knowledge.Items) != 0) || (doc != "" && (len(knowledge.Items) != 1 || knowledge.Items[0].DocID != doc)) {
					t.Fatalf("project %s knowledge: want %q, got %+v", project, doc, knowledge.Items)
				}
				records := decodeResponse[pageResult[rawItem]](t, manage(t, s, "GET", "/api/projects/"+project+"/raw-records?kind=session", "", http.StatusOK))
				if (session == "" && len(records.Items) != 0) || (session != "" && (len(records.Items) != 1 || records.Items[0].SessionID != session)) {
					t.Fatalf("project %s sessions: want %q, got %+v", project, session, records.Items)
				}
			}
			assertVisible(t, "p", "original-doc", "original-session")
			assertVisible(t, "other-project", "other-doc", "other-session")

			for _, tc := range []struct {
				name                 string
				reply                *engine.CatalogSnapshot
				wantDoc, wantSession string
			}{
				{name: "nil_snapshot", wantDoc: "original-doc", wantSession: "original-session"},
				{name: "empty_dataset_list", reply: &engine.CatalogSnapshot{}, wantDoc: "original-doc", wantSession: "original-session"},
				{name: "other_dataset_only", reply: &engine.CatalogSnapshot{Datasets: []engine.CatalogDatasetSnapshot{
					snapshot("other-dataset", "unexpected-doc", "unexpected-session"),
				}}, wantDoc: mode.omittedDoc},
			} {
				t.Run(tc.name, func(t *testing.T) {
					projector.onCall = func(targets []engine.CatalogDatasetTarget, opts engine.CatalogSnapshotOptions) (*engine.CatalogSnapshot, error) {
						if len(targets) != 1 || targets[0].DatasetID != "ds" || opts.SessionsOnly != mode.sessionsOnly {
							t.Fatalf("refresh asked for the wrong snapshot: targets=%+v options=%+v", targets, opts)
						}
						return tc.reply, nil
					}
					must(t, store.MarkCatalogPublishPending(ctx, "ds", "p"))
					_, err := mode.refresh(s, ctx, "ds")
					must(t, err)
					assertVisible(t, "p", tc.wantDoc, tc.wantSession)
					assertVisible(t, "other-project", "other-doc", "other-session")
					state, err := store.GetCatalogPublishState(ctx, "ds")
					must(t, err)
					if state.Status != mode.publish {
						t.Fatalf("pending full refresh: want %q, got %+v", mode.publish, state)
					}
				})
			}
		})
	}
}
