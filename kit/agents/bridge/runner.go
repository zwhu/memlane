package bridge

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

type driverSpec struct {
	kind, privateDir, workspaceError string
	lineLimit, totalLimit            int
	byteActivity, combinedFrameError bool
	rpcProtocol                      rpcProtocol
	interruptTurn                    func(*transport)
	args                             []string
}

var (
	codexDriver = driverSpec{
		kind: "codex", privateDir: "codex", lineLimit: 8 << 20, totalLimit: 64 << 20,
		args: []string{"app-server", "--strict-config", "--stdio"},
	}
	traeExecDriver = driverSpec{
		kind: "codex", privateDir: "codex", lineLimit: 8 << 20, totalLimit: 64 << 20,
		args: []string{"exec", "--strict-config", "--ephemeral", "--skip-git-repo-check", "--ignore-rules", "--json",
			"--disallowed-tool", "exec", "--disallowed-tool", "wait"},
	}
	piDriver = driverSpec{
		kind: "pi", privateDir: "pi", lineLimit: 1 << 20, totalLimit: 8 << 20, byteActivity: true, combinedFrameError: true, rpcProtocol: piRPCProtocol,
		args: piRPCArgs, interruptTurn: interruptPi,
	}
	antigravityDriver = driverSpec{
		kind: "antigravity", privateDir: "agy", lineLimit: MaxBodyBytes, totalLimit: 8 * MaxBodyBytes, byteActivity: true, combinedFrameError: true,
		args: []string{"--input-format", "stream-json", "--output-format", "stream-json"}, interruptTurn: interruptAntigravity,
	}
	catalogDriver = driverSpec{
		privateDir: "agent", workspaceError: "catalog_workspace_unavailable", lineLimit: 8 << 20,
		totalLimit: 32 << 20, byteActivity: true, args: []string{"app-server", "--stdio"},
	}
	featureProbeDriver = driverSpec{kind: "codex", privateDir: "probe"}
)

type workspace struct {
	root, home, private, task string
	driver                    driverSpec
	transport                 *transport
	retain                    bool
}

func (w *workspace) finish(out *string, err *error) {
	if w.transport != nil && w.driver.interruptTurn != nil && interrupted(*err) {
		w.driver.interruptTurn(w.transport)
	}
	if !w.close(err) {
		*out = ""
	}
}

func (w *workspace) close(err *error) bool {
	if w.transport != nil && !w.transport.cleanup(err) {
		w.retain = true
	}
	if !w.retain {
		_ = os.RemoveAll(w.root)
	}
	return !w.retain
}

func (d driverSpec) workspace(opts ExecOptions) (workspace, error) {
	failure := cmp.Or(d.workspaceError, d.kind+"_process_unavailable")
	root, err := os.MkdirTemp(opts.WorkspaceRoot, opts.TempPrefix+"-")
	if err != nil {
		return workspace{}, fault(failure, 503)
	}
	w := workspace{driver: d, root: root, home: filepath.Join(root, "home"), private: filepath.Join(root, d.privateDir), task: filepath.Join(root, "task")}
	for _, path := range []string{w.home, w.private, w.task} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			_ = os.RemoveAll(root)
			return workspace{}, fault(failure, 503)
		}
	}
	return w, nil
}

func writeWorkspaceFiles(files map[string][]byte) error {
	for path, body := range files {
		if err := os.WriteFile(path, body, 0o600); err != nil {
			return err
		}
	}
	return nil
}

var forwardedEnv = []string{"LANG", "LC_ALL", "HTTPS_PROXY", "HTTP_PROXY", "ALL_PROXY", "NO_PROXY"}

func (w workspace) environment(opts ExecOptions) []string {
	env := []string{"HOME=" + w.home, "TMPDIR=" + w.root, "PATH=" + buildChildPath(opts)}
	for _, key := range forwardedEnv {
		if value := opts.Environ(key); value != "" {
			env = append(env, key+"="+value)
		}
	}
	if driver := drivers[opts.BridgeKind]; driver != nil {
		env = append(env, driver.workspaceEnv(w.private)...)
	}
	return append(env, opts.ProcessingEnvKey+"=1")
}

// buildChildPath keeps the isolated bridge PATH minimal while preserving the
// pre-symlink launcher directory (e.g. nvm/volta/Homebrew bin holding `node`)
// and, for `#!/usr/bin/env <interp>` scripts, the single directory owning that
// interpreter if it is not already reachable in the minimal PATH.
func buildChildPath(opts ExecOptions) string {
	dirs := make([]string, 0, 5)
	addDir := func(dir string) {
		dir = strings.TrimSpace(dir)
		if dir == "" || !filepath.IsAbs(dir) {
			return
		}
		dir = filepath.Clean(dir)
		if !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	addDir(filepath.Dir(opts.Executable))
	addDir(opts.LauncherDir)
	if interp := envShebangInterpreter(opts.Executable); interp != "" && opts.Environ != nil &&
		findInterpreterDir(interp, append(slices.Clone(dirs), "/usr/bin", "/bin")) == "" {
		dir := findInterpreterDir(interp, filepath.SplitList(opts.Environ("PATH")))
		if dir != "" {
			if resolved, err := filepath.EvalSymlinks(dir); err == nil && filepath.IsAbs(resolved) {
				dir = resolved
			}
			addDir(dir)
		}
	}
	addDir("/usr/bin")
	addDir("/bin")
	return strings.Join(dirs, string(os.PathListSeparator))
}

func envShebangInterpreter(path string) string {
	if path == "" {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	var buf [256]byte
	n, _ := f.Read(buf[:])
	header := buf[:n]
	if !bytes.HasPrefix(header, []byte("#!")) {
		return ""
	}
	if idx := bytes.IndexByte(header, '\n'); idx >= 0 {
		header = header[:idx]
	}
	fields := strings.Fields(strings.TrimSpace(string(header[2:])))
	if len(fields) < 2 || (fields[0] != "/usr/bin/env" && fields[0] != "/bin/env") {
		return ""
	}
	for _, token := range fields[1:] {
		if strings.HasPrefix(token, "-") || strings.Contains(token, "=") {
			continue
		}
		if strings.ContainsAny(token, "/\\\x00") {
			return ""
		}
		return token
	}
	return ""
}

func findInterpreterDir(name string, dirs []string) string {
	for _, dir := range dirs {
		dir = strings.TrimSpace(dir)
		if filepath.IsAbs(dir) {
			info, err := os.Stat(filepath.Join(dir, name))
			if err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
				return dir
			}
		}
	}
	return ""
}

var errTotalLimit = errors.New("process output total limit")

type transport struct {
	process                              *IsolatedProcess
	kind                                 string
	lineLimit, totalLimit, bytesReceived int
	issued, combinedFrameError           bool
	rpcProtocol                          rpcProtocol
}

func (t *transport) frame(ctx context.Context, clock *ActivityClock) ([]byte, error) {
	line, err := readLineWithClock(ctx, t.process.Stdout, clock, t.lineLimit, t.process.Clock != nil)
	t.bytesReceived += len(line)
	if err == nil && t.bytesReceived > t.totalLimit {
		return nil, errTotalLimit
	}
	return line, err
}

func (t *transport) read(ctx context.Context, clock *ActivityClock) (map[string]any, error) {
	line, err := t.frame(ctx, clock)
	switch {
	case err == errTotalLimit || !t.combinedFrameError && errors.Is(err, errLineLimit):
		return nil, t.fault(t.kind + "_output_limit")
	case t.combinedFrameError && (errors.Is(err, io.EOF) || errors.Is(err, errLineLimit)):
		return nil, t.fault(t.kind + "_transport_closed_or_limit")
	case err != nil:
		return nil, t.failure(err)
	}
	var row map[string]any
	decodeErr := decode(line, &row)
	if err := t.check(ctx, clock); err != nil {
		return nil, err
	}
	if decodeErr != nil || row == nil {
		return nil, t.fault(t.kind + "_transport_invalid")
	}
	return row, nil
}

func (t *transport) readTurn(ctx context.Context, clock *ActivityClock, consume func(map[string]any) (done, progress bool, err error)) error {
	for {
		row, err := t.read(ctx, clock)
		if err != nil {
			return err
		}
		done, progress, err := consume(row)
		if err != nil {
			return withPhase(err, DispatchPhaseTerminal)
		}
		if progress {
			clock.Touch()
		}
		if done {
			return nil
		}
	}
}

func (t *transport) validateOutput(ctx context.Context, clock *ActivityClock, raw string, req *ParsedRequest) (string, error) {
	out, err := ValidateOutput(raw, req.OriginalSchema, req.TransportSchema, MaxBodyBytes)
	if budgetErr := t.check(ctx, clock); budgetErr != nil {
		return "", budgetErr
	}
	if err != nil {
		return "", outputSchemaFault(t.kind+"_schema_failed", err)
	}
	return out, nil
}

func (t *transport) send(ctx context.Context, clock *ActivityClock, row map[string]any, dispatch bool) error {
	encoded, err := json.Marshal(row)
	if err != nil {
		return t.fault(t.kind + "_transport_invalid")
	}
	return t.write(ctx, clock, append(encoded, '\n'), dispatch)
}

func (t *transport) write(ctx context.Context, clock *ActivityClock, payload []byte, dispatch bool) error {
	if err := t.check(ctx, clock); err != nil {
		return err
	}
	if dispatch {
		t.issued = true
	}
	return t.failure(WriteAllWithIdle(ctx, t.process.Stdin, payload, clock))
}

func (t *transport) phase() DispatchPhase {
	if t.issued {
		return DispatchPhaseIssued
	}
	return DispatchPhasePreDispatch
}

func (t *transport) fault(code string) *BridgeError {
	return NewBridgeError(code, 502, t.phase(), nil)
}

func (t *transport) check(ctx context.Context, clock *ActivityClock) error {
	return t.failure(executionErr(ctx, clock))
}

func (t *transport) failure(err error) error {
	if err == nil {
		return nil
	}
	return executionFailure(t.kind, t.phase(), err)
}

func executionFailure(kind string, phase DispatchPhase, err error) *BridgeError {
	kind = errorKind(kind)
	switch {
	case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		return NewBridgeError(kind+"_cancelled", 499, phase, err)
	case errors.Is(err, ErrSystemSleep):
		return NewBridgeError(kind+"_sleep_interrupted", 503, phase, ErrSystemSleep)
	case errors.Is(err, ErrIdleTimeout) || errors.Is(err, ErrTurnTimeout):
		return NewBridgeError(kind+"_timeout", 504, phase, err)
	default:
		return NewBridgeError(kind+"_transport_closed", 502, phase, nil)
	}
}

func preflightFailure(ctx context.Context, clock *ActivityClock, kind string) error {
	if err := executionErr(ctx, clock); err != nil {
		return executionFailure(kind, DispatchPhasePreDispatch, err)
	}
	return nil
}

func interrupted(err error) bool {
	return errors.Is(err, ErrIdleTimeout) || errors.Is(err, ErrTurnTimeout) ||
		errors.Is(err, ErrSystemSleep) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func (t *transport) interrupt(row map[string]any) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	payload, err := json.Marshal(row)
	if err != nil {
		return
	}
	_ = t.process.Stdin.SetWriteDeadline(time.Time{})
	_ = WriteAllWithIdle(ctx, t.process.Stdin, append(payload, '\n'), NewActivityClock(2*time.Second))
}

func (t *transport) cleanup(err *error) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 7*time.Second)
	defer cancel()
	if reapErr := t.process.Reap(ctx, 3*time.Second, 3*time.Second); reapErr != nil {
		phase := DispatchPhaseUnknown
		if t.issued {
			phase = DispatchPhaseIssued
		}
		*err = NewBridgeError(t.kind+"_process_cleanup_unknown", 503, phase, ErrCleanupUnknown)
		return false
	}
	return true
}

func (w *workspace) start(ctx context.Context, opts ExecOptions, clock *ActivityClock, args ...string) (*transport, error) {
	driver := w.driver
	base := driver.args
	t, err := w.launch(ctx, opts, clock, driver, append(base[:len(base):len(base)], args...)...)
	if err == nil {
		w.transport = t
		return t, nil
	}
	if err := preflightFailure(ctx, clock, driver.kind); err != nil {
		return nil, err
	}
	return nil, fault(driver.kind+"_process_unavailable", 503)
}

func (w *workspace) launch(ctx context.Context, opts ExecOptions, clock *ActivityClock, d driverSpec, args ...string) (*transport, error) {
	cmd := exec.Command(opts.Executable, args...)
	cmd.Dir, cmd.Env = w.task, w.environment(opts)
	p, err := startIsolatedProcess(ctx, cmd, clock, d.byteActivity)
	if err != nil {
		return nil, err
	}
	return &transport{process: p, kind: d.kind, lineLimit: d.lineLimit, totalLimit: d.totalLimit, combinedFrameError: d.combinedFrameError, rpcProtocol: d.rpcProtocol}, nil
}

func encodeJSON(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

func preserveProbeBudget(ctx context.Context, clock *ActivityClock, err *error) {
	if budget := preflightFailure(ctx, clock, "codex"); budget != nil && !errors.Is(*err, ErrCleanupUnknown) {
		*err = budget
	}
}

// Probes never grant progress credit. Only the request clock can turn a
// best-effort probe failure into a deadline or cancellation error.
func (w *workspace) probe(ctx context.Context, opts ExecOptions, clock *ActivityClock, args []string, lineLimit, totalLimit int, accept func(string, int) bool, err *error) (failed bool) {
	probe := clock.probeClock()
	t, startErr := w.launch(ctx, opts, probe, driverSpec{kind: "codex", lineLimit: lineLimit, totalLimit: totalLimit}, args...)
	if startErr != nil {
		return true
	}
	defer func() {
		if !t.cleanup(err) {
			w.retain, failed = true, true
		}
	}()
	for i := 0; ; i++ {
		line, readErr := t.frame(ctx, probe)
		switch {
		case readErr == io.EOF:
			return waitForDone(ctx, probe, t.process.done) != nil || t.process.waitErr != nil
		case readErr != nil || !accept(string(line), i):
			return true
		}
	}
}

// rpc shares sequencing, transport, and budget checks across Codex app-server
// and Pi. Each host retains its own envelope and accepted reply events.
type rpc struct {
	*transport
	seq int
}

func (r *rpc) initialize(ctx context.Context, clock *ActivityClock, name string, experimental bool) (bool, error) {
	params := map[string]any{"clientInfo": map[string]any{"name": name, "version": "1"}}
	if experimental {
		params["capabilities"] = map[string]any{"experimentalApi": true}
	}
	if _, err := r.call(ctx, clock, "initialize", params); err != nil {
		return false, err
	}
	return true, r.send(ctx, clock, map[string]any{"method": "initialized", "params": map[string]any{}}, false)
}

type rpcProtocol struct {
	envelope func(int, string, map[string]any) (map[string]any, bool)
	reply    func(*rpc, context.Context, *ActivityClock, map[string]any, int, string) (map[string]any, bool, error)
}

var codexRPCProtocol = rpcProtocol{
	envelope: func(id int, method string, params map[string]any) (map[string]any, bool) {
		return map[string]any{"id": id, "method": method, "params": params}, method == "turn/start"
	},
	reply: codexReply,
}

var piRPCProtocol = rpcProtocol{
	envelope: func(id int, method string, params map[string]any) (map[string]any, bool) {
		if params == nil {
			params = map[string]any{}
		}
		params["id"], params["type"] = piID(id), method
		return params, method == "prompt"
	},
	reply: func(_ *rpc, _ context.Context, _ *ActivityClock, row map[string]any, id int, method string) (map[string]any, bool, error) {
		result, err := piReply(row, piID(id), method)
		return result, true, err
	},
}

func (r *rpc) protocol() rpcProtocol {
	if r.rpcProtocol.envelope == nil {
		return codexRPCProtocol
	}
	return r.rpcProtocol
}

func (r *rpc) request(ctx context.Context, clock *ActivityClock, method string, params map[string]any) (int, error) {
	r.seq++
	envelope, issuesTurn := r.protocol().envelope(r.seq, method, params)
	return r.seq, r.send(ctx, clock, envelope, issuesTurn)
}

func sameRPCID(actual any, expected int) bool {
	n, ok := actual.(json.Number)
	i, err := n.Int64()
	return ok && err == nil && i == int64(expected)
}

func (r *rpc) call(ctx context.Context, clock *ActivityClock, method string, params map[string]any) (map[string]any, error) {
	id, err := r.request(ctx, clock, method, params)
	if err != nil {
		return nil, err
	}
	for {
		row, err := r.read(ctx, clock)
		if err != nil {
			return nil, err
		}
		if result, done, err := r.protocol().reply(r, ctx, clock, row, id, method); done || err != nil {
			return result, err
		}
	}
}

func codexReply(r *rpc, ctx context.Context, clock *ActivityClock, row map[string]any, id int, _ string) (map[string]any, bool, error) {
	if value, ok := row["id"]; ok {
		if !sameRPCID(value, id) || truth(row["method"]) || truth(row["error"]) {
			return nil, true, fault("codex_rpc_rejected")
		}
		clock.Touch()
		if err := r.check(ctx, clock); err != nil {
			return nil, true, err
		}
		return object(row["result"]), true, nil
	}
	if row["method"] == "error" {
		return nil, true, remoteError(object(row["params"])["error"])
	}
	if strings.HasPrefix(text(row["method"]), "item/") {
		return nil, true, fault("codex_tool_or_rpc_rejected")
	}
	return nil, false, nil
}

func piReply(row map[string]any, id, command string) (map[string]any, error) {
	switch row["type"] {
	case "response":
		if !piAccepted(row, id, command) {
			return nil, fault("pi_rpc_rejected")
		}
		return object(row["data"]), nil
	case "extension_ui_request":
		return nil, fault("pi_interactive_request_rejected")
	case "compaction_start", "compaction_end":
		return nil, fault("pi_auto_compaction_unexpected")
	default:
		return nil, fault("pi_unexpected_startup_event")
	}
}

func piAccepted(row map[string]any, id, command string) bool {
	return row["id"] == id && row["command"] == command && row["success"] == true
}

func piID(seq int) string { return "bridge-" + strconv.Itoa(seq) }
