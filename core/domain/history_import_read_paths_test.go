package domain

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/zwhu/memlane/core/engine"
)

func TestHistoryImportReadPathsNewEnrichOnDedupTier1AndTrailing(t *testing.T) {
	s := openTestUnified(t)
	ctx := t.Context()

	must(t, s.UpsertProject(ctx, Project{
		ID:        "proj-rp",
		DatasetID: "ds-rp",
		Name:      "ReadPaths Project",
		Aliases:   []string{"/tmp/memlane-rp"},
	}, 0))

	// 1. Import initial session with Turn 0 (no read_paths yet) + Turn 1 (with read_paths + FTS).
	res1, err := s.ImportHistoricalSessionBatch(ctx, HistorySessionBatchInput{
		ProjectID: "proj-rp",
		DatasetID: "ds-rp",
		SessionID: "sess-rp-1",
		AgentKind: "codex",
		Title:     "Read Paths Session",
		Turns: []HistoryTurnInput{
			{
				MessageID: "turn:1",
				TurnIndex: 0,
				Question:  "Audit boundaries",
				Answer:    "Checked boundaries.",
				EventAt:   "2026-12-10T10:00:00Z",
			},
			{
				MessageID:          "turn:2",
				TurnIndex:          1,
				Question:           "Check roadmap",
				Answer:             "Reviewed roadmap.",
				EventAt:            "2026-12-10T10:05:00Z",
				ReadPaths:          []string{"docs/product/roadmap.md", "AGENTS.md"},
				PostErrorReadPaths: []string{"AGENTS.md"},
			},
		},
	})
	if err != nil {
		t.Fatalf("initial import: %v", err)
	}
	if res1.ImportedQACount != 2 {
		t.Fatalf("got ImportedQACount=%d, want 2", res1.ImportedQACount)
	}

	// Capture row_id, phases, and updated_at of turn:1, and seed an existing trace phrase in search_chunks.
	var row1ID int64
	var origCapPhase, origExtPhase, origPurpose, origUpdatedAt string
	if err := s.Reader().QueryRowContext(ctx,
		`SELECT row_id, capture_phase, extract_phase, delivery_purpose, updated_at
		 FROM messages WHERE dataset_id='ds-rp' AND session_id='sess-rp-1' AND json_extract(meta_json,'$.message_id')='turn:1'`).
		Scan(&row1ID, &origCapPhase, &origExtPhase, &origPurpose, &origUpdatedAt); err != nil {
		t.Fatalf("query turn:1: %v", err)
	}
	must(t, s.WriteTx(ctx, func(tx *sql.Tx) error {
		return engine.AppendQASearchPhrasesTx(ctx, tx, "ds-rp", row1ID, []string{"ERR_EXISTING_TRACE_PHRASE"})
	}))

	// 2. H2 Enrich-on-Dedup:
	// - turn:1 matches Tier-1 uniquely -> MUST enrich read_paths + append FTS without erasing ERR_EXISTING_TRACE_PHRASE or modifying phases/updated_at!
	// - turn:tier2-only has a DIFFERENT message_id but same Q&A as turn:1 -> Tier-2 content match ONLY -> MUST NOT enrich!
	// - TrailingReadPaths -> merges into latest available capture_qa (turn:2) with zero kind='session_end' rows!
	res2, err := s.ImportHistoricalSessionBatch(ctx, HistorySessionBatchInput{
		ProjectID: "proj-rp",
		DatasetID: "ds-rp",
		SessionID: "sess-rp-1",
		AgentKind: "codex",
		Turns: []HistoryTurnInput{
			{
				MessageID:          "turn:1",
				TurnIndex:          0,
				Question:           "Audit boundaries",
				Answer:             "Checked boundaries.",
				EventAt:            "2026-12-10T10:00:00Z",
				ReadPaths:          []string{"docs/architecture/boundaries.md"},
				PostErrorReadPaths: []string{"docs/architecture/boundaries.md"},
			},
			{
				MessageID: "turn:tier2-different-id",
				TurnIndex: 99,
				Question:  "Check roadmap",
				Answer:    "Reviewed roadmap.",
				EventAt:   "2026-12-10T10:05:00Z",
				ReadPaths: []string{"should_not_enrich_via_tier2.md"},
			},
		},
		TrailingReadPaths: []string{"CONTEXT.md"},
	})
	if err != nil {
		t.Fatalf("H2 enrich import: %v", err)
	}
	if res2.ImportedQACount != 0 {
		t.Fatalf("expected 0 new QA rows on H2 enrich, got %d", res2.ImportedQACount)
	}
	if res2.EnrichedTurnCount != 2 {
		t.Fatalf("expected EnrichedTurnCount=2 (turn:1 + trailing into turn:2), got %d", res2.EnrichedTurnCount)
	}

	// Verify turn:1 meta_json, unchanged phases/updated_at, and FTS preservation.
	var meta1Raw, capPhase, extPhase, purpose, updatedAt string
	if err := s.Reader().QueryRowContext(ctx,
		`SELECT meta_json, capture_phase, extract_phase, delivery_purpose, updated_at
		 FROM messages WHERE row_id=?`, row1ID).
		Scan(&meta1Raw, &capPhase, &extPhase, &purpose, &updatedAt); err != nil {
		t.Fatalf("reload turn:1: %v", err)
	}
	if capPhase != origCapPhase || extPhase != origExtPhase || purpose != origPurpose || updatedAt != origUpdatedAt {
		t.Fatalf("H2 must not mutate phases/purpose/updated_at: got (%q,%q,%q,%q) want (%q,%q,%q,%q)",
			capPhase, extPhase, purpose, updatedAt, origCapPhase, origExtPhase, origPurpose, origUpdatedAt)
	}
	var meta1 map[string]any
	if err := json.Unmarshal([]byte(meta1Raw), &meta1); err != nil {
		t.Fatalf("unmarshal meta1: %v", err)
	}
	gotRead1 := extractMetaStringSlice(meta1["read_paths"])
	if !slices.Equal(gotRead1, []string{"docs/architecture/boundaries.md"}) {
		t.Fatalf("turn:1 read_paths = %v, want [docs/architecture/boundaries.md]", gotRead1)
	}
	var phraseExact string
	if err := s.Reader().QueryRowContext(ctx,
		`SELECT phrase_exact_tokens FROM search_chunks WHERE dataset_id='ds-rp' AND source_kind='qa' AND message_row_id=? LIMIT 1`,
		row1ID).Scan(&phraseExact); err != nil {
		t.Fatalf("query search_chunks: %v", err)
	}
	wantOldExact, _ := engine.TokenizeLexical("ERR_EXISTING_TRACE_PHRASE")
	wantNewExact, _ := engine.TokenizeLexical("docs/architecture/boundaries.md")
	if len(wantOldExact) == 0 || len(wantNewExact) == 0 ||
		!strings.Contains(phraseExact, wantOldExact[0]) || !strings.Contains(phraseExact, wantNewExact[0]) {
		t.Fatalf("search_chunks phrase_exact_tokens must retain existing trace phrase AND add read_paths: got %q", phraseExact)
	}

	// Verify turn:2 received trailing CONTEXT.md and zero kind='session_end' rows exist.
	var meta2Raw string
	if err := s.Reader().QueryRowContext(ctx,
		`SELECT meta_json FROM messages WHERE dataset_id='ds-rp' AND session_id='sess-rp-1' AND json_extract(meta_json,'$.message_id')='turn:2'`).
		Scan(&meta2Raw); err != nil {
		t.Fatalf("query turn:2: %v", err)
	}
	var meta2 map[string]any
	if err := json.Unmarshal([]byte(meta2Raw), &meta2); err != nil {
		t.Fatalf("unmarshal meta2: %v", err)
	}
	gotRead2 := extractMetaStringSlice(meta2["read_paths"])
	if !slices.Equal(gotRead2, []string{"docs/product/roadmap.md", "AGENTS.md", "CONTEXT.md"}) {
		t.Fatalf("turn:2 read_paths = %v, want [docs/product/roadmap.md AGENTS.md CONTEXT.md]", gotRead2)
	}
	var sessionEndCount int
	if err := s.Reader().QueryRowContext(ctx, `SELECT count(*) FROM messages WHERE kind='session_end'`).Scan(&sessionEndCount); err != nil {
		t.Fatalf("count session_end: %v", err)
	}
	if sessionEndCount != 0 {
		t.Fatalf("expected 0 session_end rows, got %d", sessionEndCount)
	}

	// 3. Idempotent H2 retry -> EnrichedTurnCount == 0!
	res3, err := s.ImportHistoricalSessionBatch(ctx, HistorySessionBatchInput{
		ProjectID: "proj-rp",
		DatasetID: "ds-rp",
		SessionID: "sess-rp-1",
		AgentKind: "codex",
		Turns: []HistoryTurnInput{
			{
				MessageID: "turn:1",
				TurnIndex: 0,
				Question:  "Audit boundaries",
				Answer:    "Checked boundaries.",
				ReadPaths: []string{"docs/architecture/boundaries.md"},
			},
		},
		TrailingReadPaths: []string{"CONTEXT.md"},
	})
	if err != nil {
		t.Fatalf("idempotent retry: %v", err)
	}
	if res3.EnrichedTurnCount != 0 {
		t.Fatalf("expected idempotent retry EnrichedTurnCount=0, got %d", res3.EnrichedTurnCount)
	}

	// 4. 0-QA, 0-trace subagent trailing read -> merges into parent session's latest capture_qa.subagent_read_paths!
	resSub, err := s.ImportHistoricalSessionBatch(ctx, HistorySessionBatchInput{
		ProjectID:         "proj-rp",
		DatasetID:         "ds-rp",
		SessionID:         "sess-rp-sub-0qa",
		ParentSessionID:   "sess-rp-1",
		SubagentRole:      "reviewer",
		AgentKind:         "codex",
		TrailingReadPaths: []string{"core/AGENTS.md"},
	})
	if err != nil {
		t.Fatalf("0-QA subagent trailing import: %v", err)
	}
	if resSub.EnrichedTurnCount != 1 {
		t.Fatalf("expected 0-QA subagent to enrich parent capture_qa, got EnrichedTurnCount=%d", resSub.EnrichedTurnCount)
	}
	if err := s.Reader().QueryRowContext(ctx,
		`SELECT meta_json FROM messages WHERE dataset_id='ds-rp' AND session_id='sess-rp-1' AND json_extract(meta_json,'$.message_id')='turn:2'`).
		Scan(&meta2Raw); err != nil {
		t.Fatalf("reload turn:2: %v", err)
	}
	meta2 = nil
	if err := json.Unmarshal([]byte(meta2Raw), &meta2); err != nil {
		t.Fatalf("unmarshal meta2: %v", err)
	}
	gotSub := extractMetaStringSlice(meta2["subagent_read_paths"])
	if !slices.Equal(gotSub, []string{"core/AGENTS.md"}) {
		t.Fatalf("parent turn:2 subagent_read_paths = %v, want [core/AGENTS.md]", gotSub)
	}

	// 5. Tombstoned session must NEVER be enriched!
	if _, err := s.EraseCaptureArchive(ctx, CaptureArchiveScope{
		DatasetID: "ds-rp",
		SessionID: "sess-rp-1",
		AgentID:   res1.AgentID,
		UserID:    res1.UserID,
	}); err != nil {
		t.Fatalf("EraseCaptureArchive: %v", err)
	}
	resTomb, err := s.ImportHistoricalSessionBatch(ctx, HistorySessionBatchInput{
		ProjectID: "proj-rp",
		DatasetID: "ds-rp",
		SessionID: "sess-rp-1",
		AgentKind: "codex",
		Turns: []HistoryTurnInput{
			{
				MessageID: "turn:1",
				TurnIndex: 0,
				Question:  "Audit boundaries",
				Answer:    "Checked boundaries.",
				ReadPaths: []string{"resurrect.md"},
			},
		},
	})
	if err != nil {
		t.Fatalf("tombstone enrich attempt: %v", err)
	}
	if !resTomb.TombstoneSkipped || resTomb.EnrichedTurnCount != 0 {
		t.Fatalf("expected tombstone skip with 0 enriched turns, got %+v", resTomb)
	}
}

func TestHistoryImportReadPathsTruncationIdempotencyNewSessionTrailingAndSensitiveGuard(t *testing.T) {
	s := openTestUnified(t)
	ctx := t.Context()

	must(t, s.UpsertProject(ctx, Project{
		ID:        "proj-rp2",
		DatasetID: "ds-rp2",
		Name:      "ReadPaths Guard Project",
		Aliases:   []string{"/tmp/memlane-rp2"},
	}, 0))

	// Build 70 valid paths + 2 invalid/sensitive paths (must be filtered in domain defense-in-depth).
	paths := make([]string, 0, 72)
	paths = append(paths, ".env", "../escape.md")
	for i := range 70 {
		paths = append(paths, fmt.Sprintf("docs/f%02d.md", i))
	}

	// Brand-new session with >64 paths + trailing read paths -> EnrichedTurnCount MUST stay 0!
	resNew, err := s.ImportHistoricalSessionBatch(ctx, HistorySessionBatchInput{
		ProjectID: "proj-rp2",
		DatasetID: "ds-rp2",
		SessionID: "sess-rp2-new",
		AgentKind: "codex",
		Turns: []HistoryTurnInput{
			{
				MessageID:          "turn:big",
				TurnIndex:          0,
				Question:           "Read many files",
				Answer:             "Read all.",
				ReadPaths:          paths[:64],
				ReadPathsTruncated: 6,
			},
		},
		TrailingReadPaths: []string{"AGENTS.md"},
	})
	if err != nil {
		t.Fatalf("new session import: %v", err)
	}
	if resNew.ImportedQACount != 1 || resNew.EnrichedTurnCount != 0 {
		t.Fatalf("new session trailing merge must not inflate EnrichedTurnCount: got %+v", resNew)
	}

	// Re-run H2 with identical >64 paths -> must be 100% idempotent (EnrichedTurnCount == 0, truncated unchanged).
	resAgain, err := s.ImportHistoricalSessionBatch(ctx, HistorySessionBatchInput{
		ProjectID: "proj-rp2",
		DatasetID: "ds-rp2",
		SessionID: "sess-rp2-new",
		AgentKind: "codex",
		Turns: []HistoryTurnInput{
			{
				MessageID:          "turn:big",
				TurnIndex:          0,
				Question:           "Read many files",
				Answer:             "Read all.",
				ReadPaths:          paths[:64],
				ReadPathsTruncated: 6,
			},
		},
	})
	if err != nil {
		t.Fatalf("idempotent >64 retry: %v", err)
	}
	if resAgain.EnrichedTurnCount != 0 {
		t.Fatalf("expected 0 enriched turns on idempotent >64 retry, got %d", resAgain.EnrichedTurnCount)
	}

	var metaRaw string
	if err := s.Reader().QueryRowContext(ctx,
		`SELECT meta_json FROM messages WHERE dataset_id='ds-rp2' AND session_id='sess-rp2-new' AND kind='capture_qa' LIMIT 1`).
		Scan(&metaRaw); err != nil {
		t.Fatalf("query meta_json: %v", err)
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(metaRaw), &meta); err != nil {
		t.Fatalf("unmarshal meta: %v", err)
	}
	gotPaths := extractMetaStringSlice(meta["read_paths"])
	if len(gotPaths) != 63 { // 62 valid from paths[:64] (excluding .env, ../escape.md) + AGENTS.md trailing
		t.Fatalf("got %d read_paths, want 63 (sensitive/escaping filtered)", len(gotPaths))
	}
	if slices.Contains(gotPaths, ".env") || slices.Contains(gotPaths, "../escape.md") {
		t.Fatalf("sensitive/escaping path leaked into read_paths: %v", gotPaths)
	}
	if trunc := extractMetaInt(meta["read_paths_truncated"]); trunc != 6 {
		t.Fatalf("read_paths_truncated = %d, want 6 (idempotent)", trunc)
	}
}

