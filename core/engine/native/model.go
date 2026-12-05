package native

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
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

func (e *Engine) saveRuntimeState(ctx context.Context, s ModelRuntimeSnapshot) error {
	return e.store.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := sqliteutil.Exec(ctx, tx, `UPDATE ops_records SET payload_json=json_set(payload_json,'$.is_current',0) WHERE `+handoffScope+` AND json_extract(payload_json,'$.is_current')=1`); err != nil {
			return err
		}
		return sqliteutil.Exec(ctx, tx, `INSERT INTO ops_records(id,kind,scope_id,ref_id,status,payload_json,created_at,updated_at) VALUES(?,'model_handoff','native',?,'applied',json_object('config_digest',?,'model_digest',?,'output_language',?,'is_current',1),?,?) ON CONFLICT(id) DO UPDATE SET status='applied',error_code='',payload_json=excluded.payload_json,updated_at=excluded.updated_at`,
			"native-handoff:"+s.LastOpID, s.LastOpID, s.ConfigDigest, s.ModelDigest, s.OutputLanguage, s.UpdatedAt, s.UpdatedAt)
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
	if e.draining {
		return out, handoffBusy()
	}
	out = engine.ApplyModelResult{OK: true, Applied: true, ModelDigest: digest, OperationID: req.OperationID}

	e.draining = true
	defer func() { e.draining = false; e.drainCond.Broadcast() }()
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
	if err = e.saveRuntimeState(ctx, state); err != nil {
		return engine.ApplyModelResult{}, err
	}
	e.model = modelSnapshot{ModelRuntimeSnapshot: state, config: config}
	return out, nil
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
