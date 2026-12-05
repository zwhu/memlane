package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/zwhu/memlane"
	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/hooks"
	"github.com/zwhu/memlane/core/setup"
	"github.com/zwhu/memlane/internal/bootstrap"
	"github.com/zwhu/memlane/internal/setupcli"
	"github.com/zwhu/memlane/kit/agents"
	"github.com/zwhu/memlane/kit/daemon"
)

func runSetup(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		args = []string{"help"}
	}
	if args[0] == "migrate-v30" {
		return runMigrateV30(ctx, args[1:], stdout)
	}
	if args[0] == "uninstall" {
		return runUninstall(ctx, args[1:], stdout, stderr)
	}
	if handled, code := setupcli.DispatchIO(ctx, args, memlane.RuntimeAssets, setup.DefaultVersion, stdout, stderr); handled {
		return code
	}
	return reportError(stderr, fmt.Errorf("unknown setup command %q", args[0]))
}

type uninstalledHost struct {
	Host          string               `json:"host"`
	Applied       bool                 `json:"applied"`
	Files         []string             `json:"files"`
	RetainedHooks []hooks.RetainedHook `json:"retained_hooks,omitempty"`
}

func runUninstall(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("setup uninstall", flag.ContinueOnError)
	flags.SetOutput(stderr)
	path := flags.String("config", "", "runtime configuration")
	host := flags.String("host", "", "host to uninstall")
	dryRun := flags.Bool("dry-run", false, "preview the changes")
	apply := flags.Bool("apply", false, "stop runtime and apply changes")
	jsonOut := flags.Bool("json", false, "print JSON")
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		return 0
	} else if err != nil || flags.NArg() != 0 || *apply && *dryRun {
		return 2
	}
	configPath := firstNonempty(*path, os.Getenv("MEMLANE_DEV_RUNTIME_CONFIG"))
	if configPath == "" {
		var err error
		configPath, err = bootstrap.DefaultRuntimeConfig()
		if err != nil {
			return reportError(stderr, err)
		}
	}
	cfg, err := readRuntime(configPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) || *apply {
			return reportError(stderr, err)
		}
		if _, statErr := os.Lstat(cfg.Path); !errors.Is(statErr, os.ErrNotExist) {
			return reportError(stderr, err)
		}
		cfg.StoreRoot, err = bootstrap.ProspectiveStoreRoot(cfg.Path)
		if err != nil {
			return reportError(stderr, err)
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return reportError(stderr, err)
	}
	bindingPath, err := hooks.ResolveBindingFilePath(home, os.Getenv)
	if err != nil {
		return reportError(stderr, err)
	}
	binding, _, _, err := hooks.ReadHookBinding(bindingPath, "", "")
	if err != nil && !errors.Is(err, hooks.ErrHookBindingMissing) {
		return reportError(stderr, err)
	}
	selected := hooks.CanonicalHost(*host)
	if *host != "" && selected == "" {
		return reportError(stderr, errors.New("unknown uninstall host"))
	}
	piProfiles, err := uninstallPiProfiles(ctx, cfg)
	if err != nil {
		return reportError(stderr, err)
	}
	targets := uninstallHookTargets(home, selected, cfg.StoreRoot, binding, piProfiles)
	if *apply {
		for _, opts := range targets {
			if _, err := hooks.UninstallHostConfig(opts); err != nil {
				return reportError(stderr, err)
			}
		}
		if err := cfg.validateStore(); err != nil {
			return reportError(stderr, err)
		}
		s, err := daemon.InspectOwnerReadOnly(cfg.StoreRoot)
		if err != nil {
			return reportError(stderr, err)
		}
		if s.Locked {
			if err := stopOwner(ctx, cfg); err != nil {
				return reportError(stderr, err)
			}
		}
	}
	results := make([]uninstalledHost, 0, len(targets))
	count := 0
	for _, opts := range targets {
		opts.Apply = *apply
		out, err := hooks.UninstallHostConfig(opts)
		if err != nil {
			return reportError(stderr, err)
		}
		if *apply && len(binding.Hosts[hooks.CanonicalHost(opts.Host)]) != 0 {
			if _, err := hooks.RemoveHookBinding(bindingPath, opts.Host, opts.ProfileDir); err != nil {
				return reportError(stderr, err)
			}
		}
		item := uninstalledHost{
			Host: out.Host, Applied: out.Applied, Files: make([]string, 0, len(out.Previews)),
			RetainedHooks: out.RetainedHooks,
		}
		if !*jsonOut {
			for _, hook := range item.RetainedHooks {
				fmt.Fprintf(stderr, "Retained Hook with uncertain Memlane ownership in %s (%s %s). Review it in the host configuration.\n", hook.Path, item.Host, hook.Event)
			}
		}
		for _, p := range out.Previews {
			item.Files = append(item.Files, p.Path)
		}
		count += len(item.Files)
		results = append(results, item)
	}
	if *apply {
		binding, _, _, err = hooks.ReadHookBinding(bindingPath, "", "")
		if err != nil && !errors.Is(err, hooks.ErrHookBindingMissing) {
			return reportError(stderr, err)
		}
		if !hasRemainingSkillBinding(home, binding, piProfiles) {
			skill, err := hooks.UninstallHostSkill(hooks.SkillInstallOptions{HomeDir: home})
			if err != nil {
				return reportError(stderr, err)
			}
			if skill.Action == "removed" {
				count++
			}
		}
	}
	storePath := setupcli.SanitizeString(cfg.StoreRoot, home)
	summary := fmt.Sprintf("Memlane configuration files affected: %d", count)
	if storePath != "" {
		summary += "\nPreserved memory library: " + storePath
	}
	return printResult(stdout, stderr, *jsonOut, summary,
		map[string]any{"schema_version": 1, "applied": *apply, "store_root": storePath, "hosts": results})
}

func uninstallPiProfiles(ctx context.Context, cfg runtimeConfig) ([]string, error) {
	var profiles []string
	path := filepath.Join(cfg.StoreRoot, "memlane.sqlite3")
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return profiles, nil
	}
	if err := validateNativeStoreFiles(cfg.StoreRoot, cfg.Path); err != nil {
		return nil, err
	}
	registered, err := domain.ListStoredAgents(ctx, path)
	for _, a := range registered {
		if a.Kind == hooks.HostPi && a.HostProfile != "" {
			profiles = append(profiles, a.HostProfile)
		}
	}
	return profiles, err
}

func uninstallHookTargets(home, selected, storeRoot string, binding hooks.HookBindingFile, piProfiles []string) []hooks.InstallOptions {
	var targets []hooks.InstallOptions
	seen := make(map[[2]string]bool)
	add := func(host, profile, binary string) {
		_, canonical := hooks.CanonicalHookProfileKey(profile)
		key := [2]string{host, canonical}
		if host == "" || canonical == "" || seen[key] ||
			host == hooks.HostPi && hooks.PiBindingUsesOtherStore(profile, storeRoot) {
			return
		}
		seen[key] = true
		targets = append(targets, hooks.InstallOptions{
			Host: host, ProfileDir: profile, HomeDir: home, BinaryPath: binary,
			MCPConfigPath: hooks.DefaultHostMCPConfigPath(host, home), StoreRoot: storeRoot,
		})
	}
	for _, host := range slices.Sorted(maps.Keys(binding.Hosts)) {
		if selected != "" && host != selected {
			continue
		}
		for _, profile := range slices.Sorted(maps.Keys(binding.Hosts[host])) {
			add(host, profile, binding.Hosts[host][profile].BinaryPath)
		}
	}
	if selected == "" || selected == hooks.HostPi {
		for _, profile := range piProfiles {
			add(hooks.HostPi, profile, "")
		}
	}
	discovery := agents.DiscoveryOptions{Home: home}
	if selected != "" {
		kind := selected
		if kind == hooks.HostTraeIDE {
			kind = agents.HostTraeIDE
		}
		add(selected, agents.DefaultProfileDir(kind, discovery), "")
	} else {
		for _, item := range agents.DetectHosts(discovery) {
			if item.ProfileFound {
				add(hooks.CanonicalHost(item.Kind), item.ProfileDir, "")
			}
		}
	}
	return targets
}

func hasRemainingSkillBinding(home string, binding hooks.HookBindingFile, piProfiles []string) bool {
	for host, profiles := range binding.Hosts {
		if hooks.CanonicalHost(host) != "" && len(profiles) != 0 {
			return true
		}
	}
	profile := agents.DefaultProfileDir(agents.HostPi, agents.DiscoveryOptions{Home: home})
	for _, dir := range append(slices.Clone(piProfiles), profile) {
		if _, installed, repair := hooks.InspectPiExtension(dir); installed || repair {
			return true
		}
	}
	return false
}
