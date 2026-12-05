package bridge

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/zwhu/memlane/kit/agents"
)

const (
	defaultCodexMaxUsesPerWorker = 64
	defaultCodexIdleTimeout      = 150 * time.Second
	defaultCodexMaxIdlePerKey    = 6
	defaultCodexSweepInterval    = 30 * time.Second
)

type codexPoolConfig struct {
	maxUsesPerWorker int
	idleTimeout      time.Duration
	maxIdlePerKey    int
	sweepInterval    time.Duration
	elapsed          func() time.Duration
}

func defaultCodexPoolConfig() codexPoolConfig {
	return codexPoolConfig{
		maxUsesPerWorker: defaultCodexMaxUsesPerWorker,
		idleTimeout:      defaultCodexIdleTimeout,
		maxIdlePerKey:    defaultCodexMaxIdlePerKey,
		sweepInterval:    defaultCodexSweepInterval,
		elapsed:          elapsedNow,
	}
}

type codexPoolScope struct {
	bridgeKind    string
	authHome      string
	workspaceRoot string
}

type codexPoolKey struct {
	bridgeKind        string
	executable        string
	execDev           uint64
	execIno           uint64
	execSize          int64
	execModTimeNS     int64
	authHome          string
	authSHA256        [32]byte
	provider          string
	model             string
	reasoningEffort   string
	serviceTier       string
	permissionProfile string
	clientName        string
	features          string
	envSHA256         [32]byte
}

func buildCodexPoolKey(opts ExecOptions, fk featureKey, authSHA256 [32]byte, provider string, features []string, envSHA256 [32]byte) codexPoolKey {
	return codexPoolKey{
		bridgeKind:        opts.BridgeKind,
		executable:        fk.executable,
		execDev:           fk.dev,
		execIno:           fk.ino,
		execSize:          fk.size,
		execModTimeNS:     fk.modified,
		authHome:          opts.AuthHome,
		authSHA256:        authSHA256,
		provider:          provider,
		model:             opts.Model,
		reasoningEffort:   opts.Defaults.ReasoningEffort,
		serviceTier:       opts.Defaults.ServiceTier,
		permissionProfile: opts.PermissionProfile,
		clientName:        opts.ClientName,
		features:          strings.Join(features, ","),
		envSHA256:         envSHA256,
	}
}

func readCodexAuth(opts ExecOptions) ([]byte, [32]byte, error) {
	path := filepath.Join(opts.AuthHome, "auth.json")
	if opts.BridgeKind == "traex" {
		path = filepath.Join(opts.AuthHome, "cli", "auth.json")
	}
	raw, err := agents.SafeReadFile(path, 1<<20)
	if err != nil {
		return nil, [32]byte{}, err
	}
	return raw, sha256.Sum256(raw), nil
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
	for _, key := range []string{"LANG", "LC_ALL", "HTTPS_PROXY", "HTTP_PROXY", "ALL_PROXY", "NO_PROXY"} {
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
		clean := w.rpc.cleanup(err)
		if clean {
			_ = os.RemoveAll(w.w.root)
		}
		w.clean = clean
	})
	return w.clean
}

func (w *codexWorker) destroy() bool {
	var discard error
	return w.destroyWithErr(&discard)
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
			if w.rpc.interrupted(e) && thread.thread != "" && thread.active() != "" {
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
	out, e = ValidateOutput(thread.final, req.OriginalSchema, req.TransportSchema, MaxBodyBytes)
	if err := w.rpc.check(ctx, reqClock); err != nil {
		return "", true, err
	}
	if e != nil {
		return "", true, outputSchemaFault("codex_schema_failed", e)
	}
	return out, true, nil
}

type codexWorkerPool struct {
	mu          sync.Mutex
	cond        *sync.Cond
	cfg         codexPoolConfig
	generation  uint64
	closing     int
	active      int
	reaping     int
	idle        map[codexPoolKey][]*codexWorker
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
		idle:     map[codexPoolKey][]*codexWorker{},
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

func (p *codexWorkerPool) finishReap() {
	p.mu.Lock()
	p.reaping--
	if p.reaping == 0 {
		p.cond.Broadcast()
	}
	p.mu.Unlock()
}

func (p *codexWorkerPool) finishActive() {
	p.mu.Lock()
	p.active--
	if p.active == 0 && p.reaping == 0 {
		p.cond.Broadcast()
	}
	p.mu.Unlock()
}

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

func (p *codexWorkerPool) acquire(scope codexPoolScope, key codexPoolKey) (*codexWorker, uint64, bool) {
	var picked *codexWorker
	var stale []*codexWorker

	p.mu.Lock()
	if p.closing > 0 {
		p.mu.Unlock()
		return nil, 0, false
	}
	gen := p.generation
	if prev, ok := p.scopeKey[scope]; ok && prev != key {
		for k, bucket := range p.idle {
			if k == key {
				continue
			}
			var keep []*codexWorker
			for _, w := range bucket {
				if w.scope == scope {
					detachIdleLocked(w)
					stale = append(stale, w)
				} else {
					keep = append(keep, w)
				}
			}
			if len(keep) == 0 {
				delete(p.idle, k)
			} else {
				p.idle[k] = keep
			}
		}
	}
	p.scopeKey[scope] = key

	now := p.cfg.elapsed()
	bucket := p.idle[key]
	for len(bucket) > 0 {
		last := bucket[len(bucket)-1]
		bucket = bucket[:len(bucket)-1]
		detachIdleLocked(last)
		if !last.alive() || p.cfg.idleTimeout <= 0 || now-last.lastUsedAt >= p.cfg.idleTimeout {
			stale = append(stale, last)
			continue
		}
		picked = last
		break
	}
	if len(bucket) == 0 {
		delete(p.idle, key)
	} else {
		p.idle[key] = bucket
	}
	if len(p.idle) == 0 {
		p.stopSweeperLocked()
	}
	if picked != nil {
		p.active++
	}
	p.reaping += len(stale)
	p.mu.Unlock()

	for _, w := range stale {
		go func(worker *codexWorker) {
			defer p.finishReap()
			worker.destroy()
		}(w)
	}
	return picked, gen, true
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
		len(p.idle[w.key]) < p.cfg.maxIdlePerKey &&
		w.alive()
	if canPool {
		w.lastUsedAt = p.cfg.elapsed()
		stop := make(chan struct{})
		w.idleCancel = stop
		p.idle[w.key] = append(p.idle[w.key], w)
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
	p.reaping++
	p.mu.Unlock()

	go func() {
		defer p.finishReap()
		w.destroy()
	}()
}

func (p *codexWorkerPool) evictExited(target *codexWorker) {
	p.mu.Lock()
	bucket := p.idle[target.key]
	found := false
	for i, w := range bucket {
		if w == target {
			bucket = append(bucket[:i], bucket[i+1:]...)
			found = true
			break
		}
	}
	if !found {
		p.mu.Unlock()
		return
	}
	detachIdleLocked(target)
	if len(bucket) == 0 {
		delete(p.idle, target.key)
	} else {
		p.idle[target.key] = bucket
	}
	if len(p.idle) == 0 {
		p.stopSweeperLocked()
	}
	p.reaping++
	p.mu.Unlock()

	defer p.finishReap()
	target.destroy()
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

func (p *codexWorkerPool) stopSweeperLocked() {
	if p.sweeperStop != nil {
		close(p.sweeperStop)
		p.sweeperStop = nil
	}
}

func (p *codexWorkerPool) sweep(stop chan struct{}) bool {
	var expired []*codexWorker

	p.mu.Lock()
	if p.sweeperStop != stop {
		p.mu.Unlock()
		return false
	}
	now := p.cfg.elapsed()
	for key, bucket := range p.idle {
		var keep []*codexWorker
		for _, w := range bucket {
			if !w.alive() || p.cfg.idleTimeout <= 0 || now-w.lastUsedAt >= p.cfg.idleTimeout {
				detachIdleLocked(w)
				expired = append(expired, w)
			} else {
				keep = append(keep, w)
			}
		}
		if len(keep) == 0 {
			delete(p.idle, key)
		} else {
			p.idle[key] = keep
		}
	}
	keepRunning := len(p.idle) > 0
	if !keepRunning {
		p.stopSweeperLocked()
	}
	p.reaping += len(expired)
	p.mu.Unlock()

	for _, w := range expired {
		go func(worker *codexWorker) {
			defer p.finishReap()
			worker.destroy()
		}(w)
	}
	return keepRunning
}

func (p *codexWorkerPool) drainIdleLocked(bumpGeneration bool) []*codexWorker {
	if bumpGeneration {
		p.generation++
		clear(p.scopeKey)
	}
	var all []*codexWorker
	for key, bucket := range p.idle {
		for _, w := range bucket {
			detachIdleLocked(w)
			all = append(all, w)
		}
		delete(p.idle, key)
	}
	p.stopSweeperLocked()
	p.reaping += len(all)
	return all
}

func (p *codexWorkerPool) destroyReapedAsync(workers []*codexWorker) {
	for _, w := range workers {
		go func(worker *codexWorker) {
			defer p.finishReap()
			worker.destroy()
		}(w)
	}
}

func (p *codexWorkerPool) closeIdle() {
	p.mu.Lock()
	workers := p.drainIdleLocked(false)
	p.mu.Unlock()
	p.destroyReapedAsync(workers)
	p.mu.Lock()
	for p.reaping > 0 {
		p.cond.Wait()
	}
	p.mu.Unlock()
}

func (p *codexWorkerPool) closeAll() {
	p.mu.Lock()
	p.closing++
	workers := p.drainIdleLocked(true)
	p.mu.Unlock()
	p.destroyReapedAsync(workers)
	p.mu.Lock()
	for p.active > 0 || p.reaping > 0 {
		p.cond.Wait()
	}
	p.closing--
	p.cond.Broadcast()
	p.mu.Unlock()
}

func (p *codexWorkerPool) idleCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	total := 0
	for _, bucket := range p.idle {
		total += len(bucket)
	}
	return total
}

func detachIdleLocked(w *codexWorker) {
	if w.idleCancel != nil {
		close(w.idleCancel)
		w.idleCancel = nil
	}
}
