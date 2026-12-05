package hooks

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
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
	kind := discoveryHost(host)
	policy := DefaultConflictPolicy(opts.BinaryPath)
	if opts.ConflictPolicy != nil {
		policy = *opts.ConflictPolicy
	}
	policy.HookBinaryPath = cmp.Or(policy.HookBinaryPath, opts.BinaryPath)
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
		path = filepath.Join(opts.ProfileDir, "cli", "hooks.json")
	}
	err = editHooks(path, remove)
	if err == nil && host == HostTraeX {
		err = editHooks(filepath.Join(opts.ProfileDir, "hooks.json"), true)
	}
	if err != nil {
		return result, err
	}
	editMCP := func(path string) error {
		return add(jsonPreview(path, remove, func(doc object) error { return editMCPServersJSON(doc, opts, remove) }))
	}
	switch host {
	case HostCodex, HostTraeX:
		name := "config.toml"
		if host == HostTraeX {
			name = "traecli.toml"
		}
		err = add(tomlPreview(filepath.Join(opts.ProfileDir, name), host, opts, remove))
	case HostAntigravity:
		err = editMCP(filepath.Join(opts.ProfileDir, "mcp_config.json"))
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
			err = editMCP(mcpPath)
		}
	}
	if err != nil {
		return result, err
	}
	result.Previews = previews
	return finishInstall(result, opts.Apply, remove)
}

func finishInstall(result InstallResult, apply, remove bool) (InstallResult, error) {
	if !apply {
		return result, nil
	}
	var err error
	if result.Host == HostPi {
		err = applyPiPreview(result, remove)
	} else {
		err = ApplyHostInstallPreview(result.Previews)
	}
	result.Applied = err == nil
	return result, err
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
		return formattedJSONPreview(path, nil, doc, "add managed Memlane integration")
	}
	if err != nil {
		return agents.EditPreview{}, err
	}
	return agents.PreviewJSONEdit(path, mutate, "edit managed Memlane integration")
}

func formattedJSONPreview(path string, before []byte, doc object, summary string) (agents.EditPreview, error) {
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return agents.EditPreview{}, err
	}
	return filePreview(path, before, append(data, '\n'), summary), nil
}

func newPreview(path string, data []byte) agents.EditPreview {
	return filePreview(path, nil, data, "add managed Memlane integration")
}

func sameFileContent(a, b []byte) bool {
	return (a == nil) == (b == nil) && bytes.Equal(a, b)
}

func filePreview(path string, before, after []byte, summary string) agents.EditPreview {
	return agents.EditPreview{
		Path: path, Before: before, After: after, Summary: summary,
		BeforeSHA256: fmt.Sprintf("%x", sha256.Sum256(before)),
		AfterSHA256:  fmt.Sprintf("%x", sha256.Sum256(after)),
		Changed:      !sameFileContent(before, after),
	}
}

func discoveryHost(host string) string {
	if host == HostTraeIDE {
		return agents.HostTraeIDE
	}
	return host
}

func nonDefaultProfileArg(host, profileDir, homeDir string) string {
	home := strings.TrimSpace(homeDir)
	if home == "" {
		return ""
	}
	defaultDir := agents.DefaultProfileDir(discoveryHost(host), agents.DiscoveryOptions{Home: home})
	profile := canonicalProfile(profileDir)
	if profile == canonicalProfile(defaultDir) {
		return ""
	}
	return profile
}

func mcpStdioArgs(opts InstallOptions) []any {
	host := CanonicalHost(opts.Host)
	args := []any{"mcp", "--host", host}
	if profileArg := nonDefaultProfileArg(host, opts.ProfileDir, opts.HomeDir); profileArg != "" {
		args = append(args, "--profile", profileArg)
	}
	return args
}

var errMCPNameConflict = errors.New("MCP server named memlane already exists")

func editMCPServersJSON(doc object, opts InstallOptions, remove bool) error {
	servers, err := configGroup(doc, "mcpServers", !remove)
	if err != nil || servers == nil {
		return err
	}
	for _, key := range legacyNames {
		delete(servers, key)
	}
	if old, exists := servers["memlane"]; exists && !managedServer(old) {
		if remove {
			return nil
		}
		return errMCPNameConflict
	}
	if remove {
		delete(servers, "memlane")
	} else {
		servers["memlane"] = object{"command": opts.BinaryPath, "args": mcpStdioArgs(opts), "_memlane_managed": marker}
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
	servers, _ := doc["mcpServers"].(object)
	for _, name := range slices.Sorted(maps.Keys(servers)) {
		entry := servers[name]
		fields, _ := entry.(object)
		if managedServer(entry) || fields["disabled"] == true || fields["enabled"] == false {
			continue
		}
		blob, _ := json.Marshal(entry)
		text := strings.ToLower(name + " " + string(blob))
		matches := func(marker string) bool {
			return marker != "" && strings.Contains(text, strings.ToLower(marker))
		}
		if !slices.ContainsFunc(policy.ManagedMarkers, matches) && slices.ContainsFunc(policy.ConflictKeywords, matches) {
			return &agents.ConflictFinding{
				Tier: agents.TierThirdPartyConflict, Action: agents.ActionBlock,
				HostKind: hostKind, Surface: "mcp_server", EntryName: name, ConfigPath: path, Blocked: true,
			}, nil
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
		quoted := make([]string, 0, len(args))
		for _, item := range args {
			raw, _ := json.Marshal(item)
			quoted = append(quoted, string(raw))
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
	deleteEntry := func(group, name string) {
		edits = append(edits, agents.DeleteTable([]string{group, name}), agents.DeleteKey([]string{group}, name))
	}
	for _, name := range legacyNames {
		if _, exists := servers[name]; exists {
			deleteEntry("mcp_servers", name)
		}
	}
	if old, exists := servers["memlane"]; exists {
		switch {
		case managedServer(old) && remove:
			deleteEntry("mcp_servers", "memlane")
		case !managedServer(old) && !remove:
			return agents.EditPreview{}, errMCPNameConflict
		}
	}
	if !remove {
		plugins, _ := doc["plugins"].(object)
		for _, name := range slices.Sorted(maps.Keys(plugins)) {
			if isLegacyPluginName(name) {
				deleteEntry("plugins", name)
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
		if err := agents.ApplyEditPreview(preview, 0o600); err != nil {
			return err
		}
	}
	return nil
}
