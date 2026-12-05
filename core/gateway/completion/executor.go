package completion

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"reflect"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zwhu/memlane/kit/agents"
	"github.com/zwhu/memlane/kit/agents/bridge"
)

const (
	DefaultBridgeMaxConcurrency = 4
	MaxBridgeConcurrencyLimit   = 32
)

type ActiveProfile struct {
	SelectionDigest                                                                                             string
	Mode, BridgeKind, BridgeProvider, Model, RouteModel, Executable, LauncherDir, AuthHome, ExpectedFingerprint string
	MaxConcurrency                                                                                              int
	FollowAgentDefaults                                                                                         bool
	Defaults                                                                                                    *agents.ModelDefaults
	ExtensionBytes                                                                                              []byte
}

type ActiveProfileGate interface {
	ResolveActive(ctx context.Context) (*ActiveProfile, error)
}

type StaticProfileGate struct{ Profile *ActiveProfile }

func (g StaticProfileGate) ResolveActive(ctx context.Context) (*ActiveProfile, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	profile, _, err := checkProfile(g.Profile)
	return profile, err
}

type ExecutorConfig struct {
	MaxConcurrency           int
	MaxInflight              int
	MaxBodyBytes             int64
	IdleTimeout, TurnTimeout time.Duration
	Gate                     ActiveProfileGate
	Executor                 func(context.Context, bridge.ExecOptions, *bridge.ParsedRequest) (string, error)
	BridgeOptionsCustomizer  func(*bridge.ExecOptions)
	OnTrace                  func(bridge.TraceEvent)
}

type ExecuteRequest struct {
	// RawBody, when supplied, is parsed and validated against the active route.
	RawBody []byte
	// Parsed accepts a trusted pre-parsed request when RawBody is nil.
	Parsed *bridge.ParsedRequest
}

type ExecuteResult struct {
	RequestID string
	Model     string
	Content   string
	WaitDur   time.Duration
	ExecDur   time.Duration
	TotalDur  time.Duration
}

type Executor struct {
	cfg            ExecutorConfig
	slotMu         sync.Mutex
	slotCond       *sync.Cond
	executing      int
	effectiveLimit int
	appliedSeq     uint64
	resolveSeq     atomic.Uint64
	admitted       atomic.Int32
}

func DefaultMemlaneBridgeOptions(opts *bridge.ExecOptions) {
	opts.ClientName = "memlane_completion"
	opts.PermissionProfile = "memlane_completion"
	opts.AgentName = "memlane-processing"
	opts.ProcessingEnvKey = "MEMLANE_PROCESSING_SESSION"
	opts.SchemaEventPrefix = "memlane_schema"
	opts.SchemaName = "memlane_organization"
}

func NewExecutor(cfg ExecutorConfig) (*Executor, error) {
	if cfg.MaxConcurrency == 0 {
		cfg.MaxConcurrency = DefaultBridgeMaxConcurrency
	}
	if cfg.MaxInflight == 0 {
		cfg.MaxInflight = MaxBridgeConcurrencyLimit
	}
	if cfg.MaxConcurrency < 1 || cfg.MaxConcurrency > cfg.MaxInflight || cfg.MaxInflight > MaxBridgeConcurrencyLimit {
		return nil, errors.New("completion concurrency or inflight limit invalid")
	}
	if cfg.MaxBodyBytes == 0 {
		cfg.MaxBodyBytes = bridge.MaxBodyBytes
	}
	if cfg.IdleTimeout == 0 {
		cfg.IdleTimeout = bridge.DefaultIdleTimeout
	}
	if cfg.MaxBodyBytes < 0 || cfg.IdleTimeout < 0 {
		return nil, errors.New("completion body or idle limit invalid")
	}
	if cfg.Executor == nil {
		cfg.Executor = bridge.Execute
	}
	if cfg.TurnTimeout == 0 {
		cfg.TurnTimeout = bridge.DefaultTurnTimeout
	}
	if cfg.TurnTimeout < 0 || cfg.TurnTimeout > bridge.MaxTurnTimeout {
		return nil, gatewayError("bridge_turn_timeout_invalid", 400)
	}
	e := &Executor{cfg: cfg, effectiveLimit: cfg.MaxConcurrency}
	e.slotCond = sync.NewCond(&e.slotMu)
	return e, nil
}

func (e *Executor) effectiveLimitFor(active *ActiveProfile) int {
	limit := e.cfg.MaxConcurrency
	if active != nil && active.MaxConcurrency > 0 {
		limit = active.MaxConcurrency
	}
	if limit < 1 {
		limit = 1
	}
	if limit > e.cfg.MaxInflight {
		limit = e.cfg.MaxInflight
	}
	return limit
}

func (e *Executor) applyEffectiveLimit(limit int, seq uint64) bool {
	e.slotMu.Lock()
	defer e.slotMu.Unlock()
	if seq < e.appliedSeq {
		return false
	}
	e.appliedSeq = seq
	if limit > e.effectiveLimit {
		e.effectiveLimit = limit
		e.slotCond.Broadcast()
	} else {
		e.effectiveLimit = limit
	}
	return true
}

func (e *Executor) currentLimit() int {
	e.slotMu.Lock()
	defer e.slotMu.Unlock()
	return e.effectiveLimit
}

func (e *Executor) slotExceeded(limit int) bool {
	e.slotMu.Lock()
	defer e.slotMu.Unlock()
	return e.executing > limit
}

func (e *Executor) resolveAndSyncLimit(ctx context.Context) (*ActiveProfile, string, int, error) {
	for attempt := range 2 {
		seq := e.resolveSeq.Add(1)
		active, stamp, err := e.resolve(ctx)
		if err != nil {
			return nil, "", 0, err
		}
		limit := e.effectiveLimitFor(active)
		if e.applyEffectiveLimit(limit, seq) || attempt == 1 {
			return active, stamp, limit, nil
		}
		if e.currentLimit() == limit {
			return active, stamp, limit, nil
		}
	}
	return nil, "", 0, gatewayError("bridge_profile_mismatch", 409)
}

func (e *Executor) acquireSlot(ctx context.Context) bool {
	stop := context.AfterFunc(ctx, func() {
		e.slotMu.Lock()
		e.slotCond.Broadcast()
		e.slotMu.Unlock()
	})
	defer stop()
	e.slotMu.Lock()
	defer e.slotMu.Unlock()
	for e.executing >= e.effectiveLimit && ctx.Err() == nil {
		e.slotCond.Wait()
	}
	if ctx.Err() != nil {
		return false
	}
	e.executing++
	return true
}

func (e *Executor) releaseSlot() {
	e.slotMu.Lock()
	e.executing--
	e.slotCond.Signal()
	e.slotMu.Unlock()
}

func gatewayError(code string, status int) *bridge.BridgeError {
	return bridge.NewBridgeError(code, status, bridge.DispatchPhasePreDispatch, nil)
}

func admissionCancelled(ctx context.Context) *bridge.BridgeError {
	return bridge.NewBridgeError("bridge_busy", 429, bridge.DispatchPhasePreDispatch, ctx.Err())
}

func checkProfile(input *ActiveProfile) (*ActiveProfile, string, error) {
	if input == nil || input.Mode != "agent_bridge" {
		return nil, "", gatewayError("bridge_inactive", 503)
	}
	active := *input
	active.ExtensionBytes = bytes.Clone(input.ExtensionBytes)
	if active.BridgeKind == "pi" && active.ExtensionBytes == nil {
		active.ExtensionBytes = bridge.PiExtensionSource()
	}
	if !active.FollowAgentDefaults && active.Model == "" {
		return nil, "", gatewayError("bridge_profile_mismatch", 409)
	}
	opts := agents.ModelDefaultsOptions{}
	runtime, err := agents.CheckBridgeRuntime(active.BridgeKind, active.Executable, active.AuthHome, opts)
	if err != nil {
		return nil, "", gatewayError("bridge_profile_mismatch", 409)
	}
	fingerprint, err := agents.BridgeRuntimeFingerprint(active.BridgeKind, active.Executable, active.AuthHome, active.ExtensionBytes, opts)
	if err != nil || active.ExpectedFingerprint != "" && fingerprint != active.ExpectedFingerprint {
		return nil, "", gatewayError("generation_bridge_changed_revalidate", 409)
	}
	var defaults agents.ModelDefaults
	if active.Defaults == nil {
		defaults, err = agents.ReadModelDefaults(active.BridgeKind, runtime.Home, opts)
		if err != nil {
			return nil, "", gatewayError("bridge_profile_mismatch", 409)
		}
	} else {
		defaults = *active.Defaults
	}
	if defaults.Model == "" {
		return nil, "", gatewayError("bridge_profile_mismatch", 409)
	}
	if active.FollowAgentDefaults {
		active.Model = defaults.Model
	} else if defaults.Model != active.Model {
		return nil, "", gatewayError("bridge_profile_mismatch", 409)
	}
	provider := map[string]string{"codex": "openai", "traex": "trae", "antigravity": "google"}[active.BridgeKind]
	if active.BridgeKind == "pi" {
		provider = defaults.Provider
		if provider != "deepseek" && provider != "ollama" {
			return nil, "", gatewayError("bridge_profile_mismatch", 409)
		}
	}
	if defaults.Provider != "" && defaults.Provider != provider {
		return nil, "", gatewayError("bridge_profile_mismatch", 409)
	}
	if !active.FollowAgentDefaults && active.BridgeProvider != "" && active.BridgeProvider != provider {
		return nil, "", gatewayError("bridge_profile_mismatch", 409)
	}
	if active.LauncherDir == "" {
		active.LauncherDir = runtime.LauncherDir
	}
	active.Executable, active.AuthHome, active.BridgeProvider = runtime.Executable, runtime.Home, provider
	active.Defaults = &defaults
	return &active, fingerprint, nil
}

func (e *Executor) resolve(ctx context.Context) (active *ActiveProfile, stamp string, err error) {
	defer func() {
		if ctx.Err() != nil {
			active, stamp, err = nil, "", admissionCancelled(ctx)
		}
	}()
	if ctx.Err() != nil {
		return nil, "", admissionCancelled(ctx)
	}
	switch gate := e.cfg.Gate.(type) {
	case StaticProfileGate:
		return checkProfile(gate.Profile)
	case *StaticProfileGate:
		if gate != nil {
			return checkProfile(gate.Profile)
		}
	}
	if e.cfg.Gate == nil {
		return nil, "", gatewayError("bridge_inactive", 503)
	}
	gate := reflect.ValueOf(e.cfg.Gate)
	switch gate.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Func, reflect.Map, reflect.Slice, reflect.Chan:
		if gate.IsNil() {
			return nil, "", gatewayError("bridge_inactive", 503)
		}
	}
	profile, err := e.cfg.Gate.ResolveActive(ctx)
	if err != nil {
		var safe *bridge.BridgeError
		if errors.As(err, &safe) && safe != nil {
			switch safe.Code {
			case "generation_bridge_changed_revalidate", "bridge_profile_mismatch":
				return nil, "", gatewayError(safe.Code, 409)
			case "bridge_inactive":
				return nil, "", gatewayError("bridge_inactive", 503)
			}
		}
		return nil, "", gatewayError("bridge_profile_mismatch", 409)
	}
	return checkProfile(profile)
}

func (e *Executor) Health(ctx context.Context) (map[string]any, error) {
	active, _, limit, err := e.resolveAndSyncLimit(ctx)
	if err != nil {
		return nil, err
	}
	return map[string]any{"status": "ready", "model": active.Model, "agent_default": active.Defaults,
		"provider": active.BridgeKind, "active_or_waiting": e.admitted.Load(), "max_concurrency": limit, "max_inflight": e.cfg.MaxInflight}, nil
}

func (e *Executor) admit() bool {
	for {
		existing := e.admitted.Load()
		if existing >= int32(e.cfg.MaxInflight) {
			return false
		}
		if e.admitted.CompareAndSwap(existing, existing+1) {
			return true
		}
	}
}

func (e *Executor) Execute(ctx context.Context, req ExecuteRequest) (ExecuteResult, error) {
	return e.execute(ctx, req, nil)
}

// readBody lets HTTP retain admission and profile checks before consuming the body.
func (e *Executor) execute(ctx context.Context, input ExecuteRequest, readBody func() ([]byte, error)) (ExecuteResult, error) {
	if !e.admit() {
		return ExecuteResult{}, gatewayError("bridge_busy", 429)
	}
	defer e.admitted.Add(-1)
	active, stamp, _, err := e.resolveAndSyncLimit(ctx)
	if err != nil {
		return ExecuteResult{}, err
	}
	if readBody != nil {
		input.RawBody, err = readBody()
		if ctx.Err() != nil {
			return ExecuteResult{}, admissionCancelled(ctx)
		}
		if err != nil {
			return ExecuteResult{}, err
		}
	}
	req, err := e.parseRequest(active, input)
	if ctx.Err() != nil {
		return ExecuteResult{}, admissionCancelled(ctx)
	}
	if err != nil {
		return ExecuteResult{}, err
	}
	admittedAt := time.Now()
	var queued *ActiveProfile
	var queuedStamp string
	var waitDur time.Duration
	var queuedLimit int
	for {
		if !e.acquireSlot(ctx) {
			curLimit := e.currentLimit()
			log.Printf("completion bridge status=429 code=bridge_busy bridge=%s model=%s wait_ms=%d exec_ms=0 total_ms=%d inflight=%d/%d",
				active.BridgeKind, active.Model, time.Since(admittedAt).Milliseconds(), time.Since(admittedAt).Milliseconds(), e.admitted.Load(), curLimit)
			return ExecuteResult{}, admissionCancelled(ctx)
		}
		waitDur = time.Since(admittedAt)
		if ctx.Err() != nil {
			e.releaseSlot()
			curLimit := e.currentLimit()
			log.Printf("completion bridge status=429 code=bridge_busy bridge=%s model=%s wait_ms=%d exec_ms=0 total_ms=%d inflight=%d/%d",
				active.BridgeKind, active.Model, waitDur.Milliseconds(), time.Since(admittedAt).Milliseconds(), e.admitted.Load(), curLimit)
			return ExecuteResult{}, admissionCancelled(ctx)
		}
		queued, queuedStamp, queuedLimit, err = e.resolveAndSyncLimit(ctx)
		if err != nil {
			e.releaseSlot()
			return ExecuteResult{}, err
		}
		if e.slotExceeded(queuedLimit) {
			e.releaseSlot()
			continue
		}
		break
	}
	defer e.releaseSlot()
	if active.FollowAgentDefaults != queued.FollowAgentDefaults || active.SelectionDigest != queued.SelectionDigest ||
		active.BridgeKind != queued.BridgeKind || active.AuthHome != queued.AuthHome ||
		active.Executable != queued.Executable || active.ExpectedFingerprint != queued.ExpectedFingerprint {
		return ExecuteResult{}, gatewayError("bridge_profile_mismatch", 409)
	}
	if active.FollowAgentDefaults {
		// Freeze the live Agent model snapshot upon entering the execution slot.
		active = queued
	} else {
		if active.BridgeProvider != queued.BridgeProvider || active.Model != queued.Model {
			return ExecuteResult{}, gatewayError("bridge_profile_mismatch", 409)
		}
		if stamp != queuedStamp {
			return ExecuteResult{}, gatewayError("generation_bridge_changed_revalidate", 409)
		}
	}
	return e.run(ctx, active, req, len(input.RawBody), admittedAt, waitDur, queuedLimit, &e.admitted)
}

func (e *Executor) ExecuteWithProfile(ctx context.Context, candidate *ActiveProfile, req ExecuteRequest) (ExecuteResult, error) {
	if ctx.Err() != nil {
		return ExecuteResult{}, admissionCancelled(ctx)
	}
	active, _, err := checkProfile(candidate)
	if ctx.Err() != nil {
		return ExecuteResult{}, admissionCancelled(ctx)
	}
	if err != nil {
		return ExecuteResult{}, err
	}
	parsed, err := e.parseRequest(active, req)
	if ctx.Err() != nil {
		return ExecuteResult{}, admissionCancelled(ctx)
	}
	if err != nil {
		return ExecuteResult{}, err
	}
	return e.run(ctx, active, parsed, len(req.RawBody), time.Now(), 0, 1, nil)
}

func (e *Executor) parseRequest(active *ActiveProfile, req ExecuteRequest) (*bridge.ParsedRequest, error) {
	if req.RawBody == nil && req.Parsed != nil {
		return req.Parsed, nil
	}
	// A supplied wire payload is authoritative for model and schema validation.
	raw := req.RawBody
	expectedModel := active.Model
	if active.FollowAgentDefaults && active.RouteModel != "" && active.RouteModel != active.Model {
		var envelope struct {
			Model string `json:"model"`
		}
		if json.Unmarshal(raw, &envelope) == nil && envelope.Model == active.RouteModel {
			expectedModel = active.RouteModel
		}
	}
	return bridge.ParseChatRequest(raw, expectedModel, e.cfg.MaxBodyBytes)
}

func (e *Executor) run(ctx context.Context, active *ActiveProfile, req *bridge.ParsedRequest, bodyBytes int, admittedAt time.Time, waitDur time.Duration, limit int, admitted *atomic.Int32) (ExecuteResult, error) {
	if ctx.Err() != nil {
		return ExecuteResult{}, admissionCancelled(ctx)
	}
	id := randomID()
	opts := bridge.ExecOptions{RequestID: id, BridgeKind: active.BridgeKind, Executable: active.Executable, LauncherDir: active.LauncherDir, AuthHome: active.AuthHome,
		Model: active.Model, BridgeProvider: active.BridgeProvider, Defaults: active.Defaults, IdleTimeout: e.cfg.IdleTimeout, TurnTimeout: e.cfg.TurnTimeout, OnTrace: e.cfg.OnTrace}
	DefaultMemlaneBridgeOptions(&opts)
	if e.cfg.BridgeOptionsCustomizer != nil {
		e.cfg.BridgeOptionsCustomizer(&opts)
	}
	if ctx.Err() != nil {
		return ExecuteResult{}, admissionCancelled(ctx)
	}
	if opts.IdleTimeout == 0 {
		opts.IdleTimeout = bridge.DefaultIdleTimeout
	}
	if opts.IdleTimeout < 0 {
		return ExecuteResult{}, gatewayError("bridge_idle_timeout_invalid", 400)
	}
	if opts.TurnTimeout == 0 {
		opts.TurnTimeout = bridge.DefaultTurnTimeout
	}
	if opts.TurnTimeout < 0 || opts.TurnTimeout > bridge.MaxTurnTimeout {
		return ExecuteResult{}, gatewayError("bridge_turn_timeout_invalid", 400)
	}
	reqClock := bridge.NewExecutionClock(opts.IdleTimeout, opts.TurnTimeout)
	opts.OnTrace = e.cfg.OnTrace
	if opts.OnTrace == nil {
		trace := requestTrace{id: id}
		opts.OnTrace = trace.log
		defer trace.summary()
	}
	execStart := time.Now()
	content, err := e.cfg.Executor(bridge.WithExecutionClock(ctx, reqClock), opts, req)
	execDur := time.Since(execStart)
	totalDur := time.Since(admittedAt)
	status, code := 200, "ok"
	if err != nil {
		status, code = failureStatusAndCode(err)
	}
	inflight := int32(1)
	if admitted != nil {
		inflight = admitted.Load()
	}
	log.Printf("completion bridge request_id=%s bridge=%s model=%s status=%d code=%s wait_ms=%d exec_ms=%d total_ms=%d inflight=%d/%d request_bytes=%d",
		id, active.BridgeKind, active.Model, status, code, waitDur.Milliseconds(), execDur.Milliseconds(), totalDur.Milliseconds(), inflight, limit, bodyBytes)
	return ExecuteResult{RequestID: id, Model: active.Model, Content: content, WaitDur: waitDur, ExecDur: execDur, TotalDur: totalDur}, err
}

func randomID() string {
	var data [16]byte
	if _, err := rand.Read(data[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(data[:])
}

func failureStatusAndCode(err error) (int, string) {
	var be *bridge.BridgeError
	var ae *agents.AgentError
	if errors.As(err, &be) && be != nil && safeCode(be.Code) && validErrorStatus(be.Status) {
		return be.Status, be.Code
	}
	if errors.As(err, &ae) && ae != nil && safeCode(ae.Code) && validErrorStatus(ae.Status) {
		return ae.Status, ae.Code
	}
	return 502, "bridge_execution_failed"
}
