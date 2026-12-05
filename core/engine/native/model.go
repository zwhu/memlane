package native

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/engine/native/internal/sqliteutil"
)

var _ engine.ModelController = (*Engine)(nil)

func ComputeModelDigest(cfg map[string]any) (string, error) {
	raw, err := modelJSON(cfg)
	if err != nil {
		return "", err
	}
	return contentHash(string(raw)), nil
}

func modelJSON(config map[string]any) ([]byte, error) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	err := encoder.Encode(config)
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), err
}

type modelSnapshot struct {
	ModelRuntimeSnapshot
	config map[string]any
}

const handoffScope = `kind='model_handoff' AND scope_id='native'`

func (e *Engine) LoadRuntimeState(ctx context.Context) (ModelRuntimeSnapshot, error) {
	state := ModelRuntimeSnapshot{Mode: "ready"}
	err := e.store.Reader().QueryRowContext(ctx, `SELECT ref_id,json_extract(payload_json,'$.model_digest'),json_extract(payload_json,'$.config_digest'),json_extract(payload_json,'$.output_language'),updated_at FROM ops_records WHERE `+handoffScope+` AND status='applied' AND json_extract(payload_json,'$.is_current')=1 ORDER BY updated_at DESC LIMIT 1`).Scan(&state.LastOpID, &state.ModelDigest, &state.ConfigDigest, &state.OutputLanguage, &state.UpdatedAt)
	if isMissing(err) {
		return ModelRuntimeSnapshot{Mode: "setup_ready"}, nil
	}
	return state, err
}

func (e *Engine) GetHandoff(ctx context.Context, id string) (ModelHandoffRecord, bool, error) {
	r := ModelHandoffRecord{OperationID: id}
	err := e.store.Reader().QueryRowContext(ctx, `SELECT json_extract(payload_json,'$.config_digest'),json_extract(payload_json,'$.model_digest'),json_extract(payload_json,'$.output_language'),CASE status WHEN 'running' THEN 'applying' ELSE status END,coalesce(nullif(error_code,''),json_extract(payload_json,'$.error_message'),''),created_at,updated_at FROM ops_records WHERE `+handoffScope+` AND ref_id=?`, id).Scan(&r.ConfigDigest, &r.ModelDigest, &r.OutputLanguage, &r.Status, &r.ErrorMessage, &r.StartedAt, &r.FinishedAt)
	if isMissing(err) {
		return r, false, nil
	}
	return r, err == nil, err
}

func (e *Engine) BeginHandoff(ctx context.Context, r ModelHandoffRecord) error {
	return e.store.WriteTx(ctx, func(tx *sql.Tx) error {
		return sqliteutil.Exec(ctx, tx, `INSERT INTO ops_records(id,kind,scope_id,ref_id,status,payload_json,created_at,updated_at) VALUES(?,'model_handoff','native',?,'running',json_object('config_digest',?,'model_digest',?,'output_language',?,'is_current',0),?,?) ON CONFLICT(id) DO UPDATE SET status='running',error_code='',payload_json=excluded.payload_json,updated_at=excluded.updated_at`,
			"native-handoff:"+r.OperationID, r.OperationID, r.ConfigDigest, r.ModelDigest, r.OutputLanguage, r.StartedAt, r.StartedAt)
	})
}

func (e *Engine) FinishHandoffAndApply(ctx context.Context, r ModelHandoffRecord, s ModelRuntimeSnapshot) error {
	return e.store.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := sqliteutil.Exec(ctx, tx, `UPDATE ops_records SET payload_json=json_set(payload_json,'$.is_current',0) WHERE `+handoffScope+` AND json_extract(payload_json,'$.is_current')=1`); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE ops_records SET status='applied',payload_json=json_set(payload_json,'$.is_current',1),updated_at=? WHERE `+handoffScope+` AND ref_id=? AND status='running'`, s.UpdatedAt, r.OperationID)
		return requireAffectedRows(res, err, 1, toolGraphScopeChanged())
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
	input, err := json.Marshal(req.GenerationConfig)
	if err != nil {
		return out, err
	}
	var config map[string]any
	if err := decodeNumberedJSON(string(input), &config); err != nil {
		return out, err
	}
	switch field(config, "mode") {
	case "", "provider", "local", "ollama", "agent_bridge":
	default:
		return out, engine.ErrInvalidArgument
	}
	raw, err := modelJSON(config)
	if err != nil {
		return out, err
	}
	digest := contentHash(string(raw))
	receiptJSON, err := modelJSON(map[string]any{"generation_config": json.RawMessage(raw), "output_language": req.OutputLanguage})
	if err != nil {
		return out, err
	}
	configDigest := contentHash(string(receiptJSON))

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
		failureClass = cmp.Or(failureClass, handoffErrorClass(err))

		failure := e.store.WriteTx(persist, func(tx *sql.Tx) error {
			return sqliteutil.Exec(persist, tx, `UPDATE ops_records SET status='failed',error_code=?,updated_at=? WHERE `+handoffScope+` AND ref_id=? AND status='running'`, failureClass, nowText(), r.OperationID)
		})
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
