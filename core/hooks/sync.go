package hooks

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/zwhu/memlane/kit/agents"
)

type BoundAgent struct {
	ID, Kind, ProfileDir, KeyFile string
	Inactive                      bool
}

// SyncManagedIntegrations updates integrations already bound to this store.
func SyncManagedIntegrations(storeRoot, gatewayURL, binary string, discovery agents.DiscoveryOptions, registered []BoundAgent) error {
	home, env := discovery.Home, discovery.Environ
	if env == nil {
		env = os.Getenv
	}
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return err
		}
	}
	bindingPath, err := ResolveBindingFilePath(home, env)
	if err != nil {
		return err
	}
	file, _, _, err := ReadHookBinding(bindingPath, "", "")
	if errors.Is(err, ErrHookBindingMissing) {
		err = nil
	}
	_, boundRoot := CanonicalHookProfileKey(file.StoreRoot)
	_, store := CanonicalHookProfileKey(storeRoot)
	connected := false
	if err == nil && boundRoot != "" && boundRoot == store {
		stable, _, _ := ResolveStableHookBinary(binary, home, env)
		if info, err := os.Stat(stable); err != nil || !info.Mode().IsRegular() || info.Mode()&0111 == 0 {
			stable = ""
		}
		for host, profiles := range file.Hosts {
			if host == HostPi {
				continue
			}
			for profile, entry := range profiles {
				if _, statErr := os.Stat(profile); errors.Is(statErr, os.ErrNotExist) || retiredBinding(registered, host, profile, entry) {
					continue
				}
				connected = true
				if entry.HooksVersion >= ManagedHooksVersion {
					continue
				}
				target := entry.BinaryPath
				if stable != "" {
					target = stable
				}
				hostGateway := entry.GatewayURL
				if hostGateway == "" {
					hostGateway = file.GatewayURL
				}
				opts := InstallOptions{Host: host, ProfileDir: profile, HomeDir: home, BinaryPath: target,
					GatewayURL: hostGateway, KeyFile: entry.KeyFile, MCPConfigPath: DefaultHostMCPConfigPath(host, home)}
				policy := DefaultConflictPolicy(entry.BinaryPath)
				opts.ConflictPolicy = &policy
				err = errors.Join(err, syncBoundHost(bindingPath, storeRoot, file.GatewayURL, entry, opts))
			}
		}
	}
	profiles := map[string]bool{}
	_, defaultPi := CanonicalHookProfileKey(agents.DefaultProfileDir(agents.HostPi, discovery))
	profiles[defaultPi] = true
	for _, a := range registered {
		if a.Kind == HostPi && !a.Inactive {
			_, profile := CanonicalHookProfileKey(a.ProfileDir)
			profiles[profile] = true
		}
	}
	delete(profiles, "")
	for profile := range profiles {
		binding, _ := readManagedPiBinding(filepath.Join(piExtensionDir(profile), "host-binding.json"))
		boundURL, _ := binding["gateway_url"].(string)
		keyFile, _ := binding["token_file"].(string)
		if _, keyErr := boundKeyPath(storeRoot, keyFile); keyErr != nil || !agents.SameLoopbackGatewayURL(boundURL, gatewayURL) ||
			retiredBinding(registered, HostPi, profile, HookHostBinding{KeyFile: keyFile}) {
			continue
		}
		connected = true
		opts := InstallOptions{Host: HostPi, ProfileDir: profile, HomeDir: home, GatewayURL: gatewayURL, KeyFile: keyFile}
		result, previewErr := InstallHostConfig(opts)
		if previewErr == nil && piBindingMatches(result.piBinding.Before, gatewayURL, keyFile) {
			previewErr = ApplyHostInstallResult(result)
		}
		err = errors.Join(err, previewErr)
	}
	if connected {
		_, skillErr := InstallHostSkill(SkillInstallOptions{HomeDir: home})
		err = errors.Join(err, skillErr)
	}
	return err
}

func retiredBinding(registered []BoundAgent, host, profile string, entry HookHostBinding) bool {
	_, profile = CanonicalHookProfileKey(profile)
	retired := false
	for _, a := range registered {
		if CanonicalHost(a.Kind) != host {
			continue
		}
		_, agentProfile := CanonicalHookProfileKey(a.ProfileDir)
		if agentProfile != "" && agentProfile == profile || entry.AgentID != "" && entry.AgentID == a.ID ||
			entry.KeyFile != "" && agents.SameHookKeyFile(entry.KeyFile, a.KeyFile) {
			if !a.Inactive {
				return false
			}
			retired = true
		}
	}
	return retired
}

func syncBoundHost(bindingPath, storeRoot, gatewayURL string, entry HookHostBinding, opts InstallOptions) error {
	res, err := InstallHostConfig(opts)
	if err != nil || len(DisabledLegacyPlugins(res)) > 0 {
		return err
	}
	update := NewHookBindingUpdate(opts, entry.AgentID, ManagedHooksVersion)
	plan, err := PlanHookBindingUpsert(bindingPath, storeRoot, gatewayURL, []HookBindingUpdate{update}, false)
	if err != nil {
		return err
	}
	_, store := CanonicalHookProfileKey(storeRoot)
	_, boundRoot := CanonicalHookProfileKey(plan.Baseline.StoreRoot)
	if boundRoot == "" || boundRoot != store || plan.Baseline.Hosts[opts.Host][opts.ProfileDir] != entry {
		return ErrHookBindingChanged
	}
	_, err = plan.Apply(func() error { return ApplyHostInstallPreview(res.Previews) })
	return err
}
