package native

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/zwhu/memlane/core/engine"
)

type Engine struct {
	completer              Completer
	httpCompleter          HTTPCompleter
	modelMu                sync.Mutex
	schemaMu               sync.Mutex
	splitSchema            map[string]bool
	drainCond              *sync.Cond
	drainTimeout           time.Duration
	model                  modelSnapshot
	draining, modelClosing bool
	activeTasks            map[*extractTask]struct{}
	datasetLocks           keyedLocks
	attemptLocks           keyedLocks

	store         Store
	chunks        ChunkRepo
	embedder      Embedder
	queryVecCache *queryVecCache
	location      *time.Location
	path          string
	lifecycle     sync.RWMutex
	closed        bool
	closeErr      error

	conflictRetryMu sync.Mutex
	conflictRetries map[string]int
	conflictWake    chan struct{}
	bgCtx           context.Context
	bgCancel        context.CancelFunc
	bgWG            sync.WaitGroup
	bgSlots         chan struct{}
	bgWake          chan struct{}
	bgMu            sync.Mutex
	bgQueue         []string
	bgJobs          map[string]bool        // true when a running job needs another pass
	fileScans       map[[2]string]struct{} // guarded by bgMu
}

var (
	_ engine.MemoryEngine         = (*Engine)(nil)
	_ engine.CatalogProjector     = (*Engine)(nil)
	_ engine.DatasetDiscoverer    = (*Engine)(nil)
	_ engine.SessionHistoryReader = (*Engine)(nil)
	_ engine.SessionCacheCleaner  = (*Engine)(nil)
	_ engine.ActivityReader       = (*Engine)(nil)
	_ io.Closer                   = (*Engine)(nil)
)

const timestampLayout = "2006-01-02T15:04:05.000000000Z"

func (e *Engine) useSplitSchema(digest string) bool {
	e.schemaMu.Lock()
	defer e.schemaMu.Unlock()
	return e.splitSchema[digest]
}

func (e *Engine) markSplitSchema(digest string) {
	e.schemaMu.Lock()
	defer e.schemaMu.Unlock()
	if e.splitSchema == nil {
		e.splitSchema = make(map[string]bool)
	}
	e.splitSchema[digest] = true
}

func nowText() string { return time.Now().UTC().Format(timestampLayout) }
func contentHash(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}
func marshalJSON(value any) (string, error) {
	data, err := json.Marshal(value)
	return string(data), err
}
func objectJSON(text string) (map[string]any, error) {
	result := map[string]any{}
	err := json.Unmarshal([]byte(text), &result)
	if result == nil {
		result = map[string]any{}
	}
	return result, err
}
func field(meta map[string]any, key string) string {
	value, _ := meta[key].(string)
	return value
}
func collectRows[T any](rows *sql.Rows, scan func(*sql.Rows) (T, error)) ([]T, error) {
	defer rows.Close()
	out := []T{}
	for rows.Next() {
		entry, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, entry)
	}
	return out, rows.Err()
}
func pageLimit(limit, defaultLimit int) int {
	if limit <= 0 {
		return defaultLimit
	}
	return limit
}
func Open(ctx context.Context, cfg Config) (*Engine, error) {
	path := cfg.DBPath
	if path == "" {
		if cfg.StorePath == "" {
			return nil, fmt.Errorf("%w: memory store path required", engine.ErrInvalidArgument)
		}
		path = filepath.Join(cfg.StorePath, NativeDBFilename)
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	store, err := OpenStore(ctx, path, cfg.MaxReadConns)
	if err != nil {
		return nil, err
	}
	if cfg.Location == nil {
		cfg.Location = time.Local
	}
	if cfg.Embedder == nil && (cfg.Embedding.BaseURL != "" || cfg.Embedding.Model != "") {
		cfg.Embedder = NewHTTPEmbedder(cfg.Embedding)
	}
	e := &Engine{store: store, chunks: NewChunkRepo(), embedder: cfg.Embedder, location: cfg.Location, path: filepath.Dir(path)}
	e.completer = cfg.Completer
	e.httpCompleter = NewHTTPCompleter()
	e.model.Mode, e.model.OutputLanguage = "setup_ready", cfg.OutputLanguage
	e.drainTimeout = cfg.ModelDrainTimeout
	if e.drainTimeout <= 0 {
		e.drainTimeout = DefaultModelDrainTimeout
	}
	e.drainCond = sync.NewCond(&e.modelMu)
	e.activeTasks = make(map[*extractTask]struct{})
	if err := e.restoreModel(ctx); err != nil {
		return nil, errors.Join(err, store.Close())
	}
	if err := store.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE file_scan_runs SET phase='cancelled', finished_at=? WHERE phase='running'", nowText())
		return err
	}); err != nil {
		return nil, errors.Join(err, store.Close())
	}
	e.bgCtx, e.bgCancel = context.WithCancel(context.WithoutCancel(ctx))
	e.queryVecCache = newQueryVecCache(defaultQueryVecCacheCapacity, defaultQueryVecCacheTTL, nil)
	e.queryVecCache.shutdown = e.bgCtx
	if e.embedder != nil {
		if err := e.startBackfills(ctx); err != nil {
			return nil, errors.Join(err, e.Close())
		}
	}
	e.conflictWake = make(chan struct{}, 1)
	e.bgWG.Go(e.recoverConflictReviews)
	return e, nil
}
func (e *Engine) begin() (func(), error) {
	e.lifecycle.RLock()
	if e.closed {
		e.lifecycle.RUnlock()
		return nil, ErrEngineClosed
	}
	return e.lifecycle.RUnlock, nil
}
func (e *Engine) Close() error {
	e.modelMu.Lock()
	e.modelClosing = true
	e.cancelActiveExtracts()
	for len(e.activeTasks) > 0 {
		e.drainCond.Wait()
	}
	e.modelMu.Unlock()
	e.bgMu.Lock()
	e.bgCancel()
	e.bgMu.Unlock()
	// Searches hold the lifecycle read lock while waiting for query embeddings.
	if e.queryVecCache != nil {
		e.queryVecCache.Close()
	}
	e.bgWG.Wait()
	e.lifecycle.Lock()
	defer e.lifecycle.Unlock()
	if !e.closed {
		e.closed = true
		e.closeErr = e.store.Close()
	}
	return e.closeErr
}
func (e *Engine) Health(ctx context.Context) (engine.HealthStatus, error) {
	status := engine.HealthStatus{Engine: EngineName, Version: EngineVersion, StorePath: e.path, Mode: engine.HealthModeSetupReady, VectorMode: string(VectorModeFTSFallback),
		Capabilities: engine.Capabilities{ToolGraph: true, ModelHandoff: true, HybridRecall: true, SessionContext: true, FileSync: true, CodeSearch: true, SearchModes: []string{"chunks", "hybrid", "graph", "code"}}}
	end, err := e.begin()
	if err != nil {
		return status, err
	}
	defer end()
	if err := e.store.VerifyExtensions(ctx); err != nil {
		return status, err
	}
	err = e.store.WithReadTx(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, "SELECT model_digest FROM model_handoffs WHERE is_current=1").Scan(&status.ModelDigest)
		if err == nil {
			status.Mode = engine.HealthModeReady
		} else if !isMissing(err) {
			return err
		}
		if e.embedder == nil {
			return nil
		}
		info := e.embedder.Info()
		var ready bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM datasets d JOIN embedding_spaces es ON es.id=d.embed_active_space_id
    WHERE d.embed_backfill_state='ready' AND es.provider=? AND es.model=? AND (?=0 OR es.dims=?))`, info.Provider, info.Model, info.Dims, info.Dims).Scan(&ready)
		if ready && info.Egress != EmbeddingEgressDisabled {
			status.VectorMode = string(VectorModeHybrid)
		}
		return err
	})
	status.OK = err == nil
	return status, err
}
func requireDataset(ctx context.Context, tx *sql.Tx, ds string) error {
	var id string
	err := tx.QueryRowContext(ctx, "SELECT id FROM datasets WHERE id=?", ds).Scan(&id)
	if isMissing(err) {
		return engine.ErrDatasetNotProvisioned
	}
	return err
}
func documentKind(ds string, meta map[string]any) DocumentKind {
	switch ds {
	case ReservedProfileDatasetID:
		return DocumentKindProfile
	case ReservedCommonDatasetID:
		return DocumentKindCommon
	}
	for _, key := range []string{"kind", "document_kind", "memlane_kind"} {
		switch DocumentKind(field(meta, key)) {
		case DocumentKindMemory:
			return DocumentKindMemory
		case DocumentKindFile:
			return DocumentKindFile
		}
	}
	return DocumentKindDirect
}
func mappedKind(kind string) string {
	switch DocumentKind(kind) {
	case DocumentKindMemory, DocumentKindDirect:
		return "knowledge"
	case DocumentKindCommon:
		return "common"
	default:
		return "raw_doc"
	}
}

func (e *Engine) Ingest(ctx context.Context, req engine.IngestRequest) (engine.IngestResult, error) {
	out := engine.IngestResult{}
	end, err := e.begin()
	if err != nil {
		return out, err
	}
	defer end()
	ds := req.Scope.DatasetID
	if strings.TrimSpace(ds) == "" {
		return out, engine.ErrInvalidArgument
	}
	meta := req.SourceMeta.ExternalMetadata
	session := req.SourceMeta.SessionID
	var kind, body, payload, title string
	switch req.Kind {
	case engine.IngestKindDocument:
		switch content := req.Content.(type) {
		case string:
			body = content
		case json.RawMessage:
			if strings.TrimSpace(string(content)) == "null" || json.Unmarshal(content, &body) != nil {
				return out, fmt.Errorf("%w: document content must be text", engine.ErrInvalidArgument)
			}
		default:
			return out, fmt.Errorf("%w: document content must be text", engine.ErrInvalidArgument)
		}
		kind = string(documentKind(ds, meta))
		title = field(meta, "title")
		if title == "" {
			title = strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(strings.SplitN(body, "\n", 2)[0]), "#"))
			title, _ = truncateRunes(title, 120)
		}
		metadata := make(map[string]any, len(meta)+1)
		for key, value := range meta {
			metadata[key] = value
		}
		if len(req.SourceMeta.NodeSet) > 0 {
			metadata["node_set"] = req.SourceMeta.NodeSet
		}
		payload, err = marshalJSON(metadata)
		out.ContentHash = contentHash(body)
	case engine.IngestKindCaptureQA, engine.IngestKindCaptureTrace:
		kind = "trace"
		if req.Kind == engine.IngestKindCaptureQA {
			kind = "qa"
		}
		payload, err = marshalJSON(req.Content)
		if err != nil {
			return out, err
		}
		raw, err := parsePayload(payload)
		if err != nil {
			return out, err
		}
		if len(req.SourceMeta.NodeSet) > 0 {
			raw["node_set"] = req.SourceMeta.NodeSet
			payload, err = marshalJSON(raw)
			if err != nil {
				return out, err
			}
		}
		if session == "" {
			session = field(raw, "session_id")
		}
		if session == "" {
			return out, fmt.Errorf("%w: session ID required", engine.ErrInvalidArgument)
		}
		if kind == "qa" {
			title = cleanSessionLabel(field(raw, "question"))
			body = formatQA(raw)
		}
		out.ContentHash = contentHash(payload)
	default:
		return out, engine.ErrInvalidArgument
	}
	if err != nil {
		return out, err
	}
	key := req.IdempotencyKey
	id := uuid.NewString()
	if key == "" && req.Kind != engine.IngestKindDocument {
		key = id
	}
	var chunks []ChunkRecord
	var observed datasetSpace
	var embedInfo EmbeddingSpaceInfo
	if e.embedder != nil {
		embedInfo = e.embedder.Info()
	}
	stamp := nowText()
	err = e.store.WithWriteTx(ctx, func(tx *sql.Tx) error {
		dsKind := DatasetKindProject
		switch ds {
		case ReservedProfileDatasetID:
			dsKind = DatasetKindProfile
		case ReservedCommonDatasetID:
			dsKind = DatasetKindCommon
		}
		if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO datasets(id,name,kind,protected,created_at) VALUES(?,?,?,?,?)", ds, ds, dsKind, dsKind != DatasetKindProject, stamp); err != nil {
			return err
		}
		var previous, hash string
		if key != "" {
			query := "SELECT id,content_hash FROM raw_entries WHERE dataset_id=? AND kind=? AND idempotency_key=?"
			if req.Kind == engine.IngestKindDocument {
				query = "SELECT id,content_hash FROM documents WHERE dataset_id=? AND kind=? AND idempotency_key=? AND lifecycle_state<>'deleted'"
			}
			err := tx.QueryRowContext(ctx, query, ds, kind, key).Scan(&previous, &hash)
			if err == nil {
				if hash != out.ContentHash {
					return engine.ErrConflict
				}
				id = previous
				out.Deduplicated = true
				if e.embedder == nil || kind == "trace" || kind == "profile" {
					return nil
				}
				observed, err = readDatasetSpace(ctx, tx, ds)
				if err != nil {
					return err
				}
				spaceID := observed.Active
				if observed.Building != "" {
					spaceID = observed.Building
				}
				chunks, err = readEmbeddingChunks(ctx, tx, ds, spaceID, " AND (document_id=? OR raw_entry_id=?)", id, id)
				return err
			}
			if !isMissing(err) {
				return err
			}
		}
		if req.Kind == engine.IngestKindDocument {
			_, err := tx.ExecContext(ctx, `INSERT INTO documents(id,dataset_id,kind,idempotency_key,title,content,content_hash,session_id,lesson_type,state_key,common_category,root_id,source_path,source_mtime_ns,effective_date,effective_date_src,metadata_json,created_at,updated_at)
   VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, id, ds, kind, key, title, body, out.ContentHash, session, field(meta, "lesson_type"), field(meta, "state_key"), field(meta, "common_category"), optionalID(field(meta, "root_id")), field(meta, "source_path"), numberField(meta, "source_mtime_ns"), req.SourceMeta.ContextDate,
				dateSource(req.SourceMeta.ContextDate), payload, stamp, stamp)
			if err != nil {
				return err
			}
		} else {
			agent := field(meta, "agent_id")
			if agent == "" {
				agent, err = agentFromPayload(payload)
				if err != nil {
					return err
				}
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO raw_entries(id,dataset_id,session_id,user_id,agent_id,kind,idempotency_key,content_hash,payload_json,context_date,created_at)
    VALUES(?,?,?,?,?,?,?,?,?,?,?)`, id, ds, session, req.Scope.UserID, agent, kind, key, out.ContentHash, payload, req.SourceMeta.ContextDate, stamp)
			if err != nil {
				return err
			}
		}
		if kind == "trace" || kind == "profile" {
			return nil
		}
		for _, c := range SplitChunks(body) {
			c.DatasetID, c.Kind, c.Title, c.CreatedAt = ds, ChunkKind(kind), title, stamp
			c.ContentHash = contentHash(c.Text)
			if kind == "qa" {
				c.RawEntryID = id
			} else {
				c.DocumentID = id
			}
			c.ID, err = e.chunks.InsertTx(ctx, tx, c)
			if err != nil {
				return err
			}
			chunks = append(chunks, c)
		}
		if e.embedder != nil && len(chunks) > 0 {
			observed, err = readDatasetSpace(ctx, tx, ds)
			return err
		}
		return nil
	})
	if err != nil {
		return engine.IngestResult{}, err
	}
	if req.Kind == engine.IngestKindDocument {
		out.DocumentID = id
	} else {
		out.EntryID = id
	}
	out.OK = true
	if e.embedder == nil || len(chunks) == 0 {
		return out, nil
	}
	return out, e.encodeCommittedChunks(ctx, chunks, embedInfo, observed)
}

func (e *Engine) encodeCommittedChunks(ctx context.Context, chunks []ChunkRecord, embedInfo EmbeddingSpaceInfo, observed datasetSpace) error {
	ds := chunks[0].DatasetID
	vectors, err := e.embed(ctx, chunks, embedInfo)
	if err != nil {
		if storageErr := e.markEmbeddingFailure(ctx, chunks, err, "", nil); storageErr != nil {
			return storageErr
		}
		if errors.Is(err, ErrEmbedderUnavailable) {
			return nil
		}
		return err
	}
	embedInfo.Dims = len(vectors[0])
	var building bool
	err = e.store.WithWriteTx(ctx, func(tx *sql.Tx) error {
		current, err := readDatasetSpace(ctx, tx, ds)
		if err != nil {
			return err
		}
		if current != observed || current.Building != "" {
			// A concurrent ingest may have established this exact space. An
			// in-flight embedding cannot override a different building space.
			var id string
			err := tx.QueryRowContext(ctx, "SELECT id FROM embedding_spaces WHERE provider=? AND model=? AND dims=?", embedInfo.Provider, embedInfo.Model, embedInfo.Dims).Scan(&id)
			if isMissing(err) {
				return nil
			}
			if err != nil {
				return err
			}
			if id != current.Active && id != current.Building {
				return nil
			}
		}
		var remaining bool
		ids := make([]int64, len(chunks))
		for i, chunk := range chunks {
			ids[i] = chunk.ID
		}
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM chunks WHERE dataset_id=? AND
		 id IN (SELECT value FROM json_each(?)) AND `+activeChunkSQL+")", ds, jsonList(ids)).Scan(&remaining)
		if err != nil || !remaining {
			return err
		}
		space, err := ensureSpaceTx(ctx, tx, ds, embedInfo)
		if err != nil {
			return err
		}
		if err := writeEmbeddings(ctx, tx, chunks, space.Info.ID, vectors); err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, "SELECT embed_backfill_state='building' FROM datasets WHERE id=?", ds).Scan(&building)
	})
	if err == nil && building {
		e.scheduleBackfill(ds)
	}
	return err
}
func dateSource(day string) string {
	if day != "" {
		return "session_date"
	}
	return ""
}
func numberField(meta map[string]any, key string) int64 {
	switch v := meta[key].(type) {
	case int:
		return int64(v)
	case int64:
		return v
	case float64:
		return int64(v)
	case json.Number:
		n, _ := v.Int64()
		return n
	}
	return 0
}

type rowScanner interface{ Scan(...any) error }

const itemColumns = `id,dataset_id,kind,title,content,content_hash,created_at,updated_at,extract_state,metadata_json,session_id,source_path`

func scanItem(row rowScanner) (engine.Item, error) {
	var i engine.Item
	var kind, meta, session, path string
	if err := row.Scan(&i.ID, &i.DatasetID, &kind, &i.Label, &i.Content, &i.ContentHash, &i.CreatedAt, &i.UpdatedAt, &i.PipelineStatus, &meta, &session, &path); err != nil {
		return i, err
	}
	i.Name, i.Kind, i.MimeType = i.Label, mappedKind(kind), "text/markdown"
	var err error
	i.Metadata, err = objectJSON(meta)
	i.Metadata["native_kind"] = kind
	if path != "" {
		i.Metadata["source_path"] = path
	}
	setSessionMetadata(i.Metadata, session)
	return i, err
}
func setSessionMetadata(meta map[string]any, session string) {
	if session != "" {
		meta["session_id"] = session
		meta["source_session_id"] = session
	}
}
func (e *Engine) GetItem(ctx context.Context, scope engine.Scope, id string) (engine.Item, error) {
	end, err := e.begin()
	if err != nil {
		return engine.Item{}, err
	}
	defer end()
	var item engine.Item
	err = e.store.WithReadTx(ctx, func(tx *sql.Tx) error {
		if err := requireDataset(ctx, tx, scope.DatasetID); err != nil {
			return err
		}
		item, err = getItemTx(ctx, tx, scope, id)
		return err
	})
	return item, err
}
func getItemTx(ctx context.Context, tx *sql.Tx, scope engine.Scope, id string) (engine.Item, error) {
	item, err := scanItem(tx.QueryRowContext(ctx, "SELECT "+itemColumns+" FROM documents WHERE dataset_id=? AND id=? AND lifecycle_state='active'", scope.DatasetID, id))
	if !isMissing(err) {
		return item, err
	}

	if rawID, ok := strings.CutPrefix(id, RawQADocPrefix); ok && rawID != "" {
		item := engine.Item{ID: id, DatasetID: scope.DatasetID, Kind: "raw_doc", MimeType: "text/markdown"}
		var session, payload string
		err := tx.QueryRowContext(ctx, `SELECT session_id,payload_json,content_hash,created_at FROM raw_entries WHERE dataset_id=? AND id=? AND kind='qa' AND (?='' OR user_id=?)`, scope.DatasetID, rawID, scope.UserID, scope.UserID).
			Scan(&session, &payload, &item.ContentHash, &item.CreatedAt)
		if isMissing(err) {
			return engine.Item{}, engine.ErrNotFound
		}
		if err != nil {
			return engine.Item{}, err
		}
		item.Metadata, err = parsePayload(payload)
		if err != nil {
			return engine.Item{}, err
		}
		item.Metadata["native_kind"] = "qa"
		item.Content = formatQA(item.Metadata)
		item.Label = cleanSessionLabel(field(item.Metadata, "question"))
		item.Name, item.UpdatedAt = item.Label, item.CreatedAt
		setSessionMetadata(item.Metadata, session)
		return item, nil
	}
	return engine.Item{}, engine.ErrNotFound
}

type itemCursor struct{ UpdatedAt, ID string }

func (e *Engine) ListItems(ctx context.Context, req engine.ListRequest) (engine.ListResult, error) {
	out := engine.ListResult{Items: []engine.Item{}}
	end, err := e.begin()
	if err != nil {
		return out, err
	}
	defer end()
	limit := min(pageLimit(req.Limit, 20), 1000)
	var cursor itemCursor
	if req.Cursor != "" {
		data, err := base64.RawURLEncoding.DecodeString(req.Cursor)
		if err != nil || json.Unmarshal(data, &cursor) != nil || cursor.ID == "" || cursor.UpdatedAt == "" {
			return out, engine.ErrInvalidArgument
		}
	}
	err = e.store.WithReadTx(ctx, func(tx *sql.Tx) error {
		if err := requireDataset(ctx, tx, req.Scope.DatasetID); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, "SELECT "+itemColumns+` FROM documents WHERE dataset_id=? AND lifecycle_state='active'
   AND (?='' OR (updated_at,id)<(?,?)) ORDER BY updated_at DESC,id DESC LIMIT ?`, req.Scope.DatasetID, cursor.ID, cursor.UpdatedAt, cursor.ID, limit+1)
		if err != nil {
			return err
		}
		out.Items, err = collectRows(rows, func(rows *sql.Rows) (engine.Item, error) { return scanItem(rows) })
		return err
	})
	if err != nil {
		return out, err
	}
	if len(out.Items) > limit {
		out.HasMore = true
		out.Items = out.Items[:limit]
		last := out.Items[limit-1]
		out.NextCursor = base64.RawURLEncoding.EncodeToString([]byte(jsonList(itemCursor{last.UpdatedAt, last.ID})))
	}
	out.OK = true
	return out, nil
}
func (e *Engine) DeleteItem(ctx context.Context, scope engine.Scope, id string) error {
	end, err := e.begin()
	if err != nil {
		return err
	}
	defer end()
	var revived bool
	err = e.store.WithWriteTx(ctx, func(tx *sql.Tx) error {
		ds := scope.DatasetID
		if err := requireDataset(ctx, tx, ds); err != nil {
			return err
		}
		var found string
		err := tx.QueryRowContext(ctx, "SELECT id FROM documents WHERE dataset_id=? AND id=? AND lifecycle_state='active'", ds, id).Scan(&found)
		if isMissing(err) {
			return engine.ErrNotFound
		}
		if err != nil {
			return err
		}
		if _, err := e.chunks.DeleteByDocumentTx(ctx, tx, ds, id); err != nil {
			return err
		}
		revived, err = deleteGraphDocumentSources(ctx, tx, ds, id)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "UPDATE documents SET superseded_by_doc=NULL,lifecycle_state='deleted',index_revoked_at=?,updated_at=? WHERE dataset_id=? AND id=?", nowText(), nowText(), ds, id)
		return err
	})
	if err == nil && revived {
		e.scheduleBackfill(scope.DatasetID)
	}
	return err
}
func (e *Engine) PurgeDataset(ctx context.Context, ds string) error {
	end, err := e.begin()
	if err != nil {
		return err
	}
	defer end()
	return e.store.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if err := requireDataset(ctx, tx, ds); err != nil {
			return err
		}
		if _, err := e.chunks.DeleteByDatasetTx(ctx, tx, ds); err != nil {
			return err
		}
		if err := deleteGraphVectorsByDatasetTx(ctx, tx, ds); err != nil {
			return err
		}
		for _, query := range []string{"UPDATE edges SET superseded_by=NULL WHERE dataset_id=?", "UPDATE documents SET superseded_by_doc=NULL WHERE dataset_id=?", "DELETE FROM datasets WHERE id=?"} {
			if _, err := tx.ExecContext(ctx, query, ds); err != nil {
				return err
			}
		}
		return nil
	})
}
