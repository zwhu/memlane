package gateway

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/gateway/recall"
	"github.com/zwhu/memlane/core/hooks"
	"github.com/zwhu/memlane/kit/agents"
)

type agentView struct {
	ID            string             `json:"id"`
	Kind          string             `json:"kind"`
	Name          string             `json:"name"`
	PrincipalID   string             `json:"principal_id"`
	DefaultAccess domain.AccessLevel `json:"default_access"`
	Archived      bool               `json:"archived"`
	RetiredAt     string             `json:"retired_at,omitempty"`
}

func publicAgent(a domain.Agent) agentView {
	return agentView{a.ID, a.Kind, a.Name, a.PrincipalID, a.DefaultAccess, a.Archived, a.RetiredAt}
}

func (s *Server) listAgents(w http.ResponseWriter, r *http.Request) {
	var registered []domain.Agent
	var err error
	if s.cfg.Unified != nil {
		registered, err = s.cfg.Unified.ListAgents(r.Context(), true)
	} else {
		registered, err = s.cfg.Store.ListAgents(r.Context(), true)
	}
	if err != nil {
		writeDomainError(w, err)
		return
	}
	out := make([]agentView, 0, len(registered))
	for _, a := range registered {
		out = append(out, publicAgent(a))
	}
	writeJSON(w, 200, map[string]any{"detected_hosts": agents.DetectHosts(s.cfg.DiscoveryOptions), "registered_agents": out})
}

func (s *Server) connectAgent(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ID               string `json:"id"`
		AgentID          string `json:"agent_id"`
		Kind             string `json:"kind"`
		Name             string `json:"name"`
		PrincipalID      string `json:"principal_id"`
		KeyFile          string `json:"key_file"`
		ControlTokenFile string `json:"control_token_file"`
		HostProfile      string `json:"host_profile"`
		Reconcile        bool   `json:"reconcile"`
	}
	if !decodeJSON(w, r, s.cfg.MaxBodyBytes, &in) {
		return
	}
	if in.ID == "" {
		in.ID = in.AgentID
	}
	if in.ID == "" {
		in.ID = rand.Text()
	}
	if strings.ContainsAny(in.ID, "/\\") || strings.TrimSpace(in.ID) != in.ID {
		writeDomainError(w, domain.ErrInvalidArgument)
		return
	}
	if in.Name == "" {
		in.Name = in.Kind
		if in.Name == "" {
			in.Name = in.ID
		}
	}
	a := domain.Agent{ID: in.ID, Kind: in.Kind, Name: in.Name, PrincipalID: in.PrincipalID, KeyFile: in.KeyFile,
		ControlTokenFile: in.ControlTokenFile, HostProfile: in.HostProfile, DefaultAccess: domain.AccessNone}
	s.registryMu.Lock()
	defer s.registryMu.Unlock()
	if in.Reconcile {
		existing, err := s.cfg.Store.GetAgent(r.Context(), in.ID)
		if errors.Is(err, domain.ErrNotFound) {
			existing, err = s.findConnectionAgent(r.Context(), a)
		}
		switch {
		case err == nil:
			if existing.Kind != in.Kind || existing.Archived || strings.TrimSpace(existing.RetiredAt) != "" {
				writeDomainError(w, domain.ErrConflict)
				return
			}
			origKeyFile, origHostProfile := existing.KeyFile, existing.HostProfile
			if keyFile := strings.TrimSpace(in.KeyFile); keyFile != "" {
				if _, ok := agents.ValidPrivateKeyFile(keyFile); !ok {
					writeDomainError(w, domain.ErrInvalidArgument)
					return
				}
				existing.KeyFile = keyFile
			}
			if hostProfile := strings.TrimSpace(in.HostProfile); hostProfile != "" {
				if !filepath.IsAbs(hostProfile) {
					writeDomainError(w, domain.ErrInvalidArgument)
					return
				}
				existing.HostProfile = hostProfile
			}
			if err := s.cfg.Store.UpsertAgent(r.Context(), existing); err != nil {
				writeDomainError(w, err)
				return
			}
			if existing.KeyFile != origKeyFile || existing.HostProfile != origHostProfile {
				s.clearHookErrorForAgent(existing.ID)
			}
			writeJSON(w, 200, publicAgent(existing))
			return
		case !errors.Is(err, domain.ErrNotFound):
			writeDomainError(w, err)
			return
		}
	}
	if err := s.cfg.Store.ConnectAgent(r.Context(), a); err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, 201, publicAgent(a))
}

func (s *Server) findConnectionAgent(ctx context.Context, target domain.Agent) (domain.Agent, error) {
	registered, err := s.cfg.Store.ListAgents(ctx, false)
	if err != nil {
		return domain.Agent{}, err
	}
	_, profile := hooks.CanonicalHookProfileKey(target.HostProfile)
	_, key := hooks.CanonicalHookProfileKey(target.KeyFile)
	var match domain.Agent
	for _, a := range registered {
		_, agentProfile := hooks.CanonicalHookProfileKey(a.HostProfile)
		_, agentKey := hooks.CanonicalHookProfileKey(a.KeyFile)
		if a.RetiredAt == "" && a.Kind == target.Kind && (profile != "" && agentProfile == profile || key != "" && agentKey == key) {
			if match.ID != "" {
				return domain.Agent{}, domain.ErrConflict
			}
			match = a
		}
	}
	if match.ID == "" {
		return match, domain.ErrNotFound
	}
	return match, nil
}

func (s *Server) retireAgent(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	s.registryMu.Lock()
	defer s.registryMu.Unlock()
	a, err := s.cfg.Store.GetAgent(ctx, r.PathValue("id"))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	if strings.TrimSpace(a.RetiredAt) == "" {
		a.RetiredAt = domain.NowUTCNS()
		if err := s.cfg.Store.UpsertAgent(ctx, a); err != nil {
			writeDomainError(w, err)
			return
		}
	}
	s.clearHookErrorForAgent(a.ID)
	writeJSON(w, 200, publicAgent(a))
}

type conflictFinding struct {
	Kind    string                `json:"host_kind"`
	Surface string                `json:"surface"`
	Name    string                `json:"entry_name"`
	Path    string                `json:"config_path"`
	Action  agents.ConflictAction `json:"action"`
	Blocked bool                  `json:"blocked"`
}

func appendFindings(out []conflictFinding, source []agents.ConflictFinding) []conflictFinding {
	for _, f := range source {
		out = append(out, conflictFinding{f.HostKind, f.Surface, f.EntryName, f.ConfigPath, f.Action, f.Blocked})
	}
	return out
}

func (s *Server) hookBinaryPath(hostKind, profileDir string) string {
	if s.cfg.HookBinaryPathFn != nil {
		if path := strings.TrimSpace(s.cfg.HookBinaryPathFn(hostKind, profileDir)); path != "" {
			return path
		}
	}
	return strings.TrimSpace(s.cfg.HookBinaryPath)
}

func (s *Server) agentConflicts(w http.ResponseWriter, r *http.Request) {
	in := struct {
		Kind string `json:"kind"`
	}{Kind: r.URL.Query().Get("kind")}
	if r.Method == http.MethodPost && r.ContentLength != 0 && !decodeJSON(w, r, s.cfg.MaxBodyBytes, &in) {
		return
	}
	opts := s.cfg.DiscoveryOptions
	if in.Kind != "" {
		opts.Kinds = agents.NormalizeKinds([]string{in.Kind})
		if len(opts.Kinds) == 0 {
			writeDomainError(w, domain.ErrInvalidArgument)
			return
		}
	}
	managed, thirdParty := []conflictFinding{}, []conflictFinding{}
	total, blocked := 0, false
	for _, host := range agents.DetectHosts(opts) {
		policy := *s.cfg.ConflictPolicy
		if path := s.hookBinaryPath(host.Kind, host.ProfileDir); path != "" {
			policy.HookBinaryPath = path
		}
		report, err := agents.ScanHostConflicts(host, policy)
		if err != nil {
			writeError(w, 500, "conflict_scan_failed", "host configuration could not be scanned")
			return
		}
		managed = appendFindings(managed, report.ManagedLegacy)
		thirdParty = appendFindings(thirdParty, report.ThirdPartyConflicts)
		total += report.UnrelatedCount
		blocked = blocked || report.Blocked
	}
	writeJSON(w, 200, map[string]any{"managed_legacy": managed, "third_party_conflicts": thirdParty, "unrelated_count": total, "blocked": blocked})
}

type accessAgent struct {
	ID            string             `json:"id"`
	Name          string             `json:"name"`
	Kind          string             `json:"kind"`
	DefaultAccess domain.AccessLevel `json:"default_access,omitempty"`
}

func (s *Server) activeAgents(ctx context.Context) ([]accessAgent, error) {
	registered, err := s.cfg.Store.ListAgents(ctx, false)
	if err != nil {
		return nil, err
	}
	out := make([]accessAgent, 0, len(registered))
	for _, a := range registered {
		if strings.TrimSpace(a.RetiredAt) == "" {
			out = append(out, accessAgent{ID: a.ID, Name: a.Name, Kind: a.Kind, DefaultAccess: a.DefaultAccess})
		}
	}
	return out, nil
}

type connectionCaptureState struct {
	ProjectID   string  `json:"project_id,omitempty"`
	State       string  `json:"state"`
	Permission  string  `json:"permission,omitempty"`
	ReviewSHA   string  `json:"review_sha,omitempty"`
	Reason      string  `json:"reason,omitempty"`
	SavedCount  int     `json:"saved_count,omitempty"`
	LastSavedAt float64 `json:"last_saved_at,omitempty"`
	CheckedAt   float64 `json:"checked_at,omitempty"`
}

type hookErrorView struct {
	At        float64 `json:"at"`
	Script    string  `json:"script"`
	ErrorType string  `json:"error_type"`
	Reason    string  `json:"reason"`
}

type connectionView struct {
	ID                  string                      `json:"instance_id"`
	Kind                string                      `json:"kind"`
	Status              string                      `json:"status"`
	Detected            bool                        `json:"detected"`
	Registered          bool                        `json:"agent_registered"`
	Version             string                      `json:"host_version,omitempty"`
	Profile             string                      `json:"profile,omitempty"`
	NewSessions         int                         `json:"new_sessions"`
	NeedsHookRepair     bool                        `json:"needs_hook_repair"`
	NeedsHookTrust      bool                        `json:"needs_hook_trust,omitempty"`
	UntrustedHookCount  int                         `json:"untrusted_hook_count,omitempty"`
	ModifiedHookCount   int                         `json:"modified_hook_count,omitempty"`
	DisabledHookCount   int                         `json:"disabled_hook_count,omitempty"`
	UntrustedHookEvents []string                    `json:"untrusted_hook_events,omitempty"`
	LastReceiptAt       float64                     `json:"last_receipt_at,omitempty"`
	PluginVersion       string                      `json:"plugin_version,omitempty"`
	EnvironmentVerified bool                        `json:"environment_verified,omitempty"`
	Capture             *connectionCaptureState     `json:"capture,omitempty"`
	LastHookError       *hookErrorView              `json:"last_hook_error,omitempty"`
	Preview             *codexConnectionPreviewView `json:"preview,omitempty"`
}

type managedHookStatus struct {
	installed       bool
	needsRepair     bool
	bindingMismatch bool
	pluginVersion   string
	configPath      string
	configModAt     float64
}

const (
	managedHookConfigLimit      = 1 << 20
	hookTrustCacheTTL           = 60 * time.Second
	hookTrustCacheMaxItems      = 128
	hookConfigStaleReceiptGrace = 5 * time.Second
	minRealisticUnixTimestamp   = 1577836800 // 2020-01-01T00:00:00Z
)

type hookTrustCacheKey struct {
	hostKind   string
	executable string
	profileDir string
	binaryPath string
	stamp      string
}

type hookTrustCacheEntry struct {
	report   agents.HostHookTrustReport
	cachedAt time.Time
}

var (
	hookTrustCacheMu sync.RWMutex
	hookTrustCache   = map[hookTrustCacheKey]hookTrustCacheEntry{}
)

func fileModUnix(path string) float64 {
	info, err := os.Stat(path)
	if err != nil || info.ModTime().IsZero() {
		return 0
	}
	return float64(info.ModTime().UnixMicro()) / 1e6
}

func hookTrustFilesStamp(executable string, hookPaths, tomlPaths []string) string {
	var b strings.Builder
	writeStat := func(label, path string) {
		b.WriteString(label)
		b.WriteByte('=')
		b.WriteString(path)
		b.WriteByte(':')
		if info, err := os.Stat(path); err == nil {
			fmt.Fprintf(&b, "%d:%d;", info.ModTime().UnixNano(), info.Size())
		} else {
			b.WriteString("missing;")
		}
	}
	if executable != "" {
		writeStat("exe", executable)
	}
	for _, p := range hookPaths {
		writeStat("h", p)
	}
	for _, p := range tomlPaths {
		writeStat("t", p)
	}
	return b.String()
}

func probeHostHookTrustCached(ctx context.Context, hostKind, executable, profileDir, binaryPath string, force bool) agents.HostHookTrustReport {
	hookPaths, tomlPaths := agents.HookTrustConfigFiles(hostKind, profileDir)
	key := hookTrustCacheKey{
		hostKind:   hostKind,
		executable: executable,
		profileDir: profileDir,
		binaryPath: binaryPath,
		stamp:      hookTrustFilesStamp(executable, hookPaths, tomlPaths),
	}
	now := time.Now()
	if !force {
		hookTrustCacheMu.RLock()
		cached, ok := hookTrustCache[key]
		hookTrustCacheMu.RUnlock()
		if ok && now.Sub(cached.cachedAt) < hookTrustCacheTTL {
			return cached.report
		}
	}
	report := agents.ProbeHostHookTrustWithBinary(ctx, hostKind, executable, profileDir, hookPaths, binaryPath)
	if (ctx != nil && ctx.Err() != nil) || !report.Evaluated || report.Source == "none" {
		return report
	}
	cachedAt := time.Now()
	hookTrustCacheMu.Lock()
	if len(hookTrustCache) >= hookTrustCacheMaxItems {
		for k, v := range hookTrustCache {
			if cachedAt.Sub(v.cachedAt) >= hookTrustCacheTTL {
				delete(hookTrustCache, k)
			}
		}
		if len(hookTrustCache) >= hookTrustCacheMaxItems {
			clear(hookTrustCache)
		}
	}
	hookTrustCache[key] = hookTrustCacheEntry{report: report, cachedAt: cachedAt}
	hookTrustCacheMu.Unlock()
	return report
}

func isReceiptStaleAfterHookConfig(kind string, hookStatus managedHookStatus, stats captureActivityStats, trustReport agents.HostHookTrustReport) bool {
	switch kind {
	case agents.HostCodex, agents.HostTraeX, agents.HostTraeIDE:
	default:
		return false
	}
	if !hookStatus.installed || stats.newSessions <= 0 || stats.lastSavedAt < minRealisticUnixTimestamp || hookStatus.configModAt < minRealisticUnixTimestamp {
		return false
	}
	if trustReport.Source == "app_server" && trustReport.Evaluated && !trustReport.NeedsTrust() && trustReport.TotalManaged > 0 {
		return false
	}
	return hookStatus.configModAt-stats.lastSavedAt > hookConfigStaleReceiptGrace.Seconds()
}

func supportedHookEvent(hostKind, event string) bool {
	switch hostKind {
	case agents.HostTraeIDE:
		return event == hooks.SessionStart || event == hooks.UserPromptSubmit || event == hooks.PostToolUse || event == hooks.Stop
	case agents.HostAntigravity:
		return event == hooks.SessionStart || event == hooks.PreInvocation || event == hooks.PostToolUse || event == hooks.Stop
	default:
		return true
	}
}

type hookBindingExpectation struct {
	expectedGatewayURL string
	expectedKeyFile    string
	bindingPath        string
	profileDir         string
}

func dynamicHookBinaryStatus(binaryPath string) (existsExecutable bool, legacyDevCache bool) {
	binaryPath = strings.TrimSpace(binaryPath)
	if binaryPath == "" || !filepath.IsAbs(binaryPath) {
		return false, false
	}
	info, err := os.Stat(binaryPath)
	if err != nil || info.IsDir() || info.Mode()&0o111 == 0 {
		return false, false
	}
	return true, hooks.IsLegacyDevCacheBinary(binaryPath)
}

func dynamicHookBindingMatches(hostKind string, diag agents.HookBindingInspection, exp hookBindingExpectation) bool {
	if strings.TrimSpace(exp.bindingPath) == "" {
		return false
	}
	lookupProfile := strings.TrimSpace(diag.ProfileDir)
	if lookupProfile == "" {
		lookupProfile = strings.TrimSpace(exp.profileDir)
	}
	if lookupProfile == "" {
		return false
	}
	file, entry, found, err := hooks.ReadHookBinding(exp.bindingPath, hostKind, lookupProfile)
	if err != nil || !found {
		return false
	}
	actualGatewayURL := strings.TrimSpace(entry.GatewayURL)
	if actualGatewayURL == "" {
		actualGatewayURL = strings.TrimSpace(file.GatewayURL)
	}
	actualKeyFile := strings.TrimSpace(entry.KeyFile)
	if exp.expectedGatewayURL != "" && !agents.SameLoopbackGatewayURL(actualGatewayURL, exp.expectedGatewayURL) {
		return false
	}
	if exp.expectedKeyFile != "" && !agents.SameHookKeyFile(actualKeyFile, exp.expectedKeyFile) {
		return false
	}
	return true
}

func scanHookEventGroups(groups map[string]any, hostKind, name, binaryPath string, legacyLayout bool, exp hookBindingExpectation) (installed, needsRepair, bindingMismatch bool) {
	checkBinding := exp.expectedGatewayURL != "" || exp.expectedKeyFile != ""
	for event, raw := range groups {
		rows, ok := raw.([]any)
		if !ok {
			continue
		}
		event = agents.DisplayHookEventName(event)
		if event == "" {
			continue
		}
		ctx := agents.HookCommandContext{HostKind: hostKind, Event: event, GroupName: name, BinaryPath: binaryPath}
		inspect := func(row map[string]any) {
			kind := agents.ClassifyHookEntry(row, ctx)
			diag := agents.InspectManagedHookBinding(row, ctx)
			if kind == agents.HookCommandOther {
				if !diag.Managed {
					return
				}
				installed = true
				needsRepair = true
				if checkBinding {
					switch {
					case diag.Dynamic:
						existsExec, _ := dynamicHookBinaryStatus(diag.BinaryPath)
						if !existsExec || !dynamicHookBindingMatches(hostKind, diag, exp) {
							bindingMismatch = true
						}
					case diag.Static:
						if (exp.expectedGatewayURL != "" && !agents.SameLoopbackGatewayURL(diag.GatewayURL, exp.expectedGatewayURL)) ||
							(exp.expectedKeyFile != "" && !agents.SameHookKeyFile(diag.KeyFile, exp.expectedKeyFile)) {
							bindingMismatch = true
						}
					default:
						bindingMismatch = true
					}
				}
				return
			}
			installed = true
			if diag.Dynamic {
				needsRepair = needsRepair || legacyLayout || !supportedHookEvent(hostKind, event)
				if hooks.IsLegacyDevCacheBinary(diag.BinaryPath) {
					needsRepair = true
				}
				if checkBinding {
					existsExec, _ := dynamicHookBinaryStatus(diag.BinaryPath)
					if !existsExec || !dynamicHookBindingMatches(hostKind, diag, exp) {
						needsRepair = true
						bindingMismatch = true
					}
				}
				return
			}
			needsRepair = needsRepair || legacyLayout || !supportedHookEvent(hostKind, event)
			if kind == agents.HookCommandManagedLegacy && (checkBinding || !diag.Static) {
				needsRepair = true
			}
			if checkBinding && diag.Static {
				if (exp.expectedGatewayURL != "" && !agents.SameLoopbackGatewayURL(diag.GatewayURL, exp.expectedGatewayURL)) ||
					(exp.expectedKeyFile != "" && !agents.SameHookKeyFile(diag.KeyFile, exp.expectedKeyFile)) {
					needsRepair = true
					bindingMismatch = true
				}
			}
		}
		for _, row := range rows {
			obj, _ := row.(map[string]any)
			if nested, ok := obj["hooks"].([]any); ok {
				for _, child := range nested {
					entry, _ := child.(map[string]any)
					inspect(entry)
				}
			} else {
				inspect(obj)
			}
		}
	}
	return installed, needsRepair, bindingMismatch
}

func scanHooksFile(path, kind, binaryPath string, exp hookBindingExpectation) (installed, needsRepair, bindingMismatch bool) {
	raw, err := agents.SafeReadFile(path, managedHookConfigLimit)
	if err != nil {
		return false, false, false
	}
	doc, err := agents.ParseJSONC(raw)
	if err != nil {
		return false, false, false
	}
	wrapper, wrapped := doc["hooks"].(map[string]any)
	if kind != agents.HostAntigravity {
		if wrapped {
			v := doc["version"]
			legacyLayout := kind == agents.HostTraeIDE && v != float64(1) && v != json.Number("1")
			return scanHookEventGroups(wrapper, kind, "", binaryPath, legacyLayout, exp)
		}
		return scanHookEventGroups(doc, kind, "", binaryPath, kind == agents.HostTraeIDE, exp)
	}

	merge := func(groups map[string]any, name string, legacyLayout bool) {
		inst, repair, mismatch := scanHookEventGroups(groups, kind, name, binaryPath, legacyLayout, exp)
		installed = installed || inst
		needsRepair = needsRepair || repair
		bindingMismatch = bindingMismatch || mismatch
	}
	merge(doc, "", true)
	for name, value := range doc {
		if group, ok := value.(map[string]any); ok {
			merge(group, name, name != "memlane")
		}
	}
	return installed, needsRepair, bindingMismatch
}

func inspectManagedHookStatus(kind, profileDir, binaryPath, expectedGatewayURL, expectedKeyFile, bindingPath string) managedHookStatus {
	if strings.TrimSpace(profileDir) == "" {
		return managedHookStatus{}
	}
	if kind == agents.HostPi {
		bindingPath, installed, repair, mismatch := hooks.InspectPiExtensionWithExpected(profileDir, expectedGatewayURL, expectedKeyFile)
		if installed || mismatch {
			return managedHookStatus{installed: installed, needsRepair: repair, bindingMismatch: mismatch,
				pluginVersion: "memlane-pi", configPath: bindingPath, configModAt: fileModUnix(bindingPath)}
		}
		return managedHookStatus{needsRepair: repair, bindingMismatch: mismatch, configPath: bindingPath}
	}

	exp := hookBindingExpectation{
		expectedGatewayURL: expectedGatewayURL,
		expectedKeyFile:    expectedKeyFile,
		bindingPath:        bindingPath,
		profileDir:         profileDir,
	}

	if kind == agents.HostTraeX {
		// Current traecli loads hooks from <profile>/cli/hooks.json and ignores deprecated <profile>/hooks.json.
		cliHooksPath := filepath.Join(profileDir, "cli", "hooks.json")
		activeInstalled, activeRepair, activeMismatch := scanHooksFile(cliHooksPath, kind, binaryPath, exp)
		deprecatedInstalled, _, _ := scanHooksFile(filepath.Join(profileDir, "hooks.json"), kind, binaryPath, hookBindingExpectation{})
		var result managedHookStatus
		if activeInstalled {
			result.installed = true
			result.pluginVersion = "memlane-hook"
			result.configPath = cliHooksPath
			result.configModAt = fileModUnix(cliHooksPath)
			result.needsRepair = activeRepair
			result.bindingMismatch = activeMismatch
		}
		if deprecatedInstalled {
			result.needsRepair = true
		}
		return result
	}

	hooksPath := filepath.Join(profileDir, "hooks.json")
	inst, repair, mismatch := scanHooksFile(hooksPath, kind, binaryPath, exp)
	if !inst {
		return managedHookStatus{}
	}
	return managedHookStatus{installed: true, needsRepair: repair, bindingMismatch: mismatch,
		pluginVersion: "memlane-hook", configPath: hooksPath, configModAt: fileModUnix(hooksPath)}
}

type captureActivityStats struct {
	newSessions int
	savedCount  int
	lastSavedAt float64
}

func isCaptureManagedHostKind(kind string) bool {
	switch kind {
	case agents.HostCodex, agents.HostPi, agents.HostTraeX, agents.HostTraeIDE, agents.HostAntigravity:
		return true
	default:
		return false
	}
}

func parseUnixTimestamp(raw string) float64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05.999999",
		"2006-01-02 15:04:05.999999",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
	} {
		if t, err := time.Parse(layout, raw); err == nil {
			return float64(t.UnixMicro()) / 1e6
		}
	}
	if sec, err := strconv.ParseFloat(raw, 64); err == nil && sec > 0 && !math.IsNaN(sec) && !math.IsInf(sec, 0) {
		return sec
	}
	return 0
}

func (s *Server) loadCaptureActivity(ctx context.Context) (map[string]captureActivityStats, map[string]captureActivityStats, error) {
	type activityRow struct {
		key         string
		newSessions int
		savedCount  int
		maxUpdated  string
	}
	scanRow := func(row rowScanner) (activityRow, error) {
		var r activityRow
		err := row.Scan(&r.key, &r.newSessions, &r.savedCount, &r.maxUpdated)
		return r, err
	}
	inboxRows, err := readRows(ctx, s.cfg.Store.Reader(),
		`SELECT agent_id, COUNT(DISTINCT session_id), COUNT(*), coalesce(max(coalesce(nullif(json_extract(meta_json,'$.capture_phase_at'),''),updated_at)),'')
		 FROM messages WHERE agent_id<>'' AND capture_phase='saved' GROUP BY agent_id`, nil, scanRow)
	if err != nil {
		return nil, nil, err
	}
	receiptRows, err := readRows(ctx, s.cfg.Store.Reader(),
		`SELECT user_id, COUNT(DISTINCT session_id), COUNT(*), coalesce(max(coalesce(nullif(json_extract(meta_json,'$.receipt_updated_at'),''),updated_at)),'')
		 FROM messages WHERE capture_phase='saved' AND entry_id<>'' GROUP BY user_id`, nil, scanRow)
	if err != nil {
		return nil, nil, err
	}
	toMap := func(rows []activityRow) map[string]captureActivityStats {
		out := make(map[string]captureActivityStats, len(rows))
		for _, r := range rows {
			out[r.key] = captureActivityStats{
				newSessions: r.newSessions,
				savedCount:  r.savedCount,
				lastSavedAt: parseUnixTimestamp(r.maxUpdated),
			}
		}
		return out
	}
	return toMap(inboxRows), toMap(receiptRows), nil
}

func mergeCaptureStats(a domain.Agent, inboxByAgent, receiptByUser map[string]captureActivityStats) captureActivityStats {
	stats := inboxByAgent[a.ID]
	merge := func(candidate captureActivityStats) {
		stats.newSessions = max(stats.newSessions, candidate.newSessions)
		stats.savedCount = max(stats.savedCount, candidate.savedCount)
		stats.lastSavedAt = max(stats.lastSavedAt, candidate.lastSavedAt)
	}
	if a.PrincipalID != "" {
		if r, ok := receiptByUser[a.PrincipalID]; ok {
			merge(r)
		}
	}
	if r, ok := receiptByUser[a.ID]; ok {
		merge(r)
	}
	return stats
}

func (s *Server) projectLastSavedAt(ctx context.Context, a domain.Agent, p domain.Project) (float64, error) {
	var inboxAt, receiptAt string
	err := s.cfg.Store.Reader().QueryRowContext(ctx, `SELECT
		(SELECT coalesce(max(coalesce(nullif(json_extract(meta_json,'$.capture_phase_at'),''),updated_at)),'') FROM messages
		 WHERE agent_id=? AND project_id=? AND capture_phase='saved'),
		(SELECT coalesce(max(coalesce(nullif(json_extract(meta_json,'$.receipt_updated_at'),''),updated_at)),'') FROM messages
		 WHERE capture_phase='saved' AND entry_id<>''
		   AND (agent_id=? OR (
		     agent_id='' AND user_id<>'' AND (user_id=? OR (
		       ?<>'' AND user_id=? AND NOT EXISTS (
		         SELECT 1 FROM agents other WHERE other.id<>? AND other.principal_id=?
		       )
		     ))
		   ))
		   AND (project_id=? OR (project_id='' AND dataset_id<>'' AND memlane_catalog_identity(dataset_id)=memlane_catalog_identity(?))))`,
		a.ID, p.ID, a.ID, a.ID, a.PrincipalID, a.PrincipalID, a.ID, a.PrincipalID, p.ID, p.DatasetID).Scan(&inboxAt, &receiptAt)
	if err != nil {
		return 0, err
	}
	return max(parseUnixTimestamp(inboxAt), parseUnixTimestamp(receiptAt)), nil
}

func hookErrorResolved(rec *agentHookErrorRecord, p domain.Project, acl domain.EffectiveACL) bool {
	if recall.IsProtectedProject(p) {
		return false
	}
	switch rec.ErrorType {
	case "project_write_denied":
		return acl.Access == domain.AccessMaintain
	case "project_disabled":
		return p.AutoCapture && acl.CanCapture
	case "dataset_read_denied":
		return acl.Access == domain.AccessRead || acl.Access == domain.AccessMaintain
	default:
		return false
	}
}

func (s *Server) resolveActiveHookErrorSlot(ctx context.Context, a domain.Agent, rec *agentHookErrorRecord, configModAt float64) (*agentHookErrorRecord, error) {
	if rec == nil {
		return nil, nil
	}
	if configModAt >= minRealisticUnixTimestamp && rec.At <= configModAt {
		s.clearHookErrorIfSame(a.ID, rec)
		return nil, nil
	}
	p, err := s.cfg.Store.GetProject(ctx, rec.ProjectID)
	if errors.Is(err, domain.ErrNotFound) {
		s.clearHookErrorIfSame(a.ID, rec)
		return nil, nil
	}
	if err != nil {
		return rec, err
	}
	acl, err := s.cfg.Store.EvaluateProjectACL(ctx, p.ID, a.ID)
	switch {
	case errors.Is(err, domain.ErrNotFound):
		s.clearHookErrorIfSame(a.ID, rec)
		return nil, nil
	case errors.Is(err, domain.ErrForbidden):
		return rec, nil
	case err != nil:
		return rec, err
	}
	projectSavedAt, err := s.projectLastSavedAt(ctx, a, p)
	if err != nil {
		return rec, err
	}
	if rec.At <= projectSavedAt || hookErrorResolved(rec, p, acl) {
		s.clearHookErrorIfSame(a.ID, rec)
		return nil, nil
	}
	return rec, nil
}

func (s *Server) listConnections(w http.ResponseWriter, r *http.Request) {
	s.registryMu.Lock()
	defer s.registryMu.Unlock()
	out, revision, err := s.connectionRows(r.Context(), r.URL.Query().Get("force") == "1")
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"revision": revision, "connections": out})
}

func (s *Server) connectionRows(ctx context.Context, force bool) ([]connectionView, int, error) {
	allAgents, err := s.cfg.Store.ListAgents(ctx, false)
	if err != nil {
		return nil, 0, err
	}
	registered := make([]domain.Agent, 0, len(allAgents))
	for _, a := range allAgents {
		if strings.TrimSpace(a.RetiredAt) == "" {
			registered = append(registered, a)
		}
	}
	defaults, err := s.cfg.Store.GetRegistryDefaults(ctx)
	if err != nil {
		return nil, 0, err
	}
	inboxByAgent, receiptByUser, err := s.loadCaptureActivity(ctx)
	if err != nil {
		return nil, 0, err
	}
	hosts := agents.DetectHosts(s.cfg.DiscoveryOptions)
	hostByKind := make(map[string]agents.DetectedHost, len(hosts))
	for _, host := range hosts {
		hostByKind[host.Kind] = host
	}
	checkedAt := float64(time.Now().UnixMilli()) / 1000
	expectedGatewayURL := strings.TrimSpace(s.cfg.GatewayURL)
	env := s.cfg.DiscoveryOptions.Environ
	if env == nil {
		env = os.Getenv
	}
	bindingPath, _ := hooks.ResolveBindingFilePath(s.cfg.DiscoveryOptions.Home, env)
	out := make([]connectionView, 0, len(hosts)+len(registered))
	seen := map[string]bool{}
	for _, a := range registered {
		row := connectionView{
			ID:         a.ID,
			Kind:       a.Kind,
			Status:     "registered",
			Registered: true,
			Profile:    strings.TrimSpace(a.HostProfile),
		}
		var detectedHost agents.DetectedHost
		if host, ok := hostByKind[a.Kind]; ok {
			detectedHost = host
			row.Detected = host.Detected
			row.Version = host.Version
			if row.Profile == "" {
				row.Profile = host.ProfileDir
			}
		}
		stats := mergeCaptureStats(a, inboxByAgent, receiptByUser)
		row.NewSessions = stats.newSessions
		if isCaptureManagedHostKind(a.Kind) {
			row.Status = hookConnectionStatus(true, false)
		}
		if isCaptureManagedHostKind(a.Kind) && row.Profile != "" {
			binaryPath := s.hookBinaryPath(a.Kind, row.Profile)
			expectedKeyFile := strings.TrimSpace(a.KeyFile)
			hookStatus := inspectManagedHookStatus(a.Kind, row.Profile, binaryPath, expectedGatewayURL, expectedKeyFile, bindingPath)
			row.NeedsHookRepair = hookStatus.needsRepair
			var trustReport agents.HostHookTrustReport
			if hookStatus.installed && !hookStatus.bindingMismatch && (a.Kind == agents.HostCodex || a.Kind == agents.HostTraeX) {
				trustReport = probeHostHookTrustCached(ctx, a.Kind, detectedHost.Executable, row.Profile, binaryPath, force)
			}
			configured := hookStatus.installed || hookStatus.bindingMismatch
			row.Status = hookConnectionStatus(true, configured)
			if configured {
				switch {
				case hookStatus.bindingMismatch:
					row.NeedsHookRepair = true
					row.EnvironmentVerified = false
					row.PluginVersion = hookStatus.pluginVersion
					row.LastReceiptAt = stats.lastSavedAt
					row.Capture = &connectionCaptureState{
						State:       "needs_hook_repair",
						Permission:  "observed",
						Reason:      "hook_binding_mismatch",
						SavedCount:  stats.savedCount,
						LastSavedAt: stats.lastSavedAt,
						CheckedAt:   checkedAt,
					}
				case trustReport.NeedsTrust():
					row.NeedsHookTrust = true
					row.UntrustedHookCount = trustReport.UntrustedCount
					row.ModifiedHookCount = trustReport.ModifiedCount
					row.DisabledHookCount = trustReport.DisabledCount
					row.UntrustedHookEvents = trustReport.UntrustedEvents
					row.PluginVersion = hookStatus.pluginVersion
					row.LastReceiptAt = stats.lastSavedAt
					row.Capture = &connectionCaptureState{
						State:       "needs_hook_trust",
						Permission:  "observed",
						Reason:      "host_hooks_untrusted",
						SavedCount:  stats.savedCount,
						LastSavedAt: stats.lastSavedAt,
						CheckedAt:   checkedAt,
					}
				case stats.newSessions > 0 && isReceiptStaleAfterHookConfig(a.Kind, hookStatus, stats, trustReport):
					row.PluginVersion = hookStatus.pluginVersion
					row.LastReceiptAt = stats.lastSavedAt
					row.Capture = &connectionCaptureState{
						State:       "waiting_session",
						Permission:  "observed",
						Reason:      "hook_config_updated_after_receipt",
						SavedCount:  stats.savedCount,
						LastSavedAt: stats.lastSavedAt,
						CheckedAt:   checkedAt,
					}
				case stats.newSessions > 0:
					row.Capture = &connectionCaptureState{
						State:       "healthy",
						Permission:  "observed",
						SavedCount:  stats.savedCount,
						LastSavedAt: stats.lastSavedAt,
						CheckedAt:   checkedAt,
					}
					row.LastReceiptAt = stats.lastSavedAt
					if hookStatus.installed {
						row.EnvironmentVerified = true
						row.PluginVersion = hookStatus.pluginVersion
					}
				default:
					row.Capture = &connectionCaptureState{
						State:      "waiting_session",
						Permission: "observed",
						CheckedAt:  checkedAt,
					}
				}
				if hookStatus.installed && !hookStatus.bindingMismatch && !trustReport.NeedsTrust() {
					s.applyConnectionHookErrors(ctx, a, hookStatus, stats, checkedAt, &row)
				}
			}
		}
		seen[a.Kind] = true
		out = append(out, row)
	}
	for _, host := range hosts {
		if !seen[host.Kind] {
			profile := ""
			if host.Detected || host.ProfileFound {
				profile = host.ProfileDir
			}
			row := connectionView{
				ID:       host.Kind,
				Kind:     host.Kind,
				Status:   "not_connected",
				Detected: host.Detected,
				Version:  host.Version,
				Profile:  profile,
			}
			out = append(out, row)
		}
	}
	for i := range out {
		s.showPreparedConnection(&out[i])
	}
	return out, defaults.Revision, nil
}

func (s *Server) applyConnectionHookErrors(ctx context.Context, a domain.Agent, hookStatus managedHookStatus, stats captureActivityStats, checkedAt float64, row *connectionView) {
	slots := s.getHookErrors(a.ID)
	activeCapture, captureErr := s.resolveActiveHookErrorSlot(ctx, a, slots.capture, hookStatus.configModAt)
	activeRecall, recallErr := s.resolveActiveHookErrorSlot(ctx, a, slots.recall, hookStatus.configModAt)
	diagnostic := activeCapture
	if diagnostic == nil {
		diagnostic = activeRecall
	}
	if diagnostic != nil {
		row.LastHookError = &hookErrorView{
			At: diagnostic.At, Script: diagnostic.Script, ErrorType: diagnostic.ErrorType, Reason: diagnostic.Reason,
		}
	}
	capture := connectionCaptureState{
		Permission: "observed", SavedCount: stats.savedCount, LastSavedAt: stats.lastSavedAt, CheckedAt: checkedAt,
	}
	switch {
	case captureErr != nil || recallErr != nil:
		capture.State = "check_failed"
		capture.Reason = "hook_error_check_failed"
	case activeCapture != nil:
		capture.State = activeCapture.ErrorType
		capture.ProjectID = activeCapture.ProjectID
		capture.Reason = activeCapture.Reason
	default:
		return
	}
	row.EnvironmentVerified = false
	row.PluginVersion = hookStatus.pluginVersion
	row.LastReceiptAt = stats.lastSavedAt
	row.Capture = &capture
}
