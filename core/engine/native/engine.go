package native

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/engine/native/internal/sqliteutil"
	_ "modernc.org/sqlite"
)

type Engine struct {
	completer              Completer
	httpCompleter          HTTPCompleter
	modelMu                sync.Mutex
	drainCond              *sync.Cond
	drainTimeout           time.Duration
	model                  modelSnapshot
	draining, modelClosing bool
	activeTasks            map[*extractTask]struct{}
	datasetLocks           keyedLocks

	store     engine.SQLiteHandles
	location  *time.Location
	path      string
	lifecycle sync.RWMutex
	closed    bool
}

var (
	_ engine.MemoryEngine = (*Engine)(nil)
	_ io.Closer           = (*Engine)(nil)
)

const messageUserSQL = `coalesce(nullif(json_extract(meta_json,'$.engine_user_id'),''),user_id)`
const messageHashSQL = `coalesce(json_extract(meta_json,'$.content_hash'),json_extract(meta_json,'$.payload_sha256'),'')`
const scopedMessageUserSQL = `(?='' OR ` + messageUserSQL + `=?)`
const messageContentSQL = `CASE WHEN json_type(payload_json,'$.content')='object' AND json_type(payload_json,'$.source_meta')='object' THEN json_extract(payload_json,'$.content') ELSE payload_json END`

func v30SortTSDescKey(stamp string) int64 {
	ts, err := time.Parse(time.RFC3339Nano, stamp)
	if err != nil {
		return 0
	}
	return -ts.UnixNano()
}

func (e *Engine) readTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := e.store.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	return sqliteutil.FinishTx(tx, fn)
}
func (e *Engine) verifyFTS(ctx context.Context) error {
	return e.store.Reader().QueryRowContext(ctx, "SELECT count(*) FROM search_fts WHERE search_fts MATCH 'memlane_health'").Scan(new(int))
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
	e := &Engine{
		store:         handles,
		location:      cfg.Location,
		path:          cfg.StorePath,
		completer:     cfg.Completer,
		httpCompleter: NewHTTPCompleter(),
		activeTasks:   make(map[*extractTask]struct{}),
		drainTimeout:  cfg.ModelDrainTimeout,
	}
	if e.drainTimeout <= 0 {
		e.drainTimeout = DefaultModelDrainTimeout
	}
	e.httpCompleter.BridgeResponseHeaderTimeout = cfg.BridgeResponseHeaderTimeout
	e.model.Mode, e.model.OutputLanguage = "setup_ready", cfg.OutputLanguage
	e.drainCond = sync.NewCond(&e.modelMu)
	if err := e.verifyFTS(ctx); err != nil {
		return nil, err
	}
	if err := e.ensureSearchIndexVersion(ctx); err != nil {
		return nil, err
	}
	state, err := e.LoadRuntimeState(ctx)
	if err != nil {
		return nil, err
	}
	if state.Mode == "ready" {
		e.model.ModelRuntimeSnapshot = state
	}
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

const timestampLayout = "2006-01-02T15:04:05.000000000Z"

func nowText() string { return time.Now().UTC().Format(timestampLayout) }
func contentHash(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}
func marshalJSON(value any) (string, error) {
	data, err := json.Marshal(value)
	return string(data), err
}
func sameJSON(left, right string) bool {
	var a, b any
	return json.Unmarshal([]byte(left), &a) == nil &&
		json.Unmarshal([]byte(right), &b) == nil && jsonList(a) == jsonList(b)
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
func pageLimit(limit, defaultLimit int) int {
	if limit <= 0 {
		return defaultLimit
	}
	return limit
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
	e.lifecycle.Lock()
	defer e.lifecycle.Unlock()
	e.closed = true
	return nil
}
func (e *Engine) Health(ctx context.Context) (engine.HealthStatus, error) {
	status := engine.HealthStatus{Engine: EngineName, Version: EngineVersion, StorePath: e.path, Mode: engine.HealthModeSetupReady,
		Capabilities: engine.Capabilities{ModelHandoff: true, CodeSearch: false, SearchModes: []string{"chunks"}}}
	end, err := e.begin()
	if err != nil {
		return status, err
	}
	defer end()

	err = e.verifyFTS(ctx)
	status.OK = err == nil
	e.modelMu.Lock()
	status.ModelDigest = e.model.ModelDigest
	e.modelMu.Unlock()
	if status.ModelDigest != "" {
		status.Mode = engine.HealthModeReady
	}
	return status, err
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
		metadata := maps.Clone(meta)
		if metadata == nil {
			metadata = map[string]any{}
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
		raw, err := parseEntryPayload(RawEntryKind(kind), payload)
		if err != nil {
			return out, err
		}
		agent = cmp.Or(agent, field(raw, "agent_id"))
		if len(req.SourceMeta.NodeSet) > 0 {
			raw["node_set"] = req.SourceMeta.NodeSet
			payload, err = marshalJSON(raw)
			if err != nil {
				return out, err
			}
		}
		session = cmp.Or(session, field(raw, "session_id"))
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

	return e.persistIngest(ctx, req, kind, body, payload, title, session, agent, out.ContentHash)
}

type rowScanner interface{ Scan(...any) error }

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

	return readItem(ctx, e.store.Reader(), scope, id)
}

func isoText(raw string) string {
	raw = strings.TrimSpace(raw)
	if len(raw) >= 19 && raw[10] == ' ' {
		return raw[:10] + "T" + raw[11:]
	}
	return raw
}
func parseTimestamp(raw string) time.Time {
	raw = isoText(raw)
	if len(raw) < 19 || raw[10] != 'T' || strings.Contains(raw, ",") {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05"} {
		stamp, err := time.Parse(layout, raw)
		if err == nil && stamp.Year() > 0 {
			return stamp
		}
	}
	return time.Time{}
}

func listField(meta map[string]any, key string) []string {
	switch values := meta[key].(type) {
	case []any:
		out := make([]string, 0, len(values))
		for _, value := range values {
			if s, ok := value.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	case []string:
		return values
	case string:
		if values != "" {
			return []string{values}
		}
	}
	return []string{}
}

const memoryItemColumns = "id,dataset_id,kind,title,content,content_hash,created_at,updated_at,coalesce(json_extract(meta_json,'$.extract_state'),'pending'),meta_json,session_id,coalesce(json_extract(meta_json,'$.source_path'),'')"

func readItem(ctx context.Context, db sqliteutil.RowQueryer, scope engine.Scope, id string) (engine.Item, error) {
	if entry, ok := strings.CutPrefix(id, RawQADocPrefix); ok {
		var payload, session string
		item := engine.Item{ID: id, DatasetID: scope.DatasetID, Kind: "raw_doc", MimeType: "text/markdown"}
		err := db.QueryRowContext(ctx, `SELECT `+messageContentSQL+`,session_id,event_at,`+messageHashSQL+`
 FROM messages WHERE dataset_id=? AND kind='capture_qa' AND archive_state='available' AND auxiliary_kind='' AND entry_id=? AND (`+scopedMessageUserSQL+` OR coalesce(json_extract(meta_json,'$.capture_origin'),'')='history_import')`, scope.DatasetID, entry, scope.UserID, scope.UserID).Scan(&payload, &session, &item.CreatedAt, &item.ContentHash)
		if isMissing(err) {
			return item, engine.ErrNotFound
		}
		if err != nil {
			return item, err
		}
		item.Metadata, err = parseEntryPayload(RawEntryKindQA, payload)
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

	item, err := scanItem(db.QueryRowContext(ctx, "SELECT "+memoryItemColumns+" FROM memories WHERE dataset_id=? AND id=? AND lifecycle_state IN ('active','stale')", scope.DatasetID, id))
	if isMissing(err) {
		return item, engine.ErrNotFound
	}
	return item, err
}
func removeMemoryIndexes(ctx context.Context, tx *sql.Tx, ds, id string) error {
	return (SearchIndexRepo{}).deleteTx(ctx, tx, "dataset_id=? AND memory_id=?", ds, id)
}
func indexMemory(ctx context.Context, tx *sql.Tx, ds, id, kind, title, body string, terms []string, phrases []string) error {
	if kind == "profile" {
		return nil
	}
	return indexText(ctx, tx, SearchIndexChunk{ChunkRecord: ChunkRecord{
		DatasetID: ds, DocumentID: id, Kind: ChunkKind(kind), Title: title,
		SearchTerms: terms, SourcePhrases: phrases,
	}}, body)
}

func activeProjectID(ctx context.Context, db sqliteutil.RowQueryer, dataset string) (string, error) {
	id, err := sqliteutil.Value[string](ctx, db, "SELECT id FROM projects WHERE dataset_id=? AND status='active'", dataset)
	if isMissing(err) {
		return "", engine.ErrDatasetNotProvisioned
	}
	return id, err
}

type memoryWrite struct {
	id, dataset, kind, key, title, content, hash, session, agent, date string
	lessonType, stateKey, category, metadata, stamp                    string
	sources, terms                                                     []string
	phrases                                                            []SourcePhrase
}

func (m memoryWrite) insert(ctx context.Context, tx *sql.Tx) error {
	if err := sqliteutil.Exec(ctx, tx, `INSERT INTO memories(
 id,dataset_id,kind,idempotency_key,title,content,content_hash,session_id,agent_id,effective_date,
 lesson_type,state_key,category,meta_json,created_at,updated_at,sort_ts_desc_key,
 source_message_ids_json,search_terms_json,source_phrases_json)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		m.id, m.dataset, m.kind, m.key, m.title, m.content, m.hash, m.session, m.agent, m.date,
		m.lessonType, m.stateKey, m.category, m.metadata, m.stamp, m.stamp, v30SortTSDescKey(m.stamp),
		nonNullJSONArray(m.sources), nonNullJSONArray(m.terms), nonNullJSONArray(m.phrases)); err != nil {
		return err
	}
	return indexMemory(ctx, tx, m.dataset, m.id, m.kind, m.title, m.content, m.terms, extractPhraseStrings(m.phrases))
}

func nonNullJSONArray[T any](items []T) string {
	if items == nil {
		return "[]"
	}
	return jsonList(items)
}

func (e *Engine) persistIngest(ctx context.Context, req engine.IngestRequest, kind, body, payload, title, session, agent, hash string) (out engine.IngestResult, err error) {
	ds, key, id, stamp := req.Scope.DatasetID, req.IdempotencyKey, uuid.NewString(), nowText()
	out.ContentHash = hash
	err = e.store.WriteTx(ctx, func(tx *sql.Tx) error {
		project, err := activeProjectID(ctx, tx, ds)
		if err != nil {
			return err
		}
		var previous, previousHash string
		if key != "" {
			query := "SELECT id,content_hash FROM memories WHERE dataset_id=? AND kind=? AND idempotency_key=? AND lifecycle_state<>'deleted'"
			args := []any{ds, kind, key}
			if req.Kind != engine.IngestKindDocument {
				query = "SELECT entry_id," + messageContentSQL + " FROM messages WHERE dataset_id=? AND kind=? AND native_idem_key=? AND entry_id<>'' AND archive_state='available' AND coalesce(json_extract(meta_json,'$.engine_user_id'),user_id)=?"
				args = []any{ds, req.Kind, key, req.Scope.UserID}
			}
			err := tx.QueryRowContext(ctx, query, args...).Scan(&previous, &previousHash)
			if err == nil {
				match := previousHash == hash
				if req.Kind != engine.IngestKindDocument {
					match = sameJSON(previousHash, payload)
				}
				if !match {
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
			effectiveDate := strings.TrimSpace(req.SourceMeta.ContextDate)
			if effectiveDate == "" {
				effectiveDate = time.Now().Format(time.DateOnly)
			}
			return (memoryWrite{
				id: id, dataset: ds, kind: kind, key: key, title: title, content: body,
				hash: hash, session: session, agent: agent, date: effectiveDate,
				lessonType: field(meta, "lesson_type"), stateKey: field(meta, "state_key"),
				category: field(meta, "common_category"), metadata: payload, stamp: stamp,
			}).insert(ctx, tx)
		}
		purpose := "qa"
		if kind == "trace" {
			purpose = "tool_evidence"
		}
		var row int64
		var eligible bool
		var readPathsJSON string
		err = tx.QueryRowContext(ctx, `INSERT INTO messages(entry_id,native_idem_key,dataset_id,project_id,session_id,agent_id,user_id,kind,delivery_purpose,capture_phase,payload_json,meta_json,event_at,updated_at)
 VALUES(?,?,?,?,?,?,?,?,?,'saved',?,json_object('content_hash',?,'context_date',?),?,?)
 ON CONFLICT(dataset_id,kind,native_idem_key) WHERE native_idem_key<>'' DO UPDATE SET
 entry_id=excluded.entry_id,capture_phase='saved',extract_phase=CASE WHEN messages.extract_phase='awaiting_capture' AND messages.kind='capture_trace' THEN 'reviewed_empty' WHEN messages.extract_phase='awaiting_capture' THEN 'queued' ELSE messages.extract_phase END,payload_json=CASE WHEN json_type(messages.payload_json,'$.content')='object' AND json_type(messages.payload_json,'$.source_meta')='object' THEN json_set(messages.payload_json,'$.content',json(excluded.payload_json)) ELSE excluded.payload_json END,
 meta_json=json_patch(messages.meta_json,excluded.meta_json),updated_at=excluded.updated_at
 WHERE messages.entry_id='' AND messages.archive_state='available' AND messages.session_id=excluded.session_id
 AND messages.agent_id=excluded.agent_id AND coalesce(json_extract(messages.meta_json,'$.engine_user_id'),messages.user_id)=excluded.user_id
 RETURNING row_id, delivery_purpose='qa' AND extract_result_unknown=0 AND coalesce(json_extract(meta_json,'$.session_end_result_unknown'),0)=0, coalesce(json_extract(meta_json,'$.read_paths'),'[]')`, id, key, ds, project, session, agent, req.Scope.UserID, req.Kind, purpose, payload, hash, req.SourceMeta.ContextDate, stamp, stamp).Scan(&row, &eligible, &readPathsJSON)
		if isMissing(err) {
			return engine.ErrConflict
		}
		if err != nil || !eligible {
			return err
		}

		enrichment, err := recentTurnTraceEnrichmentTx(ctx, tx, ds, session, agent, req.Scope.UserID, row)
		if err != nil {
			return err
		}
		if readPathsJSON != "" && readPathsJSON != "[]" {
			var readPaths []string
			if json.Unmarshal([]byte(readPathsJSON), &readPaths) == nil && len(readPaths) > 0 {
				enrichment = mergeQAEnrichmentPhrases(enrichment, readPaths)
			}
		}
		return indexText(ctx, tx, SearchIndexChunk{
			ChunkRecord:  ChunkRecord{DatasetID: ds, Kind: "qa", Title: title, SourcePhrases: enrichment},
			MessageRowID: row,
		}, body)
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
func (e *Engine) DeleteItem(ctx context.Context, scope engine.Scope, id string) error {
	end, err := e.begin()
	if err != nil {
		return err
	}
	defer end()

	return e.store.WriteTx(ctx, func(tx *sql.Tx) error {
		if entry, ok := strings.CutPrefix(id, RawQADocPrefix); ok {
			row, err := sqliteutil.Value[int64](ctx, tx, "SELECT row_id FROM messages WHERE dataset_id=? AND entry_id=? AND kind='capture_qa' AND archive_state='available' AND ("+scopedMessageUserSQL+" OR coalesce(json_extract(meta_json,'$.capture_origin'),'')='history_import')", scope.DatasetID, entry, scope.UserID, scope.UserID)
			if isMissing(err) {
				return engine.ErrNotFound
			}
			if err != nil {
				return err
			}
			if err := (SearchIndexRepo{}).DeleteSourceTx(ctx, tx, scope.DatasetID, "qa", row); err != nil {
				return err
			}
			return sqliteutil.Exec(ctx, tx, "UPDATE messages SET archive_state='deleted',payload_json='{}',meta_json=json_set(meta_json,'$.archive_title',''),updated_at=? WHERE row_id=?", nowText(), row)
		}
		if _, err := readItem(ctx, tx, scope, id); err != nil {
			return err
		}
		if err := removeMemoryIndexes(ctx, tx, scope.DatasetID, id); err != nil {
			return err
		}
		stamp := nowText()
		return sqliteutil.Exec(ctx, tx, "UPDATE memories SET lifecycle_state='deleted',updated_at=?,sort_ts_desc_key=? WHERE dataset_id=? AND id=?", stamp, v30SortTSDescKey(stamp), scope.DatasetID, id)
	})
}

func requireAffectedRows(res sql.Result, err error, want int, mismatch error) error {
	if err != nil {
		return err
	}
	count, err := res.RowsAffected()
	if err == nil && count != int64(want) {
		return mismatch
	}
	return err
}

func recentTurnTraceEnrichmentTx(ctx context.Context, tx *sql.Tx, ds, session, agent, userID string, qaRowID int64) ([]string, error) {
	if session == "" {
		return nil, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT entry_id,`+messageContentSQL+` FROM messages
 WHERE dataset_id=? AND session_id=? AND agent_id=? AND `+scopedMessageUserSQL+`
 AND kind='capture_trace' AND delivery_purpose='tool_evidence' AND archive_state='available' AND capture_phase='saved'
 AND row_id > COALESCE((SELECT MAX(row_id) FROM messages WHERE dataset_id=? AND session_id=? AND agent_id=? AND `+scopedMessageUserSQL+` AND kind='capture_qa' AND row_id < ?), 0)
 AND row_id < ?
 ORDER BY row_id DESC LIMIT 32`, ds, session, agent, userID, userID, ds, session, agent, userID, userID, qaRowID, qaRowID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var traces []RawEntryRow
	for rows.Next() {
		var row RawEntryRow
		var payload string
		if err := rows.Scan(&row.ID, &payload); err != nil {
			return nil, err
		}
		row.Kind = RawEntryKindTrace
		parsed, err := parseEntryPayload(RawEntryKindTrace, payload)
		if err != nil {
			continue
		}
		row.Payload = parsed
		traces = append(traces, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(traces) == 0 {
		return nil, nil
	}
	return extractTraceEnrichmentPhrases(traces), nil
}

func enrichQASearchChunkTx(ctx context.Context, tx *sql.Tx, ds, entryID string, phrases []string) error {
	if entryID == "" {
		return nil
	}
	var rowID int64
	var payload string
	err := tx.QueryRowContext(ctx, `SELECT row_id,`+messageContentSQL+` FROM messages
 WHERE dataset_id=? AND entry_id=? AND kind='capture_qa' AND archive_state='available'
 AND delivery_purpose='qa' AND extract_result_unknown=0
 AND coalesce(json_extract(meta_json,'$.session_end_result_unknown'),0)=0
 LIMIT 1`, ds, entryID).Scan(&rowID, &payload)
	if isMissing(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(phrases) == 0 {
		hasStalePhrases, err := sqliteutil.Value[bool](ctx, tx, `SELECT EXISTS(
 SELECT 1 FROM search_chunks
 WHERE dataset_id=? AND source_kind='qa' AND message_row_id=?
 AND (phrase_exact_tokens<>'' OR phrase_fts_tokens<>''))`, ds, rowID)
		if err != nil {
			return err
		}
		if !hasStalePhrases {
			return nil
		}
	}
	raw, err := parseEntryPayload(RawEntryKindQA, payload)
	if err != nil {
		return nil
	}
	title := cleanSessionLabel(field(raw, "question"))
	body := formatQA(raw)
	if err := (SearchIndexRepo{}).DeleteSourceTx(ctx, tx, ds, "qa", rowID); err != nil {
		return err
	}
	return indexText(ctx, tx, SearchIndexChunk{
		ChunkRecord:  ChunkRecord{DatasetID: ds, Kind: "qa", Title: title, SourcePhrases: phrases},
		MessageRowID: rowID,
	}, body)
}

const (
	currentSearchIndexVersion  = 2
	searchIndexVersionRecordID = "config:search_index_version"
	searchIndexVersionRefID    = "search_index_version"
)

func commitSearchIndexVersionTx(ctx context.Context, tx *sql.Tx) error {
	stamp := nowText()
	if err := sqliteutil.Exec(ctx, tx, `INSERT INTO ops_records(
 id,kind,scope_id,subject_id,ref_id,status,schema_ver,payload_json,created_at,updated_at)
 VALUES(?,'app_config','native_engine','',?,'committed',?,'{}',?,?)
 ON CONFLICT(id) DO UPDATE SET status='committed',schema_ver=excluded.schema_ver,updated_at=excluded.updated_at
 ON CONFLICT(kind,scope_id,subject_id,ref_id) WHERE ref_id<>'' DO UPDATE SET status='committed',schema_ver=excluded.schema_ver,updated_at=excluded.updated_at`,
		searchIndexVersionRecordID, searchIndexVersionRefID, currentSearchIndexVersion, stamp, stamp); err != nil {
		return err
	}
	return sqliteutil.Exec(ctx, tx, `DELETE FROM ops_records
 WHERE kind='app_config' AND scope_id='native_engine' AND subject_id=''
 AND ref_id IN ('v31_synonym_reindex','v31_arm4_fts_reindex')`)
}

func (e *Engine) ensureSearchIndexVersion(ctx context.Context) error {
	var ver int
	err := e.store.Reader().QueryRowContext(ctx,
		`SELECT schema_ver FROM ops_records
 WHERE kind='app_config' AND scope_id='native_engine' AND subject_id=''
 AND ref_id=? AND status='committed'`, searchIndexVersionRefID).Scan(&ver)
	if err == nil && ver >= currentSearchIndexVersion {
		return nil
	}
	if err != nil && !isMissing(err) {
		if strings.Contains(err.Error(), "no such table: ops_records") {
			return nil
		}
		return err
	}

	return e.store.WriteTx(ctx, func(tx *sql.Tx) error {
		var curVer int
		err := tx.QueryRowContext(ctx,
			`SELECT schema_ver FROM ops_records
 WHERE kind='app_config' AND scope_id='native_engine' AND subject_id=''
 AND ref_id=? AND status='committed'`, searchIndexVersionRefID).Scan(&curVer)
		if err == nil && curVer >= currentSearchIndexVersion {
			return nil
		}
		if err != nil && !isMissing(err) {
			return err
		}

		// Smooth transition for dev stores that already completed the legacy Arm 4
		// FTS reindex (which already recomputed synonym_tokens and Arm 4 tokens).
		if isMissing(err) {
			hasArm4, err := sqliteutil.Value[bool](ctx, tx,
				`SELECT EXISTS(SELECT 1 FROM ops_records
 WHERE kind='app_config' AND scope_id='native_engine' AND subject_id=''
 AND ref_id='v31_arm4_fts_reindex' AND status='committed')`)
			if err != nil {
				return err
			}
			if hasArm4 {
				return commitSearchIndexVersionTx(ctx, tx)
			}
		}

		hasChunks, err := sqliteutil.Value[bool](ctx, tx, `SELECT EXISTS(SELECT 1 FROM search_chunks)`)
		if err != nil {
			return err
		}
		hasUnindexedMemories, err := sqliteutil.Value[bool](ctx, tx,
			`SELECT EXISTS(SELECT 1 FROM memories m
 WHERE m.kind IN ('memory','common','direct','file')
 AND m.lifecycle_state IN ('active','stale')
 AND NOT EXISTS(SELECT 1 FROM search_chunks sc WHERE sc.dataset_id=m.dataset_id AND sc.memory_id=m.id))`)
		if err != nil {
			return err
		}
		if !hasChunks && !hasUnindexedMemories {
			return commitSearchIndexVersionTx(ctx, tx)
		}

		if hasChunks {
			type chunkReindexRow struct {
				chunkRowID  int64
				hasMemory   bool
				title       string
				headingPath string
				content     string
				rawPhrases  string
				rawTerms    string
			}
			rows, err := sqliteutil.Query(ctx, tx, func(r *sql.Rows) (chunkReindexRow, error) {
				var out chunkReindexRow
				var memID sql.NullString
				err := r.Scan(&out.chunkRowID, &memID, &out.title, &out.headingPath, &out.content, &out.rawPhrases, &out.rawTerms)
				out.hasMemory = memID.Valid && memID.String != ""
				return out, err
			}, `SELECT c.chunk_rowid, c.memory_id, c.title, c.heading_path, c.content,
 coalesce(m.source_phrases_json, ''), coalesce(m.search_terms_json, '')
 FROM search_chunks c
 LEFT JOIN memories m ON m.dataset_id=c.dataset_id AND m.id=c.memory_id`)
			if err != nil {
				return err
			}
			updMem, err := tx.PrepareContext(ctx, `UPDATE search_chunks
 SET exact_tokens=?, fts_tokens=?, phrase_exact_tokens=?, phrase_fts_tokens=?, synonym_tokens=?
 WHERE chunk_rowid=?`)
			if err != nil {
				return err
			}
			defer updMem.Close()
			updOther, err := tx.PrepareContext(ctx, `UPDATE search_chunks
 SET exact_tokens=?, fts_tokens=?
 WHERE chunk_rowid=?`)
			if err != nil {
				return err
			}
			defer updOther.Close()

			for _, row := range rows {
				exactTokens, ftsTokens := TokenizeForIndex(row.content, row.title, row.headingPath)
				if row.hasMemory {
					var phraseExact, phraseFTS, synTokens string
					if phrases := searchSourcePhrases(row.rawPhrases); len(phrases) > 0 {
						phraseExact, phraseFTS = TokenizeForIndex(strings.Join(phrases, "\n"), "", "")
					}
					var rawTerms []string
					if row.rawTerms != "" && json.Unmarshal([]byte(row.rawTerms), &rawTerms) == nil && len(rawTerms) > 0 {
						if filtered := filterSearchTerms(rawTerms, row.title, row.content); len(filtered) > 0 {
							synExact, synFTS := TokenizeForIndex(strings.Join(filtered, "\n"), "", "")
							synTokens = joinNonEmptyTokens(synExact, synFTS)
						}
					}
					if _, err := updMem.ExecContext(ctx, exactTokens, ftsTokens, phraseExact, phraseFTS, synTokens, row.chunkRowID); err != nil {
						return err
					}
				} else {
					if _, err := updOther.ExecContext(ctx, exactTokens, ftsTokens, row.chunkRowID); err != nil {
						return err
					}
				}
			}
		}

		if hasUnindexedMemories {
			type missingMemRow struct {
				dataset, id, kind, lifecycle, title, content, rawTerms, rawPhrases string
			}
			missingRows, err := sqliteutil.Query(ctx, tx, func(r *sql.Rows) (missingMemRow, error) {
				var out missingMemRow
				err := r.Scan(&out.dataset, &out.id, &out.kind, &out.lifecycle, &out.title, &out.content, &out.rawTerms, &out.rawPhrases)
				return out, err
			}, `SELECT m.dataset_id,m.id,m.kind,m.lifecycle_state,m.title,m.content,m.search_terms_json,m.source_phrases_json
 FROM memories m
 WHERE m.kind IN ('memory','common','direct','file')
 AND m.lifecycle_state IN ('active','stale')
 AND NOT EXISTS(SELECT 1 FROM search_chunks sc WHERE sc.dataset_id=m.dataset_id AND sc.memory_id=m.id)`)
			if err != nil {
				return err
			}
			for _, m := range missingRows {
				var terms []string
				_ = json.Unmarshal([]byte(m.rawTerms), &terms)
				phrases := searchSourcePhrases(m.rawPhrases)
				if err := indexMemory(ctx, tx, m.dataset, m.id, m.kind, m.title, m.content, terms, phrases); err != nil {
					return err
				}
				if m.lifecycle == "stale" {
					if err := sqliteutil.Exec(ctx, tx, `UPDATE search_chunks SET lifecycle_state='stale' WHERE dataset_id=? AND memory_id=?`, m.dataset, m.id); err != nil {
						return err
					}
				}
			}
		}

		if err := sqliteutil.Exec(ctx, tx, `INSERT INTO search_fts(search_fts) VALUES('rebuild')`); err != nil {
			return err
		}
		if err := (SearchIndexRepo{}).VerifyIntegrityTx(ctx, tx); err != nil {
			return err
		}
		return commitSearchIndexVersionTx(ctx, tx)
	})
}
