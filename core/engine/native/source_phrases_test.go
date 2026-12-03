package native

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zwhu/memlane/core/engine"
)

func TestMigrateV4ToV5AddsSourcePhraseColumnsAndRebuildsFTS(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), NativeDBFilename)

	// Create a v4-shaped database (without phrase_* columns and with 4-col chunks_fts).
	db := openMigrationTestDB(t, path)
	v4Schema := strings.ReplaceAll(testV5SchemaSQL, "    phrase_exact_tokens TEXT NOT NULL DEFAULT '',\n    phrase_fts_tokens   TEXT NOT NULL DEFAULT '',\n", "")
	v4Schema = strings.ReplaceAll(v4Schema, "    exact_tokens, fts_tokens, title, heading_path, phrase_exact_tokens, phrase_fts_tokens,", "    exact_tokens, fts_tokens, title, heading_path,")
	if _, err := db.ExecContext(ctx, v4Schema); err != nil {
		t.Fatalf("init v4 schema: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO datasets(id,name,kind,created_at) VALUES('ds-v4','V4','project','2026-12-01T00:00:00Z')`); err != nil {
		t.Fatalf("insert dataset: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO documents(id,dataset_id,kind,title,content,content_hash,created_at,updated_at)
		VALUES('doc-v4','ds-v4','memory','Legacy WAL','Use WAL mode for concurrency','h1','2026-12-01T00:00:00Z','2026-12-01T00:00:00Z')`); err != nil {
		t.Fatalf("insert doc: %v", err)
	}
	exact, fts := TokenizeForIndex("Use WAL mode for concurrency", "Legacy WAL", "")
	if _, err := db.ExecContext(ctx, `INSERT INTO chunks(id,dataset_id,document_id,kind,chunk_index,title,heading_path,text,exact_tokens,fts_tokens,content_hash,created_at)
		VALUES(1,'ds-v4','doc-v4','memory',0,'Legacy WAL','','Use WAL mode for concurrency',?,?, 'h1','2026-12-01T00:00:00Z')`, exact, fts); err != nil {
		t.Fatalf("insert chunk: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO chunks_fts(rowid,exact_tokens,fts_tokens,title,heading_path) VALUES(1,?,?,'Legacy WAL','')`, exact, fts); err != nil {
		t.Fatalf("insert fts: %v", err)
	}
	if _, err := db.ExecContext(ctx, `PRAGMA user_version = 4`); err != nil {
		t.Fatalf("set user_version=4: %v", err)
	}
	must(t, db.Close())

	store, err := OpenStore(ctx, path, 1)
	must(t, err)
	defer store.Close()

	var version int
	must(t, store.Reader().QueryRowContext(ctx, "PRAGMA user_version").Scan(&version))
	if version != NativeSchemaVersion {
		t.Fatalf("user_version = %d, want %d", version, NativeSchemaVersion)
	}
	var phraseCount int
	must(t, store.Reader().QueryRowContext(ctx, `SELECT count(*) FROM chunks_fts WHERE chunks_fts MATCH '{fts_tokens phrase_fts_tokens}:"concurrency"'`).Scan(&phraseCount))
	if phraseCount != 1 {
		t.Fatalf("rebuilt 6-col chunks_fts match count = %d, want 1", phraseCount)
	}
}

func TestVerifySourcePhrasesStrictEntryAndRoleMatching(t *testing.T) {
	rows := []RawEntryRow{
		{
			ID:   "e-qa-1",
			Kind: RawEntryKindQA,
			Payload: map[string]any{
				"question": "Why did SQLite throw SQLITE_BUSY 5000ms during concurrent writes?",
				"answer":   "Because writerDB must use SetMaxOpenConns(1) with WAL mode enabled.",
			},
		},
		{
			ID:   "e-qa-2",
			Kind: RawEntryKindQA,
			Payload: map[string]any{
				"question": "Unrelated other entry question about Redis cache.",
				"answer":   "Redis cache is not used here.",
			},
		},
		{
			ID:   "e-trace-1",
			Kind: RawEntryKindTrace,
			Payload: map[string]any{
				"origin_function": "run_command",
				"error_message":   "exit status 31: errCodeIndexUnsupported",
			},
		},
	}
	texts := buildSourceEntryTexts(rows)
	claimed := []string{"e-qa-1", "e-qa-2", "e-trace-1"}
	lessonSources := []string{"e-qa-1", "e-trace-1"}

	candidates := []SourcePhrase{
		{EntryID: "e-qa-1", Role: "user", Phrase: "SQLITE_BUSY 5000ms"},
		{EntryID: "e-qa-1", Role: "assistant", Phrase: "SetMaxOpenConns(1)"},
		{EntryID: "e-trace-1", Role: "tool", Phrase: "errCodeIndexUnsupported"},
		// Negative cases:
		{EntryID: "e-qa-1", Role: "assistant", Phrase: "SQLITE_BUSY 5000ms"},       // wrong role
		{EntryID: "e-qa-2", Role: "user", Phrase: "Redis cache"},                   // not in lessonSources
		{EntryID: "e-qa-1", Role: "user", Phrase: "fabricated paraphrased phrase"}, // not in source
		{EntryID: "e-qa-1", Role: "user", Phrase: "a"},                             // too short (<2 runes)
		{EntryID: "e-qa-1", Role: "user", Phrase: strings.Repeat("x", 161)},        // too long (>160 runes)
		{EntryID: "e-qa-1", Role: "user", Phrase: "sqlite_busy   5000ms"},          // duplicate after normalization
	}

	verified, dropped := verifySourcePhrases(candidates, claimed, lessonSources, texts)
	if len(verified) != 3 {
		t.Fatalf("verified = %+v, want 3", verified)
	}
	if dropped != 5 {
		t.Fatalf("dropped = %d, want 5", dropped)
	}
}

func TestSearchMatchesVerifiedPhraseDisplaysConclusionAndMultiChunkZeroOnly(t *testing.T) {
	ctx := t.Context()
	longBody := "统一使用单写连接池避免锁竞争。" + strings.Repeat("这是用于触发多块切分的架构说明正文。", 120)
	var qaEntryID string
	cfg := Config{
		StorePath: t.TempDir(),
		Completer: completionFunc(func(ctx context.Context, r CompletionRequest) (string, error) {
			return fmt.Sprintf(`{"lessons":[{
				"title":"单写连接池约定",
				"statement":%q,
				"why_learned":"实测复现",
				"lesson_type":"pitfall",
				"state_key":"sqlite-single-writer",
				"source_entry_ids":[%q],
				"source_phrases":[
					{"entry_id":%q,"role":"user","phrase":"SQLITE_BUSY 5000ms"},
					{"entry_id":%q,"role":"assistant","phrase":"FABRICATED_PHRASE_XYZ"}
				]
			}],"entities":[],"edges":[]}`, longBody, qaEntryID, qaEntryID, qaEntryID), nil
		}),
	}
	e := openSlice2(t, cfg)
	ingestRes, err := e.Ingest(ctx, engine.IngestRequest{
		Scope:          engine.Scope{DatasetID: "ds"},
		Kind:           engine.IngestKindCaptureQA,
		IdempotencyKey: "qa-phrase-1",
		Content: map[string]any{
			"qa_id":    "qa-100",
			"question": "为什么并发写的时候会报 SQLITE_BUSY 5000ms 错误？",
			"answer":   "因为需要限制 writer 连接数为 1。",
			"time":     "2026-12-03T10:00:00Z",
		},
		SourceMeta: engine.SourceMeta{SessionID: "sess-p1", ContextDate: "2026-12-03"},
	})
	must(t, err)
	qaEntryID = ingestRes.EntryID

	extRes, err := e.Extract(ctx, extractionRequest("att-phrase-1", qaEntryID))
	must(t, err)
	if len(extRes.TouchedDocIDs) != 1 {
		t.Fatalf("TouchedDocIDs = %v, want 1", extRes.TouchedDocIDs)
	}
	docID := extRes.TouchedDocIDs[0]

	// Verify multi-chunk invariant: only chunk_index == 0 has phrase_*_tokens.
	rows, err := e.store.Reader().QueryContext(ctx, `SELECT chunk_index, phrase_exact_tokens, phrase_fts_tokens FROM chunks WHERE document_id=? ORDER BY chunk_index`, docID)
	must(t, err)
	defer rows.Close()
	chunkCount := 0
	for rows.Next() {
		var idx int
		var pe, pf string
		must(t, rows.Scan(&idx, &pe, &pf))
		chunkCount++
		if idx == 0 && pe == "" && pf == "" {
			t.Fatal("chunk_index=0 should have populated phrase tokens")
		}
		if idx > 0 && (pe != "" || pf != "") {
			t.Fatalf("chunk_index=%d must not duplicate phrase tokens: exact=%q fts=%q", idx, pe, pf)
		}
	}
	if chunkCount < 2 {
		t.Fatalf("expected multi-chunk document, got %d chunks", chunkCount)
	}

	// Search by verified source phrase (not in conclusion body) -> matches conclusion!
	searchRes, err := e.Search(ctx, engine.SearchRequest{
		Scopes:  []engine.Scope{{DatasetID: "ds"}},
		Query:   "SQLITE_BUSY",
		Mode:    engine.SearchModeHybrid,
		Filters: engine.SearchFilters{Kind: "distilled"},
		Limit:   5,
	})
	must(t, err)
	if len(searchRes.Hits) != 1 || searchRes.Hits[0].DocumentID != docID {
		t.Fatalf("phrase search hits = %+v, want doc %s", searchRes.Hits, docID)
	}
	if !strings.Contains(searchRes.Hits[0].Snippet, "统一使用单写连接池避免锁竞争") {
		t.Fatalf("expected conclusion snippet, got %q", searchRes.Hits[0].Snippet)
	}
	sourceIDs, _ := searchRes.Hits[0].Metadata["source_entry_ids"].([]string)
	if len(sourceIDs) != 1 || sourceIDs[0] != qaEntryID {
		t.Fatalf("metadata source_entry_ids = %#v, want [%s]", searchRes.Hits[0].Metadata["source_entry_ids"], qaEntryID)
	}

	// Fabricated phrase must not match.
	fabRes, err := e.Search(ctx, engine.SearchRequest{
		Scopes:  []engine.Scope{{DatasetID: "ds"}},
		Query:   "FABRICATED_PHRASE_XYZ",
		Mode:    engine.SearchModeChunks,
		Filters: engine.SearchFilters{Kind: "distilled"},
		Limit:   5,
	})
	must(t, err)
	if len(fabRes.Hits) != 0 {
		t.Fatalf("fabricated phrase should not match, got %+v", fabRes.Hits)
	}

	// Verify rawqa: hit exposes entry_id in metadata.
	rawRes, err := e.Search(ctx, engine.SearchRequest{
		Scopes:  []engine.Scope{{DatasetID: "ds"}},
		Query:   "SQLITE_BUSY",
		Mode:    engine.SearchModeChunks,
		Filters: engine.SearchFilters{Kind: "qa"},
		Limit:   5,
	})
	must(t, err)
	if len(rawRes.Hits) != 1 || rawRes.Hits[0].Metadata["entry_id"] != qaEntryID {
		t.Fatalf("rawqa hit metadata = %+v, want entry_id=%s", rawRes.Hits, qaEntryID)
	}
}

func TestMemoryUpdateAndForgetSyncsSourcePhraseIndex(t *testing.T) {
	ctx := t.Context()
	var currentEntryID, currentPhrase, currentStatement string
	cfg := Config{
		StorePath: t.TempDir(),
		Completer: completionFunc(func(ctx context.Context, r CompletionRequest) (string, error) {
			return fmt.Sprintf(`{"lessons":[{
				"title":"连接池状态",
				"statement":%q,
				"why_learned":"实测",
				"lesson_type":"state",
				"state_key":"pool-policy",
				"source_entry_ids":[%q],
				"source_phrases":[{"entry_id":%q,"role":"user","phrase":%q}]
			}],"entities":[],"edges":[]}`, currentStatement, currentEntryID, currentEntryID, currentPhrase), nil
		}),
	}
	e := openSlice2(t, cfg)

	// Step 1: initial extraction with LEGACY_ALPHA_TOKEN
	res1, err := e.Ingest(ctx, engine.IngestRequest{
		Scope:          engine.Scope{DatasetID: "ds"},
		Kind:           engine.IngestKindCaptureQA,
		IdempotencyKey: "qa-upd-1",
		Content:        map[string]any{"qa_id": "qa-1", "question": "遇到了 LEGACY_ALPHA_TOKEN 报错", "answer": "先用旧方案", "time": "2026-12-01T10:00:00Z"},
		SourceMeta:     engine.SourceMeta{SessionID: "s1", ContextDate: "2026-12-01"},
	})
	must(t, err)
	currentEntryID, currentPhrase, currentStatement = res1.EntryID, "LEGACY_ALPHA_TOKEN", "旧结论方案"
	_, err = e.Extract(ctx, extractionRequest("att-upd-1", res1.EntryID))
	must(t, err)

	// Step 2: supersede via same state_key with MODERN_BETA_MARKER
	res2, err := e.Ingest(ctx, engine.IngestRequest{
		Scope:          engine.Scope{DatasetID: "ds"},
		Kind:           engine.IngestKindCaptureQA,
		IdempotencyKey: "qa-upd-2",
		Content:        map[string]any{"qa_id": "qa-2", "question": "升级后改成了 MODERN_BETA_MARKER", "answer": "已验证新方案", "time": "2026-12-02T10:00:00Z"},
		SourceMeta:     engine.SourceMeta{SessionID: "s2", ContextDate: "2026-12-02"},
	})
	must(t, err)
	currentEntryID, currentPhrase, currentStatement = res2.EntryID, "MODERN_BETA_MARKER", "新结论方案"
	ext2, err := e.Extract(ctx, extractionRequest("att-upd-2", res2.EntryID))
	must(t, err)
	newDocID := ext2.TouchedDocIDs[0]

	// Old phrase must return 0 distilled hits; new phrase returns newDocID.
	oldSearch, err := e.Search(ctx, engine.SearchRequest{Scopes: []engine.Scope{{DatasetID: "ds"}}, Query: "LEGACY_ALPHA_TOKEN", Filters: engine.SearchFilters{Kind: "distilled"}, Limit: 5})
	must(t, err)
	if len(oldSearch.Hits) != 0 {
		t.Fatalf("superseded old phrase still matched: %+v", oldSearch.Hits)
	}
	newSearch, err := e.Search(ctx, engine.SearchRequest{Scopes: []engine.Scope{{DatasetID: "ds"}}, Query: "MODERN_BETA_MARKER", Filters: engine.SearchFilters{Kind: "distilled"}, Limit: 5})
	must(t, err)
	if len(newSearch.Hits) != 1 || newSearch.Hits[0].DocumentID != newDocID {
		t.Fatalf("new phrase search = %+v, want %s", newSearch.Hits, newDocID)
	}

	// Step 3: forget (DeleteItem) -> new phrase and conclusion both return 0 hits, raw_entries intact.
	must(t, e.DeleteItem(ctx, engine.Scope{DatasetID: "ds"}, newDocID))
	afterForget, err := e.Search(ctx, engine.SearchRequest{Scopes: []engine.Scope{{DatasetID: "ds"}}, Query: "MODERN_BETA_MARKER", Filters: engine.SearchFilters{Kind: "distilled"}, Limit: 5})
	must(t, err)
	if len(afterForget.Hits) != 0 {
		t.Fatalf("deleted memory phrase still matched: %+v", afterForget.Hits)
	}
	var rawCount int
	must(t, e.store.Reader().QueryRowContext(ctx, `SELECT count(*) FROM raw_entries WHERE dataset_id='ds'`).Scan(&rawCount))
	if rawCount != 2 {
		t.Fatalf("raw_entries count = %d, want 2 (must never be deleted by memory update/forget)", rawCount)
	}
	// Ensure metadata_json stored source_phrases on newDocID before deletion.
	var metaJSON string
	must(t, e.store.Reader().QueryRowContext(ctx, `SELECT metadata_json FROM documents WHERE id=?`, newDocID).Scan(&metaJSON))
	var meta map[string]any
	must(t, json.Unmarshal([]byte(metaJSON), &meta))
	if _, ok := meta["source_phrases"]; !ok {
		t.Fatalf("documents.metadata_json missing source_phrases: %s", metaJSON)
	}
}

func TestStrictHookRelevanceBlocksChitchatAndUnrelatedQueries(t *testing.T) {
	ctx := t.Context()
	e := openSlice2(t, Config{StorePath: t.TempDir()})
	_, err := e.Ingest(ctx, engine.IngestRequest{
		Scope:          engine.Scope{DatasetID: "ds"},
		Kind:           engine.IngestKindDocument,
		IdempotencyKey: "direct-1",
		Content:        "# SQLite WAL 配置\nMemlane 使用 SQLite WAL 模式与单写连接池处理并发写入。",
	})
	must(t, err)

	for _, unrelated := range []string{
		"今天中午吃什么好",
		"please help me check how this works",
		"帮我写个快速排序",
	} {
		res, err := e.Search(ctx, engine.SearchRequest{
			Scopes: []engine.Scope{{DatasetID: "ds"}},
			Query:  unrelated,
			Mode:   engine.SearchModeHybrid,
			Filters: engine.SearchFilters{
				Kind:                "distilled",
				StrictHookRelevance: true,
			},
			Limit: 5,
		})
		must(t, err)
		if len(res.Hits) != 0 {
			t.Fatalf("strict hook query %q should return 0 hits, got %+v", unrelated, res.Hits)
		}
	}

	// Relevant technical query still matches.
	rel, err := e.Search(ctx, engine.SearchRequest{
		Scopes: []engine.Scope{{DatasetID: "ds"}},
		Query:  "SQLite WAL 模式",
		Mode:   engine.SearchModeHybrid,
		Filters: engine.SearchFilters{
			Kind:                "distilled",
			StrictHookRelevance: true,
		},
		Limit: 5,
	})
	must(t, err)
	if len(rel.Hits) != 1 {
		t.Fatalf("relevant strict hook query should match, got %+v", rel.Hits)
	}
}

func TestVerifySourcePhrasesDecodesStructuredToolOutput(t *testing.T) {
	const phrase = `unknown column "tenant_id"`
	for _, output := range []any{
		map[string]any{"stderr": []any{map[string]any{"message": phrase}}},
		`{"stderr":[{"message":"unknown column \"tenant_id\""}]}`,
	} {
		texts := buildSourceEntryTexts([]RawEntryRow{{
			ID: "trace", Kind: RawEntryKindTrace,
			Payload: map[string]any{"method_return_value": output},
		}})
		candidates := []SourcePhrase{
			{EntryID: "trace", Role: "tool", Phrase: phrase},
			{EntryID: "trace", Role: "assistant", Phrase: phrase},
		}
		verified, dropped := verifySourcePhrases(candidates, []string{"trace"}, []string{"trace"}, texts)
		if len(verified) != 1 || verified[0] != candidates[0] || dropped != 1 {
			t.Fatalf("output %v: verified=%v dropped=%d", output, verified, dropped)
		}
	}
}
