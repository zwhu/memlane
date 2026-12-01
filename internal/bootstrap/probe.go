package bootstrap

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/zwhu/memlane/kit/aiinstaller"
)

type PythonInfo struct {
	Version    string `json:"version"`
	Machine    string `json:"machine"`
	Executable string `json:"executable"`
	Prefix     string `json:"prefix"`
	BasePrefix string `json:"base_prefix"`
}

var (
	routineProbeTimeout = 30 * time.Second
	cogneeImportTimeout = 2 * time.Minute
	probeWaitDelay      = 2 * time.Second
)

func probeTimeoutText(timeout time.Duration) string {
	unit, label := time.Second, "秒"
	if timeout < time.Second {
		unit, label = time.Millisecond, "毫秒"
	}
	return fmt.Sprintf("%g %s", float64(timeout)/float64(unit), label)
}

func isolatedPython(ctx context.Context, timeout time.Duration, executable, code string, args ...string) ([]byte, error) {
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	home, err := os.MkdirTemp("", "memlane-bootstrap-probe-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(home)
	command := exec.CommandContext(probeCtx, executable, append([]string{"-I", "-B", "-c", code}, args...)...)
	var timedOut atomic.Bool
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	command.Cancel = func() error {
		if command.Process == nil {
			return os.ErrProcessDone
		}
		err := syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		if err == nil && probeCtx.Err() != nil && ctx.Err() == nil {
			timedOut.Store(true)
		}
		return err
	}
	command.WaitDelay = probeWaitDelay
	command.Dir = home
	command.Env = []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "HOME=" + home, "TMPDIR=" + home,
		"LANG=en_US.UTF-8", "HF_HOME=" + filepath.Join(home, "hf"), "HF_HUB_OFFLINE=1", "TRANSFORMERS_OFFLINE=1",
		"XDG_CACHE_HOME=" + filepath.Join(home, "cache"), "COGNEE_LOGS_DIR=" + filepath.Join(home, "logs"),
		"LOGS_ROOT_DIRECTORY=" + filepath.Join(home, "logs"), "TELEMETRY_DISABLED=true", "PYTHON_DOTENV_DISABLED=1", "LITELLM_LOCAL_MODEL_COST_MAP=true"}
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	// Probe snippets emit bounded metadata; don't propagate inherited credentials.
	if err := command.Start(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if probeCtx.Err() != nil {
			return nil, context.DeadlineExceeded
		}
		return nil, err
	}
	pgid := command.Process.Pid
	waitDone := make(chan struct{})
	var watchWG sync.WaitGroup
	watchWG.Add(1)
	go func() {
		defer watchWG.Done()
		select {
		case <-waitDone:
		case <-probeCtx.Done():
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
		}
	}()
	err = command.Wait()
	close(waitDone)
	watchWG.Wait()
	// Ensure no descendant holding stdout/stderr survives after the probe ends.
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	probeExpired := timedOut.Load() || probeCtx.Err() != nil
	var exit *exec.ExitError
	if err != nil && errors.As(err, &exit) {
		exit.Stderr = stderr.Bytes()
		// A wrapper can report its child's SIGKILL as exit 137 when the
		// deadline kills the process group. Preserve other deterministic exits
		// even if the deadline elapsed while draining a descendant's pipes.
		code := exit.ExitCode()
		normalExit := code >= 0 && (!probeExpired || code != 128+int(syscall.SIGKILL))
		if ws, ok := exit.ProcessState.Sys().(syscall.WaitStatus); ok {
			if (ws.Exited() && normalExit) || (ws.Signaled() && ws.Signal() != syscall.SIGKILL) {
				return nil, exit
			}
		} else if normalExit {
			return nil, exit
		}
	}
	if timedOut.Load() || (err != nil && probeCtx.Err() != nil) {
		return nil, context.DeadlineExceeded
	}
	if err != nil {
		return nil, err
	}
	return stdout.Bytes(), nil
}

func ProbePython(ctx context.Context, executable string) (Observation, error) {
	o := Observation{Path: executable, Status: Missing}
	info, err := os.Stat(executable)
	if errors.Is(err, os.ErrNotExist) {
		o.Reason = "路径不存在"
		return o, nil
	}
	if err != nil {
		return o, err
	}
	o.Status = Incompatible
	if !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		o.Reason = "不是可执行的 Python"
		return o, nil
	}
	b, err := isolatedPython(ctx, routineProbeTimeout, executable, `import json,platform,sys; print(json.dumps(dict(version=platform.python_version(),machine=platform.machine(),executable=sys.executable,prefix=sys.prefix,base_prefix=sys.base_prefix)))`)
	if err != nil {
		if ctx.Err() != nil {
			return o, ctx.Err()
		}
		o.Reason = "无法执行 Python 版本检测"
		if errors.Is(err, context.DeadlineExceeded) {
			o.Reason = "Python 版本检测超时（" + probeTimeoutText(routineProbeTimeout) + "）"
			o.transientTimeout = true
		}
		return o, nil
	}
	var p PythonInfo
	if err := json.Unmarshal(b, &p); err != nil {
		o.Reason = "Python 检测回执无效"
		return o, nil
	}
	o.Version = p.Version
	want := map[string]string{"arm64": "arm64", "amd64": "x86_64"}[runtime.GOARCH]
	if !supportedLocalPython(p.Version) || p.Machine != want {
		o.Reason = "需要与本机架构一致的 Python 3.10–3.14"
		return o, nil
	}
	h := sha256.Sum256(b)
	o.Status, o.Fingerprint = Available, hex.EncodeToString(h[:])
	return o, nil
}

func VerifySource(archive, source, expectedSHA string, packages []string) error {
	return aiinstaller.VerifyTarGzSource(archive, source, expectedSHA, packages)
}

func defaultLocalPython() string {
	roots := []string{os.Getenv("VIRTUAL_ENV"), os.Getenv("CONDA_PREFIX")}
	if dir, err := os.Getwd(); err == nil {
		for {
			roots = append(roots, filepath.Join(dir, ".venv"))
			parent := filepath.Dir(dir)
			if dir == parent {
				break
			}
			dir = parent
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		roots = append(roots, filepath.Join(home, ".venv"))
	}
	for _, root := range roots {
		if root == "" {
			continue
		}
		path, err := filepath.Abs(filepath.Join(root, "bin/python"))
		if err == nil {
			if _, err := os.Stat(path); err == nil {
				return path
			}
		}
	}
	for _, name := range []string{"python3", "python"} {
		if path, err := exec.LookPath(name); err == nil {
			if path != "/usr/bin/python3" {
				if abs, err := filepath.Abs(path); err == nil {
					return abs
				}
			}
		}
	}
	for _, path := range []string{"/opt/homebrew/bin/python3", "/usr/local/bin/python3"} {
		if _, err := os.Stat(path); err == nil {
			return path
		}
	}
	// The macOS /usr/bin shim prompts to install developer tools when missing.
	if err := exec.Command("/usr/bin/xcode-select", "-p").Run(); err == nil {
		return "/usr/bin/python3"
	}
	return ""
}

func supportedLocalPython(version string) bool {
	parts := strings.Split(version, ".")
	if len(parts) != 3 || parts[0] != "3" {
		return false
	}
	minor, err := strconv.Atoi(parts[1])
	return err == nil && minor >= 10 && minor <= 14
}

func probeLocalCognee(ctx context.Context, python, expectedVersion string) (Observation, error) {
	observation := Observation{Status: Incompatible, Path: python}
	code := `import contextlib,importlib.metadata,json,sys
with contextlib.redirect_stdout(sys.stderr):
    try: version = importlib.metadata.version('cognee')
    except importlib.metadata.PackageNotFoundError:
        print(json.dumps({'missing': True}), file=sys.__stdout__)
        sys.exit()
    result = dict(version=version)
    if version == sys.argv[1]:
        try: import cognee, ladybug._lbug, lancedb, fastembed, uvicorn
        except Exception as error: result['error'] = type(error).__name__
print(json.dumps(result))`
	raw, err := isolatedPython(ctx, cogneeImportTimeout, python, code, expectedVersion)
	if err != nil {
		if ctx.Err() != nil {
			return observation, ctx.Err()
		}
		observation.Reason = "无法导入 Cognee 及其原生依赖"
		var exit *exec.ExitError
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			observation.Reason = "Cognee 探测超时（" + probeTimeoutText(cogneeImportTimeout) + "）"
			observation.transientTimeout = true
		case errors.As(err, &exit):
			observation.Reason = fmt.Sprintf("Cognee 探测进程退出（exit_code=%d）", exit.ExitCode())
			if category := classifyDependencyProbeStderr(exit.Stderr); category != "" {
				observation.Reason += "：" + category
			}
		}
		return observation, nil
	}
	var result struct {
		Missing bool
		Version string
		Error   string
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		observation.Reason = "Cognee 检测回执无效"
		return observation, nil
	}
	observation.Version = result.Version
	switch {
	case result.Missing:
		observation.Status, observation.Reason = Missing, "当前 Python 环境缺少 Cognee "+expectedVersion
	case result.Version != expectedVersion:
		observation.Reason = "当前 Python 环境需要 Cognee " + expectedVersion
	case result.Error != "":
		observation.Reason = "Cognee 或原生运行库加载失败：" + result.Error
	default:
		observation.Status = Available
	}
	return observation, nil
}

func inspectLocalPython(ctx context.Context, path, sdk string) (Observation, Observation, error) {
	python, err := ProbePython(ctx, path)
	if err != nil {
		return python, Observation{}, err
	}
	if python.Status == Missing {
		python.Reason = "找不到默认 Python 环境"
	}
	if python.Status != Available {
		return python, Observation{Status: Missing, Path: path, Reason: "请先准备当前 Python 环境"}, nil
	}
	engine, err := probeLocalCognee(ctx, path, sdk)
	return python, engine, err
}

// classifyDependencyProbeStderr maps probe stderr to fixed diagnostic categories
// so arbitrary paths or secrets from stderr are never persisted in Observations.
func classifyDependencyProbeStderr(stderr []byte) string {
	lower := strings.ToLower(string(stderr))
	switch {
	case strings.Contains(lower, "dyld") || strings.Contains(lower, "library not loaded") || strings.Contains(lower, "symbol not found") || strings.Contains(lower, "dlopen"):
		return "动态库加载失败"
	case strings.Contains(lower, "bad cpu type") || strings.Contains(lower, "incompatible architecture") || strings.Contains(lower, "mach-o"):
		return "架构不兼容"
	case strings.Contains(lower, "permission denied") || strings.Contains(lower, "operation not permitted") || strings.Contains(lower, "code signature"):
		return "系统权限或签名限制"
	case strings.Contains(lower, "modulenotfounderror") || strings.Contains(lower, "importerror"):
		return "模块导入失败"
	case strings.Contains(lower, "segmentation fault") || strings.Contains(lower, "abort trap") || strings.Contains(lower, "killed"):
		return "进程异常中止"
	default:
		return ""
	}
}
