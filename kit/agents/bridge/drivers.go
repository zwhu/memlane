package bridge

import (
	"context"
	"path/filepath"
)

// BridgeDriver runs an isolated completion using its host's protocol and workspace.
type BridgeDriver interface {
	Execute(context.Context, ExecOptions, *ParsedRequest) (string, error)
	workspaceEnv(privateDir string) []string
}

type completionDriver struct {
	execute func(context.Context, ExecOptions, *ParsedRequest) (string, error)
	env     func(string) []string
}

func (d completionDriver) Execute(ctx context.Context, opts ExecOptions, req *ParsedRequest) (string, error) {
	return d.execute(ctx, opts, req)
}

func (d completionDriver) workspaceEnv(privateDir string) []string {
	if d.env == nil {
		return nil
	}
	return d.env(privateDir)
}

var drivers map[string]BridgeDriver

func init() {
	drivers = map[string]BridgeDriver{
		"codex": completionDriver{
			execute: func(ctx context.Context, opts ExecOptions, req *ParsedRequest) (string, error) {
				return executeCodexWithPool(ctx, opts, req, defaultCodexPool)
			},
			env: func(dir string) []string { return []string{"CODEX_HOME=" + dir} },
		},
		"traex": completionDriver{
			execute: executeTraeCompletion,
			env: func(dir string) []string {
				return []string{"TRAE_HOME=" + dir, "TRAECLI_HOME=" + filepath.Join(dir, "cli")}
			},
		},
		"pi": completionDriver{
			execute: ExecutePi,
			env: func(dir string) []string {
				return []string{"PI_CODING_AGENT_DIR=" + dir, "PI_OFFLINE=1", "PI_TELEMETRY=0"}
			},
		},
		"antigravity": completionDriver{execute: ExecuteAntigravity},
	}
}

func Execute(ctx context.Context, opts ExecOptions, req *ParsedRequest) (string, error) {
	driver := drivers[opts.BridgeKind]
	if driver == nil {
		return "", fault("unsupported_generation_bridge", 400)
	}
	return driver.Execute(ctx, opts, req)
}
