package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/zwhu/memlane/core/hooks"
	"github.com/zwhu/memlane/kit/agents"
)

func discoveryHost(host string) string {
	if host == hooks.HostTraeIDE {
		return agents.HostTraeIDE
	}
	return host
}

func resolveHostProfileDir(host, explicitProfile string) string {
	if trimmed := strings.TrimSpace(explicitProfile); trimmed != "" {
		return trimmed
	}
	kind := discoveryHost(hooks.CanonicalHost(host))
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
	flags := commandFlags("hook", stderr)
	var profileDir string
	flags.StringVar(&profileDir, "profile", "", "explicit host profile directory")
	flags.StringVar(&cfg.GatewayURL, "gateway-url", os.Getenv("MEMLANE_GATEWAY_URL"), "loopback gateway URL")
	flags.StringVar(&cfg.KeyFile, "key-file", os.Getenv("MEMLANE_AGENT_KEY_FILE"), "private agent key file")
	if ms, err := strconv.Atoi(os.Getenv("MEMLANE_HOOK_TIMEOUT_MS")); err == nil && ms > 0 && uint64(ms) <= uint64((1<<63-1)/time.Millisecond) {
		cfg.Timeout = time.Duration(ms) * time.Millisecond
	}
	flags.DurationVar(&cfg.Timeout, "timeout", cfg.Timeout, "gateway request timeout")
	flags.BoolVar(&cfg.Verbose, "verbose", false, "write redacted hook diagnostics")
	if ok, code := parseFlags(flags, args[2:], false); !ok {
		return code
	}
	var binding hooks.HookBindingFile
	host := args[0]
	event := args[1]
	if cfg.GatewayURL == "" || cfg.KeyFile == "" {
		bindingPath, err := hooks.ResolveBindingFilePath("", os.Getenv)
		if err != nil {
			return reportError(stderr, err)
		}
		resolvedProfile := resolveHostProfileDir(host, profileDir)
		file, entry, token, found, err := hooks.ResolveHookBinding(bindingPath, host, resolvedProfile)
		if err != nil && !errors.Is(err, hooks.ErrHookBindingMissing) {
			return reportError(stderr, err)
		}
		binding = file
		if err == nil && found {
			cfg.GatewayURL, cfg.KeyFile, cfg.KeyToken = entry.GatewayURL, entry.KeyFile, token
		}
	}
	if cfg.GatewayURL == "" || cfg.KeyFile == "" {
		runtime, err := readRuntimeNoCWD("")
		if err != nil && binding.StoreRoot != "" {
			return reportError(stderr, err)
		}
		if err == nil {
			keyFile := runtime.agentKeyFile(hooks.CanonicalHost(host))
			if binding.StoreRoot != "" {
				if !filepath.IsAbs(runtime.StoreRoot) {
					return reportError(stderr, errors.New("fallback runtime has no absolute store root"))
				}
				expected, bindingErr := canonicalizeExistingOrParent(binding.StoreRoot)
				actual, runtimeErr := canonicalizeExistingOrParent(runtime.StoreRoot)
				if err := errors.Join(bindingErr, runtimeErr); err != nil {
					return reportError(stderr, err)
				}
				if actual != expected {
					return reportError(stderr, errors.New("fallback runtime store does not match hook binding store"))
				}
				if !agents.SameLoopbackGatewayURL(runtime.GatewayURL, binding.GatewayURL) {
					return reportError(stderr, errors.New("fallback runtime gateway does not match hook binding gateway"))
				}
				cfg.KeyToken, err = hooks.ValidateBoundKeyFile(binding.StoreRoot, keyFile)
				if err != nil {
					return reportError(stderr, err)
				}
			}
			cfg.GatewayURL = runtime.GatewayURL
			cfg.KeyFile = keyFile
		}
	}
	return reportError(stderr, hooks.Run(ctx, host, event, stdin, stdout, cfg))
}
