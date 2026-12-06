package native

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/zwhu/memlane/core/engine"
)

func seedHighTraceSession(t *testing.T, e *Engine, db *sql.DB, scope engine.Scope, session string, tracesPerTurn []int) (qaIDs, traceIDs []string) {
	t.Helper()
	ctx := t.Context()
	base := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	sec := 0
	nextTime := func() string {
		sec++
		return base.Add(time.Duration(sec) * time.Second).Format(time.RFC3339)
	}
	for turnIdx, nTraces := range tracesPerTurn {
		promptTime := nextTime()
		for j := range nTraces {
			var payload map[string]any
			switch {
			case j == nTraces-2 && nTraces >= 4:
				payload = map[string]any{
					"time":            nextTime(),
					"origin_function": "run_command",
					"status":          "error",
					"method_params":   map[string]any{"command": fmt.Sprintf("go test ./pkg/turn%d", turnIdx)},
					"error_message":   fmt.Sprintf("turn%d failure reproduced", turnIdx),
				}
			case j%7 == 0:
				payload = map[string]any{
					"time":            nextTime(),
					"origin_function": "edit_file",
					"status":          "success",
					"method_params":   map[string]any{"path": fmt.Sprintf("core/turn%d/file%d.go", turnIdx, j)},
				}
			case j%5 == 0:
				payload = map[string]any{
					"time":            nextTime(),
					"origin_function": "run_command",
					"status":          "success",
					"method_params":   map[string]any{"command": fmt.Sprintf("go test ./core/turn%d", turnIdx)},
				}
			default:
				payload = map[string]any{
					"time":            nextTime(),
					"origin_function": "read_file",
					"status":          "success",
					"method_params":   map[string]any{"path": fmt.Sprintf("core/turn%d/read%d.go", turnIdx, j)},
				}
			}
			res, err := e.Ingest(ctx, engine.IngestRequest{
				Scope:      scope,
				Kind:       engine.IngestKindCaptureTrace,
				SourceMeta: engine.SourceMeta{SessionID: session, ContextDate: "2026-12-06"},
				Content:    payload,
			})
			must(t, err)
			traceIDs = append(traceIDs, res.EntryID)
		}
		res, err := e.Ingest(ctx, engine.IngestRequest{
			Scope:      scope,
			Kind:       engine.IngestKindCaptureQA,
			SourceMeta: engine.SourceMeta{SessionID: session, ContextDate: "2026-12-06"},
			Content: map[string]any{
				"prompt_time": promptTime,
				"time":        nextTime(),
				"question":    fmt.Sprintf("How does turn %d slicing work?", turnIdx),
				"answer":      fmt.Sprintf("Turn %d conclusion: QA %d is preserved cleanly.", turnIdx, turnIdx),
			},
		})
		must(t, err)
		qaIDs = append(qaIDs, res.EntryID)
	}
	// Mark all rows as claimed/engine_started like Gateway InboxWorker before Extract.
	_, err := db.ExecContext(ctx, `UPDATE messages SET extract_phase='engine_started', extract_attempt_id='attempt-1', extract_batch_id='attempt-1'
		WHERE dataset_id=? AND session_id=?`, scope.DatasetID, session)
	must(t, err)
	return qaIDs, traceIDs
}

func TestHighTraceSessionSlicingSkipsZeroQAAndSettlesTraces(t *testing.T) {
	cases := []struct {
		name          string
		tracesPerTurn []int
	}{
		{"4_qas_153_traces_balanced", []int{38, 38, 38, 39}},
		{"4_qas_153_traces_skewed_single_turn", []int{150, 1, 1, 1}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			scope := engine.Scope{DatasetID: "d"}
			var prompts []string
			e, db := openV30Test(t, completionFunc(func(_ context.Context, req CompletionRequest) (string, error) {
				userPrompt := req.Messages[len(req.Messages)-1].Content
				prompts = append(prompts, userPrompt)
				if !strings.Contains(userPrompt, "[role=user] User:") {
					t.Errorf("dispatched a 0-QA trace-only slice to the LLM:\n%s", userPrompt)
				}
				return `{"lessons":[{"title":"Slicing rule","statement":"High-trace turns keep QA anchored and trim overflow traces.","why_learned":"Observed in session QA turns.","lesson_type":"convention","source_indices":[1],"search_terms":["high-trace slicing"]}],"entities":[],"edges":[]}`, nil
			}))

			qaIDs, traceIDs := seedHighTraceSession(t, e, db, scope, "s-7861561c", tc.tracesPerTurn)
			allIDs := slices.Concat(qaIDs, traceIDs)
			if len(qaIDs) != 4 || len(traceIDs) != 153 || len(allIDs) != 157 {
				t.Fatalf("unexpected fixture size: qas=%d traces=%d", len(qaIDs), len(traceIDs))
			}

			// Verify naive 40-entry slicing would have emitted >= 4 windows.
			rows, err := e.readSessionEntries(ctx, engine.ExtractRequest{Scope: scope, SessionIDs: []string{"s-7861561c"}})
			must(t, err)
			naiveWindows, _ := PackBudgetWindows(BuildTurns(rows), allIDs, maxWindowsPerRun)
			if len(naiveWindows) < 4 {
				t.Fatalf("expected naive 40-entry slicing to need >= 4 windows, got %d", len(naiveWindows))
			}

			committedGroups := map[string][]string{}
			req := engine.ExtractRequest{
				Scope:            scope,
				Mode:             engine.ExtractModeSessions,
				SessionIDs:       []string{"s-7861561c"},
				ExpectedEntryIDs: allIDs,
				AttemptID:        "attempt-1",
				PrepareGroupCommit: func(key string, ids []string) error {
					committedGroups[key] = slices.Clone(ids)
					return nil
				},
			}
			out, err := e.Extract(ctx, req)
			must(t, err)
			if !out.OK || out.PendingGroups != 0 {
				t.Fatalf("extract result = %+v", out)
			}
			// (a) 0 LLM calls on 0-QA trace-only slices (checked in completer too)
			// (c) Dramatic drop in LLM calls: 1 call vs >= 4 naive 40-entry slices.
			if out.ModelCalls != 1 || len(prompts) != 1 {
				t.Fatalf("ModelCalls=%d prompts=%d, want 1 (naive=%d)", out.ModelCalls, len(prompts), len(naiveWindows))
			}
			// (b) All 4 QAs appear in the LLM prompt and a lesson is published.
			for i := range 4 {
				wantQA := fmt.Sprintf("How does turn %d slicing work?", i)
				if !strings.Contains(prompts[0], wantQA) {
					t.Errorf("LLM prompt missing QA %d (%q)", i, wantQA)
				}
			}
			if len(out.TouchedDocIDs) != 1 {
				t.Fatalf("TouchedDocIDs = %v, want 1 published lesson", out.TouchedDocIDs)
			}
			hits, err := e.Search(ctx, engine.SearchRequest{
				Scopes:  []engine.Scope{scope},
				Query:   "high-trace slicing",
				Filters: engine.SearchFilters{Kind: "distilled"},
			})
			must(t, err)
			if len(hits.Hits) != 1 || hits.Hits[0].DocumentID != out.TouchedDocIDs[0] {
				t.Fatalf("published lesson not searchable: %+v", hits.Hits)
			}
			// (d) All 157 entries covered and settled cleanly; zero queued/claimed/engine_started leaks.
			covered := slices.Clone(out.CoveredEntryIDs)
			wantAll := slices.Clone(allIDs)
			slices.Sort(covered)
			slices.Sort(wantAll)
			if !slices.Equal(covered, wantAll) {
				t.Fatalf("CoveredEntryIDs count=%d want %d", len(covered), len(wantAll))
			}
			confirmed, err := e.ConfirmSessionEntryCoverage(ctx, req)
			must(t, err)
			if !slices.Equal(confirmed, wantAll) {
				t.Fatalf("ConfirmSessionEntryCoverage count=%d want %d", len(confirmed), len(wantAll))
			}
			var unsettled int
			must(t, db.QueryRowContext(ctx, `SELECT count(*) FROM messages
				WHERE dataset_id='d' AND session_id='s-7861561c'
				AND (extract_phase NOT IN ('succeeded','reviewed_empty') OR extract_result_unknown<>0)`).Scan(&unsettled))
			if unsettled != 0 {
				t.Fatalf("leaked %d unsettled message rows", unsettled)
			}
			// Trimmed supporting traces have a committed empty extract_group_run receipt.
			var emptyReceipts int
			must(t, db.QueryRowContext(ctx, `SELECT count(*) FROM ops_records
				WHERE kind='extract_group_run' AND scope_id='d' AND status='committed'
				AND json_array_length(payload_json,'$.document_ids')=0
				AND json_array_length(payload_json,'$.entry_ids')>0`).Scan(&emptyReceipts))
			if emptyReceipts != 1 {
				t.Fatalf("empty trimmed trace receipts = %d, want 1", emptyReceipts)
			}
			// Replay reuses both the QA window receipt and the trimmed trace receipt with 0 LLM calls.
			req.AttemptID = "attempt-replay"
			replay, err := e.Extract(ctx, req)
			must(t, err)
			if !replay.OK || replay.ModelCalls != 0 || replay.ReusedGroups != len(committedGroups) {
				t.Fatalf("replay = %+v, committedGroups=%d", replay, len(committedGroups))
			}
			must(t, e.VerifySearchIndexIntegrity(ctx))
		})
	}
}

func TestHighTraceSession11QAs290TracesReduction(t *testing.T) {
	ctx := t.Context()
	scope := engine.Scope{DatasetID: "d"}
	// 11 QAs + 290 traces (similar to real session 1c1934c8).
	tracesPerTurn := []int{30, 25, 28, 22, 35, 20, 26, 24, 30, 25, 25}
	e, db := openV30Test(t, completionFunc(func(_ context.Context, req CompletionRequest) (string, error) {
		userPrompt := req.Messages[len(req.Messages)-1].Content
		if !strings.Contains(userPrompt, "[role=user] User:") {
			t.Errorf("dispatched 0-QA trace-only slice to LLM")
		}
		return `{"lessons":[],"entities":[],"edges":[]}`, nil
	}))
	qaIDs, traceIDs := seedHighTraceSession(t, e, db, scope, "s-1c1934c8", tracesPerTurn)
	allIDs := slices.Concat(qaIDs, traceIDs)
	if len(qaIDs) != 11 || len(traceIDs) != 290 {
		t.Fatalf("fixture mismatch: qas=%d traces=%d", len(qaIDs), len(traceIDs))
	}

	req := engine.ExtractRequest{
		Scope:            scope,
		Mode:             engine.ExtractModeSessions,
		SessionIDs:       []string{"s-1c1934c8"},
		ExpectedEntryIDs: allIDs,
		AttemptID:        "attempt-11",
	}
	out, err := e.Extract(ctx, req)
	must(t, err)
	if !out.OK || out.PendingGroups != 0 {
		t.Fatalf("extract = %+v", out)
	}
	// Naive 40-entry slicing needed 8 windows (301/40); QA-anchored slicing needs 3.
	if out.ModelCalls != 3 {
		t.Fatalf("ModelCalls = %d, want 3 (down from 8 naive windows)", out.ModelCalls)
	}
	confirmed, err := e.ConfirmSessionEntryCoverage(ctx, req)
	must(t, err)
	if len(confirmed) != len(allIDs) {
		t.Fatalf("confirmed = %d, want %d", len(confirmed), len(allIDs))
	}
	var leaked int
	must(t, db.QueryRowContext(ctx, `SELECT count(*) FROM messages
		WHERE dataset_id='d' AND session_id='s-1c1934c8' AND extract_phase NOT IN ('succeeded','reviewed_empty')`).Scan(&leaked))
	if leaked != 0 {
		t.Fatalf("leaked %d rows", leaked)
	}
}

func TestZeroQATraceOnlySessionMakesZeroLLMCallsAndPreservesToolGraph(t *testing.T) {
	ctx := t.Context()
	scope := engine.Scope{DatasetID: "d"}
	toolGraphCalls := 0
	allowLLM := false
	e, db := openV30Test(t, completionFunc(func(context.Context, CompletionRequest) (string, error) {
		if !allowLLM {
			t.Fatal("normal session distillation must not call LLM on 0-QA trace-only session")
		}
		toolGraphCalls++
		return `{"entities":[{"name":"Inputs","entity_type":"concept","summary":"Primary","aliases":[]},{"name":"Outputs","entity_type":"concept","summary":"Secondary","aliases":[]}],"edges":[{"src_name":"Inputs","src_type":"concept","dst_name":"Outputs","dst_type":"concept","rel":"links","fact_text":"Inputs link outputs"}]}`, nil
	}))
	var traceIDs []string
	for i := range 60 {
		res, err := e.Ingest(ctx, engine.IngestRequest{
			Scope:      scope,
			Kind:       engine.IngestKindCaptureTrace,
			SourceMeta: engine.SourceMeta{SessionID: "trace-only"},
			Content:    map[string]any{"origin_function": "read_file", "status": "success", "method_params": map[string]any{"path": fmt.Sprintf("f%d.go", i)}},
		})
		must(t, err)
		traceIDs = append(traceIDs, res.EntryID)
	}
	_, err := db.ExecContext(ctx, `UPDATE messages SET extract_phase='engine_started', extract_attempt_id='a1', extract_batch_id='a1' WHERE session_id='trace-only'`)
	must(t, err)

	req := engine.ExtractRequest{
		Scope:            scope,
		Mode:             engine.ExtractModeSessions,
		SessionIDs:       []string{"trace-only"},
		ExpectedEntryIDs: traceIDs,
		AttemptID:        "a1",
	}
	out, err := e.Extract(ctx, req)
	must(t, err)
	if !out.OK || out.ModelCalls != 0 || out.PendingGroups != 0 || len(out.CoveredEntryIDs) != 60 {
		t.Fatalf("trace-only ExtractModeSessions = %+v", out)
	}
	confirmed, err := e.ConfirmSessionEntryCoverage(ctx, req)
	must(t, err)
	if len(confirmed) != 60 {
		t.Fatalf("confirmed = %d, want 60", len(confirmed))
	}
	var reviewedEmpty int
	must(t, db.QueryRowContext(ctx, `SELECT count(*) FROM messages WHERE session_id='trace-only' AND extract_phase='reviewed_empty' AND extract_result_unknown=0`).Scan(&reviewedEmpty))
	if reviewedEmpty != 60 {
		t.Fatalf("reviewed_empty = %d, want 60", reviewedEmpty)
	}

	// Explicit ExtractModeToolGraph on the same trace-only session still runs normally.
	allowLLM = true
	preview, err := e.PreviewToolGraph(ctx, engine.ToolGraphPreviewRequest{Scope: scope, SessionIDs: []string{"trace-only"}})
	must(t, err)
	if len(preview.Sessions) != 1 {
		t.Fatalf("tool_graph preview = %+v", preview)
	}
	tgOut, err := e.Extract(ctx, engine.ExtractRequest{
		Scope:          scope,
		Mode:           engine.ExtractModeToolGraph,
		SessionIDs:     []string{"trace-only"},
		ToolGraphScope: []engine.ToolGraphSessionPreview{preview.Sessions[0]},
	})
	must(t, err)
	if !tgOut.OK || toolGraphCalls == 0 || len(tgOut.TouchedDocIDs) == 0 {
		t.Fatalf("explicit tool_graph broken: calls=%d out=%+v", toolGraphCalls, tgOut)
	}
}

func TestPackSessionWindowsPrioritizesErrorsAndTrimsHugeQAOverflow(t *testing.T) {
	// 1. Priority ordering: error > change/verify > recent explore, preserving chronological order.
	var traces []RawEntryRow
	var ids []string
	ids = append(ids, "qa-1")
	for i := range 20 {
		id := fmt.Sprintf("t-%02d", i)
		ids = append(ids, id)
		var payload map[string]any
		switch i {
		case 3:
			payload = map[string]any{"origin_function": "run_command", "status": "error", "error_message": "boom", "method_params": map[string]any{"command": "go test ./..."}}
		case 7:
			payload = map[string]any{"origin_function": "edit_file", "status": "success", "method_params": map[string]any{"path": "a.go"}}
		case 12:
			payload = map[string]any{"origin_function": "run_command", "status": "success", "method_params": map[string]any{"command": "go test ./..."}}
		default:
			payload = map[string]any{"origin_function": "read_file", "status": "success", "method_params": map[string]any{"path": fmt.Sprintf("r%d.go", i)}}
		}
		traces = append(traces, RawEntryRow{ID: id, Kind: RawEntryKindTrace, DeliveryPurpose: "tool_evidence", Payload: payload})
	}
	turns := []Turn{{QAEntryID: "qa-1", Request: "fix test", FinalAnswer: "fixed", Traces: traces}}
	windows, skipped, deferred := PackSessionWindows(turns, ids, maxWindowsPerRun)
	if len(windows) != 1 || len(skipped) != 0 || len(deferred) != 0 {
		t.Fatalf("windows=%d skipped=%d deferred=%d", len(windows), len(skipped), len(deferred))
	}
	wantClaimed := []string{"qa-1", "t-03", "t-07", "t-12", "t-15", "t-16", "t-17", "t-18", "t-19"}
	if !slices.Equal(windows[0].ClaimedEntryIDs, wantClaimed) {
		t.Fatalf("ClaimedEntryIDs = %v, want %v", windows[0].ClaimedEntryIDs, wantClaimed)
	}
	if len(windows[0].TrimmedEntryIDs) != 20-MaxSupportingTracesPerTurn {
		t.Fatalf("TrimmedEntryIDs len = %d, want %d", len(windows[0].TrimmedEntryIDs), 20-MaxSupportingTracesPerTurn)
	}

	// 2. Large QAs + long traces split cleanly across QA-anchored windows without ever spawning a 0-QA continuation window.
	var longTraces []RawEntryRow
	for i := range 12 {
		longTraces = append(longTraces, RawEntryRow{
			ID: fmt.Sprintf("lt-%02d", i), Kind: RawEntryKindTrace, DeliveryPurpose: "tool_evidence",
			Payload: map[string]any{"origin_function": "run_command", "status": "success", "method_params": map[string]any{"command": "go test " + strings.Repeat("pkg ", 90)}},
		})
	}
	hugeTurn := Turn{
		QAEntryID:   "qa-huge-1",
		Request:     strings.Repeat("问", MaxQAQuestionRunes),
		FinalAnswer: strings.Repeat("答", MaxQAAnswerRunes),
		Traces:      longTraces,
	}
	hugeTurn2 := Turn{
		QAEntryID:   "qa-huge-2",
		Request:     strings.Repeat("问", MaxQAQuestionRunes),
		FinalAnswer: strings.Repeat("答", MaxQAAnswerRunes),
		Traces: []RawEntryRow{{
			ID: "lt-turn2", Kind: RawEntryKindTrace, DeliveryPurpose: "tool_evidence",
			Payload: map[string]any{"origin_function": "edit_file", "status": "success", "method_params": map[string]any{"path": "core/a.go"}},
		}},
	}
	hugeIDs := []string{"qa-huge-1", "qa-huge-2", "lt-turn2"}
	for _, tr := range longTraces {
		hugeIDs = append(hugeIDs, tr.ID)
	}
	windows, skipped, deferred = PackSessionWindows([]Turn{hugeTurn, hugeTurn2}, hugeIDs, 0)
	if len(windows) != 2 || len(skipped) != 0 || len(deferred) != 0 {
		t.Fatalf("huge QA packing: windows=%d skipped=%d deferred=%d", len(windows), len(skipped), len(deferred))
	}
	for i, w := range windows {
		if !strings.Contains(w.FormattedText, "[role=user] User:") {
			t.Fatalf("window %d is missing QA", i)
		}
		if utf8.RuneCountInString(w.FormattedText+w.LeadInContext) > DefaultWindowMaxChars {
			t.Fatalf("window %d exceeded DefaultWindowMaxChars", i)
		}
	}
}

func TestPackSessionWindowsDefersTracesOfDeferredQAs(t *testing.T) {
	makeTurn := func(idx int, nTraces int) (Turn, []string) {
		qaID := fmt.Sprintf("qa-%d", idx)
		turn := Turn{
			QAEntryID:   qaID,
			Request:     strings.Repeat("q", MaxQAQuestionRunes),
			FinalAnswer: strings.Repeat("a", MaxQAAnswerRunes),
		}
		ids := []string{qaID}
		for j := range nTraces {
			tid := fmt.Sprintf("t-%d-%d", idx, j)
			turn.Traces = append(turn.Traces, RawEntryRow{
				ID: tid, Kind: RawEntryKindTrace, DeliveryPurpose: "tool_evidence",
				Payload: map[string]any{"origin_function": "edit_file", "method_params": map[string]any{"path": tid + ".go"}},
			})
			ids = append(ids, tid)
		}
		return turn, ids
	}
	// Each turn is ~11,000 runes, so 2 turns fit in window 0 (~22,500 runes) and turn 2 overflows to window 1.
	t0, ids0 := makeTurn(0, 12)
	t1, ids1 := makeTurn(1, 12)
	t2, ids2 := makeTurn(2, 12)
	all := slices.Concat(ids0, ids1, ids2)

	windows, skipped, deferred := PackSessionWindows([]Turn{t0, t1, t2}, all, 1)
	if len(windows) != 1 || len(skipped) != 0 {
		t.Fatalf("windows=%d skipped=%d, want 1 and 0", len(windows), len(skipped))
	}
	// Turn 2's QA AND all 12 of Turn 2's traces must remain deferred for Run 2 (not trimmed into Window 0).
	if !slices.Equal(deferred, ids2) {
		t.Fatalf("deferred = %v, want %v", deferred, ids2)
	}
	// Exact disjoint partition check across claimed + trimmed + deferred.
	got := slices.Concat(windows[0].ClaimedEntryIDs, windows[0].TrimmedEntryIDs, deferred)
	slices.Sort(got)
	want := slices.Clone(all)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("partition mismatch: got %d entries, want %d", len(got), len(want))
	}
}
