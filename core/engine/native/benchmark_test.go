package native

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"text/tabwriter"
	"time"
	"unicode"

	"github.com/zwhu/memlane/core/engine"
	"modernc.org/sqlite"
)

const (
	scaleDataset        = "native-scale"
	scaleStamp          = "2026-01-01T00:00:00.000000000Z"
	scaleLimit          = 10
	scaleReaders        = 4
	scaleWALLimit       = 4 << 20
	scaleWriterInterval = 50 * time.Millisecond
	scaleCaptureHeading = "## Capture offset "
)

type scaleFixtureSpec struct {
	documents, sections, entities, edges, dims int
}

var fullScaleSpec = scaleFixtureSpec{documents: 2000, sections: 5, entities: 500, edges: 1500, dims: 512}

type scaleTopic struct {
	symbol, chinese, english, note string
}

// The same engineering vocabulary drives the corpus, entity aliases and queries.
var scaleTopics = []scaleTopic{
	{"inbox_worker.go", "提炼失败重试", "redelivery", "收件箱保留失败批次的回执。 The worker retries pending entries after a timeout."},
	{"ML023", "薄壳约束", "Cognee", "引擎适配层只转发参数。 Count adapter lines separately from upstream source."},
	{"ConfirmSessionEntryCoverage", "崩溃恢复", "receipt", "恢复时逐条核对已提交的会话记录。 Replay skips entries covered by a committed receipt."},
	{"wal_checkpoint", "并发读写锁", "snapshot", "长读事务固定快照，写连接仍可提交。 Inspect the oldest reader before checkpointing."},
	{"chunks_vec_512", "向量空间切换", "partition", "新空间补齐之前沿用词法召回。 Validate the partition dimension before promotion."},
	{"resolveRuntime", "运行配置解析", "manifest", "启动时按清单解析可执行文件。 Resolve relative paths against the runtime root."},
	{"$session_id", "会话归属", "binding", "归档时保留原始会话标识。 Bind the capture to its originating session."},
	{"sqliteStore.CheckpointPassive", "日志回收", "checkpoint", "空闲时记录尚未回收的页数。 Inspect the sidecar after releasing read transactions."},
	{"UpsertEntitiesAndEdgesTx", "关系溯源", "provenance", "关系证据必须指向当前文档版本。 Compare the source digest inside the transaction."},
	{"BackfillDatasetEmbeddings", "增量补算", "backfill", "只读取缺少向量回执的段落。 Resume from missing receipts after interruption."},
	{"CompileFTSQuery", "中文检索", "tokenizer", "检索时保留标识符与中文双字词。 Quote terms before combining lexical clauses."},
	{"graphSearch", "一跳图谱", "traversal", "召回实体后沿一跳关系读取依据。 Expand aliases and discard orphaned evidence."},
	{"VerifySource", "上游源码校验", "checksum", "加载前比对源码摘要。 Reject a mismatched digest before importing the module."},
	{"ApplyModel", "模型交接", "drain", "切换之前等待旧请求结束。 Persist the handoff before publishing the new model."},
	{"scan_generation", "文件索引撤销", "reconciliation", "确认本轮扫描完成后撤销旧文件。 Reconcile missing paths against the completed scan."},
	{"IdempotencyKey", "重复采集", "deduplication", "同一采集键只接受相同正文。 Compare both key and content hash on replay."},
	{"effective_date", "时间归因", "chronology", "会话日期决定材料生效时间。 Preserve the original observation date during import."},
	{"dataset_acl", "访问授权", "principal", "检索前解析主体可见的数据集。 Resolve grants before constructing search scopes."},
	{"WithWriteTx", "事务回滚", "atomicity", "正文与索引应当一并提交。 Roll back both changes if the index write fails."},
	{"bridge.sock", "本地模型代理", "handshake", "连接本地代理后先校验协议版本。 Verify the peer before dispatching a completion."},
}

func (t scaleTopic) query() string { return t.symbol + " " + t.chinese + " " + t.english }

var scaleQueryTexts = func() map[string]bool {
	queries := make(map[string]bool, len(scaleTopics))
	for _, topic := range scaleTopics {
		queries[topic.query()] = true
	}
	return queries
}()

type scaleEmbedStats struct {
	total, chunks int64
	queries       map[string]int64
}

type scaleMockEmbedder struct {
	dims  int
	mu    sync.Mutex
	stats scaleEmbedStats
}

var _ Embedder = (*scaleMockEmbedder)(nil)

func (m *scaleMockEmbedder) Info() EmbeddingSpaceInfo {
	return EmbeddingSpaceInfo{Provider: "bench-local", Model: fmt.Sprintf("deterministic-%d", m.dims), Dims: m.dims, Egress: EmbeddingEgressLocal}
}

func (m *scaleMockEmbedder) recordCall(texts []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stats.total++
	if len(texts) != 1 {
		return
	}
	text := texts[0]
	switch {
	case strings.HasPrefix(text, scaleCaptureHeading):
		m.stats.chunks++
	case scaleQueryTexts[text]:
		if m.stats.queries == nil {
			m.stats.queries = make(map[string]int64)
		}
		m.stats.queries[text]++
	}
}

func (m *scaleMockEmbedder) snapshot() scaleEmbedStats {
	m.mu.Lock()
	defer m.mu.Unlock()
	stats := m.stats
	stats.queries = maps.Clone(stats.queries)
	return stats
}

func (m *scaleMockEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	m.recordCall(texts)
	out := make([][]float32, len(texts))
	for i, text := range texts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		v := make([]float32, m.dims)
		tokens := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' && r != '$'
		})
		for _, token := range tokens {
			hash := uint32(2166136261)
			var prev rune
			for _, r := range token {
				hash = (hash ^ uint32(r)) * 16777619
				if isCJK(r) && isCJK(prev) {
					bigram := uint32(prev)*16777619 ^ uint32(r)
					v[bigram%uint32(m.dims)]++
				}
				prev = r
			}
			v[hash%uint32(m.dims)]++
		}
		if len(tokens) == 0 {
			v[0] = 1
		}
		norm, err := vectorNorm(v)
		if err != nil {
			return nil, err
		}
		inverse := float32(1 / norm)
		for k := range v {
			v[k] *= inverse
		}
		out[i] = v
	}
	return out, nil
}

type scaleSource struct{ id, hash string }

var scaleObservations = [...]string{
	"重启后再次读取同一条记录。 Compare the receipt before and after recovery.",
	"两个会话同时提交了不同版本。 Inspect the revision visible to each reader.",
	"首次执行在提交前中断。 Replay the saved input and compare its digest.",
	"切换配置后复查缓存。 Record the active generation alongside the result.",
	"新建项目可以复现。 Trace the first write from an empty dataset.",
}

func insertScaleDocument(ctx context.Context, e *Engine, tx *sql.Tx, spec scaleFixtureSpec, doc int) (scaleSource, []ChunkRecord, error) {
	var body strings.Builder
	for section := range spec.sections {
		topic := scaleTopics[(doc*spec.sections+section)%len(scaleTopics)]
		heading := "##"
		if section%2 == 1 {
			heading = "###"
		}
		observation := scaleObservations[(doc+section)%len(scaleObservations)]
		fmt.Fprintf(&body, "%s %s / %s\n%s\n%s\nTrace %04d.%d records %s in %s.\n",
			heading, topic.chinese, topic.symbol, topic.note, observation, doc, section, topic.english, topic.symbol)
	}
	title := fmt.Sprintf("Engineering notebook %04d", doc)
	source := scaleSource{fmt.Sprintf("notebook-%04d", doc), contentHash(body.String())}
	_, err := tx.ExecContext(ctx, `INSERT INTO documents(id,dataset_id,kind,title,content,content_hash,created_at,updated_at)
		VALUES(?,?,'direct',?,?,?,?,?)`, source.id, scaleDataset, title, body.String(), source.hash, scaleStamp, scaleStamp)
	if err != nil {
		return source, nil, err
	}
	chunks := SplitChunks(body.String())
	if len(chunks) != spec.sections {
		return source, nil, fmt.Errorf("%s split into %d sections, want %d", source.id, len(chunks), spec.sections)
	}
	for i := range chunks {
		c := &chunks[i]
		c.DatasetID, c.DocumentID, c.Kind, c.Title = scaleDataset, source.id, ChunkKindDirect, title
		c.ContentHash, c.CreatedAt = contentHash(c.Text), scaleStamp
		c.ID, err = e.chunks.InsertTx(ctx, tx, *c)
		if err != nil {
			return source, nil, err
		}
	}
	return source, chunks, nil
}

func (s scaleFixtureSpec) superseded() int {
	return min(max(0, s.edges-s.entities), max(1, s.entities/10))
}

func seedScaleGraph(ctx context.Context, tx *sql.Tx, s scaleFixtureSpec, evidence [][]scaleSource) error {
	nodes := make([]EntityInput, s.entities)
	types := [...]string{"Module", "Component", "Concept", "Symbol", "Policy"}
	for i := range nodes {
		topic := scaleTopics[i%len(scaleTopics)]
		name := topic.symbol
		if i >= len(scaleTopics) {
			name = fmt.Sprintf("%s %s %02d", topic.english, types[i%len(types)], i/len(scaleTopics))
		}
		nodes[i] = EntityInput{Name: name, Type: types[i%len(types)], Summary: topic.note}
	}
	for i, topic := range scaleTopics {
		n := &nodes[i%len(nodes)]
		n.Aliases = append(n.Aliases, topic.chinese, topic.english, topic.symbol)
	}
	for i, node := range nodes {
		entities := []EntityInput{node}
		var edges []EdgeInput
		for k := i; k < s.edges; k += s.entities {
			layer := k / s.entities
			offset := layer + 1
			relation := "depends_on"
			action := "checks the result of"
			if i < s.superseded() && layer <= 1 {
				offset = 1
				relation = "validates"
				action = []string{"uses the cached result of", "requires the current result of"}[layer]
			}
			target := nodes[(i+offset)%len(nodes)]
			entities = append(entities, target)
			edges = append(edges, EdgeInput{Source: 0, Target: len(entities) - 1, Relationship: relation,
				FactText:   fmt.Sprintf("%s %s %s.", node.Name, action, target.Name),
				SourceDate: time.Date(2026, 1, layer+1, 0, 0, 0, 0, time.UTC).Format(time.DateOnly)})
		}
		sources := evidence[i%len(scaleTopics)]
		source := sources[i%len(sources)]
		if err := UpsertEntitiesAndEdgesTx(ctx, tx, scaleDataset, source.id, source.hash, entities, edges); err != nil {
			return err
		}
		if i < s.superseded() {
			_, err := tx.ExecContext(ctx, `UPDATE edges AS old SET superseded_at=?, superseded_by=(
				SELECT new.id FROM edges AS new WHERE new.dataset_id=old.dataset_id AND new.src_id=old.src_id
				AND new.dst_id=old.dst_id AND new.rel=old.rel AND new.seq>old.seq AND new.fact_text=?)
				WHERE old.dataset_id=? AND old.fact_text=?`, edges[1].SourceDate, edges[1].FactText, scaleDataset, edges[0].FactText)
			if err != nil {
				return err
			}
		}
	}
	_, err := tx.ExecContext(ctx, "UPDATE datasets SET conflict_dirty=0 WHERE id=?", scaleDataset)
	return err
}

func checkScaleCounts(ctx context.Context, e *Engine, s scaleFixtureSpec) error {
	table, err := vecTable(s.dims)
	if err != nil {
		return err
	}
	n := s.documents * s.sections
	for _, check := range []struct {
		from string
		want int
	}{
		{"documents WHERE lifecycle_state='active'", s.documents}, {"chunks", n}, {"chunks_fts", n},
		// An unqualified count on external-content FTS5 can read the content table.
		{`chunks_fts WHERE chunks_fts MATCH 'fts_tokens:"notebook"'`, n},
		{"entities", s.entities}, {"edges", s.edges},
		{`edge_sources s JOIN documents d ON d.dataset_id=s.dataset_id AND d.id=s.document_id
			AND d.content_hash=s.content_hash AND d.lifecycle_state='active'`, s.edges},
		{`edges o JOIN edges n ON n.dataset_id=o.dataset_id AND n.id=o.superseded_by
			AND n.seq>o.seq AND n.superseded_by IS NULL`, s.superseded()},
		{"datasets WHERE conflict_dirty=0 AND conflict_updated_at<>''", 1}, {"datasets WHERE embed_backfill_state='ready'", 1},
		{"chunks WHERE embed_space_id IS NOT NULL AND embed_content_hash=content_hash", n}, {table, n},
	} {
		var count int
		if err := e.store.Reader().QueryRowContext(ctx, "SELECT COUNT(*) FROM "+check.from).Scan(&count); err != nil {
			return fmt.Errorf("count %s: %w", check.from, err)
		}
		if count != check.want {
			return fmt.Errorf("count %s = %d, want %d", check.from, count, check.want)
		}
	}
	return nil
}

func buildScaleFixture(ctx context.Context, path string, s scaleFixtureSpec) (err error) {
	if s.documents < 1 || s.sections < 1 || s.documents*s.sections < len(scaleTopics) || s.entities < 2 || s.edges < s.entities {
		return fmt.Errorf("insufficient scale for corpus and graph: %+v", s)
	}
	if _, err := vecTable(s.dims); err != nil {
		return err
	}
	mock := &scaleMockEmbedder{dims: s.dims}
	e, err := Open(ctx, Config{DBPath: path, Embedder: mock})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, e.Close()) }()
	var space datasetSpace
	err = e.store.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "INSERT INTO datasets(id,name,created_at) VALUES(?,?,?)", scaleDataset, scaleDataset, scaleStamp); err != nil {
			return err
		}
		var err error
		space, err = ensureSpaceTx(ctx, tx, scaleDataset, mock.Info())
		return err
	})
	if err != nil {
		return err
	}
	chunks := make([]ChunkRecord, 0, s.documents*s.sections)
	evidence := make([][]scaleSource, len(scaleTopics))
	for start := 0; start < s.documents; start += 32 {
		err := e.store.WithWriteTx(ctx, func(tx *sql.Tx) error {
			for doc := start; doc < min(start+32, s.documents); doc++ {
				source, sections, err := insertScaleDocument(ctx, e, tx, s, doc)
				if err != nil {
					return err
				}
				for _, chunk := range sections {
					i := len(chunks) % len(scaleTopics)
					evidence[i] = append(evidence[i], source)
					chunks = append(chunks, chunk)
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	if err := e.store.WithWriteTx(ctx, func(tx *sql.Tx) error { return seedScaleGraph(ctx, tx, s, evidence) }); err != nil {
		return err
	}
	for batch := range slices.Chunk(chunks, 256) {
		// Engine.embed calls Embed and validates the complete batch before taking the writer.
		vectors, err := e.embed(ctx, batch, mock.Info())
		if err != nil {
			return err
		}
		if err := e.store.WithWriteTx(ctx, func(tx *sql.Tx) error {
			return writeEmbeddings(ctx, tx, batch, space.Info.ID, vectors)
		}); err != nil {
			return err
		}
	}
	if err := e.BackfillDatasetEmbeddings(ctx, scaleDataset, 256); err != nil {
		return err
	}
	return checkScaleCounts(ctx, e, s)
}

var scaleTemplate struct {
	once sync.Once
	dir  string
	err  error
}

func TestMain(m *testing.M) {
	code := m.Run()
	if scaleTemplate.dir != "" {
		if err := os.RemoveAll(scaleTemplate.dir); err != nil {
			fmt.Fprintln(os.Stderr, err)
			code = 1
		}
	}
	os.Exit(code)
}

func scaleCheck(tb testing.TB, err error) {
	tb.Helper()
	if err != nil {
		tb.Fatalf("%v", err)
	}
}

func copyScaleDB(src, dst string) (err error) {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, in.Close()) }()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, out.Close()) }()
	_, err = io.Copy(out, in)
	return err
}

func fullScaleCopy(tb testing.TB, dir string) string {
	tb.Helper()
	scaleTemplate.once.Do(func() {
		scaleTemplate.dir, scaleTemplate.err = os.MkdirTemp("", "memlane-native-scale-")
		if scaleTemplate.err == nil {
			scaleTemplate.err = buildScaleFixture(tb.Context(), filepath.Join(scaleTemplate.dir, NativeDBFilename), fullScaleSpec)
		}
	})
	scaleCheck(tb, scaleTemplate.err)
	path := filepath.Join(dir, NativeDBFilename)
	scaleCheck(tb, copyScaleDB(filepath.Join(scaleTemplate.dir, NativeDBFilename), path))
	return path
}

type scaleDB struct {
	*Engine
	path                 string
	mode                 engine.SearchMode
	mock                 *scaleMockEmbedder
	close                func() error
	openTime, healthTime time.Duration
}

// Cold means a new engine and connection pools over a closed database copy.
// The OS file cache is shared. Neither copying nor fixture checks are timed.
func openScaleDB(tb testing.TB, path string, mode engine.SearchMode, dims int) *scaleDB {
	tb.Helper()
	db := &scaleDB{path: path, mode: mode}
	cfg := Config{DBPath: path}
	want := VectorModeFTSFallback
	if mode == engine.SearchModeHybrid {
		db.mock = &scaleMockEmbedder{dims: dims}
		cfg.Embedder, want = db.mock, VectorModeHybrid
	}
	ctx := tb.Context()
	start := time.Now()
	e, err := Open(ctx, cfg)
	db.openTime = time.Since(start)
	if err != nil {
		tb.Fatalf("open %s: %v", path, err)
	}
	status, err := e.Health(ctx)
	db.healthTime = time.Since(start)
	if err != nil || !status.OK || status.VectorMode != string(want) {
		tb.Fatalf("Health for %s = %+v, want %s, error=%v, close=%v", mode, status, want, err, e.Close())
	}
	db.Engine, db.close = e, sync.OnceValue(e.Close)
	return db
}

func scalePrivateFiles(path string) error {
	for _, suffix := range []string{"", "-wal", "-shm"} {
		info, err := os.Stat(path + suffix)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
			return fmt.Errorf("%s mode %v, want a 0600 regular file", path+suffix, info.Mode())
		}
	}
	return nil
}

var scaleScope = engine.Scope{DatasetID: scaleDataset}

func (db *scaleDB) searchSample(ctx context.Context, i int) (time.Duration, error) {
	topic := scaleTopics[i%len(scaleTopics)]
	req := engine.SearchRequest{Mode: db.mode, Query: topic.query(), Scopes: []engine.Scope{scaleScope}, Limit: scaleLimit}
	start := time.Now()
	out, err := db.Search(ctx, req)
	elapsed := time.Since(start)
	if err != nil {
		return elapsed, fmt.Errorf("%s search %q: %w", db.mode, req.Query, err)
	}
	if !out.OK || len(out.Hits) == 0 {
		return elapsed, fmt.Errorf("%s search %q returned no hits (ok=%t)", db.mode, req.Query, out.OK)
	}
	if db.mode == engine.SearchModeHybrid {
		graph := out.GraphContext
		if graph == nil || len(graph.Entities) == 0 || len(graph.Facts) == 0 {
			return elapsed, fmt.Errorf("hybrid search %q missing entities or facts", req.Query)
		}
		if i%len(scaleTopics) == 0 && len(graph.Conflicts) == 0 {
			return elapsed, fmt.Errorf("hybrid search %q missed its superseded fact", req.Query)
		}
	}
	return elapsed, nil
}

func scaleSerial(tb testing.TB, db *scaleDB, n int) []time.Duration {
	tb.Helper()
	times := make([]time.Duration, n)
	ctx := tb.Context()
	for i := range times {
		elapsed, err := db.searchSample(ctx, i)
		if err != nil {
			tb.Fatalf("sample %d: %v", i, err)
		}
		times[i] = elapsed
	}
	return times
}

func scaleIngest(ctx context.Context, db *scaleDB, i int) error {
	out, err := db.Ingest(ctx, engine.IngestRequest{Scope: scaleScope, Kind: engine.IngestKindDocument,
		Content: fmt.Sprintf(scaleCaptureHeading+"%d\n采集游标已持久化。 The heartbeat records the acknowledged offset %d.", i, i)})
	if err != nil {
		return fmt.Errorf("ingest %d: %w", i, err)
	}
	if !out.OK || out.Deduplicated || out.DocumentID == "" {
		return fmt.Errorf("ingest %d returned %+v", i, out)
	}
	return nil
}

func scaleWALSize(path string) (int64, error) {
	info, err := os.Stat(path + "-wal")
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

// The single writer's page counter includes frames written into reused WAL space.
// Count the page and its 24-byte frame header, excluding the shared WAL file header.
func scaleWALFrameBytes(t *testing.T, db *scaleDB) int64 {
	t.Helper()
	ctx := t.Context()
	conn, err := db.store.Writer().Conn(ctx)
	must(t, err)
	defer func() { must(t, conn.Close()) }()
	var pageSize int64
	must(t, conn.QueryRowContext(ctx, "PRAGMA page_size").Scan(&pageSize))
	var pages int
	must(t, conn.Raw(func(driverConn any) error {
		var err error
		pages, _, err = driverConn.(sqlite.DBStatus).Status(sqlite.DBStatusCacheWrite, false)
		return err
	}))
	return int64(pages) * (pageSize + 24)
}

// Acquire all four WAL snapshots, then hold them across acknowledged commits.
// Search uses these same four pool slots, so pin them only after timed queries finish.
func holdScaleSnapshots(parent context.Context, db *scaleDB, committed <-chan time.Time) (retErr error) {
	// Release the pinned pool even if a regressed writer waits for a reader connection.
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	for range scaleReaders {
		tx, err := db.store.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return err
		}
		defer func() {
			if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
				retErr = errors.Join(retErr, rollbackErr)
			}
		}()
		var id int64
		if err := tx.QueryRowContext(ctx, "SELECT id FROM chunks ORDER BY id LIMIT 1").Scan(&id); err != nil {
			return err
		}
	}
	pinnedAt := time.Now()
	for fresh := 0; fresh < 3; {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case started := <-committed:
			if !started.Before(pinnedAt) {
				fresh++
			}
		}
	}
	return nil
}

type scaleLoad struct {
	times                             []time.Duration
	writes                            int
	peak, pre, postPassive, postClose int64
}

func runScaleLoad(parent context.Context, db *scaleDB, perReader int, pin bool) (scaleLoad, error) {
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	load := scaleLoad{times: make([]time.Duration, scaleReaders*perReader)}
	var before scaleEmbedStats
	if db.mock != nil {
		// Every distinct query in this workload must start cold.
		db.queryVecCache.Clear()
		before = db.mock.snapshot()
	}

	samplerStop := make(chan struct{})
	var sampler sync.WaitGroup
	sampler.Go(func() {
		tick := time.NewTicker(2 * time.Millisecond)
		defer tick.Stop()
		for {
			size, err := scaleWALSize(db.path)
			if err != nil {
				cancel(err)
				return
			}
			load.peak = max(load.peak, size)
			select {
			case <-tick.C:
			case <-samplerStop:
				return
			}
		}
	})

	firstCommit := make(chan struct{})
	committed := make(chan time.Time, 1)
	writerStop := make(chan struct{})
	var writer sync.WaitGroup
	writer.Go(func() {
		tick := time.NewTicker(scaleWriterInterval)
		defer tick.Stop()
		for {
			// Let an in-flight ingest finish on normal shutdown, including its vector receipt.
			started := time.Now()
			if err := scaleIngest(ctx, db, load.writes); err != nil {
				cancel(err)
				return
			}
			load.writes++
			if load.writes == 1 {
				close(firstCommit)
			}
			select {
			case committed <- started:
			default:
			}
			select {
			case <-ctx.Done():
				return
			case <-writerStop:
				return
			case <-tick.C:
			}
		}
	})

	var readers sync.WaitGroup
	for worker := range scaleReaders {
		readers.Go(func() {
			select {
			case <-ctx.Done():
				return
			case <-firstCommit:
			}
			for i := range perReader {
				elapsed, err := db.searchSample(ctx, i+worker*7)
				if err != nil {
					cancel(err)
					return
				}
				load.times[worker*perReader+i] = elapsed
			}
		})
	}
	readers.Wait()
	if pin && ctx.Err() == nil {
		if err := holdScaleSnapshots(ctx, db, committed); err != nil {
			cancel(err)
		}
	}
	close(writerStop)
	writer.Wait()
	close(samplerStop)
	sampler.Wait()
	if err := context.Cause(ctx); err != nil {
		return load, err
	}
	if db.mock != nil {
		after := db.mock.snapshot()
		chunkDelta := after.chunks - before.chunks
		if chunkDelta != int64(load.writes) {
			return load, fmt.Errorf("hybrid workload made %d write chunk embedding calls, want %d", chunkDelta, load.writes)
		}
		distinctQueries := make(map[string]bool, len(scaleTopics))
		for worker := range scaleReaders {
			for i := range min(perReader, len(scaleTopics)) {
				distinctQueries[scaleTopics[(i+worker*7)%len(scaleTopics)].query()] = true
			}
		}
		var queryDelta int64
		for query := range distinctQueries {
			delta := after.queries[query] - before.queries[query]
			if delta < 1 {
				return load, fmt.Errorf("hybrid workload did not embed query %q", query)
			}
			queryDelta += delta
		}
		// Repeated reads can reuse a cached vector.
		if queryDelta < int64(len(distinctQueries)) || queryDelta > int64(len(load.times)) {
			return load, fmt.Errorf("hybrid workload made %d query embedding calls, want %d–%d", queryDelta, len(distinctQueries), len(load.times))
		}
		if total := after.total - before.total; total != chunkDelta+queryDelta {
			return load, fmt.Errorf("hybrid workload made %d embedding calls outside the write chunks and issued queries", total-chunkDelta-queryDelta)
		}
	}
	var err error
	load.pre, err = scaleWALSize(db.path)
	load.peak = max(load.peak, load.pre)
	if err == nil && (load.writes == 0 || load.peak == 0) {
		return load, fmt.Errorf("empty WAL workload: writes=%d peak=%d", load.writes, load.peak)
	}
	return load, err
}

func (r *scaleLoad) recoverWAL(ctx context.Context, db *scaleDB) error {
	if err := db.store.CheckpointPassive(ctx); err != nil {
		return err
	}
	var err error
	r.postPassive, err = scaleWALSize(db.path)
	if err != nil {
		return err
	}
	if err := scalePrivateFiles(db.path); err != nil {
		return err
	}
	if err := db.close(); err != nil {
		return err
	}
	r.postClose, err = scaleWALSize(db.path)
	return err
}

func TestNativeScaleFixtureSmoke(t *testing.T) {
	spec := scaleFixtureSpec{documents: 8, sections: 5, entities: 10, edges: 20, dims: 64}
	path := filepath.Join(t.TempDir(), NativeDBFilename)
	must(t, buildScaleFixture(t.Context(), path, spec))

	fts := openScaleDB(t, path, engine.SearchModeChunks, spec.dims)
	defer func() { must(t, fts.close()) }()
	scaleSerial(t, fts, 1)
	must(t, fts.close())

	db := openScaleDB(t, path, engine.SearchModeHybrid, spec.dims)
	defer func() { must(t, db.close()) }()
	must(t, checkScaleCounts(t.Context(), db.Engine, spec))
	a, b := scaleTopics[0].query(), scaleTopics[1].query()
	vectors, err := db.mock.Embed(t.Context(), []string{a, b, a})
	must(t, err)
	if !slices.Equal(vectors[0], vectors[2]) || slices.Equal(vectors[0], vectors[1]) {
		t.Fatalf("feature hashing failed to distinguish the queries reproducibly")
	}
	for _, v := range vectors {
		norm, err := vectorNorm(v)
		must(t, err)
		if len(v) != spec.dims || math.Abs(norm-1) > 1e-5 {
			t.Fatalf("vector dims=%d norm=%g, want %d unit features", len(v), norm, spec.dims)
		}
	}
	scaleSerial(t, db, 1)
	load, err := runScaleLoad(t.Context(), db, 1, false)
	must(t, err)
	must(t, load.recoverWAL(t.Context(), db))
	if load.postClose > scaleWALLimit {
		t.Errorf("wal_post_close_bytes=%d, want <=%d", load.postClose, scaleWALLimit)
	}
}

type scaleLatency struct{ p50, p95 time.Duration }

func scalePercentiles(times []time.Duration) scaleLatency {
	// Nearest rank, including the one-sample benchmark calibration.
	slices.Sort(times)
	return scaleLatency{times[(50*len(times)-1)/100], times[(95*len(times)-1)/100]}
}

func scaleMS(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

var scaleStages = [...]string{"embed", "ftsCandidates", "knn", "aliasSeeds+graphSearch", "scoreCandidates", "endToEndSearch", "endToEndMinusSQL"}

func scaleStageBreakdown(t *testing.T, db *scaleDB) [len(scaleStages)]scaleLatency {
	t.Helper()
	ctx := t.Context()
	filter := makeRecallScope(scaleScope, engine.SearchFilters{}, engine.SearchModeHybrid)
	restriction := " AND chunk_id IN (SELECT chunks.id FROM chunks" + recallJoins + " WHERE " + filter.where + ")"
	size := max(64, scaleLimit*4)
	var samples [len(scaleStages)][]time.Duration
	for i := range 3 * len(scaleTopics) {
		query := scaleTopics[i%len(scaleTopics)].query()
		compiled := CompileFTSQuery(query)
		start := time.Now()
		vectors, err := db.mock.Embed(ctx, []string{query})
		samples[0] = append(samples[0], time.Since(start))
		must(t, err)
		var sqlTotal time.Duration
		err = db.store.WithReadTx(ctx, func(tx *sql.Tx) error {
			recordSQL := func(stage int, start time.Time) {
				elapsed := time.Since(start)
				samples[stage] = append(samples[stage], elapsed)
				sqlTotal += elapsed
			}
			start := time.Now()
			lexical, err := ftsCandidates(ctx, tx, compiled, filter, size, false)
			recordSQL(1, start)
			if err != nil {
				return err
			}
			start = time.Now()
			neighbors, err := knn(ctx, tx, scaleDataset, vectors[0], size, restriction, filter.args...)
			recordSQL(2, start)
			if err != nil {
				return err
			}
			start = time.Now()
			seeds, err := aliasSeeds(ctx, tx, scaleDataset, query, compiled)
			if err != nil {
				return err
			}
			var graph engine.GraphSearchContext
			_, err = graphSearch(ctx, tx, scaleDataset, seeds, &graph, nil)
			recordSQL(3, start)
			if err != nil {
				return err
			}
			hits := make(map[[2]string]searchCandidate)
			start = time.Now()
			err = scoreCandidates(ctx, tx, scaleDataset, lexical, neighbors, len(lexical), true, hits)
			recordSQL(4, start)
			if err != nil {
				return err
			}
			if len(lexical) == 0 || len(neighbors) == 0 || len(graph.Entities) == 0 || len(graph.Facts) == 0 || len(hits) == 0 {
				return fmt.Errorf("empty retrieval stage for %q: fts=%d knn=%d entities=%d facts=%d scored=%d",
					query, len(lexical), len(neighbors), len(graph.Entities), len(graph.Facts), len(hits))
			}
			return nil
		})
		must(t, err)
		elapsed, err := db.searchSample(ctx, i)
		must(t, err)
		samples[5] = append(samples[5], elapsed)
		// Pair the two runs before taking percentiles. The warm repeat can be faster.
		samples[6] = append(samples[6], elapsed-sqlTotal)
	}
	var result [len(scaleStages)]scaleLatency
	for i, times := range samples {
		p := scalePercentiles(times)
		result[i] = p
		t.Logf("stage=%s samples=%d p50_ms=%.3f p95_ms=%.3f", scaleStages[i], len(times), scaleMS(p.p50), scaleMS(p.p95))
	}
	return result
}

func TestNativeScaleLatencyReport(t *testing.T) {
	if os.Getenv("MEMLANE_RUN_SCALE_BENCH") != "1" {
		t.Skip("set MEMLANE_RUN_SCALE_BENCH=1 to run the fixed-scale latency report")
	}
	var missed []string
	var summary strings.Builder
	table := tabwriter.NewWriter(&summary, 0, 2, 2, ' ', 0)
	fmt.Fprintln(table, "Workload\tMetric\tObserved\tTarget\tVerdict")
	for _, item := range []struct {
		label  string
		mode   engine.SearchMode
		budget time.Duration
	}{
		{"FTS5", engine.SearchModeChunks, 30 * time.Millisecond},
		{"Hybrid", engine.SearchModeHybrid, 80 * time.Millisecond},
	} {
		for _, phase := range []string{"cold", "1R", "4R+1W"} {
			t.Run(item.label+"/"+phase, func(t *testing.T) {
				path := fullScaleCopy(t, t.TempDir())
				db := openScaleDB(t, path, item.mode, fullScaleSpec.dims)
				defer func() { must(t, db.close()) }()
				label := item.label + " " + phase
				ctx := t.Context()
				if phase == "cold" {
					must(t, checkScaleCounts(ctx, db.Engine, fullScaleSpec))
					must(t, scalePrivateFiles(path))
					t.Logf("mode=%s open_ms=%.3f open_plus_health_ms=%.3f chunks=10000 entities=500 edges=1500 vectors=10000 permissions=0600",
						item.label, scaleMS(db.openTime), scaleMS(db.healthTime))
					fmt.Fprintf(table, "%s\tOpen / Open+Health\t%.3f / %.3f ms\thealthy, counts, 0600\tPASS\n",
						label, scaleMS(db.openTime), scaleMS(db.healthTime))
					return
				}
				var times []time.Duration
				if phase == "1R" {
					times = scaleSerial(t, db, 120)
				} else {
					before := scaleWALFrameBytes(t, db)
					load, err := runScaleLoad(ctx, db, 60, true)
					must(t, err)
					bytesPerWrite := float64(scaleWALFrameBytes(t, db)-before) / float64(load.writes)
					must(t, load.recoverWAL(ctx, db))
					times = load.times
					t.Logf("mode=%s readers=4 writes=%d wal_bytes_per_write=%.2f wal_peak_bytes=%d wal_pre_checkpoint_bytes=%d wal_post_passive_checkpoint_bytes=%d wal_post_close_bytes=%d",
						item.label, load.writes, bytesPerWrite, load.peak, load.pre, load.postPassive, load.postClose)
					verdict := "PASS"
					if load.postClose > scaleWALLimit {
						verdict = "FAIL"
						t.Errorf("%s WAL after Close = %d bytes, want <=%d", label, load.postClose, scaleWALLimit)
					}
					fmt.Fprintf(table, "%s\tWAL peak / pre / passive / close\t%d / %d / %d / %d B\tclose <=4 MiB, 0600\t%s\n",
						label, load.peak, load.pre, load.postPassive, load.postClose, verdict)
				}
				p := scalePercentiles(times)
				verdict := "PASS"
				if p.p95 >= item.budget {
					verdict = "FAIL"
					missed = append(missed, fmt.Sprintf("%s p95=%v (target <%v)", label, p.p95, item.budget))
				}
				t.Logf("mode=%s load=%s samples=%d p50_ms=%.3f p95_ms=%.3f target_p95_ms_lt=%d verdict=%s",
					item.label, phase, len(times), scaleMS(p.p50), scaleMS(p.p95), item.budget.Milliseconds(), verdict)
				fmt.Fprintf(table, "%s\tSearch P50 / P95\t%.3f / %.3f ms\tP95 <%d ms\t%s\n",
					label, scaleMS(p.p50), scaleMS(p.p95), item.budget.Milliseconds(), verdict)
			})
		}
	}
	t.Run("Hybrid/stages", func(t *testing.T) {
		db := openScaleDB(t, fullScaleCopy(t, t.TempDir()), engine.SearchModeHybrid, fullScaleSpec.dims)
		defer func() { must(t, db.close()) }()
		for i, p := range scaleStageBreakdown(t, db) {
			fmt.Fprintf(table, "Hybrid 1R\t%s P50 / P95\t%.3f / %.3f ms\tdiagnostic\t—\n",
				scaleStages[i], scaleMS(p.p50), scaleMS(p.p95))
		}
	})
	must(t, table.Flush())
	t.Logf("V2 §8.3.2\n%s", summary.String())
	if os.Getenv("MEMLANE_SCALE_STRICT") == "1" && len(missed) > 0 {
		t.Errorf("latency budget exceeded: %s", strings.Join(missed, ", "))
	}
}

func BenchmarkNativeScaleColdOpen(b *testing.B) {
	for _, mode := range []engine.SearchMode{engine.SearchModeChunks, engine.SearchModeHybrid} {
		b.Run(string(mode), func(b *testing.B) {
			root := b.TempDir()
			var openTotal time.Duration
			b.StopTimer()
			b.ResetTimer()
			for range b.N {
				dir, err := os.MkdirTemp(root, "cold-")
				scaleCheck(b, err)
				path := fullScaleCopy(b, dir)
				b.StartTimer()
				db := openScaleDB(b, path, mode, fullScaleSpec.dims)
				b.StopTimer()
				openTotal += db.openTime
				scaleCheck(b, db.close())
				scaleCheck(b, os.RemoveAll(dir))
			}
			b.ReportMetric(scaleMS(openTotal)/float64(b.N), "open-ms/op")
		})
	}
}

func reportScalePercentiles(b *testing.B, times []time.Duration) {
	p := scalePercentiles(times)
	b.ReportMetric(scaleMS(p.p50), "p50-ms")
	b.ReportMetric(scaleMS(p.p95), "p95-ms")
}

func benchmarkScaleSearch(b *testing.B, mode engine.SearchMode) {
	db := openScaleDB(b, fullScaleCopy(b, b.TempDir()), mode, fullScaleSpec.dims)
	defer func() { scaleCheck(b, db.close()) }()
	b.ResetTimer()
	times := scaleSerial(b, db, b.N)
	b.StopTimer()
	reportScalePercentiles(b, times)
}

func BenchmarkNativeScaleSearchFTS5(b *testing.B) {
	benchmarkScaleSearch(b, engine.SearchModeChunks)
}

func BenchmarkNativeScaleSearchHybrid(b *testing.B) {
	benchmarkScaleSearch(b, engine.SearchModeHybrid)
}

func BenchmarkNativeScaleConcurrent4R1W(b *testing.B) {
	db := openScaleDB(b, fullScaleCopy(b, b.TempDir()), engine.SearchModeHybrid, fullScaleSpec.dims)
	defer func() { scaleCheck(b, db.close()) }()
	b.ResetTimer()
	load, err := runScaleLoad(b.Context(), db, b.N, false)
	b.StopTimer()
	scaleCheck(b, err)
	scaleCheck(b, load.recoverWAL(b.Context(), db))
	if load.postClose > scaleWALLimit {
		b.Fatalf("wal_post_close_bytes=%d, want <=%d", load.postClose, scaleWALLimit)
	}
	reportScalePercentiles(b, load.times)
	b.ReportMetric(scaleReaders, "searches/op")
	b.ReportMetric(float64(load.peak)/1024, "wal-peak-KiB")
	b.ReportMetric(float64(load.postPassive)/1024, "wal-post-ckpt-KiB")
}
