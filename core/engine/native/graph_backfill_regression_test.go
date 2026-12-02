package native

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestGraphVectorInputRuneBudget(t *testing.T) {
	var aliases []string
	for i := range 750 {
		aliases = append(aliases, fmt.Sprintf("别名%03d%s", i, strings.Repeat("词", 10)))
	}
	const summary = "摘要保留完整"
	entity := graphEntityVectorText("工具", "概念", aliases, summary)
	if count := utf8.RuneCountInString(entity); count > maxGraphVectorTextRunes ||
		!strings.HasPrefix(entity, "工具 (概念) | 别名000") || !strings.HasSuffix(entity, " | "+summary) {
		t.Fatalf("entity embedding lost its label or summary, or exceeded rune budget (%d)", count)
	}
	for _, edge := range []string{
		graphEdgeVectorText(strings.Repeat("边", 3000), "", "", ""),
		graphEdgeVectorText("", "A", "links", strings.Repeat("节点", 3000)),
	} {
		if n := utf8.RuneCountInString(edge); n != maxGraphVectorTextRunes || !utf8.ValidString(edge) {
			t.Fatalf("edge embedding text has %d runes, want %d valid runes", n, maxGraphVectorTextRunes)
		}
	}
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
			var calls, probes int
			cause := errors.New("provider rejected row")
			embed.call = func(texts []string) ([][]float32, error) {
				calls++
				if slices.Equal(texts, []string{"probe"}) {
					probes++
				}
				for _, text := range texts {
					if strings.Contains(text, poison) {
						return nil, cause
					}
				}
				return encode(texts)
			}
			e.embedder = embed
			must(t, e.BackfillDatasetEmbeddings(t.Context(), ds, batchSize))
			if want := map[int]int{1: 1, 4: 0}[batchSize]; probes != want {
				t.Fatalf("provider received %d health probes, want %d", probes, want)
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
