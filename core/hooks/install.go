package hooks

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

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
	Previews      []agents.EditPreview
	Applied       bool
	RetainedHooks []RetainedHook `json:"retained_hooks,omitempty"`
}

func InstallHostConfig(opts InstallOptions) (InstallResult, error)   { return editHost(opts, false) }
func UninstallHostConfig(opts InstallOptions) (InstallResult, error) { return editHost(opts, true) }

const marker = "memlane-hook"

// DefaultConflictPolicy is retained for dev sync-hooks.
func DefaultConflictPolicy(string) agents.ConflictPolicy { return agents.ConflictPolicy{} }

func editHost(opts InstallOptions, remove bool) (InstallResult, error) {
	host := CanonicalHost(opts.Host)
	result := InstallResult{Host: host}
	if host == "" || !filepath.IsAbs(opts.ProfileDir) {
		return result, errors.New("invalid host or profile directory")
	}
	spec := hostSpecs[host]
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
	hookPath := filepath.Join(opts.ProfileDir, spec.hooksFile)
	reportRetained := func(event string) {
		hook := RetainedHook{Path: hookPath, Event: event}
		if remove && !slices.Contains(result.RetainedHooks, hook) {
			result.RetainedHooks = append(result.RetainedHooks, hook)
		}
	}
	err := add(jsonPreview(hookPath, remove, func(doc object) error {
		edit := hookEdit{host: host, opts: opts, retained: reportRetained}
		if opts.HomeDir != "" {
			edit.boundBinary = boundHookBinary(opts.HomeDir, host, opts.ProfileDir)
		}
		if host == HostAntigravity {
			return edit.antigravity(doc, remove)
		}
		return edit.grouped(doc, remove)
	}))
	if err != nil {
		return result, err
	}
	editMCP := func(path string) error {
		return add(jsonPreview(path, remove, func(doc object) error {
			return editMCPServersJSON(doc, opts, remove)
		}))
	}
	switch host {
	case HostCodex, HostTraeX:
		err = add(tomlPreview(filepath.Join(opts.ProfileDir, spec.mcpFile), host, opts, remove))
	case HostAntigravity:
		err = editMCP(filepath.Join(opts.ProfileDir, spec.mcpFile))
	case HostTraeIDE:
		if mcpPath := strings.TrimSpace(opts.MCPConfigPath); mcpPath != "" {
			if !filepath.IsAbs(mcpPath) {
				return result, errors.New("absolute MCP config path required")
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

func managedServer(entry any) bool {
	server, _ := entry.(object)
	return server["_memlane_managed"] == marker && server["url"] == nil && server["serverUrl"] == nil
}

func jsonPreview(path string, skipMissing bool, mutate func(object) error) (agents.EditPreview, error) {
	preview, err := agents.PreviewJSONEdit(path, mutate, "edit managed Memlane integration")
	if !errors.Is(err, os.ErrNotExist) {
		return preview, err
	}
	if skipMissing {
		return agents.EditPreview{}, nil
	}
	doc := object{}
	if err := mutate(doc); err != nil {
		return agents.EditPreview{}, err
	}
	return formattedJSONPreview(path, nil, doc, "add managed Memlane integration")
}

func formattedJSONPreview(path string, before []byte, doc object, summary string) (agents.EditPreview, error) {
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return agents.EditPreview{}, err
	}
	return filePreview(path, before, append(data, '\n'), summary), nil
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

func nonDefaultProfileArg(host, profileDir, homeDir string) string {
	home := strings.TrimSpace(homeDir)
	if home == "" {
		return ""
	}
	defaultDir := agents.DefaultProfileDir(cmp.Or(hostSpecs[host].discoveryKind, host), agents.DiscoveryOptions{Home: home})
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

func tomlPreview(path, host string, opts InstallOptions, remove bool) (agents.EditPreview, error) {
	raw, err := agents.SafeReadFile(path, 1<<20)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return agents.EditPreview{}, err
	}
	table := []string{"mcp_servers", "memlane"}
	doc, err := agents.ParseTOML(raw)
	if err != nil {
		return agents.EditPreview{}, err
	}
	servers, err := configGroup(doc, "mcp_servers", false)
	if err != nil {
		return agents.EditPreview{}, err
	}
	var edits []agents.TOMLChange
	if old, exists := servers["memlane"]; exists {
		switch {
		case managedServer(old) && remove:
			edits = append(edits, agents.DeleteTable(table), agents.DeleteKey(table[:1], "memlane"))
		case !managedServer(old) && !remove:
			return agents.EditPreview{}, errMCPNameConflict
		}
	}
	if !remove {
		if host == HostCodex {
			edits = append(edits, agents.SetKey([]string{"features"}, "hooks", true))
		}
		edits = append(edits,
			agents.SetKey(table, "command", opts.BinaryPath),
			agents.SetKey(table, "args", mcpStdioArgs(opts)),
			agents.SetKey(table, "_memlane_managed", marker),
		)
	}
	if len(edits) == 0 {
		return agents.EditPreview{}, nil
	}
	return agents.PreviewTOMLEdit(path, raw, edits, "edit managed Memlane integration")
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
