package native

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/zwhu/memlane/core/engine"
)

func TestTraceRetentionEvidenceUsesOnlyRealFragments(t *testing.T) {
	payload := map[string]any{
		"origin_function": "run_command", "status": "error",
		"method_params":       map[string]any{"command": "cat retained-parameter.go"},
		"method_return_value": `{"stderr":"real retained start ⟦omitted 420 runes⟧ real retained ending","image":"⟦media omitted; chars=12000⟧","_memlane_omitted":"⟦omitted members⟧"}`,
		"result":              map[string]any{"message": "unique result fragment"},
		"output":              []any{"independent phrase ⟦omitted 83 runes⟧ suffix", "independent phrase suffix", "⟦omitted members⟧"},
		"error_message":       "runner timeout ⟦omitted 4000 runes⟧ process group terminated",
		"trace_retention":     map[string]any{"version": json.Number("1"), "fields": []any{"method_return_value", "output", "error_message"}},
	}
	entry := sourceEntryTexts{Kind: RawEntryKindTrace, ToolValues: traceSourceValues(payload)}
	for _, phrase := range []string{"real retained start", "real retained ending", "cat retained-parameter.go", "runner timeout", "process group terminated", "unique result fragment", "independent phrase suffix"} {
		if !matchesSourcePhrase(entry, "tool", phrase) {
			t.Errorf("rejected genuine evidence %q", phrase)
		}
	}
	for _, phrase := range []string{"retained start real retained ending", "runner timeout process group terminated", "omitted 420 runes", "media omitted", "chars=12000", "omitted members", "removed middle secret", "_memlane_omitted"} {
		if matchesSourcePhrase(entry, "tool", phrase) {
			t.Errorf("accepted generated or missing evidence %q", phrase)
		}
	}
	row := RawEntryRow{Kind: RawEntryKindTrace, Payload: payload}
	for _, summary := range []string{traceSnippet(row), distillTraceSnippet(row)} {
		if utf8.RuneCountInString(summary) > 400 || !strings.Contains(summary, "runner timeout") {
			t.Errorf("bad summary length or diagnostics: %s", summary)
		}
	}
	legacy := sourceEntryTexts{Kind: RawEntryKindTrace, ToolValues: traceSourceValues(map[string]any{
		"method_return_value": map[string]any{"stderr": "old structure diagnostic"},
		"result":              `{"message":"old inside a string"}`,
	})}
	for _, phrase := range []string{"old structure diagnostic", "old inside a string"} {
		if !matchesSourcePhrase(legacy, "tool", phrase) {
			t.Errorf("old trace rejected %q", phrase)
		}
	}
}

func TestTraceRetentionNativeFTSLifecycleAndToolPhase(t *testing.T) {
	ctx := t.Context()
	e := openSlice2(t, Config{DBPath: filepath.Join(t.TempDir(), NativeDBFilename)})
	scope := engine.Scope{DatasetID: "ds"}
	qa, err := e.Ingest(ctx, engine.IngestRequest{Scope: scope, Kind: engine.IngestKindCaptureQA,
		IdempotencyKey: "qa", SourceMeta: engine.SourceMeta{SessionID: "s", NodeSet: []string{"set-one"}},
		Content: map[string]any{"question": "Why is archivequartz searchable?", "answer": "The pre-extract FTS is updated when ingest commits."}})
	must(t, err)
	var traces []RawEntryRow
	for _, key := range []string{"trace1", "trace2"} {
		trace, err := e.Ingest(ctx, engine.IngestRequest{Scope: scope, Kind: engine.IngestKindCaptureTrace,
			IdempotencyKey: key, SourceMeta: engine.SourceMeta{SessionID: "s", NodeSet: []string{"set-one"}},
			Content: map[string]any{"origin_function": "Bash", "method_params": map[string]any{"command": "cat README.md"}, "method_return_value": "tracevermilion",
				"trace_retention": map[string]any{"version": 1, "fields": []string{"method_return_value"}}}})
		must(t, err)
		var data []byte
		must(t, e.store.Reader().QueryRow(`SELECT payload_json FROM raw_entries WHERE id=?`, trace.EntryID).Scan(&data))
		payload := make(map[string]any)
		must(t, json.Unmarshal(data, &payload))
		if labels, ok := payload["node_set"].([]any); !ok || len(labels) != 1 || labels[0] != "set-one" {
			t.Fatalf("Native lost node set: %+v", payload)
		}
		traces = append(traces, RawEntryRow{ID: trace.EntryID, Kind: RawEntryKindTrace, Payload: payload})
	}
	if phases := BuildPhaseBlocks(traces); len(phases) != 1 || phases[0].End-phases[0].Start != 2 {
		t.Fatalf("same tool parameters created different phases: %+v", phases)
	}
	count := func(query string) int {
		t.Helper()
		var result int
		must(t, e.store.Reader().QueryRow(`SELECT count(*) FROM chunks_fts WHERE chunks_fts MATCH ?`, query).Scan(&result))
		return result
	}
	if count("archivequartz") == 0 || count("tracevermilion") != 0 {
		t.Fatal("QA should be indexed before extraction, Trace should have no raw FTS chunk")
	}
	var n int
	must(t, e.store.Reader().QueryRow(`SELECT count(*) FROM chunks WHERE raw_entry_id=?`, qa.EntryID).Scan(&n))
	if n == 0 {
		t.Fatal("QA chunk had no source entry ID")
	}
	must(t, e.store.Reader().QueryRow(`SELECT count(*) FROM raw_entries WHERE id=?`, qa.EntryID).Scan(&n))
	if n != 1 {
		t.Fatal("QA raw entry was missing before cache cleanup")
	}
	must(t, e.DeleteSessionCache(ctx, scope, "s"))
	if count("archivequartz") != 0 {
		t.Fatal("deleted QA still matches FTS")
	}
	must(t, e.store.Reader().QueryRow(`SELECT count(*) FROM chunks WHERE raw_entry_id=?`, qa.EntryID).Scan(&n))
	if n != 0 {
		t.Fatal("deleted QA kept a source chunk")
	}
	must(t, e.store.Reader().QueryRow(`SELECT count(*) FROM raw_entries WHERE id=?`, qa.EntryID).Scan(&n))
	if n != 0 {
		t.Fatal("deleted QA kept its raw entry")
	}
}

func TestTraceRetentionStructuredDiagnosticsRejectGeneratedKeysAndRoundedNumbers(t *testing.T) {
	payload := map[string]any{
		"error_message":   `{"_memlane_omitted":"⟦omitted members⟧","message":"kept diagnostic"}`,
		"result":          `{"_memlane_omitted_":"⟦omitted members⟧","exitCode":9007199254740993}`,
		"trace_retention": map[string]any{"version": 1, "fields": []string{"error_message", "result"}},
	}
	text := sourceEntryTexts{Kind: RawEntryKindTrace, ToolValues: traceSourceValues(payload)}
	for _, phrase := range []string{"_memlane_omitted", "9007199254740992"} {
		if matchesSourcePhrase(text, "tool", phrase) {
			t.Errorf("accepted text absent from the retained source: %q", phrase)
		}
	}
	for _, phrase := range []string{"kept diagnostic", "9007199254740993"} {
		if !matchesSourcePhrase(text, "tool", phrase) {
			t.Errorf("rejected retained source text: %q", phrase)
		}
	}
}

func TestTraceRetentionStructuredNumberSurvivesNativeIngestAndExtractionRead(t *testing.T) {
	e := openSlice2(t, Config{DBPath: filepath.Join(t.TempDir(), NativeDBFilename)})
	scope := engine.Scope{DatasetID: "ds"}
	for _, tc := range []struct {
		name    string
		nodeSet []string
	}{
		{name: "original"},
		{name: "node set re-encoding", nodeSet: []string{"trace-evidence"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			trace, err := e.Ingest(ctx, engine.IngestRequest{
				Scope: scope, Kind: engine.IngestKindCaptureTrace, IdempotencyKey: tc.name,
				SourceMeta: engine.SourceMeta{SessionID: "s", NodeSet: tc.nodeSet},
				Content:    json.RawMessage(`{"origin_function":"Read","result":{"id":9007199254740993,"text":"retained start ⟦omitted 2048 runes⟧ retained end"},"trace_retention":{"version":1,"original_bytes":2120,"stored_bytes":96,"fields":["result"]}}`),
			})
			must(t, err)
			rows, _, err := e.readSessionEntries(ctx, engine.ExtractRequest{Scope: scope, ExpectedEntryIDs: []string{trace.EntryID}})
			must(t, err)
			if len(rows) != 1 {
				t.Fatalf("read back %d Trace entries", len(rows))
			}
			if len(tc.nodeSet) > 0 {
				labels, ok := rows[0].Payload["node_set"].([]any)
				if !ok || len(labels) != 1 || labels[0] != tc.nodeSet[0] {
					t.Fatalf("re-encoded Trace lost the requested node set: %v", labels)
				}
			}
			candidates := []SourcePhrase{
				{EntryID: trace.EntryID, Role: "tool", Phrase: "9007199254740993"},
				{EntryID: trace.EntryID, Role: "tool", Phrase: "retained end"},
				{EntryID: trace.EntryID, Role: "tool", Phrase: "9007199254740992"},
				{EntryID: trace.EntryID, Role: "tool", Phrase: "omitted 2048 runes"},
			}
			ids := []string{trace.EntryID}
			verified, dropped := verifySourcePhrases(candidates, ids, ids, buildSourceEntryTexts(rows))
			if !slices.Equal(verified, candidates[:2]) || dropped != 2 {
				t.Fatalf("verified %+v and dropped %d candidates", verified, dropped)
			}
		})
	}
}

func TestRememberArchiveNativeSharedSessionKeepsOtherUserRows(t *testing.T) {
	ctx := t.Context()
	e := openSlice2(t, Config{DBPath: filepath.Join(t.TempDir(), NativeDBFilename)})
	insert := func(user, word string) engine.IngestResult {
		t.Helper()
		entry, err := e.Ingest(ctx, engine.IngestRequest{Scope: engine.Scope{DatasetID: "ds", UserID: user},
			Kind: engine.IngestKindCaptureQA, IdempotencyKey: user, SourceMeta: engine.SourceMeta{SessionID: "shared"},
			Content: map[string]any{"question": word, "answer": "Native archive QA"}})
		must(t, err)
		return entry
	}
	original := insert("original-user", "originalquartz")
	other := insert("other-user", "sharedcobalt")
	check := func(entryID, word string, want bool) {
		t.Helper()
		var raw, chunks, fts int
		db := e.store.Reader()
		must(t, db.QueryRowContext(ctx, `SELECT count(*) FROM raw_entries WHERE id=?`, entryID).Scan(&raw))
		must(t, db.QueryRowContext(ctx, `SELECT count(*) FROM chunks WHERE raw_entry_id=?`, entryID).Scan(&chunks))
		must(t, db.QueryRowContext(ctx, `SELECT count(*) FROM chunks_fts WHERE chunks_fts MATCH ?`, word).Scan(&fts))
		if (raw > 0) != want || (chunks > 0) != want || (fts > 0) != want {
			t.Fatalf("raw=%d chunks=%d fts=%d for %s, want present=%t", raw, chunks, fts, word, want)
		}
	}
	check(original.EntryID, "originalquartz", true)
	check(other.EntryID, "sharedcobalt", true)
	must(t, e.DeleteSessionCache(ctx, engine.Scope{DatasetID: "ds", UserID: "original-user"}, "shared"))
	check(original.EntryID, "originalquartz", false)
	check(other.EntryID, "sharedcobalt", true)
}

func TestToolGraphBatchKeepsExactTraceNumbers(t *testing.T) {
	ctx := t.Context()
	e := openSlice2(t, Config{DBPath: filepath.Join(t.TempDir(), NativeDBFilename)})
	scope := engine.Scope{DatasetID: "exact-graph"}
	for _, tc := range []struct {
		session, externalAgent, payload, wantAgent string
	}{
		{"external", "external-agent", `{"origin_function":"Read","agent_id":"ignored","result":{"number":1e309}}`, "external-agent"},
		{"payload", "", `{"origin_function":"Read","agent_id":"payload-agent","result":{"number":1e309}}`, "payload-agent"},
	} {
		t.Run(tc.session, func(t *testing.T) {
			req := engine.IngestRequest{Scope: scope, Kind: engine.IngestKindCaptureTrace,
				SourceMeta: engine.SourceMeta{SessionID: tc.session, ExternalMetadata: map[string]any{"agent_id": tc.externalAgent}},
				Content:    json.RawMessage(tc.payload)}
			exact, err := e.Ingest(ctx, req)
			must(t, err)
			var agent string
			must(t, e.store.Reader().QueryRowContext(ctx, "SELECT agent_id FROM raw_entries WHERE id=?", exact.EntryID).Scan(&agent))
			if agent != tc.wantAgent {
				t.Fatalf("stored agent = %q, want %q", agent, tc.wantAgent)
			}
			req.Content = json.RawMessage(`{"origin_function":"Read","result":"sibling marker"}`)
			sibling, err := e.Ingest(ctx, req)
			must(t, err)
			preview, err := e.PreviewToolGraph(ctx, engine.ToolGraphPreviewRequest{Scope: scope, SessionIDs: []string{tc.session}})
			must(t, err)
			if len(preview.Sessions) != 1 {
				t.Fatalf("preview sessions: %+v", preview.Sessions)
			}
			batch := engine.ToolGraphBatchRequest{Scope: scope, Action: "prepare", Review: preview.Sessions[0]}
			prepared, err := e.ToolGraphBatch(ctx, batch)
			must(t, err)
			if prepared.Batch == nil || prepared.Batch.End != 2 || !strings.Contains(prepared.Text, "1e309") || !strings.Contains(prepared.Text, "sibling marker") {
				t.Fatalf("prepared batch lost trace content: %+v", prepared)
			}
			batch.Batch = prepared.Batch
			loaded, err := e.readToolGraphBatch(ctx, batch, &engine.ToolGraphBatchResult{})
			must(t, err)
			if !slices.Contains(loaded.ids, exact.EntryID) || !slices.Contains(loaded.ids, sibling.EntryID) || loaded.text != prepared.Text {
				t.Fatalf("loaded batch disagrees with preparation: %+v", loaded)
			}
		})
	}
}

type traceReplayTestContext struct {
	context.Context
}

func (c traceReplayTestContext) LegacyTraceReplay(engine.IngestRequest, string) (string, bool) {
	return "2000-01-01T00:00:00.000400Z", true
}

func TestNativeTraceReplayCannotMatchDifferentExactNumbersOrPrincipals(t *testing.T) {
	for _, tc := range []struct {
		name, stored, incoming string
		nodes, legacy, proof   bool
		changePrincipal        string
		createdAt              string
	}{
		{name: "new without node set", stored: "9007199254740993", incoming: "9007199254740992"},
		{name: "new without node set with attempted proof", stored: "9007199254740992", incoming: "9007199254740993", proof: true},
		{name: "new with node set", stored: "9007199254740993", incoming: "9007199254740992", nodes: true},
		{name: "new with attempted proof", stored: "9007199254740992", incoming: "9007199254740993", nodes: true, proof: true},
		{name: "new lexical difference with attempted proof", stored: "1", incoming: "1.0", nodes: true, proof: true},
		{name: "legacy-shaped rounded integer without proof", stored: "9007199254740992", incoming: "9007199254740993", nodes: true, legacy: true},
		{name: "legacy lexical difference without proof", stored: "1", incoming: "1.0", nodes: true, legacy: true},
		{name: "legacy write 300 microseconds before claim", stored: "1", incoming: "1.0", nodes: true, legacy: true, proof: true, createdAt: "2000-01-01T00:00:00.000100Z"},
		{name: "legacy other session", stored: "1", incoming: "1.0", nodes: true, legacy: true, proof: true, changePrincipal: "session"},
		{name: "legacy other user", stored: "1", incoming: "1.0", nodes: true, legacy: true, proof: true, changePrincipal: "user"},
		{name: "legacy other agent", stored: "1", incoming: "1.0", nodes: true, legacy: true, proof: true, changePrincipal: "agent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var ctx context.Context = t.Context()
			e := openSlice2(t, Config{DBPath: filepath.Join(t.TempDir(), NativeDBFilename)})
			req := engine.IngestRequest{Scope: engine.Scope{DatasetID: "ds", UserID: "native-user"}, Kind: engine.IngestKindCaptureTrace,
				IdempotencyKey: "same-key", SourceMeta: engine.SourceMeta{SessionID: "session",
					ExternalMetadata: map[string]any{"agent_id": "native-agent", "legacy_trace_replay": true}}}
			if tc.nodes {
				req.SourceMeta.NodeSet = []string{"tools"}
			}
			req.Content = json.RawMessage(`{"origin_function":"Read","result":[{"number":` + tc.stored + `} ]}`)
			initial, err := e.Ingest(ctx, req)
			must(t, err)
			if !tc.legacy && initial.EntryID[14] != '7' {
				t.Errorf("new trace ID is not UUIDv7: %s", initial.EntryID)
			}
			if tc.legacy {
				must(t, e.store.WithWriteTx(ctx, func(tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, "UPDATE raw_entries SET id=?,created_at=COALESCE(NULLIF(?,''),created_at) WHERE id=?", "e88962f3-96b8-4cbc-9bc6-65a9bb96eed9", tc.createdAt, initial.EntryID)
					return err
				}))
			}
			if tc.proof {
				ctx = traceReplayTestContext{ctx}
			}
			switch tc.changePrincipal {
			case "session":
				req.SourceMeta.SessionID = "other-session"
			case "user":
				req.Scope.UserID = "other-user"
			case "agent":
				req.SourceMeta.ExternalMetadata["agent_id"] = "other-agent"
			}
			req.Content = json.RawMessage(`{"origin_function":"Read","result":[{"number":` + tc.incoming + `} ]}`)
			if got, err := e.Ingest(ctx, req); !errors.Is(err, engine.ErrConflict) {
				t.Fatalf("different request deduplicated: result=%+v err=%v", got, err)
			}
		})
	}
}
