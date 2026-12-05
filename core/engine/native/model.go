package native

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/zwhu/memlane/core/engine"
)

var _ engine.ModelController = (*Engine)(nil)
var _ ModelStateStore = (*Engine)(nil)

func ComputeModelDigest(cfg map[string]any) (string, error) {
	raw, err := encodePythonCanonicalJSON(cfg)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// encodePythonCanonicalJSON mirrors Python's
// json.dumps(obj, sort_keys=True, ensure_ascii=False, separators=(',', ':'), allow_nan=False)
// for objects transmitted from Go over HTTP JSON.
func encodePythonCanonicalJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	if err := writePythonJSONValue(&buf, v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func writePythonJSONValue(buf *bytes.Buffer, v any) error {
	switch val := v.(type) {
	case nil:
		buf.WriteString("null")
		return nil
	case bool:
		if val {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
		return nil
	case string:
		writePythonJSONString(buf, val)
		return nil
	case int:
		buf.WriteString(strconv.Itoa(val))
		return nil
	case int64:
		buf.WriteString(strconv.FormatInt(val, 10))
		return nil
	case json.Number:
		if _, err := json.Marshal(val); err != nil {
			return err
		}
		if !strings.ContainsAny(string(val), ".eE") {
			buf.WriteString(string(val))
			return nil
		}
		n, err := val.Float64()
		if err != nil {
			return err
		}
		// The number already came from the JSON transport. Preserve the
		// distinction between a floating-point token and an integer token.
		text, err := pythonFloatRepresentation(n)
		if err != nil {
			return err
		}
		buf.WriteString(text)
		return nil
	case float64:
		s, err := formatPythonJSONFloat(val)
		if err != nil {
			return err
		}
		buf.WriteString(s)
		return nil
	case map[string]string:
		keys := make([]string, 0, len(val))
		for k := range val {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		buf.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			writePythonJSONString(buf, k)
			buf.WriteByte(':')
			writePythonJSONString(buf, val[k])
		}
		buf.WriteByte('}')
		return nil
	case map[string]any:
		keys := make([]string, 0, len(val))
		for k := range val {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		buf.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			writePythonJSONString(buf, k)
			buf.WriteByte(':')
			if err := writePythonJSONValue(buf, val[k]); err != nil {
				return err
			}
		}
		buf.WriteByte('}')
		return nil
	case []any:
		buf.WriteByte('[')
		for i, item := range val {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writePythonJSONValue(buf, item); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
		return nil
	default:
		var tmp bytes.Buffer
		enc := json.NewEncoder(&tmp)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(val); err != nil {
			return err
		}
		var normalized any
		dec := json.NewDecoder(bytes.NewReader(tmp.Bytes()))
		dec.UseNumber()
		if err := dec.Decode(&normalized); err != nil {
			return err
		}
		return writePythonJSONValue(buf, normalized)
	}
}

func writePythonJSONString(buf *bytes.Buffer, s string) {
	buf.WriteByte('"')
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			switch b {
			case '"':
				buf.WriteString(`\"`)
			case '\\':
				buf.WriteString(`\\`)
			case '\b':
				buf.WriteString(`\b`)
			case '\f':
				buf.WriteString(`\f`)
			case '\n':
				buf.WriteString(`\n`)
			case '\r':
				buf.WriteString(`\r`)
			case '\t':
				buf.WriteString(`\t`)
			default:
				if b < 0x20 {
					fmt.Fprintf(buf, `\u%04x`, b)
				} else {
					buf.WriteByte(b)
				}
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			buf.WriteString(`\ufffd`)
		} else {
			buf.WriteString(s[i : i+size])
		}
		i += size
	}
	buf.WriteByte('"')
}

func formatPythonJSONFloat(f float64) (string, error) {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return "", errors.New("non-finite float in generation config")
	}
	// Go's encoding/json sends integral floats in [1e-6, 1e21) (e.g. 0, 1, 2) without a
	// decimal point, which Python's json.loads parses as int and re-dumps without ".0".
	goWire, err := json.Marshal(f)
	if err != nil {
		return "", err
	}
	wireStr := string(goWire)
	if !strings.ContainsAny(wireStr, ".eE") {
		return wireStr, nil
	}
	// Otherwise Python parses it as float and json.dumps formats via Python repr(float):
	// scientific notation when abs < 1e-4 or abs >= 1e16, fixed decimal otherwise.
	return pythonFloatRepresentation(f)
}

func pythonFloatRepresentation(f float64) (string, error) {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return "", errors.New("non-finite float in generation config")
	}
	abs := math.Abs(f)
	if abs != 0 && (abs < 1e-4 || abs >= 1e16) {
		return strconv.FormatFloat(f, 'e', -1, 64), nil
	}
	out := strconv.FormatFloat(f, 'f', -1, 64)
	if !strings.ContainsRune(out, '.') {
		out += ".0"
	}
	return out, nil
}

type modelSnapshot struct {
	ModelRuntimeSnapshot
	config map[string]any
}

func (e *Engine) restoreModel(ctx context.Context) error {
	state, err := e.LoadRuntimeState(ctx)
	if err != nil {
		return err
	}
	if state.Mode == "ready" {
		e.model.ModelRuntimeSnapshot = state
	} else {
		e.model.Mode = state.Mode
		if state.OutputLanguage != "" {
			e.model.OutputLanguage = state.OutputLanguage
		}
	}
	return e.store.WithWriteTx(ctx, func(tx *sql.Tx) error {
		stamp := nowText()
		for _, query := range []string{
			"UPDATE model_handoffs SET status='failed',error_message='interrupted_by_restart',finished_at=? WHERE status='applying'",
			"UPDATE extract_attempts SET phase='failed',error_class='interrupted_by_restart',finished_at=? WHERE phase IN ('engine_waiting','engine_started')",
			"UPDATE raw_entries SET tool_graph_state='pending',tool_graph_doc_id='',tool_graph_op_id='',tool_graph_updated_at=? WHERE kind='trace' AND tool_graph_state='staged'",
		} {
			if _, err := tx.ExecContext(ctx, query, stamp); err != nil {
				return err
			}
		}
		return nil
	})
}

func (e *Engine) LoadRuntimeState(ctx context.Context) (ModelRuntimeSnapshot, error) {
	if e.unified {
		state := ModelRuntimeSnapshot{Mode: "ready"}
		err := e.store.Reader().QueryRowContext(ctx, `SELECT ref_id,json_extract(payload_json,'$.model_digest'),json_extract(payload_json,'$.config_digest'),json_extract(payload_json,'$.output_language'),updated_at FROM ops_records WHERE kind='model_handoff' AND scope_id='native' AND status='applied' AND json_extract(payload_json,'$.is_current')=1 ORDER BY updated_at DESC LIMIT 1`).Scan(&state.LastOpID, &state.ModelDigest, &state.ConfigDigest, &state.OutputLanguage, &state.UpdatedAt)
		if isMissing(err) {
			return ModelRuntimeSnapshot{Mode: "setup_ready"}, nil
		}
		return state, err
	}
	s := ModelRuntimeSnapshot{Mode: "ready"}
	err := e.store.Reader().QueryRowContext(ctx, "SELECT operation_id,model_digest,config_digest,output_language,finished_at FROM model_handoffs WHERE is_current=1").Scan(&s.LastOpID, &s.ModelDigest, &s.ConfigDigest, &s.OutputLanguage, &s.UpdatedAt)
	if isMissing(err) {
		return ModelRuntimeSnapshot{Mode: "setup_ready"}, nil
	}
	return s, err
}

func (e *Engine) GetHandoff(ctx context.Context, id string) (ModelHandoffRecord, bool, error) {
	if e.unified {
		var r ModelHandoffRecord
		r.OperationID = id
		err := e.store.Reader().QueryRowContext(ctx, `SELECT json_extract(payload_json,'$.config_digest'),json_extract(payload_json,'$.model_digest'),json_extract(payload_json,'$.output_language'),CASE status WHEN 'running' THEN 'applying' ELSE status END,coalesce(nullif(error_code,''),json_extract(payload_json,'$.error_message'),''),created_at,updated_at FROM ops_records WHERE kind='model_handoff' AND scope_id='native' AND ref_id=?`, id).Scan(&r.ConfigDigest, &r.ModelDigest, &r.OutputLanguage, &r.Status, &r.ErrorMessage, &r.StartedAt, &r.FinishedAt)
		if isMissing(err) {
			return r, false, nil
		}
		return r, err == nil, err
	}
	var r ModelHandoffRecord
	err := e.store.Reader().QueryRowContext(ctx, "SELECT operation_id,config_digest,model_digest,output_language,status,error_message,started_at,finished_at FROM model_handoffs WHERE operation_id=?", id).Scan(&r.OperationID, &r.ConfigDigest, &r.ModelDigest, &r.OutputLanguage, &r.Status, &r.ErrorMessage, &r.StartedAt, &r.FinishedAt)
	if isMissing(err) {
		return r, false, nil
	}
	return r, err == nil, err
}

func (e *Engine) BeginHandoff(ctx context.Context, r ModelHandoffRecord) error {
	if e.unified {
		return e.store.WithWriteTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO ops_records(id,kind,scope_id,ref_id,status,payload_json,created_at,updated_at) VALUES(?,'model_handoff','native',?,'running',json_object('config_digest',?,'model_digest',?,'output_language',?,'is_current',0),?,?) ON CONFLICT(id) DO UPDATE SET status='running',error_code='',payload_json=excluded.payload_json,updated_at=excluded.updated_at`,
				"native-handoff:"+r.OperationID, r.OperationID, r.ConfigDigest, r.ModelDigest, r.OutputLanguage, r.StartedAt, r.StartedAt)
			return err
		})
	}
	_, err := e.store.Writer().ExecContext(ctx, `INSERT INTO model_handoffs(operation_id,config_digest,model_digest,output_language,status,started_at,is_current) VALUES(?,?,?,?,'applying',?,0)
 ON CONFLICT(operation_id) DO UPDATE SET config_digest=excluded.config_digest,model_digest=excluded.model_digest,output_language=excluded.output_language,status='applying',started_at=excluded.started_at,finished_at='',error_message='',is_current=0`, r.OperationID, r.ConfigDigest, r.ModelDigest, r.OutputLanguage, r.StartedAt)
	return err
}

func (e *Engine) FinishHandoffAndApply(ctx context.Context, r ModelHandoffRecord, s ModelRuntimeSnapshot) error {
	if e.unified {
		return e.store.WithWriteTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `UPDATE ops_records SET payload_json=json_set(payload_json,'$.is_current',0) WHERE kind='model_handoff' AND scope_id='native' AND json_extract(payload_json,'$.is_current')=1`); err != nil {
				return err
			}
			res, err := tx.ExecContext(ctx, `UPDATE ops_records SET status='applied',payload_json=json_set(payload_json,'$.is_current',1),updated_at=? WHERE kind='model_handoff' AND scope_id='native' AND ref_id=? AND status='running'`, s.UpdatedAt, r.OperationID)
			return requireToolGraphRows(res, err, 1)
		})
	}
	return e.store.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "UPDATE model_handoffs SET is_current=0 WHERE is_current=1"); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE model_handoffs SET status='applied',is_current=1,model_digest=?,config_digest=?,output_language=?,finished_at=? WHERE operation_id=?`,
			s.ModelDigest, s.ConfigDigest, s.OutputLanguage, s.UpdatedAt, r.OperationID)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err == nil && n == 0 {
			return engine.ErrNotFound
		}
		return err
	})
}

func handoffBusy() error {
	return &engine.EngineError{StatusCode: 409, Code: "generation_handoff_busy", Message: "generation_handoff_busy", Err: engine.ErrConflict}
}

// waitForExtracts waits with modelMu held and wakes on both task completion and cancellation.
func (e *Engine) waitForExtracts(ctx context.Context) error {
	stop := context.AfterFunc(ctx, func() { e.modelMu.Lock(); e.drainCond.Broadcast(); e.modelMu.Unlock() })
	defer stop()
	for len(e.activeTasks) > 0 && ctx.Err() == nil {
		e.drainCond.Wait()
	}
	return ctx.Err()
}

func (e *Engine) ApplyModel(ctx context.Context, req engine.ApplyModelRequest) (out engine.ApplyModelResult, err error) {
	if req.OperationID == "" || len(req.GenerationConfig) == 0 {
		return out, engine.ErrInvalidArgument
	}
	raw, err := json.Marshal(req.GenerationConfig)
	if err != nil {
		return out, err
	}
	var config map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err = decoder.Decode(&config); err != nil {
		return out, err
	}
	digest, err := ComputeModelDigest(config)
	if err != nil {
		return out, err
	}
	configDigest, err := ComputeModelDigest(map[string]any{"generation_config": config, "output_language": req.OutputLanguage})
	if err != nil {
		return out, err
	}

	end, err := e.begin()
	if err != nil {
		return out, err
	}
	defer end()
	e.modelMu.Lock()
	defer e.modelMu.Unlock()
	if e.modelClosing {
		return out, ErrEngineClosed
	}
	r, found, err := e.GetHandoff(ctx, req.OperationID)
	if err != nil {
		return out, err
	}
	if found && r.ConfigDigest != configDigest {
		return out, engine.ErrConflict
	}
	if e.draining {
		return out, handoffBusy()
	}
	out = engine.ApplyModelResult{OK: true, Applied: true, ModelDigest: digest, OperationID: req.OperationID}
	switch r.Status {
	case HandoffApplied:
		// The locked schema stores receipts, not connection credentials. A replay of
		// the active operation can restore its connection configuration after Open.
		if e.model.config == nil && (e.model.LastOpID == req.OperationID ||
			(e.model.ModelDigest == digest && e.model.ConfigDigest == configDigest)) {
			e.model.config = config
		}
		if e.model.Mode == "ready" && len(e.model.config) > 0 {
			e.wakeConflictRecovery()
		}
		return out, nil
	case HandoffApplying:
		return engine.ApplyModelResult{}, handoffBusy()
	case HandoffRejectedConflict:
		return engine.ApplyModelResult{}, engine.ErrConflict
	}

	e.draining = true
	defer func() { e.draining = false; e.drainCond.Broadcast() }()
	r = ModelHandoffRecord{OperationID: req.OperationID, ConfigDigest: configDigest, ModelDigest: digest, OutputLanguage: req.OutputLanguage, StartedAt: nowText()}
	if err = e.BeginHandoff(ctx, r); err != nil {
		return engine.ApplyModelResult{}, err
	}
	failureClass := ""
	defer func() {
		if err == nil {
			return
		}
		persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if failureClass == "" {
			failureClass = handoffErrorClass(err)
		}
		if e.unified {
			failure := e.store.WithWriteTx(persist, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(persist, `UPDATE ops_records SET status='failed',error_code=?,updated_at=? WHERE kind='model_handoff' AND scope_id='native' AND ref_id=? AND status='running'`, failureClass, nowText(), r.OperationID)
				return err
			})
			err = errors.Join(err, failure)
			return
		}
		_, failure := e.store.Writer().ExecContext(persist, "UPDATE model_handoffs SET status='failed',error_message=?,finished_at=? WHERE operation_id=? AND status='applying'", failureClass, nowText(), r.OperationID)
		err = errors.Join(err, failure)
	}()

	drain, cancel := context.WithTimeout(ctx, e.drainTimeout)
	waitErr := e.waitForExtracts(drain)
	cancel()
	if waitErr != nil && len(e.activeTasks) > 0 {
		e.cancelActiveExtracts()
		grace, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		_ = e.waitForExtracts(grace)
		stop()
		if len(e.activeTasks) > 0 {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return engine.ApplyModelResult{}, ctxErr
			}
			failureClass = "drain_timeout"
			return engine.ApplyModelResult{}, handoffBusy()
		}
	}
	if err = ctx.Err(); err != nil {
		return engine.ApplyModelResult{}, err
	}
	if e.modelClosing {
		return engine.ApplyModelResult{}, ErrEngineClosed
	}
	state := ModelRuntimeSnapshot{Mode: "ready", ModelDigest: digest, ConfigDigest: configDigest, OutputLanguage: req.OutputLanguage, LastOpID: req.OperationID, UpdatedAt: nowText()}
	if err = e.FinishHandoffAndApply(ctx, r, state); err != nil {
		return engine.ApplyModelResult{}, err
	}
	e.model = modelSnapshot{ModelRuntimeSnapshot: state, config: config}
	e.wakeConflictRecovery()
	return out, nil
}

func handoffErrorClass(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, context.DeadlineExceeded):
		return "drain_timeout"
	case errors.Is(err, ErrEngineClosed):
		return "engine_closed"
	default:
		return "model_apply_failed"
	}
}

func (e *Engine) cancelActiveExtracts() {
	for task := range e.activeTasks {
		task.cancel()
	}
}

func (e *Engine) ModelStatus(ctx context.Context) (engine.ModelStatusResult, error) {
	if err := ctx.Err(); err != nil {
		return engine.ModelStatusResult{}, err
	}
	e.modelMu.Lock()
	defer e.modelMu.Unlock()
	if e.modelClosing {
		return engine.ModelStatusResult{}, ErrEngineClosed
	}
	return engine.ModelStatusResult{OK: true, Mode: e.model.Mode, ModelDigest: e.model.ModelDigest, OutputLanguage: e.model.OutputLanguage, ActiveTasks: len(e.activeTasks)}, nil
}
