package native

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strconv"

	"github.com/zwhu/memlane/core/engine"
)

func vecTable(dims int) (string, error) {
	if dims < 1 || dims > 8192 {
		return "", fmt.Errorf("%w: embedding dimension %d", engine.ErrInvalidArgument, dims)
	}
	return "chunks_vec_" + strconv.Itoa(dims), nil
}
func ensureVecTable(ctx context.Context, tx *sql.Tx, dims int) (string, error) {
	table, err := vecTable(dims)
	if err != nil {
		return "", err
	}
	_, err = tx.ExecContext(ctx, fmt.Sprintf("CREATE VIRTUAL TABLE IF NOT EXISTS %s USING vec0(dataset_id text partition key, chunk_id integer primary key, kind text, embedding float[%d])", table, dims))
	return table, err
}
func vectorBytes(vector []float32) []byte {
	bytes := make([]byte, 4*len(vector))
	for i, f := range vector {
		binary.LittleEndian.PutUint32(bytes[4*i:], math.Float32bits(f))
	}
	return bytes
}

func (chunkRepo) putEmbedding(ctx context.Context, tx *sql.Tx, c ChunkRecord, space string, vector []float32) error {
	table, err := vecTable(len(vector))
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE chunk_id=?", c.ID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO "+table+"(chunk_id,dataset_id,kind,embedding) VALUES(?,?,?,?)", c.ID, c.DatasetID, c.Kind, vectorBytes(vector)); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE chunks SET vector_state=?,vector_error='',embed_space_id=?,embed_content_hash=?,embedded_at=?
 WHERE dataset_id=? AND id=? AND content_hash=?`, VectorStateIndexed, space, c.ContentHash, nowText(), c.DatasetID, c.ID, c.ContentHash)
	return err
}

func (chunkRepo) setVectorState(ctx context.Context, tx *sql.Tx, c ChunkRecord, state VectorState, message string) error {
	_, err := tx.ExecContext(ctx, "UPDATE chunks SET vector_state=?,vector_error=? WHERE dataset_id=? AND id=? AND content_hash=?", state, message, c.DatasetID, c.ID, c.ContentHash)
	return err
}

func (chunkRepo) clearDatasetVectors(ctx context.Context, tx *sql.Tx, ds string) error {
	tables, err := vecTables(ctx, tx)
	if err != nil {
		return err
	}
	for _, table := range tables {
		// vec0 optimizes deletion by primary key. Read the partition first.
		rows, err := tx.QueryContext(ctx, "SELECT chunk_id FROM "+table+" WHERE dataset_id=?", ds)
		if err != nil {
			return err
		}
		ids, err := collectRows(rows, func(rows *sql.Rows) (int64, error) { var id int64; err := rows.Scan(&id); return id, err })
		if err != nil {
			return err
		}
		for _, id := range ids {
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE chunk_id=?", id); err != nil {
				return err
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE chunks SET vector_state='stale',vector_error='',embed_space_id=NULL,embed_content_hash='',embedded_at='' WHERE dataset_id=?`, ds); err != nil {
		return err
	}
	return clearDatasetGraphVectors(ctx, tx, ds)
}

type datasetSpace struct {
	Active, Building string
	Info             EmbeddingSpaceInfo
}

func readDatasetSpace(ctx context.Context, tx *sql.Tx, ds string) (datasetSpace, error) {
	var state datasetSpace
	err := tx.QueryRowContext(ctx, `SELECT coalesce(embed_active_space_id,''),coalesce(embed_building_space_id,'') FROM datasets WHERE id=?`, ds).Scan(&state.Active, &state.Building)
	if isMissing(err) {
		err = nil
	}
	return state, err
}

func activeDatasetSpace(ctx context.Context, tx *sql.Tx, ds string) (EmbeddingSpaceInfo, error) {
	var info EmbeddingSpaceInfo
	err := tx.QueryRowContext(ctx, `SELECT e.id,e.provider,e.model,e.dims,e.mrl_supported FROM datasets d
 JOIN embedding_spaces e ON e.id=d.embed_active_space_id WHERE d.id=? AND d.embed_backfill_state='ready'`, ds).
		Scan(&info.ID, &info.Provider, &info.Model, &info.Dims, &info.MRLSupported)
	if isMissing(err) {
		err = nil
	}
	return info, err
}

func ensureSpaceTx(ctx context.Context, tx *sql.Tx, ds string, info EmbeddingSpaceInfo) (datasetSpace, error) {
	var state datasetSpace
	if err := requireDataset(ctx, tx, ds); err != nil {
		return state, err
	}
	if _, err := ensureVecTable(ctx, tx, info.Dims); err != nil {
		return state, err
	}
	if info.ID == "" {
		info.ID = contentHash(jsonList([]string{info.Provider, info.Model, strconv.Itoa(info.Dims)}))
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO embedding_spaces(id,provider,model,dims,mrl_supported,created_at) VALUES(?,?,?,?,?,?) ON CONFLICT(provider,model,dims) DO NOTHING`, info.ID, info.Provider, info.Model, info.Dims, info.MRLSupported, nowText()); err != nil {
		return state, err
	}
	if err := tx.QueryRowContext(ctx, `SELECT id,mrl_supported FROM embedding_spaces WHERE provider=? AND model=? AND dims=?`, info.Provider, info.Model, info.Dims).Scan(&info.ID, &info.MRLSupported); err != nil {
		return state, err
	}
	state, err := readDatasetSpace(ctx, tx, ds)
	if err != nil {
		return state, err
	}
	state.Info = info
	if state.Active == info.ID {
		return state, nil
	}
	if state.Building == info.ID {
		_, err = tx.ExecContext(ctx, "UPDATE datasets SET embed_backfill_state='building',embed_last_error='',embed_updated_at=? WHERE id=? AND embed_backfill_state<>'building'", nowText(), ds)
		return state, err
	}
	if err := (chunkRepo{}).clearDatasetVectors(ctx, tx, ds); err != nil {
		return state, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE datasets SET embed_active_space_id=NULL,embed_building_space_id=?,embed_backfill_state='building',embed_last_error='',embed_updated_at=? WHERE id=?`, info.ID, nowText(), ds)
	state.Active, state.Building = "", info.ID
	return state, err
}

func (e *Engine) EnsureDatasetSpace(ctx context.Context, datasetID string, info EmbeddingSpaceInfo) error {
	end, err := e.begin()
	if err != nil {
		return err
	}
	defer end()
	var space datasetSpace
	err = e.store.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var err error
		space, err = ensureSpaceTx(ctx, tx, datasetID, info)
		return err
	})
	if err == nil && space.Building != "" {
		e.scheduleBackfill(datasetID)
	}
	return err
}
func (e *Engine) SwitchDatasetEmbeddingSpace(ctx context.Context, datasetID string, info EmbeddingSpaceInfo) error {
	err := e.EnsureDatasetSpace(ctx, datasetID, info)
	if err == nil && e.queryVecCache != nil {
		e.queryVecCache.Clear()
	}
	return err
}

func (e *Engine) startBackfills(ctx context.Context) error {
	var datasets []string
	info := e.embedder.Info()
	err := e.store.WithReadTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT d.id FROM datasets d
 LEFT JOIN embedding_spaces a ON a.id=d.embed_active_space_id
 WHERE d.embed_backfill_state='building'
 OR (d.embed_backfill_state='degraded_fts' AND d.embed_building_space_id IS NOT NULL)
 OR (d.embed_backfill_state='ready' AND d.embed_building_space_id IS NULL
     AND (a.provider<>? OR a.model<>? OR (? > 0 AND a.dims<>?)))
 OR (d.embed_backfill_state='ready' AND d.embed_active_space_id IS NOT NULL
 AND (
 EXISTS(SELECT 1 FROM chunks WHERE dataset_id=d.id AND `+activeChunkSQL+`
 AND (chunks.embed_space_id IS NULL OR chunks.embed_space_id<>d.embed_active_space_id
      OR chunks.embed_content_hash<>chunks.content_hash))
 OR EXISTS(SELECT 1 FROM graph_vectors WHERE dataset_id=d.id AND `+activeGraphVectorSQL+`
 AND (graph_vectors.embed_space_id IS NULL OR graph_vectors.embed_space_id<>d.embed_active_space_id
      OR graph_vectors.embed_content_hash<>graph_vectors.content_hash))))
 OR (d.embed_active_space_id IS NULL
 AND d.embed_backfill_state IN ('idle','degraded_fts')
 AND (EXISTS(SELECT 1 FROM chunks WHERE dataset_id=d.id AND `+activeChunkSQL+`)
 OR EXISTS(SELECT 1 FROM graph_vectors WHERE dataset_id=d.id AND `+activeGraphVectorSQL+")))", info.Provider, info.Model, info.Dims, info.Dims)
		if err != nil {
			return err
		}
		datasets, err = collectRows(rows, func(rows *sql.Rows) (string, error) {
			var ds string
			err := rows.Scan(&ds)
			return ds, err
		})
		return err
	})
	if err != nil {
		return err
	}
	e.bgJobs = make(map[string]bool)
	e.bgWake = make(chan struct{}, 1)
	e.bgSlots = make(chan struct{}, 2)
	e.bgWG.Go(e.dispatchBackfills)
	for _, ds := range datasets {
		e.scheduleBackfill(ds)
	}
	return nil
}

func (e *Engine) scheduleBackfill(ds string) {
	if e.embedder == nil || e.bgCtx.Err() != nil {
		return
	}
	e.bgMu.Lock()
	defer e.bgMu.Unlock()
	if _, exists := e.bgJobs[ds]; exists {
		e.bgJobs[ds] = true
		return
	}
	e.enqueueBackfill(ds)
}

// enqueueBackfill requires bgMu.
func (e *Engine) enqueueBackfill(ds string) {
	e.bgJobs[ds] = false
	e.bgQueue = append(e.bgQueue, ds)
	select {
	case e.bgWake <- struct{}{}:
	default:
	}
}

func (e *Engine) dispatchBackfills() {
	for e.bgCtx.Err() == nil {
		select {
		case <-e.bgCtx.Done():
			return
		case <-e.bgWake:
		}
		select {
		case <-e.bgCtx.Done():
			return
		case e.bgSlots <- struct{}{}:
		}
		e.bgMu.Lock()
		if len(e.bgQueue) == 0 {
			e.bgMu.Unlock()
			<-e.bgSlots
			continue
		}
		ds := e.bgQueue[0]
		e.bgQueue[0] = ""
		e.bgQueue = e.bgQueue[1:]
		e.bgJobs[ds] = false
		if len(e.bgQueue) > 0 {
			select {
			case e.bgWake <- struct{}{}:
			default:
			}
		}
		e.bgMu.Unlock()
		e.bgWG.Go(func() {
			defer func() { <-e.bgSlots }()
			err := e.backfillDatasetEmbeddings(e.bgCtx, ds, 0)
			if err != nil && e.bgCtx.Err() == nil && !errors.Is(err, ErrEmbedderUnavailable) &&
				!errors.Is(err, engine.ErrConflict) && !errors.Is(err, engine.ErrDatasetNotProvisioned) {
				slog.Warn("native embedding backfill failed", "dataset_id", ds, "error", err)
			}
			e.bgMu.Lock()
			defer e.bgMu.Unlock()
			if e.bgJobs[ds] && e.bgCtx.Err() == nil {
				e.enqueueBackfill(ds)
			} else {
				delete(e.bgJobs, ds)
			}
		})
	}
}

const activeChunkSQL = `(chunks.raw_entry_id IS NOT NULL OR EXISTS(SELECT 1 FROM documents d WHERE d.id=chunks.document_id AND d.lifecycle_state='active'))`
const missingEmbeddingSQL = `(chunks.embed_space_id IS NULL OR chunks.embed_space_id<>? OR chunks.embed_content_hash<>chunks.content_hash)`

func promoteSpace(ctx context.Context, tx *sql.Tx, ds, space string) error {
	_, err := tx.ExecContext(ctx, `UPDATE datasets SET embed_active_space_id=embed_building_space_id,embed_building_space_id=NULL,embed_backfill_state='ready',embed_last_error='',embed_updated_at=?
 WHERE id=? AND embed_building_space_id=? AND NOT EXISTS(SELECT 1 FROM chunks WHERE dataset_id=? AND `+activeChunkSQL+" AND "+missingEmbeddingSQL+`)
 AND NOT EXISTS(SELECT 1 FROM graph_vectors WHERE dataset_id=? AND `+activeGraphVectorSQL+" AND "+missingGraphEmbeddingSQL+")",
		nowText(), ds, space, ds, space, ds, space)
	return err
}

func matchesEmbedder(provider, model string, info EmbeddingSpaceInfo) bool {
	return provider == info.Provider && model == info.Model
}

func readEmbeddingChunks(ctx context.Context, tx *sql.Tx, ds, space, restriction string, args ...any) ([]ChunkRecord, error) {
	rows, err := tx.QueryContext(ctx, "SELECT id,kind,text,content_hash FROM chunks WHERE dataset_id=? AND "+activeChunkSQL+" AND "+missingEmbeddingSQL+restriction, append([]any{ds, space}, args...)...)
	if err != nil {
		return nil, err
	}
	return collectRows(rows, func(rows *sql.Rows) (ChunkRecord, error) {
		c := ChunkRecord{DatasetID: ds}
		err := rows.Scan(&c.ID, &c.Kind, &c.Text, &c.ContentHash)
		return c, err
	})
}

func (e *Engine) BackfillDatasetEmbeddings(ctx context.Context, ds string, batchSize int) error {
	end, err := e.begin()
	if err != nil {
		return err
	}
	defer end()
	return e.backfillDatasetEmbeddings(ctx, ds, batchSize)
}

func (e *Engine) backfillDatasetEmbeddings(ctx context.Context, ds string, batchSize int) error {
	var info EmbeddingSpaceInfo
	if e.embedder != nil {
		info = e.embedder.Info()
	}
	if batchSize <= 0 {
		batchSize = 64
	}
	var graphAfterID int64
	var graphSpaceID string
	for {
		var space EmbeddingSpaceInfo
		var building, ready bool
		var replaceReady string
		var observed datasetSpace
		var chunks []ChunkRecord
		var graphRows []graphVectorRow
		err := e.store.WithReadTx(ctx, func(tx *sql.Tx) error {
			if err := requireDataset(ctx, tx, ds); err != nil {
				return err
			}
			err := tx.QueryRowContext(ctx, `SELECT b.id,b.provider,b.model,b.dims,b.mrl_supported,d.embed_building_space_id IS NOT NULL,d.embed_backfill_state='ready' FROM datasets d
   JOIN embedding_spaces b ON b.id=COALESCE(d.embed_building_space_id,d.embed_active_space_id) WHERE d.id=? AND d.embed_backfill_state IN ('building','ready','degraded_fts')`, ds).
				Scan(&space.ID, &space.Provider, &space.Model, &space.Dims, &space.MRLSupported, &building, &ready)
			if isMissing(err) {
				observed, err = readDatasetSpace(ctx, tx, ds)
				if err != nil || observed.Active != "" {
					return err
				}
			}
			if err != nil {
				return err
			}
			if e.embedder != nil && space.ID != "" &&
				(!matchesEmbedder(space.Provider, space.Model, info) || info.Dims > 0 && info.Dims != space.Dims) {
				if !ready || building {
					return engine.ErrConflict
				}
				replaceReady = space.ID
				space = EmbeddingSpaceInfo{}
				if info.Dims > 0 {
					return nil
				}
			}
			chunks, err = readEmbeddingChunks(ctx, tx, ds, space.ID, " ORDER BY id LIMIT ?", batchSize)
			if err != nil || len(chunks) > 0 {
				return err
			}
			if space.ID != graphSpaceID {
				graphAfterID, graphSpaceID = 0, space.ID
			}
			graphRows, err = readGraphEmbeddingRowsAfter(ctx, tx, ds, space.ID, graphAfterID, batchSize)
			return err
		})
		if err != nil {
			return err
		}
		transitionOnly := replaceReady != "" && info.Dims > 0
		if len(chunks) == 0 && len(graphRows) == 0 && !transitionOnly {
			if graphAfterID > 0 {
				// An earlier graph row may have changed while embedding a later batch.
				graphAfterID = 0
				continue
			}
			if !building {
				return nil
			}
			if e.embedder == nil {
				return ErrEmbedderUnavailable
			}
			if err := e.store.WithWriteTx(ctx, func(tx *sql.Tx) error { return promoteSpace(ctx, tx, ds, space.ID) }); err != nil {
				return err
			}
			// Data may have changed since the preceding read snapshot.
			continue
		}
		if e.embedder == nil {
			return ErrEmbedderUnavailable
		}
		var vectors [][]float32
		var graphBatch graphEmbeddingBatch
		if !transitionOnly {
			target := space
			if space.ID == "" {
				target = info
			}
			if len(graphRows) > 0 {
				graphBatch, err = e.embedGraphVectors(ctx, graphRows, target)
			} else {
				vectors, err = e.embed(ctx, chunks, target)
			}
			if err != nil {
				// Keep the ready space eligible for reconciliation on the next Open.
				if replaceReady != "" {
					return err
				}
				var storageErr error
				if len(graphRows) > 0 {
					storageErr = e.markGraphEmbeddingFailure(ctx, graphRows, err, space.ID, &observed)
				} else {
					storageErr = e.markEmbeddingFailure(ctx, chunks, err, space.ID, &observed)
				}
				if storageErr != nil {
					return storageErr
				}
				return err
			}
		}
		if err := e.store.WithWriteTx(ctx, func(tx *sql.Tx) error {
			if space.ID == "" {
				if replaceReady != "" {
					var unchanged bool
					err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM datasets
 WHERE id=? AND embed_active_space_id=? AND embed_building_space_id IS NULL AND embed_backfill_state='ready')`, ds, replaceReady).Scan(&unchanged)
					if err != nil || !unchanged {
						return err
					}
				} else {
					current, err := readDatasetSpace(ctx, tx, ds)
					if err != nil || current != observed {
						return err
					}
				}
				target := info
				if len(graphRows) > 0 {
					target.Dims = graphBatch.dims
				} else if !transitionOnly {
					target.Dims = len(vectors[0])
				}
				established, err := ensureSpaceTx(ctx, tx, ds, target)
				if err != nil {
					return err
				}
				space = established.Info
			}
			if transitionOnly {
				return nil
			}
			if len(graphRows) > 0 {
				return writeGraphEmbeddings(ctx, tx, graphRows, space.ID, graphBatch)
			}
			return writeEmbeddings(ctx, tx, chunks, space.ID, vectors)
		}); err != nil {
			return err
		}
		if len(graphRows) > 0 && space.ID != "" {
			graphAfterID, graphSpaceID = graphRows[len(graphRows)-1].ID, space.ID
		}
	}
}

func (e *Engine) embed(ctx context.Context, chunks []ChunkRecord, info EmbeddingSpaceInfo) ([][]float32, error) {
	texts := make([]string, len(chunks))
	for i, c := range chunks {
		texts[i] = c.Text
	}
	vectors, err := e.embedder.Embed(ctx, texts)
	if err != nil {
		return nil, err
	}
	return validateEmbeddings(vectors, len(chunks), info)
}

func writeEmbeddings(ctx context.Context, tx *sql.Tx, chunks []ChunkRecord, space string, vectors [][]float32) error {
	ds := chunks[0].DatasetID
	state, err := readDatasetSpace(ctx, tx, ds)
	if err != nil {
		return err
	}
	if state.Active != space && state.Building != space {
		return nil
	}
	wrote := false
	for i, c := range chunks {
		var kind ChunkKind
		err := tx.QueryRowContext(ctx, "SELECT kind FROM chunks WHERE id=? AND dataset_id=? AND content_hash=? AND text=? AND "+activeChunkSQL, c.ID, ds, c.ContentHash, c.Text).Scan(&kind)
		if isMissing(err) {
			continue
		}
		if err != nil {
			return err
		}
		c.Kind = kind
		if err := (chunkRepo{}).putEmbedding(ctx, tx, c, space, vectors[i]); err != nil {
			return err
		}
		wrote = true
	}
	if wrote && state.Building == space {
		if err := resumeBuildingSpace(ctx, tx, ds, space); err != nil {
			return err
		}
	}
	return promoteSpace(ctx, tx, ds, space)
}

func resumeBuildingSpace(ctx context.Context, tx *sql.Tx, ds, space string) error {
	_, err := tx.ExecContext(ctx, `UPDATE datasets SET embed_backfill_state='building',embed_last_error='',embed_updated_at=?
 WHERE id=? AND embed_building_space_id=? AND embed_backfill_state='degraded_fts'`, nowText(), ds, space)
	return err
}

func (e *Engine) markEmbeddingFailure(ctx context.Context, chunks []ChunkRecord, cause error, space string, observed *datasetSpace) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	state := VectorStateEmbedFailed
	if errors.Is(cause, ErrEmbedderUnavailable) {
		state = VectorStateEmbedUnavailable
	}
	return e.store.WithWriteTx(ctx, func(tx *sql.Tx) error {
		ds := chunks[0].DatasetID
		if space == "" && observed != nil {
			current, err := readDatasetSpace(ctx, tx, ds)
			if err != nil || current != *observed {
				return err
			}
		}
		if space != "" {
			current, err := readDatasetSpace(ctx, tx, ds)
			if err != nil || (current.Active != space && current.Building != space) {
				return err
			}
		}
		if space != "" || observed != nil {
			if err := recordEmbeddingFailure(ctx, tx, ds, space, state, cause.Error()); err != nil {
				return err
			}
		}
		for _, c := range chunks {
			var indexed bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM chunks WHERE id=? AND embed_space_id IS NOT NULL AND embed_content_hash=?)`, c.ID, c.ContentHash).Scan(&indexed); err != nil {
				return err
			}
			if indexed {
				continue
			}
			if err := (chunkRepo{}).setVectorState(ctx, tx, c, state, cause.Error()); err != nil {
				return err
			}
		}
		return nil
	})
}

func recordEmbeddingFailure(ctx context.Context, tx *sql.Tx, ds, space string, state VectorState, message string) error {
	if space == "" {
		if state != VectorStateEmbedUnavailable {
			return nil
		}
		_, err := tx.ExecContext(ctx, `UPDATE datasets SET embed_backfill_state='degraded_fts',embed_last_error=?,embed_updated_at=? WHERE id=?`, message, nowText(), ds)
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE datasets SET embed_last_error=?,embed_updated_at=?,
 embed_backfill_state=CASE WHEN embed_building_space_id=? AND ? THEN 'degraded_fts' ELSE embed_backfill_state END WHERE id=?`,
		message, nowText(), space, state == VectorStateEmbedUnavailable, ds)
	return err
}

func knn(ctx context.Context, tx *sql.Tx, ds string, vector []float32, k int, restriction string, args ...any) ([]int64, error) {
	table, err := vecTable(len(vector))
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, "WITH nearest AS MATERIALIZED (SELECT chunk_id,distance FROM "+table+" WHERE dataset_id=? AND embedding MATCH ? AND k=?"+restriction+" ORDER BY distance) SELECT chunk_id FROM nearest ORDER BY distance,chunk_id", append([]any{ds, vectorBytes(vector), k}, args...)...)
	if err != nil {
		return nil, err
	}
	return collectRows(rows, func(rows *sql.Rows) (int64, error) { var id int64; err := rows.Scan(&id); return id, err })
}

func knnCandidates(ctx context.Context, tx *sql.Tx, scope engine.Scope, vector []float32, k int, filter recallScope) ([]int64, error) {
	fetchK := k
	if filter.hasOptionalFilters {
		fetchK = min(max(k*4, 64), 256)
	}
	var restriction string
	var kindArgs []any
	if filter.exactKind != "" {
		restriction = " AND kind=?"
		kindArgs = []any{filter.exactKind}
	}
	raw, err := knn(ctx, tx, scope.DatasetID, vector, fetchK, restriction, kindArgs...)
	if err != nil || len(raw) == 0 {
		return raw, err
	}

	rows, err := tx.QueryContext(ctx, "SELECT chunks.id FROM chunks"+recallJoins+
		" WHERE chunks.id IN (SELECT value FROM json_each(?)) AND "+filter.where,
		append([]any{jsonList(raw)}, filter.args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	matches := make(map[int64]bool, len(raw))
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		matches[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	filtered := make([]int64, 0, min(k, len(matches)))
	for _, id := range raw {
		if matches[id] {
			filtered = append(filtered, id)
			if len(filtered) == k {
				return filtered, nil
			}
		}
	}
	// A full page may have omitted eligible neighbors beyond the cutoff.
	if len(raw) == fetchK {
		return knn(ctx, tx, scope.DatasetID, vector, k,
			" AND chunk_id IN (SELECT chunks.id FROM chunks"+recallJoins+" WHERE "+filter.where+")", filter.args...)
	}
	return filtered, nil
}
