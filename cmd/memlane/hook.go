package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/zwhu/memlane/core/hooks"
	"github.com/zwhu/memlane/kit/agents"
)

func resolveHostProfileDir(host, explicitProfile string) string {
	if trimmed := strings.TrimSpace(explicitProfile); trimmed != "" {
		return trimmed
	}
	ch := hooks.CanonicalHost(host)
	kind := ch
	if kind == hooks.HostTraeIDE {
		kind = agents.HostTraeIDE
	}
	home, _ := os.UserHomeDir()
	return agents.DefaultProfileDir(kind, agents.DiscoveryOptions{
		Home:    home,
		Environ: os.Getenv,
	})
}

func runHook(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	cfg := hooks.Config{ErrOut: stderr}
	if os.Getenv("MEMLANE_PROCESSING_SESSION") == "1" {
		return reportError(stderr, hooks.Run(ctx, "", "", stdin, stdout, cfg))
	}
	if len(args) < 2 {
		if _, err := io.WriteString(stderr, "usage: memlane hook <host> <event> [flags]\n"); err != nil {
			return 1
		}
		return 2
	}
	flags := flag.NewFlagSet("hook", flag.ContinueOnError)
	flags.SetOutput(stderr)
	var profileDir string
	flags.StringVar(&profileDir, "profile", "", "explicit host profile directory")
	flags.StringVar(&cfg.GatewayURL, "gateway-url", os.Getenv("MEMLANE_GATEWAY_URL"), "loopback gateway URL")
	flags.StringVar(&cfg.KeyFile, "key-file", os.Getenv("MEMLANE_AGENT_KEY_FILE"), "private agent key file")
	if ms, err := strconv.Atoi(os.Getenv("MEMLANE_HOOK_TIMEOUT_MS")); err == nil && ms > 0 && uint64(ms) <= uint64((1<<63-1)/time.Millisecond) {
		cfg.Timeout = time.Duration(ms) * time.Millisecond
	}
	flags.DurationVar(&cfg.Timeout, "timeout", cfg.Timeout, "gateway request timeout")
	flags.BoolVar(&cfg.Verbose, "verbose", false, "write redacted hook diagnostics")
	if err := flags.Parse(args[2:]); err != nil || flags.NArg() != 0 {
		return 2
	}
	host := args[0]
	event := args[1]
	if cfg.GatewayURL == "" || cfg.KeyFile == "" {
		bindingPath, err := hooks.ResolveBindingFilePath("", os.Getenv)
		if err != nil {
			return reportError(stderr, err)
		}
		resolvedProfile := resolveHostProfileDir(host, profileDir)
		_, entry, found, err := hooks.ReadHookBinding(bindingPath, host, resolvedProfile)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return reportError(stderr, err)
		}
		if err == nil && found {
			cfg.GatewayURL = firstNonempty(cfg.GatewayURL, entry.GatewayURL)
			cfg.KeyFile = firstNonempty(cfg.KeyFile, entry.KeyFile)
		}
	}
	if cfg.GatewayURL == "" || cfg.KeyFile == "" {
		if runtime, err := readRuntimeNoCWD(""); err == nil {
			cfg.GatewayURL = firstNonempty(cfg.GatewayURL, runtime.GatewayURL)
			cfg.KeyFile = firstNonempty(cfg.KeyFile, runtime.agentKeyFile(hooks.CanonicalHost(host)))
		}
	}
	return reportError(stderr, hooks.Run(ctx, host, event, stdin, stdout, cfg))
}
