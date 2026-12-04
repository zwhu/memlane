package hooks

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"syscall"

	"github.com/zwhu/memlane/kit/agents"
)

type InstallOptions struct {
	Host, ProfileDir, HomeDir, BinaryPath, GatewayURL, KeyFile string
	MCPConfigPath, StoreRoot                                   string
	Apply                                                      bool
	ConflictPolicy                                             *agents.ConflictPolicy
}

// DefaultHostMCPConfigPath returns an out-of-profile MCP config file path when
// a host stores its MCP server registry outside its hooks profile directory
// (for example TRAE CN IDE's User/mcp.json on macOS) and that directory exists.
func DefaultHostMCPConfigPath(host, home string) string {
	if CanonicalHost(host) != HostTraeIDE || runtime.GOOS != "darwin" || strings.TrimSpace(home) == "" {
		return ""
	}
	userDir := filepath.Join(home, "Library", "Application Support", "Trae CN", "User")
	info, err := os.Stat(userDir)
	if err != nil || !info.IsDir() {
		return ""
	}
	return filepath.Join(userDir, "mcp.json")
}

type InstallResult struct {
	piBinding     agents.EditPreview
	Host          string
	Blocked       bool
	Conflicts     *agents.ConflictReport
	Previews      []agents.EditPreview
	Applied       bool
	RetainedHooks []RetainedHook `json:"retained_hooks,omitempty"`
}

var ErrConflictBlocked = errors.New("third-party Cognee integration blocks host configuration")

func InstallHostConfig(opts InstallOptions) (InstallResult, error)   { return editHost(opts, false) }
func UninstallHostConfig(opts InstallOptions) (InstallResult, error) { return editHost(opts, true) }

const marker = "memlane-hook"

var legacyMarketplace = regexp.MustCompile(`^cognee@memlane-[a-f0-9]{12}-[a-f0-9]{20}$`)
var legacyNames = []string{"memlane-cognee", "memlane_cognee", "memlane-memory"}

// DefaultConflictPolicy checks a hook profile for managed and third-party integrations.
func DefaultConflictPolicy(binaryPath string) agents.ConflictPolicy {
	return agents.ConflictPolicy{
		ManagedMarkers:   []string{"memlane-cognee", "memlane_cognee", "memlane-memory", "memlane hook", "memlane", "managed-marketplaces/trae_ide-"},
		ConflictKeywords: []string{"cognee"},
		HookBinaryPath:   binaryPath,
	}
}

func editHost(opts InstallOptions, remove bool) (InstallResult, error) {
	host := CanonicalHost(opts.Host)
	result := InstallResult{Host: host}
	if host == "" || !filepath.IsAbs(opts.ProfileDir) {
		return result, errors.New("invalid host or profile directory")
	}
	kind := host
	if host == HostTraeIDE {
		kind = agents.HostTraeIDE
	}
	policy := DefaultConflictPolicy(opts.BinaryPath)
	if opts.ConflictPolicy != nil {
		policy = *opts.ConflictPolicy
	}
	if policy.HookBinaryPath == "" {
		policy.HookBinaryPath = opts.BinaryPath
	}
	report, err := agents.ScanHostConflicts(agents.DetectedHost{Kind: kind, ProfileDir: opts.ProfileDir}, policy)
	result.Conflicts, result.Blocked = &report, report.Blocked
	if err != nil {
		return result, err
	}
	if report.Blocked && !remove {
		return result, ErrConflictBlocked
	}
	if !remove {
		if err := ValidateGatewayURL(opts.GatewayURL); err != nil {
			return result, err
		}
		if !filepath.IsAbs(opts.KeyFile) || host != HostPi && !filepath.IsAbs(opts.BinaryPath) {
			return result, errors.New("absolute executable and key paths required")
		}
	}
	if host == HostPi {
		return editPiExtension(opts, result, remove)
	}
	var previews []agents.EditPreview
	add := func(p agents.EditPreview, err error) error {
		if err == nil && p.Changed {
			previews = append(previews, p)
		}
		return err
	}
	editHooks := func(path string, removeFromFile bool) error {
		reportRetained := func(event string) {
			if !remove {
				return
			}
			hook := RetainedHook{Path: path, Event: event}
			if !slices.Contains(result.RetainedHooks, hook) {
				result.RetainedHooks = append(result.RetainedHooks, hook)
			}
		}
		return add(jsonPreview(path, removeFromFile, func(doc object) error {
			edit := hookEdit{host: host, opts: opts, retained: reportRetained}
			if host == HostAntigravity {
				return edit.antigravity(doc, removeFromFile)
			}
			return edit.grouped(doc, removeFromFile)
		}))
	}
	path := filepath.Join(opts.ProfileDir, "hooks.json")
	if host == HostTraeX {
		err = editHooks(filepath.Join(opts.ProfileDir, "cli", "hooks.json"), remove)
		if err == nil {
			// Remove old entries from the deprecated root file without creating it.
			err = editHooks(path, true)
		}
	} else {
		err = editHooks(path, remove)
	}
	if err != nil {
		return result, err
	}
	switch host {
	case HostCodex, HostTraeX:
		name := "config.toml"
		if host == HostTraeX {
			name = "traecli.toml"
		}
		err = add(tomlPreview(filepath.Join(opts.ProfileDir, name), host, opts, remove))
	case HostAntigravity:
		err = add(jsonPreview(filepath.Join(opts.ProfileDir, "mcp_config.json"), remove, func(doc object) error {
			return editMCPServersJSON(doc, opts, remove)
		}))
		if err == nil && !remove {
			err = add(antigravityLegacyPluginPreview(opts.ProfileDir))
		}
	case HostTraeIDE:
		if mcpPath := strings.TrimSpace(opts.MCPConfigPath); mcpPath != "" {
			if !filepath.IsAbs(mcpPath) {
				return result, errors.New("absolute MCP config path required")
			}
			if !remove {
				if conflict, scanErr := scanExtraMCPConflict(mcpPath, kind, policy); scanErr != nil {
					return result, scanErr
				} else if conflict != nil {
					result.Conflicts.ThirdPartyConflicts = append(result.Conflicts.ThirdPartyConflicts, *conflict)
					result.Conflicts.Blocked = true
					result.Blocked = true
					return result, ErrConflictBlocked
				}
			}
			err = add(jsonPreview(mcpPath, remove, func(doc object) error {
				return editMCPServersJSON(doc, opts, remove)
			}))
		}
	}
	if err != nil {
		return result, err
	}
	result.Previews = previews
	if !opts.Apply {
		return result, nil
	}
	if err := ApplyHostInstallPreview(previews); err != nil {
		return result, err
	}
	result.Applied = true
	return result, nil
}

func applyHostPreview(preview agents.EditPreview) error {
	return agents.ApplyEditPreview(preview, 0o600)
}

func configGroup(doc object, key string, create bool) (object, error) {
	if val, ok := doc[key]; ok {
		group, ok := val.(object)
		if !ok {
			return nil, fmt.Errorf("invalid %s configuration", key)
		}
		return group, nil
	}
	if !create {
		return nil, nil
	}
	group := object{}
	doc[key] = group
	return group, nil
}

func antigravityLegacyPluginPreview(profileDir string) (agents.EditPreview, error) {
	installedDirs := map[string]bool{}
	for _, name := range legacyNames {
		_, err := os.Lstat(filepath.Join(profileDir, "plugins", name))
		if err == nil {
			installedDirs[name] = true
		} else if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			return agents.EditPreview{}, err
		}
	}
	configPath := filepath.Join(profileDir, "config.json")
	if _, err := agents.SafeReadFile(configPath, 1<<20); errors.Is(err, os.ErrNotExist) {
		if len(installedDirs) == 0 {
			return agents.EditPreview{}, nil
		}
	} else if err != nil {
		return agents.EditPreview{}, err
	}
	return jsonPreview(configPath, false, func(doc object) error {
		plugins, err := configGroup(doc, "plugins", len(installedDirs) > 0)
		if err != nil || plugins == nil {
			return err
		}
		for _, name := range legacyNames {
			if installedDirs[name] {
				if entry, ok := plugins[name].(object); ok {
					entry["enabled"] = false
				} else {
					plugins[name] = object{"enabled": false}
				}
			} else {
				delete(plugins, name)
			}
		}
		return nil
	})
}

func managedServer(entry any) bool {
	server, _ := entry.(object)
	return server["_memlane_managed"] == marker || server["managed_by"] == "memlane"
}

func jsonPreview(path string, remove bool, mutate func(object) error) (agents.EditPreview, error) {
	_, err := agents.SafeReadFile(path, 1<<20)
	if errors.Is(err, os.ErrNotExist) {
		if remove {
			return agents.EditPreview{}, nil
		}
		doc := object{}
		if err := mutate(doc); err != nil {
			return agents.EditPreview{}, err
		}
		data, err := json.MarshalIndent(doc, "", "  ")
		if err != nil {
			return agents.EditPreview{}, err
		}
		return newPreview(path, append(data, '\n')), nil
	}
	if err != nil {
		return agents.EditPreview{}, err
	}
	return agents.PreviewJSONEdit(path, mutate, "edit managed Memlane integration")
}

func newPreview(path string, data []byte) agents.EditPreview {
	return agents.EditPreview{Path: path, After: data, BeforeSHA256: fmt.Sprintf("%x", sha256.Sum256(nil)), AfterSHA256: fmt.Sprintf("%x", sha256.Sum256(data)), Changed: true, Summary: "add managed Memlane integration"}
}

func nonDefaultProfileArg(host, profileDir, homeDir string) string {
	home := strings.TrimSpace(homeDir)
	if home == "" {
		return ""
	}
	kind := host
	if kind == HostTraeIDE {
		kind = agents.HostTraeIDE
	}
	defaultDir := agents.DefaultProfileDir(kind, agents.DiscoveryOptions{Home: home})
	_, canonicalProfile := CanonicalHookProfileKey(profileDir)
	_, canonicalDefault := CanonicalHookProfileKey(defaultDir)
	if canonicalProfile == "" || canonicalProfile == canonicalDefault {
		return ""
	}
	return canonicalProfile
}

func mcpStdioArgs(opts InstallOptions) []any {
	host := CanonicalHost(opts.Host)
	args := []any{"mcp", "--host", host}
	if profileArg := nonDefaultProfileArg(host, opts.ProfileDir, opts.HomeDir); profileArg != "" {
		args = append(args, "--profile", profileArg)
	}
	return args
}

func editMCPServersJSON(doc object, opts InstallOptions, remove bool) error {
	servers, err := configGroup(doc, "mcpServers", !remove)
	if err != nil || servers == nil {
		return err
	}
	for _, key := range legacyNames {
		delete(servers, key)
	}
	if old, ok := servers["memlane"]; ok {
		if !managedServer(old) {
			if remove {
				return nil
			}
			return errors.New("MCP server named memlane already exists")
		}
		delete(servers, "memlane")
	}
	if !remove {
		servers["memlane"] = object{
			"command":          opts.BinaryPath,
			"args":             mcpStdioArgs(opts),
			"_memlane_managed": marker,
		}
	}
	return nil
}

func scanExtraMCPConflict(path, hostKind string, policy agents.ConflictPolicy) (*agents.ConflictFinding, error) {
	raw, err := agents.SafeReadFile(path, 1<<20)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil
	}
	doc, err := agents.ParseJSONC(raw)
	if err != nil {
		return nil, err
	}
	servers, ok := doc["mcpServers"].(object)
	if !ok {
		return nil, nil
	}
	names := make([]string, 0, len(servers))
	for name := range servers {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		entry := servers[name]
		if managedServer(entry) {
			continue
		}
		if entryObj, ok := entry.(object); ok {
			if disabled, ok := entryObj["disabled"].(bool); ok && disabled {
				continue
			}
			if enabled, ok := entryObj["enabled"].(bool); ok && !enabled {
				continue
			}
		}
		blob, _ := json.Marshal(entry)
		text := strings.ToLower(name + " " + string(blob))
		isManaged := false
		for _, m := range policy.ManagedMarkers {
			if m != "" && strings.Contains(text, strings.ToLower(m)) {
				isManaged = true
				break
			}
		}
		if isManaged {
			continue
		}
		for _, kw := range policy.ConflictKeywords {
			if kw != "" && strings.Contains(text, strings.ToLower(kw)) {
				return &agents.ConflictFinding{
					Tier:       agents.TierThirdPartyConflict,
					Action:     agents.ActionBlock,
					HostKind:   hostKind,
					Surface:    "mcp_server",
					EntryName:  name,
					ConfigPath: path,
					Blocked:    true,
				}, nil
			}
		}
	}
	return nil, nil
}

func tomlPreview(path, host string, opts InstallOptions, remove bool) (agents.EditPreview, error) {
	raw, err := agents.SafeReadFile(path, 1<<20)
	missing := errors.Is(err, os.ErrNotExist)
	if err != nil && !missing {
		return agents.EditPreview{}, err
	}
	table := []string{"mcp_servers", "memlane"}
	args := mcpStdioArgs(opts)
	if missing {
		if remove {
			return agents.EditPreview{}, nil
		}
		prefix := ""
		if host == HostCodex {
			prefix = "[features]\nhooks = true\n\n"
		}
		quoted := make([]string, len(args))
		for i, item := range args {
			rawItem, err := json.Marshal(item)
			if err != nil {
				return agents.EditPreview{}, err
			}
			quoted[i] = string(rawItem)
		}
		data := []byte(fmt.Sprintf("%s[mcp_servers.memlane]\ncommand = %q\nargs = [%s]\n_memlane_managed = %q\n", prefix, opts.BinaryPath, strings.Join(quoted, ", "), marker))
		if _, err := agents.ParseTOML(data); err != nil {
			return agents.EditPreview{}, err
		}
		return newPreview(path, data), nil
	}
	doc, err := agents.ParseTOML(raw)
	if err != nil {
		return agents.EditPreview{}, err
	}
	servers, err := configGroup(doc, "mcp_servers", false)
	if err != nil {
		return agents.EditPreview{}, err
	}
	var edits []agents.TOMLChange
	for _, name := range legacyNames {
		if _, exists := servers[name]; exists {
			edits = append(edits, agents.DeleteTable([]string{"mcp_servers", name}), agents.DeleteKey([]string{"mcp_servers"}, name))
		}
	}
	if old, exists := servers["memlane"]; exists {
		if managedServer(old) {
			if remove {
				edits = append(edits, agents.DeleteTable(table), agents.DeleteKey([]string{"mcp_servers"}, "memlane"))
			}
		} else if !remove {
			return agents.EditPreview{}, errors.New("MCP server named memlane already exists")
		}
	}
	if !remove {
		if plugins, ok := doc["plugins"].(object); ok {
			names := make([]string, 0, len(plugins))
			for name := range plugins {
				names = append(names, name)
			}
			slices.Sort(names)
			for _, name := range names {
				if isLegacyPluginName(name) {
					edits = append(edits, agents.DeleteTable([]string{"plugins", name}), agents.DeleteKey([]string{"plugins"}, name))
				}
			}
		}
		if host == HostCodex {
			edits = append(edits, agents.SetKey([]string{"features"}, "hooks", true))
		}
		edits = append(edits,
			agents.DeleteKey(table, "url"),
			agents.DeleteKey(table, "bearer_token_file"),
			agents.SetKey(table, "command", opts.BinaryPath),
			agents.SetKey(table, "args", args),
			agents.SetKey(table, "_memlane_managed", marker),
		)
	}
	if len(edits) == 0 {
		return agents.EditPreview{}, nil
	}
	return agents.PreviewTOMLEdit(path, edits, "edit managed Memlane integration")
}

// ReviewedFiles includes Pi's binding even when only an extension asset changes.
func (r InstallResult) ReviewedFiles() []agents.EditPreview {
	if len(r.Previews) > 0 && r.piBinding.Path != "" && !r.piBinding.Changed {
		return append(slices.Clone(r.Previews), r.piBinding)
	}
	return r.Previews
}

// ApplyHostInstallResult applies the reviewed edits, including Pi's binding check.
func ApplyHostInstallResult(result InstallResult) error {
	if result.Host == HostPi {
		return applyPiPreview(result, false)
	}
	return ApplyHostInstallPreview(result.Previews)
}

func isLegacyPluginName(name string) bool {
	base, _, _ := strings.Cut(name, "@")
	return slices.Contains(legacyNames, base) || legacyMarketplace.MatchString(name)
}

// DisabledLegacyPlugins reports plugins disabled or removed by the reviewed edits.
func DisabledLegacyPlugins(result InstallResult) []string {
	var names []string
	for _, preview := range result.Previews {
		parse := agents.ParseJSONC
		serverGroup := "mcpServers"
		if filepath.Ext(preview.Path) == ".toml" {
			parse, serverGroup = agents.ParseTOML, "mcp_servers"
		}
		before, _ := parse(preview.Before)
		after, _ := parse(preview.After)
		oldPlugins, _ := before["plugins"].(object)
		newPlugins, _ := after["plugins"].(object)
		oldServers, _ := before[serverGroup].(object)
		newServers, _ := after[serverGroup].(object)
		for _, name := range legacyNames {
			_, removed := oldServers[name]
			if _, kept := newServers[name]; removed && !kept {
				names = append(names, name)
			}
		}
		for name := range oldPlugins {
			if isLegacyPluginName(name) && newPlugins[name] == nil {
				names = append(names, name)
			}
		}
		for name, value := range newPlugins {
			oldPlugin, _ := oldPlugins[name].(object)
			newPlugin, _ := value.(object)
			if isLegacyPluginName(name) && oldPlugin["enabled"] != false && newPlugin["enabled"] == false {
				names = append(names, name)
			}
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// ApplyHostInstallPreview writes the reviewed host files with the same
// baseline checks as InstallHostConfig.
func ApplyHostInstallPreview(previews []agents.EditPreview) error {
	for _, preview := range previews {
		if err := applyHostPreview(preview); err != nil {
			return err
		}
	}
	return nil
}
