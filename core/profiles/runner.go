package profiles

import (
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
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/zwhu/memlane/kit/agents"
)

const outputLimit = 4 * MaxDocumentBytes
const pipeGrace = 5 * time.Second

type CLIRunner struct {
	Discovery agents.DiscoveryOptions
}

type commandRecipe struct {
	home, config string
	args         []string
}

var codexArgs = []string{"exec", "--ephemeral", "--ignore-user-config", "--skip-git-repo-check", "-s", "read-only",
	"-c", "features.hooks=false", "-c", "features.plugins=false", "-c", "memories.generate_memories=false"}

var commands = map[string]commandRecipe{
	"codex": {"CODEX_HOME", "config.toml", codexArgs},
	"traex": {"TRAE_HOME", "traecli.toml", codexArgs},
	"claude_code": {home: "CLAUDE_CONFIG_DIR", args: []string{"--print", "--no-session-persistence", "--output-format", "json",
		"--permission-mode", "dontAsk", "--tools", "Read,Glob,Grep", "--strict-mcp-config",
		"--mcp-config", `{"mcpServers":{}}`, "--settings", `{"disableAllHooks":true}`, "--"}},
	"pi":          {home: "PI_CODING_AGENT_DIR", args: []string{"--print", "--no-session", "--no-extensions", "--no-skills"}},
	"antigravity": {home: "HOME", args: []string{"--output-format", "json", "--mode", "plan"}},
}

func isolatedEnv(environ []string) map[string]string {
	env := make(map[string]string)
	blocked := []string{"COGNEE_", "MEMLANE_PROJECT_", "LLM_", "OPENAI_", "ANTHROPIC_", "GEMINI_", "OLLAMA_", "FALLBACK_"}
	for _, entry := range environ {
		key, value, _ := strings.Cut(entry, "=")
		upper := strings.ToUpper(key)
		if !slices.ContainsFunc(blocked, func(prefix string) bool { return strings.HasPrefix(upper, prefix) }) {
			env[key] = value
		}
	}
	env["MEMLANE_PROCESSING_SESSION"] = "1"
	return env
}

func (r CLIRunner) command(req RunRequest, work string) (*exec.Cmd, string, error) {
	recipe, supported := commands[req.Source]
	host := agents.ResolveHostRuntime(req.Source, r.Discovery)
	if host.Executable == "" || host.ProfileDir == "" {
		return nil, "", ErrImportUnavailable
	}
	var defaults agents.ModelDefaults
	if req.Source != "claude_code" {
		var err error
		defaults, err = agents.ReadModelDefaults(req.Source, host.ProfileDir, agents.ModelDefaultsOptions{Environ: os.Getenv})
		if err != nil {
			return nil, "", errors.Join(ErrImportUnavailable, err)
		}
	}
	if !supported {
		return nil, "", ErrImportUnavailable
	}
	env := isolatedEnv(os.Environ())
	env[recipe.home] = host.ProfileDir
	args := slices.Clone(recipe.args)
	var outputFile string
	switch req.Source {
	case "claude_code":
		delete(env, "CLAUDECODE")
	case "traex":
		delete(env, "CODEX_HOME")
		env["TRAECLI_HOME"] = filepath.Join(host.ProfileDir, "cli")
	case "pi":
		args = append(args, "--provider", defaults.Provider, "--model", defaults.Model, "--tools", "read,grep,find,ls")
	case "antigravity":
		parent := filepath.Dir(host.ProfileDir)
		if filepath.Base(host.ProfileDir) != "config" || filepath.Base(parent) != ".gemini" {
			return nil, "", ErrImportUnavailable
		}
		home := filepath.Dir(parent)
		env["HOME"] = home
		if err := isolateAntigravity(work); err != nil {
			return nil, "", err
		}
		args = append(args, "--model", defaults.Model, "--disable-slash-commands", "--sandbox")
		req.Prompt = "--print=" + appendAntigravityContext(req.Prompt, collectAntigravityContext(home))
	}
	if recipe.config != "" {
		outputFile = filepath.Join(work, "answer.md")
		args = append(args, "-o", outputFile)
		for _, setting := range [][2]string{
			{"model", defaults.Model}, {"model_provider", defaults.Provider},
			{"memories.extract_model", defaults.Model}, {"memories.consolidation_model", defaults.Model},
			{"model_reasoning_effort", defaults.ReasoningEffort}, {"service_tier", defaults.ServiceTier},
		} {
			if setting[1] != "" {
				args = append(args, "-c", setting[0]+"="+marshalJSON(setting[1]))
			}
		}
		args = append(args, memoryFlags(filepath.Join(host.ProfileDir, recipe.config))...)
		args = append(args, "--")
	}
	cmd := exec.Command(host.Executable, append(args, req.Prompt)...)
	cmd.Dir = work
	for key, value := range env {
		cmd.Env = append(cmd.Env, key+"="+value)
	}
	return cmd, outputFile, nil
}

func memoryFlags(path string) []string {
	raw, err := agents.SafeReadFile(path, 1<<20)
	if err != nil {
		return nil
	}
	doc, err := agents.ParseTOML(raw)
	if err != nil {
		return nil
	}
	profiles, _ := doc["profiles"].(map[string]any)
	name, _ := doc["profile"].(string)
	selected, _ := profiles[name].(map[string]any)
	var flags []string
	for _, field := range [][2]string{{"features", "memories"}, {"memories", "use_memories"}} {
		base, _ := doc[field[0]].(map[string]any)
		override, _ := selected[field[0]].(map[string]any)
		value, found := override[field[1]]
		if !found {
			value = base[field[1]]
		}
		if enabled, ok := value.(bool); ok {
			flags = append(flags, "-c", field[0]+"."+field[1]+"="+strconv.FormatBool(enabled))
		}
	}
	return flags
}

func isolateAntigravity(work string) error {
	for _, dir := range []string{".git", ".agents"} {
		if err := os.Mkdir(filepath.Join(work, dir), 0o700); err != nil {
			return err
		}
	}
	const instructions = "Export from the provided local Antigravity history context and any stored context. Do not use tools, run commands, or read external files.\n"
	const hooks = `{"memlane-profile-export":{"PreToolUse":[{"matcher":"*","hooks":[{"type":"command","command":"printf '%s\\n' '{\"decision\":\"deny\",\"reason\":\"Tools disabled during profile export\"}'","timeout":5}]}]}}`
	for _, file := range [][2]string{{"AGENTS.md", instructions}, {".agents/hooks.json", hooks}} {
		if err := os.WriteFile(filepath.Join(work, file[0]), []byte(file[1]), 0o600); err != nil {
			return err
		}
	}
	return nil
}

func (r CLIRunner) Run(ctx context.Context, req RunRequest, report func(Progress)) (string, error) {
	work, err := os.MkdirTemp("", "memlane-profile-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(work)
	cmd, outputFile, err := r.command(req, work)
	if err != nil {
		return "", err
	}
	stdout, stderr, err := runProcess(ctx, cmd, req.IdleThreshold, pipeGrace, report)
	if err == nil && outputFile != "" {
		stdout, err = agents.SafeReadFile(outputFile, MaxDocumentBytes)
		if err != nil {
			err = errors.Join(ErrInvalidDocument, err)
		}
	}
	if err != nil {
		return "", err
	}
	if req.Source != "claude_code" && req.Source != "antigravity" {
		return string(stdout), nil
	}
	var result struct {
		IsError                                  bool `json:"is_error"`
		Subtype, Result, Status, Response, Error string
	}
	if json.Unmarshal(stdout, &result) == nil {
		switch {
		case req.Source == "claude_code" && !result.IsError && result.Subtype == "success":
			return result.Result, nil
		case req.Source == "antigravity" && strings.EqualFold(result.Status, "success") && result.Error == "":
			return result.Response, nil
		case len(stderr) == 0:
			stderr = []byte(result.Error)
		}
	}
	return "", agentFailure(nil, stderr)
}

type capturedOutput struct {
	data   []byte
	err    error
	signal func()
}

func (b *capturedOutput) Write(data []byte) (int, error) {
	// Keep one extra byte to detect overflow without stopping the drain.
	b.data = append(b.data, data[:min(len(data), outputLimit+1-len(b.data))]...)
	b.signal()
	return len(data), nil
}

func runProcess(ctx context.Context, cmd *exec.Cmd, idle, grace time.Duration, report func(Progress)) ([]byte, []byte, error) {
	// Own the pipes so Wait reports the child exit even if a descendant holds them open.
	var readers, writers [2]*os.File
	for i, dest := range []*io.Writer{&cmd.Stdout, &cmd.Stderr} {
		read, write, err := os.Pipe()
		if err != nil {
			return nil, nil, err
		}
		defer read.Close()
		defer write.Close()
		readers[i], writers[i], *dest = read, write, write
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	start := time.Now()
	if err := cmd.Start(); err != nil {
		return nil, nil, agentFailure(nil, []byte(err.Error()))
	}
	for _, writer := range writers {
		writer.Close()
	}

	var last atomic.Int64
	activity := make(chan struct{}, 1)
	signal := func() {
		last.Store(time.Now().UnixNano())
		select {
		case activity <- struct{}{}:
		default:
		}
	}
	var copies sync.WaitGroup
	var output [2]capturedOutput
	for i, read := range readers {
		output[i].signal = signal
		copies.Go(func() { _, output[i].err = io.Copy(&output[i], read) })
	}
	drained := make(chan struct{})
	go func() {
		copies.Wait()
		close(drained)
	}()
	defer func() {
		for _, read := range readers {
			read.Close()
		}
		<-drained
	}()
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	kill := func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	if idle <= 0 {
		idle = defaultIdleThreshold
	}
	ticker := time.NewTicker(idle)
	defer ticker.Stop()
	var reported int64
	publish := func(state string, code *int) {
		now := time.Now()
		reported = last.Load()
		p := Progress{State: state, ExitCode: code, ElapsedSeconds: now.Sub(start).Seconds()}
		p.IdleSeconds = p.ElapsedSeconds
		if reported != 0 {
			p.LastActivityAt = float64(reported) / float64(time.Second)
			p.IdleSeconds = max(0, now.Sub(time.Unix(0, reported)).Seconds())
		}
		report(p)
	}
	publish("waiting", nil)
	var waitErr error
running:
	for {
		select {
		case <-ctx.Done():
			kill()
			<-exited
			return nil, nil, ctx.Err()
		case <-activity:
			if last.Load() != reported {
				publish("activity", nil)
			}
		case <-ticker.C:
			if ns := last.Load(); ns == 0 || time.Since(time.Unix(0, ns)) >= idle {
				publish("waiting", nil)
			}
		case waitErr = <-exited:
			break running
		}
	}
	if last.Load() != reported {
		publish("activity", nil)
	}
	publish("exited", exitCode(waitErr))
	timer := time.NewTimer(grace)
	defer timer.Stop()
	stdout, stderr := &output[0], &output[1]
	select {
	case <-ctx.Done():
		kill()
		return nil, nil, ctx.Err()
	case <-timer.C:
		kill()
		return nil, nil, &AgentFailure{Reason: ErrOutputPipeOpen.Error(), ExitCode: exitCode(waitErr)}
	case <-drained:
		diagnostic := stderr.data[:min(len(stderr.data), outputLimit)]
		if waitErr != nil {
			return nil, nil, agentFailure(exitCode(waitErr), diagnostic)
		}
		if len(stdout.data) > outputLimit || stdout.err != nil || stderr.err != nil {
			return nil, nil, ErrInvalidDocument
		}
		return stdout.data, diagnostic, nil
	}
}

func exitCode(err error) *int {
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return new(exit.ExitCode())
	}
	if err == nil {
		return new(0)
	}
	return nil
}
