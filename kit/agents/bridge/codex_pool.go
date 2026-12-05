package bridge

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const defaultCodexSweepInterval = 30 * time.Second

type codexPoolConfig struct {
	maxUsesPerWorker int
	idleTimeout      time.Duration
	maxIdlePerKey    int
	sweepInterval    time.Duration
	elapsed          func() time.Duration
}

func defaultCodexPoolConfig() codexPoolConfig {
	return codexPoolConfig{
		maxUsesPerWorker: 64, idleTimeout: 150 * time.Second, maxIdlePerKey: 6,
		sweepInterval: defaultCodexSweepInterval, elapsed: elapsedNow,
	}
}

type codexPoolScope struct {
	bridgeKind    string
	authHome      string
	workspaceRoot string
}

type codexPoolKey struct {
	identity                                                                                         featureKey
	authHome, provider, model, reasoningEffort, serviceTier, permissionProfile, clientName, features string
	authSHA256, envSHA256                                                                            [32]byte
}

func buildCodexPoolKey(opts ExecOptions, fk featureKey, authSHA256 [32]byte, provider string, features []string, envSHA256 [32]byte) codexPoolKey {
	return codexPoolKey{
		identity: fk, authHome: opts.AuthHome, provider: provider, model: opts.Model,
		reasoningEffort: opts.Defaults.ReasoningEffort, serviceTier: opts.Defaults.ServiceTier,
		permissionProfile: opts.PermissionProfile, clientName: opts.ClientName, features: strings.Join(features, ","),
		authSHA256: authSHA256, envSHA256: envSHA256,
	}
}

func codexAuthPath(opts ExecOptions) string {
	if opts.BridgeKind == "traex" {
		return filepath.Join(opts.AuthHome, "cli", "auth.json")
	}
	return filepath.Join(opts.AuthHome, "auth.json")
}

func codexEnvDigest(opts ExecOptions) [32]byte {
	h := sha256.New()
	writeField := func(k, v string) {
		var hdr [16]byte
		binary.LittleEndian.PutUint64(hdr[0:8], uint64(len(k)))
		binary.LittleEndian.PutUint64(hdr[8:16], uint64(len(v)))
		_, _ = h.Write(hdr[:])
		_, _ = h.Write([]byte(k))
		_, _ = h.Write([]byte(v))
	}
	writeField("PATH", buildChildPath(opts))
	writeField("LauncherDir", opts.LauncherDir)
	writeField("WorkspaceRoot", opts.WorkspaceRoot)
	writeField("TempPrefix", opts.TempPrefix)
	writeField("ProcessingEnvKey", opts.ProcessingEnvKey)
	for _, key := range forwardedEnv {
		writeField("ENV:"+key, opts.Environ(key))
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

type codexWorker struct {
	key        codexPoolKey
	scope      codexPoolScope
	poolGen    uint64
	w          workspace
	rpc        rpc
	uses       int
	lastUsedAt time.Duration
	idleCancel chan struct{}
	closeOnce  sync.Once
	clean      bool
}

func (w *codexWorker) alive() bool {
	return w != nil && w.rpc.transport != nil && w.rpc.process != nil && !w.rpc.process.exited()
}

func (w *codexWorker) destroyWithErr(err *error) bool {
	w.closeOnce.Do(func() {
		// A worker owns its workspace after initialization.
		w.w.transport = w.rpc.transport
		w.clean = w.w.close(err)
	})
	return w.clean
}

func (w *codexWorker) runTurn(ctx context.Context, opts ExecOptions, req *ParsedRequest, provider string, reqClock *ActivityClock) (out string, turnSent bool, err error) {
	w.rpc.bytesReceived = 0
	w.rpc.issued = false
	instructions := "Complete only this isolated model request."
	if provider == "trae" {
		instructions += " Return only the JSON object constrained by outputSchema, without Markdown. For a text envelope put the answer in its text field. Required output schema: " + encodeJSON(req.TransportSchema)
	}
	start, e := w.rpc.call(ctx, reqClock, "thread/start", map[string]any{
		"cwd": w.w.task, "runtimeWorkspaceRoots": []any{}, "permissions": opts.PermissionProfile,
		"model": opts.Model, "modelProvider": provider, "approvalPolicy": "never", "ephemeral": true,
		"allowProviderModelFallback": false, "dynamicTools": []any{}, "baseInstructions": req.System, "developerInstructions": instructions,
	})
	if e != nil {
		return "", false, e
	}
	thread := codexTurn{}
	thread.thread = text(object(start["thread"])["id"])
	roots, ok := start["runtimeWorkspaceRoots"].([]any)
	if thread.thread == "" || start["model"] != opts.Model || start["modelProvider"] != provider || !ok || len(roots) != 0 ||
		object(start["activePermissionProfile"])["id"] != opts.PermissionProfile {
		return "", false, fault("codex_model_or_permissions_changed")
	}
	id, e := w.rpc.request(ctx, reqClock, "turn/start", map[string]any{
		"threadId": thread.thread, "input": []any{map[string]any{"type": "text", "text": req.Prompt, "text_elements": []any{}}},
		"outputSchema": req.TransportSchema, "permissions": opts.PermissionProfile,
	})
	if e != nil {
		return "", w.rpc.issued, e
	}
	for {
		row, e := w.rpc.read(ctx, reqClock)
		if e != nil {
			if interrupted(e) && thread.thread != "" && thread.active() != "" {
				w.rpc.interrupt(map[string]any{
					"method": "turn/interrupt",
					"id":     w.rpc.seq + 1,
					"params": map[string]any{"threadId": thread.thread, "turnId": thread.active()},
				})
			}
			return "", true, e
		}
		finished, progressed, e := thread.consume(row, id, opts)
		if e != nil {
			return "", true, withPhase(e, DispatchPhaseTerminal)
		}
		if progressed {
			reqClock.Touch()
		}
		if finished {
			break
		}
	}
	out, err = w.rpc.validateOutput(ctx, reqClock, thread.final, req)
	return out, true, err
}

type codexWorkerPool struct {
	mu          sync.Mutex
	cond        *sync.Cond
	cfg         codexPoolConfig
	generation  uint64
	closing     int
	active      int
	reaping     int
	idle        []*codexWorker
	scopeKey    map[codexPoolScope]codexPoolKey
	sweeperStop chan struct{}
}

func newCodexWorkerPool(cfg codexPoolConfig) *codexWorkerPool {
	if cfg.elapsed == nil {
		cfg.elapsed = elapsedNow
	}
	if cfg.sweepInterval <= 0 {
		if cfg.idleTimeout > 0 {
			cfg.sweepInterval = min(defaultCodexSweepInterval, max(10*time.Millisecond, cfg.idleTimeout/2))
		} else {
			cfg.sweepInterval = defaultCodexSweepInterval
		}
	}
	p := &codexWorkerPool{
		cfg:      cfg,
		scopeKey: map[codexPoolScope]codexPoolKey{},
	}
	p.cond = sync.NewCond(&p.mu)
	return p
}

var defaultCodexPool = newCodexWorkerPool(defaultCodexPoolConfig())

// CloseIdlePools immediately closes and reaps all currently idle pooled
// Codex/TraeX bridge workers and removes their isolated temporary workspaces.
func CloseIdlePools() {
	defaultCodexPool.closeIdle()
}

// CloseAllPools closes and reaps all currently idle pooled bridge workers,
// prevents new checkouts while shutting down, invalidates the pool generation,
// and waits until all active and reaping workers finish tearing down their
// process groups and isolated workspaces.
func CloseAllPools() {
	defaultCodexPool.closeAll()
}

func (p *codexWorkerPool) finish(counter *int) {
	p.mu.Lock()
	*counter -= 1
	if p.reaping == 0 {
		p.cond.Broadcast()
	}
	p.mu.Unlock()
}

func (p *codexWorkerPool) finishActive() { p.finish(&p.active) }

func (p *codexWorkerPool) beginSpawn() (uint64, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closing > 0 {
		return 0, false
	}
	p.active++
	return p.generation, true
}

func (p *codexWorkerPool) destroyActive(w *codexWorker, err *error) bool {
	defer p.finishActive()
	return w.destroyWithErr(err)
}

func (p *codexWorkerPool) acquire(scope codexPoolScope, key codexPoolKey) (*codexWorker, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closing > 0 {
		return nil, false
	}
	previous, known := p.scopeKey[scope]
	p.scopeKey[scope] = key
	now := p.cfg.elapsed()
	last := -1
	var picked *codexWorker
	for i, w := range slices.Backward(p.idle) {
		if w.key == key && !p.expired(w, now) {
			last, picked = i, w
			p.active++
			break
		}
	}
	index := -1
	p.pruneLocked(func(w *codexWorker) bool {
		index++
		return w.key == key && index >= last ||
			known && previous != key && w.scope == scope && w.key != key
	}, picked)
	return picked, true
}

func (p *codexWorkerPool) release(w *codexWorker) {
	p.mu.Lock()
	p.active--
	canPool := p.closing == 0 &&
		w.poolGen == p.generation &&
		p.scopeKey[w.scope] == w.key &&
		p.cfg.maxUsesPerWorker > 0 &&
		w.uses < p.cfg.maxUsesPerWorker &&
		p.cfg.idleTimeout > 0 &&
		p.cfg.maxIdlePerKey > 0 &&
		p.countIdleKey(w.key) < p.cfg.maxIdlePerKey &&
		w.alive()
	if canPool {
		w.lastUsedAt = p.cfg.elapsed()
		stop := make(chan struct{})
		w.idleCancel = stop
		p.idle = append(p.idle, w)
		p.ensureSweeperLocked()
		if p.active == 0 && p.reaping == 0 {
			p.cond.Broadcast()
		}
		p.mu.Unlock()
		go func(worker *codexWorker, done <-chan struct{}, cancel <-chan struct{}) {
			select {
			case <-done:
				p.evictExited(worker)
			case <-cancel:
			}
		}(w, w.rpc.process.done, stop)
		return
	}
	p.reapLocked(w)
	p.mu.Unlock()
}

func (p *codexWorkerPool) evictExited(target *codexWorker) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pruneLocked(func(w *codexWorker) bool { return w == target }, nil)
}

func (p *codexWorkerPool) countIdleKey(key codexPoolKey) int {
	count := 0
	for _, w := range p.idle {
		if w.key == key {
			count++
		}
	}
	return count
}

func (p *codexWorkerPool) pruneLocked(remove func(*codexWorker) bool, checkout *codexWorker) {
	p.idle = slices.DeleteFunc(p.idle, func(w *codexWorker) bool {
		if !remove(w) {
			return false
		}
		close(w.idleCancel)
		w.idleCancel = nil
		if w != checkout {
			p.reapLocked(w)
		}
		return true
	})
	if len(p.idle) == 0 && p.sweeperStop != nil {
		close(p.sweeperStop)
		p.sweeperStop = nil
	}
}

func (p *codexWorkerPool) reapLocked(w *codexWorker) {
	p.reaping++
	go func() {
		defer p.finish(&p.reaping)
		var discard error
		w.destroyWithErr(&discard)
	}()
}

func (p *codexWorkerPool) ensureSweeperLocked() {
	if p.sweeperStop != nil || p.cfg.sweepInterval <= 0 {
		return
	}
	stop := make(chan struct{})
	p.sweeperStop = stop
	interval := p.cfg.sweepInterval
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				if !p.sweep(stop) {
					return
				}
			}
		}
	}()
}

func (p *codexWorkerPool) sweep(stop chan struct{}) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sweeperStop != stop {
		return false
	}
	now := p.cfg.elapsed()
	p.pruneLocked(func(w *codexWorker) bool { return p.expired(w, now) }, nil)
	return len(p.idle) > 0
}

func (p *codexWorkerPool) expired(w *codexWorker, now time.Duration) bool {
	return !w.alive() || p.cfg.idleTimeout <= 0 || now-w.lastUsedAt >= p.cfg.idleTimeout
}

func (p *codexWorkerPool) closeIdle() { p.close(false) }
func (p *codexWorkerPool) closeAll()  { p.close(true) }

func (p *codexWorkerPool) close(all bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if all {
		p.closing++
		defer func() { p.closing-- }()
		p.generation++
		clear(p.scopeKey)
	}
	p.pruneLocked(func(*codexWorker) bool { return true }, nil)
	for p.reaping > 0 || all && p.active > 0 {
		p.cond.Wait()
	}
}

func (p *codexWorkerPool) idleCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.idle)
}
