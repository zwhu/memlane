package native

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/zwhu/memlane/core/engine"
)

func TestGraphVectorInputRuneBudget(t *testing.T) {
	var aliases []string
	for i := range 750 {
		aliases = append(aliases, fmt.Sprintf("别名%03d%s", i, strings.Repeat("词", 10)))
	}
	const summary = "摘要保留完整"
	entity, lexical := graphEntityTexts("工具", "概念", aliases, summary)
	if count := utf8.RuneCountInString(entity); count > maxGraphVectorTextRunes ||
		!strings.HasPrefix(entity, "工具 (概念) | 别名000") || !strings.HasSuffix(entity, " | "+summary) {
		t.Fatalf("entity embedding lost its label or summary, or exceeded rune budget (%d)", count)
	}
	lexicalTail := string([]rune(lexical)[maxGraphVectorTextRunes:])
	if !strings.Contains(lexicalTail, aliases[len(aliases)-1]) || !strings.HasSuffix(lexicalTail, " | "+summary) {
		t.Fatal("entity lexical text lost a trailing alias or summary")
	}
	for _, edge := range []string{
		graphEdgeVectorText(strings.Repeat("边", 3000), "", "", ""),
		graphEdgeVectorText("", "A", "links", strings.Repeat("节点", 3000)),
	} {
		if n := utf8.RuneCountInString(edge); n <= maxGraphVectorTextRunes || !utf8.ValidString(edge) {
			t.Fatalf("edge lexical text has %d runes, want full valid text", n)
		}
	}
}

func TestGraphVectorLexicalTextBeyondEmbeddingBudget(t *testing.T) {
	const ds, entityName, neighbor = "project", "工具", "Neighbor"
	const edgeKeyword, aliasKeyword, summaryKeyword = "edgelexical_uniqueedge", "z_aliasprobe_zsymbol", "summarylexical_uniquesummary"
	e := openTest(t, nil)
	doc := ingestDoc(t, e, ds, "Source chunk", nil)
	var aliases []string
	for i := range 300 {
		aliases = append(aliases, fmt.Sprintf("a别名%03d%s", i, strings.Repeat("词", 10)))
	}
	aliases = append(aliases, aliasKeyword, aliasKeyword)
	summary := strings.Repeat("摘", maxGraphVectorTextRunes+20) + " " + summaryKeyword
	fact := strings.Repeat("边", maxGraphVectorTextRunes+20) + " " + edgeKeyword
	entities := []EntityInput{{Name: entityName, Aliases: aliases, Summary: summary}, {Name: neighbor}}
	putRecallGraph(t, e, ds, doc, entities, []EdgeInput{{Source: 0, Target: 1, Relationship: "uses", FactText: fact}})

	for _, keyword := range []string{edgeKeyword, aliasKeyword, summaryKeyword} {
		// Explicitly check FTS, since an alias alone could also be found by the alias index.
		assertGraphFTSCount(t, e, CompileFTSQuery(keyword).Match, 1)
		for _, mode := range graphSearchModes {
			out := search(t, e, mode, keyword, []engine.Scope{{DatasetID: ds}}, engine.SearchFilters{})
			if !slices.ContainsFunc(out.GraphContext.Entities, func(seed engine.GraphSearchEntity) bool { return seed.Name == entityName }) ||
				!slices.Contains(out.GraphContext.Facts, engine.GraphSearchFact{DatasetID: ds, Text: fact}) {
				t.Fatalf("%s did not recall graph for %q", mode, keyword)
			}
			if keyword != aliasKeyword && !slices.ContainsFunc(out.Hits, func(hit engine.SearchHit) bool { return hit.DocumentID == doc.DocumentID }) {
				t.Fatalf("%s did not recall source document for %q", mode, keyword)
			}
		}
	}

	readRow := func(target string) (text, hash string) {
		t.Helper()
		must(t, e.store.Reader().QueryRowContext(t.Context(), `SELECT g.text,g.content_hash FROM graph_vectors g
 WHERE (g.target_kind='edge' AND ?='edge') OR (g.target_kind='entity' AND g.target_id=
 (SELECT id FROM entities WHERE name=?))`, target, target).Scan(&text, &hash))
		return text, hash
	}
	_, fullEntity := graphEntityTexts(entityName, "concept", aliases, summary)
	if strings.Contains(string([]rune(fullEntity)[:maxGraphVectorTextRunes]), aliasKeyword) ||
		strings.Contains(string([]rune(fullEntity)[:maxGraphVectorTextRunes]), summaryKeyword) {
		t.Fatal("test markers must occur beyond the embedding budget")
	}
	entityInput, entityHash := readRow(entityName)
	edgeText, edgeHash := readRow("edge")
	if entityHash != contentHash(fullEntity) || edgeHash != contentHash(fact) || edgeText != fact {
		t.Fatal("stored hash did not cover full entity and edge text")
	}

	record := embedded("record-graph-input", 4)
	var inputs []string
	record.call = func(texts []string) ([][]float32, error) {
		inputs = append(inputs, texts...)
		vectors := make([][]float32, len(texts))
		for i, input := range texts {
			if !utf8.ValidString(input) || utf8.RuneCountInString(input) > maxGraphVectorTextRunes {
				t.Fatalf("invalid or oversized provider input (%d runes)", utf8.RuneCountInString(input))
			}
			vectors[i] = []float32{1, 0, 0, 0}
		}
		return vectors, nil
	}
	e.embedder = record
	must(t, e.BackfillDatasetEmbeddings(t.Context(), ds, 64))
	if !slices.Contains(inputs, entityInput) || !slices.Contains(inputs, strings.Repeat("边", maxGraphVectorTextRunes)) {
		t.Fatal("backfill did not send bounded entity and edge inputs")
	}
	assertMigrationValue(t, e.store.Reader(), "SELECT count(*) FROM graph_vectors WHERE vector_state='indexed' AND embed_content_hash=content_hash", 3)

	// Edits outside the embedding budget still change the hash and replace the FTS postings.
	const updatedKeyword = "changednote_currentterm"
	entities[0].Summary = strings.Replace(summary, summaryKeyword, updatedKeyword, 1)
	putRecallGraph(t, e, ds, doc, entities, nil)
	updatedInput, updatedHash := readRow(entityName)
	if updatedInput != entityInput || updatedHash == entityHash {
		t.Fatal("tail-only summary edit must update the hash with the same embedding input")
	}
	assertGraphFTSCount(t, e, CompileFTSQuery(summaryKeyword).Match, 0)
	assertGraphFTSCount(t, e, CompileFTSQuery(updatedKeyword).Match, 1)

	const updatedEdgeKeyword = "changedrelationship_currentfact"
	updatedFact := strings.Replace(fact, edgeKeyword, updatedEdgeKeyword, 1)
	write(t, e, func(tx *sql.Tx) error {
		var id string
		ctx := t.Context()
		if err := tx.QueryRowContext(ctx, "UPDATE edges SET fact_text=? WHERE fact_text=? RETURNING id", updatedFact, fact).Scan(&id); err != nil {
			return err
		}
		_, err := syncGraphVectorsTx(ctx, tx, ds, nil, []string{id}, nowText())
		return err
	})
	if updatedText, updatedHash := readRow("edge"); updatedText != updatedFact || updatedHash == edgeHash || updatedHash != contentHash(updatedFact) {
		t.Fatal("tail-only edge edit did not update text and content hash")
	}
	assertGraphFTSCount(t, e, CompileFTSQuery(edgeKeyword).Match, 0)
	assertGraphFTSCount(t, e, CompileFTSQuery(updatedEdgeKeyword).Match, 1)
}

func TestGraphVectorBackfillCursorReconcilesEarlierDirtyRow(t *testing.T) {
	const ds, chunkText = "project", "Source chunk"
	const count, pageSize = 211, 16
	e := openTest(t, nil)
	doc := ingestDoc(t, e, ds, chunkText, nil)
	var entities []EntityInput
	for i := range count {
		entities = append(entities, EntityInput{Name: fmt.Sprintf("Node%03d", i)})
	}
	putRecallGraph(t, e, ds, doc, entities, nil)
	type namedRow struct {
		id         int64
		name, text string
	}
	rows, err := e.store.Reader().QueryContext(t.Context(), `SELECT g.id,e.name,g.text FROM graph_vectors g
 JOIN entities e ON e.dataset_id=g.dataset_id AND e.id=g.target_id ORDER BY g.id`)
	must(t, err)
	ordered, err := collectRows(rows, func(rows *sql.Rows) (namedRow, error) {
		var row namedRow
		err := rows.Scan(&row.id, &row.name, &row.text)
		return row, err
	})
	must(t, err)
	if len(ordered) != count {
		t.Fatalf("seeded %d graph rows, want %d", len(ordered), count)
	}
	read(t, e, func(tx *sql.Tx) error {
		plan := graphTestQueryPlan(t, tx, graphEmbeddingRowsAfterSQL, ds, ordered[pageSize-1].id, "", pageSize)
		if !strings.Contains(plan, "SEARCH graph_vectors USING INTEGER PRIMARY KEY (rowid>?)") || strings.Contains(plan, "USE TEMP B-TREE FOR ORDER BY") {
			t.Fatalf("embedding pages do not seek by increasing rowid: %s", plan)
		}
		return nil
	})

	first := ordered[0]
	const updated = "Current summary"
	var batches [][]string
	embed := graphTestEmbedder("graph-cursor", 4, func(string) int { return 0 })
	encode := embed.call
	embed.call = func(texts []string) ([][]float32, error) {
		if !slices.Equal(texts, []string{chunkText}) {
			batches = append(batches, slices.Clone(texts))
			if len(batches) == 2 {
				assertMigrationValue(t, e.store.Reader(), "SELECT count(*) FROM graph_vectors WHERE vector_state='indexed'", pageSize)
				putRecallGraph(t, e, ds, doc, []EntityInput{{Name: first.name, Summary: updated}}, nil)
				assertMigrationValue(t, e.store.Reader(), "SELECT vector_state FROM graph_vectors ORDER BY id LIMIT 1", "pending")
				assertMigrationValue(t, e.store.Reader(), "SELECT embed_backfill_state FROM datasets", "building")
			}
		}
		return encode(texts)
	}
	e.embedder = embed
	must(t, e.BackfillDatasetEmbeddings(t.Context(), ds, pageSize))
	firstPassBatches := (count + pageSize - 1) / pageSize
	if len(batches) != firstPassBatches+1 {
		t.Fatalf("got %d graph batches, want %d first pass batches and one reconciliation batch", len(batches), firstPassBatches)
	}
	for i, batch := range batches[:firstPassBatches] {
		var want []string
		for _, row := range ordered[i*pageSize : min((i+1)*pageSize, count)] {
			want = append(want, row.text)
		}
		if !slices.Equal(want, batch) {
			t.Fatalf("batch %d did not advance monotonically: got %q, want %q", i, batch, want)
		}
	}
	if want := []string{first.text + " | " + updated}; !slices.Equal(want, batches[firstPassBatches]) {
		t.Fatalf("reconciliation batch = %q, want %q", batches[firstPassBatches], want)
	}
	reader := e.store.Reader()
	assertMigrationValue(t, reader, "SELECT count(*) FROM graph_vectors WHERE vector_state='indexed' AND embed_content_hash=content_hash", count)
	assertMigrationValue(t, reader, "SELECT count(*) FROM graph_vec_4", count)
	assertMigrationValue(t, reader, "SELECT embed_backfill_state FROM datasets", "ready")
}

func TestGraphVectorBackfillIsolatesRejectedRow(t *testing.T) {
	const ds, poison = "project", "blocked input"
	for _, batchSize := range []int{1, 4} {
		t.Run(fmt.Sprintf("batch-%d", batchSize), func(t *testing.T) {
			e := openTest(t, nil)
			doc := ingestDoc(t, e, ds, "Source chunk", nil)
			var entities []EntityInput
			for i := range 9 {
				entities = append(entities, EntityInput{Name: fmt.Sprintf("Item%d", i)})
			}
			putRecallGraph(t, e, ds, doc, entities, nil)
			reader := e.store.Reader()
			var name string
			var id int64
			must(t, reader.QueryRowContext(t.Context(), `SELECT g.id,e.name FROM graph_vectors g
 JOIN entities e ON e.dataset_id=g.dataset_id AND e.id=g.target_id ORDER BY g.id LIMIT 1 OFFSET 2`).Scan(&id, &name))
			putRecallGraph(t, e, ds, doc, []EntityInput{{Name: name, Summary: poison}}, nil)
			embed := graphTestEmbedder("rejected-row", 4, func(string) int { return 0 })
			encode := embed.call
			var calls, probes, poisonSingletons int
			cause := errors.New("provider rejected row")
			embed.call = func(texts []string) ([][]float32, error) {
				calls++
				if slices.Equal(texts, []string{"probe"}) {
					probes++
				}
				for _, text := range texts {
					if strings.Contains(text, poison) {
						if len(texts) == 1 {
							poisonSingletons++
						}
						return nil, cause
					}
				}
				return encode(texts)
			}
			e.embedder = embed
			must(t, e.BackfillDatasetEmbeddings(t.Context(), ds, batchSize))
			if probes != 1 || poisonSingletons != 1 {
				t.Fatalf("provider received %d probes and %d rejected singletons, want one each", probes, poisonSingletons)
			}
			assertMigrationValue(t, reader, `SELECT count(*) FROM graph_vectors g JOIN datasets d ON d.id=g.dataset_id
 WHERE g.vector_state='embed_failed' AND g.vector_error='provider rejected row' AND g.embed_space_id=d.embed_active_space_id
 AND g.embed_content_hash=g.content_hash AND g.embedded_at='' AND g.text LIKE '%blocked input'`, 1)
			assertMigrationValue(t, reader, "SELECT count(*) FROM graph_vectors WHERE vector_state='indexed' AND embed_content_hash=content_hash", 8)
			assertMigrationValue(t, reader, "SELECT count(*) FROM graph_vec_4", 8)
			assertMigrationValue(t, reader, fmt.Sprintf("SELECT count(*) FROM graph_vec_4 WHERE graph_vec_id=%d", id), 0)
			assertMigrationValue(t, reader, "SELECT embed_backfill_state FROM datasets", "ready")

			before := calls
			must(t, e.BackfillDatasetEmbeddings(t.Context(), ds, batchSize))
			if calls != before {
				t.Fatalf("an unchanged rejection was retried: embed calls %d -> %d", before, calls)
			}
			putRecallGraph(t, e, ds, doc, []EntityInput{{Name: name, Summary: "Corrected input"}}, nil)
			must(t, e.BackfillDatasetEmbeddings(t.Context(), ds, batchSize))
			assertMigrationValue(t, reader, "SELECT count(*) FROM graph_vectors WHERE vector_state='indexed' AND vector_error='' AND embedded_at<>''", 9)
			assertMigrationValue(t, reader, "SELECT count(*) FROM graph_vec_4", 9)
			assertMigrationValue(t, reader, "SELECT embed_backfill_state FROM datasets", "ready")
		})
	}
}

func TestGraphVectorBackfillHealthProbeEstablishesUnknownSpace(t *testing.T) {
	const ds = "project"
	e := openTest(t, nil)
	doc := ingestDoc(t, e, ds, "Source chunk", nil)
	putRecallGraph(t, e, ds, doc, []EntityInput{{Name: "Poison"}}, nil)
	write(t, e, func(tx *sql.Tx) error {
		_, err := e.chunks.DeleteByDocumentTx(t.Context(), tx, ds, doc.DocumentID)
		return err
	})
	e.embedder = &testEmbedder{
		info: EmbeddingSpaceInfo{Provider: "test", Model: "unknown-dims"},
		call: func(texts []string) ([][]float32, error) {
			if slices.Equal(texts, []string{"probe"}) {
				return [][]float32{{1, 0, 0, 0}}, nil
			}
			return nil, errors.New("provider rejected row")
		},
	}
	must(t, e.BackfillDatasetEmbeddings(t.Context(), ds, 1))
	reader := e.store.Reader()
	assertMigrationValue(t, reader, "SELECT embed_backfill_state FROM datasets", "ready")
	assertMigrationValue(t, reader, "SELECT dims FROM embedding_spaces", 4)
	assertMigrationValue(t, reader, `SELECT count(*) FROM graph_vectors g JOIN datasets d ON d.id=g.dataset_id
 WHERE g.vector_state='embed_failed' AND g.embed_space_id=d.embed_active_space_id AND g.embed_content_hash=g.content_hash`, 1)
	assertMigrationValue(t, reader, "SELECT count(*) FROM sqlite_schema WHERE name='graph_vec_4'", 0)

	// An unchanged rejection is eligible again after switching spaces.
	e.embedder = graphTestEmbedder("new-model", 4, func(string) int { return 0 })
	must(t, e.BackfillDatasetEmbeddings(t.Context(), ds, 1))
	assertMigrationValue(t, reader, "SELECT embed_backfill_state FROM datasets", "ready")
	assertMigrationValue(t, reader, "SELECT count(*) FROM graph_vec_4", 1)
}

func graphBackfillHTTPEmbedder(t *testing.T, status func([]string) int) *HTTPEmbedder {
	t.Helper()
	embed := NewHTTPEmbedder(EmbeddingConfig{BaseURL: "http://localhost", Model: "m", Dims: 4})
	embed.client.Transport = embeddingTransport(func(req *http.Request) (*http.Response, error) {
		var body struct{ Input []string }
		must(t, json.NewDecoder(req.Body).Decode(&body))
		code := status(body.Input)
		var reply bytes.Buffer
		if code == http.StatusOK {
			type item struct {
				Index     int       `json:"index"`
				Embedding []float32 `json:"embedding"`
			}
			data := make([]item, len(body.Input))
			for i := range data {
				data[i] = item{i, []float32{1, 0, 0, 0}}
			}
			must(t, json.NewEncoder(&reply).Encode(map[string]any{"model": "m", "data": data}))
		}
		return &http.Response{StatusCode: code, Body: io.NopCloser(&reply)}, nil
	})
	return embed
}

func seedHTTPGraphBackfill(t *testing.T, embed *HTTPEmbedder, count int, poison string) (*Engine, []string) {
	t.Helper()
	const ds = "project"
	e := openTest(t, nil)
	doc := ingestDoc(t, e, ds, "Source chunk", nil)
	texts := make([]string, count)
	entities := make([]EntityInput, count)
	for i := range entities {
		name := fmt.Sprintf("Item%02d", i)
		entities[i] = EntityInput{Name: name}
		if i == 0 {
			entities[i].Summary = poison
		}
		texts[i], _ = graphEntityTexts(name, "concept", nil, entities[i].Summary)
	}
	putRecallGraph(t, e, ds, doc, entities, nil)
	// Prepare the source chunk in the building space, with the graph batch still pending.
	ctx := t.Context()
	e.embedder = embed
	write(t, e, func(tx *sql.Tx) error {
		space, err := ensureSpaceTx(ctx, tx, ds, embed.Info())
		if err != nil {
			return err
		}
		chunks, err := readEmbeddingChunks(ctx, tx, ds, space.Info.ID, "")
		if err != nil {
			return err
		}
		vectors, err := e.embed(ctx, chunks, space.Info)
		if err != nil {
			return err
		}
		return writeEmbeddings(ctx, tx, chunks, space.Info.ID, vectors)
	})
	assertMigrationValue(t, e.store.Reader(), "SELECT embed_backfill_state FROM datasets", "building")
	return e, texts
}

func TestGraphBackfillGlobalHTTPFailuresDoNotBisect(t *testing.T) {
	const ds, count = "project", 64
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			code := http.StatusOK
			var calls [][]string
			embed := graphBackfillHTTPEmbedder(t, func(texts []string) int {
				calls = append(calls, texts)
				return code
			})
			e, texts := seedHTTPGraphBackfill(t, embed, count, "")
			code = status
			checkCalls := func() {
				t.Helper()
				if len(calls) != 2 || len(calls[0]) != count || !slices.Equal(calls[1], []string{"probe"}) {
					t.Fatalf("HTTP %d: expected %d inputs and one probe, got %v", status, count, calls)
				}
			}
			calls = nil
			batch, err := e.embedGraphTextsIsolated(t.Context(), texts, embed.Info())
			if err == nil || errors.Is(err, ErrEmbedderUnavailable) || len(batch.rejections) != 0 {
				t.Fatalf("global failure produced rejections or wrong error: %v / %v", batch.rejections, err)
			}
			checkCalls()

			calls = nil
			err = e.BackfillDatasetEmbeddings(t.Context(), ds, count)
			if err == nil || errors.Is(err, ErrEmbedderUnavailable) {
				t.Fatalf("backfill returned %v for HTTP %d", err, status)
			}
			checkCalls()
			reader := e.store.Reader()
			assertMigrationValue(t, reader, "SELECT count(*) FROM graph_vectors WHERE embed_space_id IS NOT NULL OR embed_content_hash<>''", 0)
			assertMigrationValue(t, reader, "SELECT embed_backfill_state='ready' FROM datasets", false)
			assertMigrationValue(t, reader, "SELECT count(*) FROM graph_vectors WHERE vector_state='embed_failed' AND embed_space_id IS NULL AND embed_content_hash=''", count)

			code = http.StatusOK
			must(t, e.BackfillDatasetEmbeddings(t.Context(), ds, count))
			assertMigrationValue(t, reader, "SELECT count(*) FROM graph_vectors WHERE vector_state='indexed' AND embed_content_hash=content_hash", count)
			assertMigrationValue(t, reader, "SELECT embed_backfill_state FROM datasets", "ready")
		})
	}
}

func TestGraphBackfillHTTPRateLimitAbortsBatch(t *testing.T) {
	const ds, poison, count = "project", "blocked input", 4
	for _, midBisect := range []bool{false, true} {
		t.Run(map[bool]string{false: "whole_batch", true: "mid_bisection"}[midBisect], func(t *testing.T) {
			var calls [][]string
			var rateLimited bool
			badText := ""
			if midBisect {
				badText = poison
			}
			embed := graphBackfillHTTPEmbedder(t, func(texts []string) int {
				calls = append(calls, texts)
				if rateLimited && (!midBisect || len(calls) == 3) {
					return http.StatusTooManyRequests
				}
				if midBisect && slices.ContainsFunc(texts, func(text string) bool { return strings.Contains(text, poison) }) {
					return http.StatusBadRequest
				}
				return http.StatusOK
			})
			e, _ := seedHTTPGraphBackfill(t, embed, count, badText)
			calls, rateLimited = nil, true
			expectError(t, e.BackfillDatasetEmbeddings(t.Context(), ds, count), ErrEmbedderUnavailable)
			if midBisect {
				if len(calls) != 3 || len(calls[0]) != count || !slices.Equal(calls[1], []string{"probe"}) || len(calls[2]) != count/2 {
					t.Fatalf("expected batch, probe and first split, got %v", calls)
				}
			} else if len(calls) != 1 || len(calls[0]) != count {
				t.Fatalf("expected one batch and no probe, got %v", calls)
			}
			reader := e.store.Reader()
			assertMigrationValue(t, reader, "SELECT count(*) FROM graph_vectors WHERE vector_state='embed_unavailable' AND embed_space_id IS NULL AND embed_content_hash=''", count)
			assertMigrationValue(t, reader, "SELECT embed_backfill_state='ready' FROM datasets", false)

			rateLimited = false
			must(t, e.BackfillDatasetEmbeddings(t.Context(), ds, count))
			indexed := count
			if midBisect {
				indexed--
			}
			assertMigrationValue(t, reader, "SELECT count(*) FROM graph_vectors WHERE vector_state='indexed' AND embed_content_hash=content_hash", indexed)
			assertMigrationValue(t, reader, `SELECT count(*) FROM graph_vectors g JOIN datasets d ON d.id=g.dataset_id
 WHERE g.vector_state='embed_failed' AND g.embed_space_id=d.embed_active_space_id AND g.embed_content_hash=g.content_hash
 AND g.text LIKE '%blocked input'`, count-indexed)
			assertMigrationValue(t, reader, "SELECT embed_backfill_state FROM datasets", "ready")
		})
	}
}
