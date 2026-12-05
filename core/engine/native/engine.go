package native

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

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

	store     unifiedStore
	location  *time.Location
	path      string
	lifecycle sync.RWMutex
	closed    bool

	bgCtx     context.Context
	bgCancel  context.CancelFunc
	bgWG      sync.WaitGroup
	bgMu      sync.Mutex
	fileScans map[[2]string]struct{} // guarded by bgMu
}

var (
	_ engine.MemoryEngine   = (*Engine)(nil)
	_ engine.ActivityReader = (*Engine)(nil)
	_ io.Closer             = (*Engine)(nil)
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
	e.closed = true
	return nil
}
func (e *Engine) Health(ctx context.Context) (engine.HealthStatus, error) {
	status := engine.HealthStatus{Engine: EngineName, Version: EngineVersion, StorePath: e.path, Mode: engine.HealthModeSetupReady,
		Capabilities: engine.Capabilities{ToolGraph: true, ModelHandoff: true, HybridRecall: true, FileSync: true, CodeSearch: false, SearchModes: []string{"chunks", "hybrid", "graph"}}}
	end, err := e.begin()
	if err != nil {
		return status, err
	}
	defer end()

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

	return e.v30Ingest(ctx, req, kind, body, payload, title, session, agent, out.ContentHash)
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

	var item engine.Item
	err = e.store.WithReadTx(ctx, func(tx *sql.Tx) error { item, err = v30GetItem(ctx, tx, scope, id); return err })
	return item, err
}

type itemCursor struct{ UpdatedAt, ID string }

func (e *Engine) ListItems(ctx context.Context, req engine.ListRequest) (engine.ListResult, error) {
	out := engine.ListResult{Items: []engine.Item{}}
	end, err := e.begin()
	if err != nil {
		return out, err
	}
	defer end()

	return e.v30List(ctx, req)
}
func (e *Engine) DeleteItem(ctx context.Context, scope engine.Scope, id string) error {
	end, err := e.begin()
	if err != nil {
		return err
	}
	defer end()

	return e.v30Delete(ctx, scope, id)
}
