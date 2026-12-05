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
	unified                bool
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

	store     Store
	chunks    ChunkRepo
	location  *time.Location
	path      string
	lifecycle sync.RWMutex
	closed    bool
	closeErr  error

	conflictRetryMu sync.Mutex
	conflictRetries map[string]int
	conflictWake    chan struct{}
	bgCtx           context.Context
	bgCancel        context.CancelFunc
	bgWG            sync.WaitGroup
	bgMu            sync.Mutex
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

func parseTracePayload(payload string) (map[string]any, error) {
	if strings.HasPrefix(payload, `"`) {
		var nested string
		if err := json.Unmarshal([]byte(payload), &nested); err != nil {
			return nil, err
		}
		payload = nested
	}
	dec := json.NewDecoder(strings.NewReader(payload))
	dec.UseNumber()
	var result map[string]any
	if err := dec.Decode(&result); err != nil {
		return nil, err
	}
	var extra json.RawMessage
	if dec.Decode(&extra) != io.EOF {
		return nil, fmt.Errorf("invalid Trace payload: trailing JSON")
	}
	if result == nil {
		result = map[string]any{}
	}
	return result, nil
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
	if cfg.UnifiedHandles != nil {
		return OpenWithHandles(ctx, cfg, cfg.UnifiedHandles)
	}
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
	e := &Engine{store: store, chunks: NewChunkRepo(), location: cfg.Location, path: filepath.Dir(path)}
	e.completer = cfg.Completer
	e.httpCompleter = NewHTTPCompleter()
	e.httpCompleter.BridgeResponseHeaderTimeout = cfg.BridgeResponseHeaderTimeout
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
	status := engine.HealthStatus{Engine: EngineName, Version: EngineVersion, StorePath: e.path, Mode: engine.HealthModeSetupReady,
		Capabilities: engine.Capabilities{ToolGraph: true, ModelHandoff: true, HybridRecall: true, SessionContext: true, FileSync: true, CodeSearch: false, SearchModes: []string{"chunks", "hybrid", "graph"}}}
	end, err := e.begin()
	if err != nil {
		return status, err
	}
	defer end()
	if e.unified {
		status.Version = "30"
		status.Capabilities = engine.Capabilities{HybridRecall: true, ModelHandoff: true, FileSync: true, ToolGraph: true, SearchModes: []string{"chunks", "hybrid", "graph"}}
		err = e.store.VerifyExtensions(ctx)
		status.OK = err == nil
		e.modelMu.Lock()
		status.ModelDigest = e.model.ModelDigest
		e.modelMu.Unlock()
		if status.ModelDigest != "" {
			status.Mode = engine.HealthModeReady
		}
		return status, err
	}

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
		return nil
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
	agent := field(meta, "agent_id")
	var kind, body, payload, title, originalTrace string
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
		parse := parsePayload
		if kind == "trace" {
			parse = parseTracePayload
			originalTrace = payload
		}
		raw, err := parse(payload)
		if err != nil {
			return out, err
		}
		if agent == "" {
			agent = field(raw, "agent_id")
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

	if e.unified {
		return e.v30Ingest(ctx, req, kind, body, payload, title, session, agent, out.ContentHash)
	}
	key := req.IdempotencyKey
	var id string
	if kind == "trace" {
		// Version 7 distinguishes these exact writes from legacy version 4 IDs.
		id = uuid.Must(uuid.NewV7()).String()
	} else {
		id = uuid.NewString()
	}
	if key == "" && req.Kind != engine.IngestKindDocument {
		key = id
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
					matched, err := matchLegacyTraceReplay(ctx, tx, req, previous, session, agent, originalTrace, hash)
					if err != nil {
						return err
					}
					if !matched {
						return engine.ErrConflict
					}
					out.ContentHash = hash
				}
				id = previous
				out.Deduplicated = true
				return nil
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
			if _, err = e.chunks.InsertTx(ctx, tx, c); err != nil {
				return err
			}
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
	return out, nil
}

func matchLegacyTraceReplay(ctx context.Context, tx *sql.Tx, req engine.IngestRequest, id, session, agent, original, storedHash string) (bool, error) {
	proof, ok := ctx.(interface {
		LegacyTraceReplay(engine.IngestRequest, string) (string, bool)
	})
	if !ok || req.Kind != engine.IngestKindCaptureTrace || len(req.SourceMeta.NodeSet) == 0 || req.IdempotencyKey == "" {
		return false, nil
	}
	createdAt, ok := proof.LegacyTraceReplay(req, session)
	if !ok {
		return false, nil
	}
	previous, err := uuid.Parse(id)
	if err != nil || previous.Version() != 4 {
		return false, nil
	}
	legacy, err := parsePayload(original)
	if err != nil {
		return false, nil
	}
	legacy["node_set"] = req.SourceMeta.NodeSet
	reencoded, err := marshalJSON(legacy)
	if err != nil || contentHash(reencoded) != storedHash {
		return false, nil
	}
	// The worker has matched the exact persisted request. The historical
	// writer may have rounded numbers, so compare its actual stored bytes.
	var writtenAt string
	err = tx.QueryRowContext(ctx, `SELECT created_at FROM raw_entries WHERE id=? AND dataset_id=? AND kind='trace'
		AND idempotency_key=? AND session_id=? AND user_id=? AND agent_id=? AND payload_json=? AND content_hash=?`,
		id, req.Scope.DatasetID, req.IdempotencyKey, session, req.Scope.UserID, agent, reencoded, storedHash).Scan(&writtenAt)
	if isMissing(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	accepted, acceptedErr := time.Parse(time.RFC3339Nano, createdAt)
	written, writtenErr := time.Parse(time.RFC3339Nano, writtenAt)
	return acceptedErr == nil && writtenErr == nil && !written.Before(accepted), nil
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
	if e.unified {
		var item engine.Item
		err = e.store.WithReadTx(ctx, func(tx *sql.Tx) error { item, err = v30GetItem(ctx, tx, scope, id); return err })
		return item, err
	}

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
	if err == nil && item.Metadata["native_kind"] == "memory" {
		ids, err := documentSourceEntryIDs(ctx, tx, scope.DatasetID, id, field(item.Metadata, "session_id"), item.Metadata)
		if err != nil {
			return engine.Item{}, err
		}
		if len(ids) > 0 {
			item.Metadata["source_entry_ids"] = ids
		}
		return item, nil
	}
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
	if e.unified {
		return e.v30List(ctx, req)
	}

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
	if e.unified {
		return e.v30Delete(ctx, scope, id)
	}

	return e.store.WithWriteTx(ctx, func(tx *sql.Tx) error {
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
		if _, err := deleteGraphDocumentSources(ctx, tx, ds, id); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "UPDATE documents SET superseded_by_doc=NULL,lifecycle_state='deleted',index_revoked_at=?,updated_at=? WHERE dataset_id=? AND id=?", nowText(), nowText(), ds, id)
		return err
	})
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
		if err := deleteGraphLexicalByDatasetTx(ctx, tx, ds); err != nil {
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
