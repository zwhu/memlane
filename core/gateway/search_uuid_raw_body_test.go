package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
)

type searchRawResponse struct {
	Items []rawItem `json:"items"`
}

func insertRawArchiveMessage(t *testing.T, store *domain.Store, datasetID, sessionID, agentID, userID, archiveState, title, content, eventAt string, seq int) {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"content": content,
	})
	must(t, err)
	key := fmt.Sprintf("k-%s-%s-%s-%s-%d", datasetID, sessionID, agentID, userID, seq)
	_, err = store.DB().ExecContext(t.Context(), `
		INSERT INTO conversation(
			record_kind, capture_key, project_id, dataset_id, session_id,
			agent_id, user_id, kind, event_at, payload_json, archive_state, archive_title,
			created_at, updated_at
		) VALUES (
			'message', ?, 'p', ?, ?, ?, ?, 'capture_qa', ?, ?, ?, ?, ?, ?
		)`,
		key, datasetID, sessionID, agentID, userID, eventAt, string(payload), archiveState, title, eventAt, eventAt,
	)
	must(t, err)
}

func queryRawSearchSessions(t *testing.T, s *Server, q string, extraParams string) []rawItem {
	t.Helper()
	endpoint := "/api/search?q=" + url.QueryEscape(q) + "&filter=raw"
	if extraParams != "" {
		endpoint += "&" + extraParams
	}
	res := decodeResponse[searchRawResponse](t, manage(t, s, http.MethodGet, endpoint, "", http.StatusOK))
	return res.Items
}

func TestSearchRawBodyUUIDSpellingsAndSemantics(t *testing.T) {
	const (
		canonUUID  = "a1b2c3d4-e5f6-4789-abcd-ef1234567890"
		noHyphen   = "a1b2c3d4e5f64789abcdef1234567890"
		upperUUID  = "A1B2C3D4-E5F6-4789-ABCD-EF1234567890"
		bracedUUID = "{a1b2c3d4-e5f6-4789-abcd-ef1234567890}"
	)

	for _, rawFromMessages := range []bool{false, true} {
		modeName := "archive_session"
		if rawFromMessages {
			modeName = "raw_sessions_from_messages"
		}
		t.Run(modeName, func(t *testing.T) {
			s, store, _ := testServer(t, func(cfg *Config) {
				cfg.RawSessionsFromMessages = rawFromMessages
			})
			ctx := t.Context()
			must(t, store.UpsertProject(ctx, domain.Project{
				ID: "p-uuid", Name: "UUID Project", DatasetID: canonUUID, AutoCapture: true, Aliases: []string{t.TempDir()},
			}))
			must(t, store.UpsertProject(ctx, domain.Project{
				ID: "p-scope-hyphen", Name: "Scope Hyphen", DatasetID: "scope-a", AutoCapture: true, Aliases: []string{t.TempDir()},
			}))
			must(t, store.UpsertProject(ctx, domain.Project{
				ID: "p-scope-plain", Name: "Scope Plain", DatasetID: "scopea", AutoCapture: true, Aliases: []string{t.TempDir()},
			}))

			// 1. Historical UUID spelling equivalence: no-hyphen, uppercase, braced, mixed old+new in same session.
			insertRawArchiveMessage(t, store, noHyphen, "sess-nohyphen", "agent", "u1", "available", "Generic Title", "body-only-token-nohyphen", "2026-12-01T10:00:00Z", 1)
			insertRawArchiveMessage(t, store, upperUUID, "sess-upper", "agent", "u1", "available", "Generic Title", "body-only-token-upper", "2026-12-01T10:01:00Z", 2)
			insertRawArchiveMessage(t, store, bracedUUID, "sess-braced", "agent", "u1", "available", "Generic Title", "body-only-token-braced", "2026-12-01T10:02:00Z", 3)
			insertRawArchiveMessage(t, store, noHyphen, "sess-mixed", "agent", "u1", "available", "Generic Title", "body-only-token-mixed-old", "2026-12-01T10:03:00Z", 4)
			insertRawArchiveMessage(t, store, canonUUID, "sess-mixed", "agent", "u1", "available", "Generic Title", "body-only-token-mixed-new", "2026-12-01T10:04:00Z", 5)

			// 2. Non-UUID exact isolation: scope-a vs scopea.
			insertRawArchiveMessage(t, store, "scope-a", "sess-scope-a", "agent", "u1", "available", "Generic Title", "nonuuid-token-alpha", "2026-12-01T10:05:00Z", 6)
			insertRawArchiveMessage(t, store, "scopea", "sess-scopea", "agent", "u1", "available", "Generic Title", "nonuuid-token-beta", "2026-12-01T10:06:00Z", 7)

			// 3. Principal 4-tuple isolation: same dataset + session_id, different agent_id or user_id.
			insertRawArchiveMessage(t, store, noHyphen, "sess-shared", "agent-a", "u1", "available", "Generic Title", "principal-token-agent-a", "2026-12-01T10:07:00Z", 8)
			insertRawArchiveMessage(t, store, noHyphen, "sess-shared", "agent-b", "u1", "available", "Generic Title", "principal-token-agent-b", "2026-12-01T10:08:00Z", 9)
			insertRawArchiveMessage(t, store, noHyphen, "sess-shared", "agent-a", "u2", "available", "Generic Title", "principal-token-user-2", "2026-12-01T10:09:00Z", 10)

			// 4. Case-insensitivity & Chinese substring.
			insertRawArchiveMessage(t, store, noHyphen, "sess-i18n", "agent", "u1", "available", "Generic Title", "PostgreSQL 数据库连接池枯竭排查", "2026-12-01T10:10:00Z", 11)

			// 5. Deleted and legacy_missing messages must never recall.
			insertRawArchiveMessage(t, store, noHyphen, "sess-deleted", "agent", "u1", "deleted", "Generic Title", "never-recall-deleted-token", "2026-12-01T10:11:00Z", 12)
			insertRawArchiveMessage(t, store, noHyphen, "sess-legacy-missing", "agent", "u1", "legacy_missing", "Generic Title", "never-recall-legacy-missing-token", "2026-12-01T10:12:00Z", 13)

			// Unregistered dataset must never leak.
			insertRawArchiveMessage(t, store, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "sess-unreg", "agent", "u1", "available", "Generic Title", "unregistered-secret-token", "2026-12-01T10:13:00Z", 14)

			// Verify 1: historical spellings & mixed session dedup.
			for _, tc := range []struct {
				q       string
				wantSID string
			}{
				{"body-only-token-nohyphen", "sess-nohyphen"},
				{"body-only-token-upper", "sess-upper"},
				{"body-only-token-braced", "sess-braced"},
				{"body-only-token-mixed-old", "sess-mixed"},
				{"body-only-token-mixed-new", "sess-mixed"},
			} {
				got := queryRawSearchSessions(t, s, tc.q, "")
				if len(got) != 1 || got[0].SessionID != tc.wantSID {
					t.Fatalf("query %q: got %+v, want single session %q", tc.q, got, tc.wantSID)
				}
			}
			mixed := queryRawSearchSessions(t, s, "body-only-token-mixed", "")
			if len(mixed) != 1 || mixed[0].SessionID != "sess-mixed" {
				t.Fatalf("mixed session dedup: got %+v, want 1 session", mixed)
			}

			// Verify 2: non-UUID isolation (scope-a vs scopea).
			gotScopeA := queryRawSearchSessions(t, s, "nonuuid-token-alpha", "project_id=p-scope-hyphen")
			if len(gotScopeA) != 1 || gotScopeA[0].SessionID != "sess-scope-a" {
				t.Fatalf("scope-a query: got %+v", gotScopeA)
			}
			if cross := queryRawSearchSessions(t, s, "nonuuid-token-alpha", "project_id=p-scope-plain"); len(cross) != 0 {
				t.Fatalf("scopea leaked scope-a session: %+v", cross)
			}
			if cross := queryRawSearchSessions(t, s, "nonuuid-token-beta", "project_id=p-scope-hyphen"); len(cross) != 0 {
				t.Fatalf("scope-a leaked scopea session: %+v", cross)
			}

			// Verify 3: 4-tuple principal isolation & unregistered/filtered isolation.
			gotAgentA := queryRawSearchSessions(t, s, "principal-token-agent-a", "")
			if len(gotAgentA) != 1 || gotAgentA[0].AgentID != "agent-a" || gotAgentA[0].UserID != "u1" {
				t.Fatalf("agent-a isolation: got %+v", gotAgentA)
			}
			gotUser2 := queryRawSearchSessions(t, s, "principal-token-user-2", "")
			if len(gotUser2) != 1 || gotUser2[0].AgentID != "agent-a" || gotUser2[0].UserID != "u2" {
				t.Fatalf("user-2 isolation: got %+v", gotUser2)
			}
			if leaked := queryRawSearchSessions(t, s, "unregistered-secret-token", ""); len(leaked) != 0 {
				t.Fatalf("unregistered dataset leaked: %+v", leaked)
			}
			if filtered := queryRawSearchSessions(t, s, "body-only-token-nohyphen", "project_id=p-scope-hyphen"); len(filtered) != 0 {
				t.Fatalf("project_id filter leaked: %+v", filtered)
			}

			// Verify 4: case-insensitivity & Chinese substring.
			if got := queryRawSearchSessions(t, s, "postgresql", ""); len(got) != 1 || got[0].SessionID != "sess-i18n" {
				t.Fatalf("case-insensitive search failed: %+v", got)
			}
			if got := queryRawSearchSessions(t, s, "连接池", ""); len(got) != 1 || got[0].SessionID != "sess-i18n" {
				t.Fatalf("chinese substring search failed: %+v", got)
			}

			// Verify 5: deleted and legacy_missing never recall.
			if got := queryRawSearchSessions(t, s, "never-recall-deleted-token", ""); len(got) != 0 {
				t.Fatalf("deleted message recalled: %+v", got)
			}
			if got := queryRawSearchSessions(t, s, "never-recall-legacy-missing-token", ""); len(got) != 0 {
				t.Fatalf("legacy_missing message recalled: %+v", got)
			}
		})
	}
}

func TestSearchRawBodyExplainQueryPlanUsesArchiveIndex(t *testing.T) {
	const (
		canonUUID = "c1d2e3f4-1111-4222-8333-444455556666"
		noHyphen  = "c1d2e3f4111142228333444455556666"
	)
	s, store, _ := testServer(t, nil)
	ctx := t.Context()
	must(t, store.UpsertProject(ctx, domain.Project{
		ID: "p-plan", Name: "Plan Project", DatasetID: canonUUID, AutoCapture: true, Aliases: []string{t.TempDir()},
	}))
	insertRawArchiveMessage(t, store, noHyphen, "sess-plan", "agent", "u1", "available", "Title", "plan-body-token", "2026-12-01T12:00:00Z", 1)

	refs := []datasetRef{{Kind: "project", ProjectID: "p-plan", ID: canonUUID}}
	rawRefs, err := json.Marshal(refs)
	must(t, err)
	spellings, err := resolveArchiveDatasetSpellings(ctx, store.DB(), refs)
	must(t, err)

	for _, rawFromMessages := range []bool{false, true} {
		s.cfg.RawSessionsFromMessages = rawFromMessages
		query := `EXPLAIN QUERY PLAN
			SELECT x.dataset_id, x.session_id
			FROM ` + s.rawDirectory() + ` x
			JOIN (SELECT json_extract(value,'$.project') AS project_id, json_extract(value,'$.id') AS dataset,
				memlane_catalog_identity(json_extract(value,'$.id')) AS identity
				FROM json_each(?1) WHERE json_extract(value,'$.kind')='project') p
				ON p.identity=memlane_catalog_identity(x.dataset_id)
			WHERE EXISTS (
				SELECT 1 FROM json_each(?4) ds
				JOIN conversation m INDEXED BY idx_capture_messages_archive
				  ON m.dataset_id=json_extract(ds.value,'$.raw')
				 AND m.session_id=x.session_id
				 AND m.agent_id=x.agent_id
				 AND m.user_id=x.user_id
				WHERE json_extract(ds.value,'$.id')=p.identity
				  AND m.record_kind='message'
				  AND m.archive_state IN ('available','legacy_missing')
				  AND m.archive_state='available'
				  AND instr(lower(json_extract(m.payload_json,'$.content')),lower(?2))>0
			)`
		rows, err := store.DB().QueryContext(ctx, query, string(rawRefs), "plan-body-token", "[]", spellings)
		must(t, err)
		var lines []string
		for rows.Next() {
			var id, parent, notUsed int
			var detail string
			must(t, rows.Scan(&id, &parent, &notUsed, &detail))
			lines = append(lines, detail)
		}
		must(t, rows.Err())
		must(t, rows.Close())
		plan := strings.Join(lines, "\n")
		if !strings.Contains(plan, "SEARCH m USING INDEX idx_capture_messages_archive (dataset_id=? AND session_id=? AND agent_id=? AND user_id=?)") {
			t.Fatalf("rawFromMessages=%v: expected idx_capture_messages_archive 4-col prefix search, got plan:\n%s", rawFromMessages, plan)
		}
		for _, line := range lines {
			if line == "SCAN m" || strings.HasPrefix(line, "SCAN m ") {
				t.Fatalf("rawFromMessages=%v: unexpected table scan on m:\n%s", rawFromMessages, plan)
			}
		}
		t.Logf("rawFromMessages=%v EXPLAIN QUERY PLAN ok:\n%s", rawFromMessages, plan)
	}
}

func TestSearchRawBody30KZeroHitPerformance(t *testing.T) {
	const (
		canonUUID = "d1e2f3a4-5555-4666-8777-888899990000"
		noHyphen  = "d1e2f3a4555546668777888899990000"
		totalRows = 30000
	)
	s, store, _ := testServer(t, nil)
	ctx := t.Context()
	must(t, store.UpsertProject(ctx, domain.Project{
		ID: "p-perf", Name: "Perf Project", DatasetID: canonUUID, AutoCapture: true, Aliases: []string{t.TempDir()},
	}))

	tx, err := store.DB().BeginTx(ctx, nil)
	must(t, err)
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO conversation(
			record_kind, capture_key, project_id, dataset_id, session_id,
			agent_id, user_id, kind, event_at, payload_json, archive_state, archive_title,
			created_at, updated_at
		) VALUES (
			'message', ?, 'p-perf', ?, ?, 'agent', 'u1', 'capture_qa', ?, ?, 'available', 'Perf Title', ?, ?
		)`)
	must(t, err)
	baseTime := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for i := range totalRows {
		ds := canonUUID
		if i%2 == 0 {
			ds = noHyphen
		}
		sid := fmt.Sprintf("sess-%04d", i%200)
		ts := baseTime.Add(time.Duration(i) * time.Second).Format(time.RFC3339)
		key := fmt.Sprintf("perf-%d", i)
		payload := fmt.Sprintf(`{"content":"routine conversation message number %d without target needle"}`, i)
		_, err = stmt.ExecContext(ctx, key, ds, sid, ts, payload, ts, ts)
		must(t, err)
	}
	must(t, stmt.Close())
	must(t, tx.Commit())

	for _, rawFromMessages := range []bool{false, true} {
		s.cfg.RawSessionsFromMessages = rawFromMessages
		start := time.Now()
		got := queryRawSearchSessions(t, s, "definitely-missing-needle-xyz-999", "")
		elapsed := time.Since(start)
		if len(got) != 0 {
			t.Fatalf("rawFromMessages=%v: expected 0 hits, got %d", rawFromMessages, len(got))
		}
		t.Logf("30K rows zero-hit search (rawFromMessages=%v): %v", rawFromMessages, elapsed)
		if elapsed > 2*time.Second {
			t.Fatalf("rawFromMessages=%v: 30K zero-hit search too slow: %v", rawFromMessages, elapsed)
		}
	}
}
