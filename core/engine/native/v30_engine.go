package native

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/zwhu/memlane/core/engine"
)

const v30MessageUser = `coalesce(nullif(json_extract(meta_json,'$.engine_user_id'),''),user_id)`

const v30MessageContent = `CASE WHEN json_type(payload_json,'$.content')='object' AND json_type(payload_json,'$.source_meta')='object' THEN json_extract(payload_json,'$.content') ELSE payload_json END`

func v30SortTSDescKey(stamp string) int64 {
	ts, err := time.Parse(time.RFC3339Nano, stamp)
	if err != nil {
		return 0
	}
	return -ts.UnixNano()
}

type unifiedStore struct{ engine.SQLiteHandles }

func (s unifiedStore) WithReadTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	return finishTx(tx, fn)
}
func (s unifiedStore) VerifyExtensions(ctx context.Context) error {
	return s.Reader().QueryRowContext(ctx, "SELECT count(*) FROM search_fts WHERE search_fts MATCH 'memlane_health'").Scan(new(int))
}

// OpenWithHandles starts the native engine on a caller-owned Unified v30 store.
// Closing the engine drains its work and leaves the shared handles available.
func OpenWithHandles(ctx context.Context, cfg Config, handles engine.SQLiteHandles) (*Engine, error) {
	if handles == nil || handles.Reader() == nil || handles.Writer() == nil {
		return nil, engine.ErrInvalidArgument
	}
	if cfg.Location == nil {
		cfg.Location = time.Local
	}
	e := &Engine{store: unifiedStore{handles}, location: cfg.Location, path: cfg.StorePath, completer: cfg.Completer, httpCompleter: NewHTTPCompleter(), activeTasks: make(map[*extractTask]struct{}), drainTimeout: cfg.ModelDrainTimeout}
	if e.drainTimeout <= 0 {
		e.drainTimeout = DefaultModelDrainTimeout
	}
	e.httpCompleter.BridgeResponseHeaderTimeout = cfg.BridgeResponseHeaderTimeout
	e.model.Mode, e.model.OutputLanguage = "setup_ready", cfg.OutputLanguage
	e.drainCond = sync.NewCond(&e.modelMu)
	if err := e.store.VerifyExtensions(ctx); err != nil {
		return nil, err
	}
	state, err := e.LoadRuntimeState(ctx)
	if err != nil {
		return nil, err
	}
	if state.Mode == "ready" {
		e.model.ModelRuntimeSnapshot = state
	}
	e.bgCtx, e.bgCancel = context.WithCancel(context.WithoutCancel(ctx))
	return e, nil
}
func (e *Engine) VerifySearchIndexIntegrity(ctx context.Context) error {
	end, err := e.begin()
	if err != nil {
		return err
	}
	defer end()
	return e.store.WriteTx(ctx, func(tx *sql.Tx) error { return (SearchIndexRepo{}).VerifyIntegrityTx(ctx, tx) })
}

const v30ItemColumns = "id,dataset_id,kind,title,content,content_hash,created_at,updated_at,coalesce(json_extract(meta_json,'$.extract_state'),'pending'),meta_json,session_id,coalesce(json_extract(meta_json,'$.source_path'),'')"

func v30GetItem(ctx context.Context, tx *sql.Tx, scope engine.Scope, id string) (engine.Item, error) {
	if entry, ok := strings.CutPrefix(id, RawQADocPrefix); ok {
		var payload, session string
		item := engine.Item{ID: id, DatasetID: scope.DatasetID, Kind: "raw_doc", MimeType: "text/markdown"}
		err := tx.QueryRowContext(ctx, `SELECT `+v30MessageContent+`,session_id,event_at,coalesce(json_extract(meta_json,'$.content_hash'),json_extract(meta_json,'$.payload_sha256'),'')
 FROM messages WHERE dataset_id=? AND kind='capture_qa' AND archive_state='available' AND entry_id=? AND (?='' OR coalesce(nullif(json_extract(meta_json,'$.engine_user_id'),''),user_id)=?)`, scope.DatasetID, entry, scope.UserID, scope.UserID).Scan(&payload, &session, &item.CreatedAt, &item.ContentHash)
		if isMissing(err) {
			return item, engine.ErrNotFound
		}
		if err != nil {
			return item, err
		}
		item.Metadata, err = parsePayload(payload)
		if err != nil {
			return item, err
		}
		item.Metadata["native_kind"] = "qa"
		setSessionMetadata(item.Metadata, session)
		item.Content = formatQA(item.Metadata)
		item.Label = cleanSessionLabel(field(item.Metadata, "question"))
		item.Name, item.UpdatedAt = item.Label, item.CreatedAt
		return item, nil
	}

	item, err := scanItem(tx.QueryRowContext(ctx, "SELECT "+v30ItemColumns+" FROM memories WHERE dataset_id=? AND id=? AND lifecycle_state IN ('active','stale')", scope.DatasetID, id))
	if isMissing(err) {
		return item, engine.ErrNotFound
	}
	return item, err
}
func (e *Engine) v30List(ctx context.Context, req engine.ListRequest) (out engine.ListResult, err error) {
	limit := min(pageLimit(req.Limit, 20), 1000)
	var cursor itemCursor
	if req.Cursor != "" {
		b, err := base64.RawURLEncoding.DecodeString(req.Cursor)
		if err != nil || json.Unmarshal(b, &cursor) != nil || cursor.ID == "" || cursor.UpdatedAt == "" {
			return out, engine.ErrInvalidArgument
		}
	}
	err = e.store.WithReadTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, "SELECT "+v30ItemColumns+" FROM memories WHERE dataset_id=? AND lifecycle_state IN ('active','stale') AND (?='' OR (updated_at,id)<(?,?)) ORDER BY updated_at DESC,id DESC LIMIT ?", req.Scope.DatasetID, cursor.ID, cursor.UpdatedAt, cursor.ID, limit+1)
		if err != nil {
			return err
		}
		out.Items, err = collectRows(rows, func(r *sql.Rows) (engine.Item, error) { return scanItem(r) })
		return err
	})
	if len(out.Items) > limit {
		out.HasMore = true
		out.Items = out.Items[:limit]
		last := out.Items[limit-1]
		b, _ := json.Marshal(itemCursor{UpdatedAt: last.UpdatedAt, ID: last.ID})
		out.NextCursor = base64.RawURLEncoding.EncodeToString(b)
	}
	out.OK = err == nil
	return
}
func v30RemoveIndex(ctx context.Context, tx *sql.Tx, ds, id string) error {
	if err := (SearchIndexRepo{}).deleteTx(ctx, tx, "dataset_id=? AND memory_id=?", ds, id); err != nil {
		return err
	}
	return (GraphEdgeRepo{}).PruneDocumentTx(ctx, tx, ds, id)
}
func v30IndexMemory(ctx context.Context, tx *sql.Tx, ds, id, kind, title, body string, terms []string, phrases []string) error {
	if kind == "profile" {
		return nil
	}
	for _, c := range SplitChunks(body) {
		c.DatasetID, c.DocumentID, c.Kind, c.Title = ds, id, ChunkKind(kind), title
		c.SearchTerms, c.SourcePhrases = terms, phrases
		if _, err := (SearchIndexRepo{}).InsertTx(ctx, tx, SearchIndexChunk{ChunkRecord: c}); err != nil {
			return err
		}
	}
	return nil
}
func (e *Engine) v30Ingest(ctx context.Context, req engine.IngestRequest, kind, body, payload, title, session, agent, hash string) (out engine.IngestResult, err error) {
	ds, key, id, stamp := req.Scope.DatasetID, req.IdempotencyKey, uuid.NewString(), nowText()
	out.ContentHash = hash
	err = e.store.WriteTx(ctx, func(tx *sql.Tx) error {
		var project string
		if err := tx.QueryRowContext(ctx, "SELECT id FROM projects WHERE dataset_id=? AND status='active'", ds).Scan(&project); err != nil {
			if isMissing(err) {
				return engine.ErrDatasetNotProvisioned
			}
			return err
		}
		var previous, previousHash string
		if key != "" {
			query := "SELECT id,content_hash FROM memories WHERE dataset_id=? AND kind=? AND idempotency_key=? AND lifecycle_state<>'deleted'"
			k := kind
			if req.Kind != engine.IngestKindDocument {
				query = "SELECT entry_id," + v30MessageContent + " FROM messages WHERE dataset_id=? AND kind=? AND native_idem_key=? AND entry_id<>'' AND archive_state='available'"
				k = string(req.Kind)
			}
			args := []any{ds, k, key}
			if req.Kind != engine.IngestKindDocument {
				query += " AND coalesce(json_extract(meta_json,'$.engine_user_id'),user_id)=?"
				args = append(args, req.Scope.UserID)
			}
			err := tx.QueryRowContext(ctx, query, args...).Scan(&previous, &previousHash)
			if err == nil {
				if req.Kind != engine.IngestKindDocument {
					var previousContent, incomingContent any
					if json.Unmarshal([]byte(previousHash), &previousContent) != nil || json.Unmarshal([]byte(payload), &incomingContent) != nil || jsonList(previousContent) != jsonList(incomingContent) {
						return engine.ErrConflict
					}
				} else if previousHash != hash {
					return engine.ErrConflict
				}
				id, out.Deduplicated = previous, true
				return nil
			}
			if !isMissing(err) {
				return err
			}
		}
		if req.Kind == engine.IngestKindDocument {
			meta := req.SourceMeta.ExternalMetadata
			_, err := tx.ExecContext(ctx, "INSERT INTO memories(id,dataset_id,kind,idempotency_key,title,content,content_hash,session_id,agent_id,effective_date,lesson_type,state_key,category,meta_json,created_at,updated_at,sort_ts_desc_key) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)", id, ds, kind, key, title, body, hash, session, agent, req.SourceMeta.ContextDate, field(meta, "lesson_type"), field(meta, "state_key"), field(meta, "common_category"), payload, stamp, stamp, v30SortTSDescKey(stamp))
			if err != nil {
				return err
			}
			return v30IndexMemory(ctx, tx, ds, id, kind, title, body, nil, nil)
		}
		purpose := "qa"
		if kind == "trace" {
			purpose = "tool_evidence"
		}
		var row int64
		var eligible bool
		err := tx.QueryRowContext(ctx, `INSERT INTO messages(entry_id,native_idem_key,dataset_id,project_id,session_id,agent_id,user_id,kind,delivery_purpose,capture_phase,payload_json,meta_json,event_at,updated_at)
 VALUES(?,?,?,?,?,?,?,?,?,'saved',?,json_object('content_hash',?,'context_date',?),?,?)
 ON CONFLICT(dataset_id,kind,native_idem_key) WHERE native_idem_key<>'' DO UPDATE SET
 entry_id=excluded.entry_id,capture_phase='saved',extract_phase=CASE WHEN messages.extract_phase='awaiting_capture' AND messages.delivery_purpose='in_session_pending' THEN 'in_session_waiting' WHEN messages.extract_phase='awaiting_capture' AND messages.kind='capture_trace' AND coalesce(json_extract(messages.meta_json,'$.extract_mode'),json_extract(messages.payload_json,'$.extract_mode'),'')<>'tool_graph' THEN 'reviewed_empty' WHEN messages.extract_phase='awaiting_capture' THEN 'queued' ELSE messages.extract_phase END,payload_json=CASE WHEN json_type(messages.payload_json,'$.content')='object' AND json_type(messages.payload_json,'$.source_meta')='object' THEN json_set(messages.payload_json,'$.content',json(excluded.payload_json)) ELSE excluded.payload_json END,
 meta_json=json_patch(messages.meta_json,excluded.meta_json),updated_at=excluded.updated_at
 WHERE messages.entry_id='' AND messages.archive_state='available' AND messages.session_id=excluded.session_id
 AND messages.agent_id=excluded.agent_id AND coalesce(json_extract(messages.meta_json,'$.engine_user_id'),messages.user_id)=excluded.user_id
 RETURNING row_id, delivery_purpose IN ('qa','in_session_pending') AND extract_result_unknown=0 AND coalesce(json_extract(meta_json,'$.session_end_result_unknown'),0)=0`, id, key, ds, project, session, agent, req.Scope.UserID, req.Kind, purpose, payload, hash, req.SourceMeta.ContextDate, stamp, stamp).Scan(&row, &eligible)
		if isMissing(err) {
			return engine.ErrConflict
		}
		if err != nil || !eligible {
			return err
		}

		for _, c := range SplitChunks(body) {
			c.DatasetID, c.Kind, c.Title = ds, "qa", title
			if _, err := (SearchIndexRepo{}).InsertTx(ctx, tx, SearchIndexChunk{ChunkRecord: c, MessageRowID: row}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return engine.IngestResult{}, err
	}
	out.OK = true
	if req.Kind == engine.IngestKindDocument {
		out.DocumentID = id
	} else {
		out.EntryID = id
	}
	return out, nil
}
func (e *Engine) v30Delete(ctx context.Context, scope engine.Scope, id string) error {
	return e.store.WriteTx(ctx, func(tx *sql.Tx) error {
		if entry, ok := strings.CutPrefix(id, RawQADocPrefix); ok {
			var row int64
			err := tx.QueryRowContext(ctx, "SELECT row_id FROM messages WHERE dataset_id=? AND entry_id=? AND kind='capture_qa' AND archive_state='available' AND (?='' OR coalesce(nullif(json_extract(meta_json,'$.engine_user_id'),''),user_id)=?)", scope.DatasetID, entry, scope.UserID, scope.UserID).Scan(&row)
			if isMissing(err) {
				return engine.ErrNotFound
			}
			if err != nil {
				return err
			}
			if err := (SearchIndexRepo{}).DeleteSourceTx(ctx, tx, scope.DatasetID, "qa", row); err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, "UPDATE messages SET archive_state='deleted',payload_json='{}',meta_json=json_set(meta_json,'$.archive_title',''),updated_at=? WHERE row_id=?", nowText(), row)
			return err
		}
		if _, err := v30GetItem(ctx, tx, scope, id); err != nil {
			return err
		}
		if err := v30RemoveIndex(ctx, tx, scope.DatasetID, id); err != nil {
			return err
		}
		stamp := nowText()
		_, err := tx.ExecContext(ctx, "UPDATE memories SET lifecycle_state='deleted',updated_at=?,sort_ts_desc_key=? WHERE dataset_id=? AND id=?", stamp, v30SortTSDescKey(stamp), scope.DatasetID, id)
		return err
	})
}

func finishTx(tx *sql.Tx, fn func(*sql.Tx) error) error {
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}
