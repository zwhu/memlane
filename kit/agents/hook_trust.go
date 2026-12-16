package agents

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
)

const (
	HookTrustTrusted   = "trusted"
	HookTrustUntrusted = "untrusted"
	HookTrustModified  = "modified"
	HookTrustManaged   = "managed"

	defaultHookTrustProbeTimeout = 4 * time.Second
	hookTrustGracefulExitTimeout = 400 * time.Millisecond
	hookTrustScanMaxBytes        = 4 << 20
)

type HostHookTrustEntry struct {
	Key         string `json:"key,omitempty"`
	EventName   string `json:"event_name,omitempty"`
	Command     string `json:"command,omitempty"`
	SourcePath  string `json:"source_path,omitempty"`
	TrustStatus string `json:"trust_status,omitempty"`
	Enabled     bool   `json:"enabled"`
}

type HostHookTrustReport struct {
	HostKind        string               `json:"host_kind"`
	Source          string               `json:"source"`
	Evaluated       bool                 `json:"evaluated"`
	TotalManaged    int                  `json:"total_managed"`
	TrustedCount    int                  `json:"trusted_count"`
	UntrustedCount  int                  `json:"untrusted_count"`
	ModifiedCount   int                  `json:"modified_count"`
	DisabledCount   int                  `json:"disabled_count"`
	UntrustedEvents []string             `json:"untrusted_events,omitempty"`
	Entries         []HostHookTrustEntry `json:"entries,omitempty"`
}

func (r HostHookTrustReport) NeedsTrust() bool {
	return r.UntrustedCount > 0 || r.ModifiedCount > 0 || r.DisabledCount > 0
}

// HookTrustConfigFiles returns the read-only hook config files and TOML state
// files used for host hook trust probing and cache invalidation.
func HookTrustConfigFiles(hostKind, profileDir string) (hookPaths []string, tomlPaths []string) {
	profileDir = strings.TrimSpace(profileDir)
	if profileDir == "" {
		return nil, nil
	}
	return hostDefinitions[hostKind].hookTrustPaths(profileDir)
}

func (def *hostDefinition) hookTrustPaths(profileDir string) (hookPaths, tomlPaths []string) {
	if def == nil || def.hookFile == "" {
		return nil, nil
	}
	hookPaths = []string{filepath.Join(profileDir, def.hookFile)}
	tomlPaths = []string{filepath.Join(profileDir, def.model.config)}
	if def.extraTrustState != "" {
		tomlPaths = append(tomlPaths, filepath.Join(profileDir, def.extraTrustState))
	}
	return hookPaths, tomlPaths
}

// HasManagedHostHooks reports whether any hook configuration file for the
// given host contains at least one Memlane-managed hook entry.
func HasManagedHostHooks(hostKind, profileDir string, hookPaths []string) bool {
	return HasManagedHostHooksWithBinary(hostKind, profileDir, hookPaths, "")
}

// HasManagedHostHooksWithBinary also recognizes the configured hook executable.
func HasManagedHostHooksWithBinary(hostKind, profileDir string, hookPaths []string, binaryPath string) bool {
	if def := hostDefinitions[hostKind]; def == nil || def.hookFile == "" {
		return false
	}
	if len(hookPaths) == 0 {
		hookPaths, _ = HookTrustConfigFiles(hostKind, profileDir)
	}
	return len(collectManagedHookIndex(hostKind, hookPaths, binaryPath).entries) != 0
}

// ProbeHostHookTrust performs a strictly read-only probe of host hook trust
// status for Codex and TRAE CLI. It first queries `<executable> app-server`
// via JSON-RPC (`initialize` -> `initialized` -> `hooks/list`), and falls back
// conservatively to parsing `[hooks.state]` in config.toml / traecli.toml for
// known Memlane-managed hook entries when app-server is unavailable or times out.
func ProbeHostHookTrust(ctx context.Context, hostKind, executable, profileDir string, hookPaths []string) HostHookTrustReport {
	return ProbeHostHookTrustWithBinary(ctx, hostKind, executable, profileDir, hookPaths, "")
}

// ProbeHostHookTrustWithBinary also recognizes the configured hook executable.
func ProbeHostHookTrustWithBinary(ctx context.Context, hostKind, executable, profileDir string, hookPaths []string, binaryPath string) HostHookTrustReport {
	empty := HostHookTrustReport{HostKind: hostKind, Source: "none"}
	if def := hostDefinitions[hostKind]; def == nil || def.hookFile == "" {
		return empty
	}
	if ctx == nil {
		ctx = context.Background()
	}
	defaultHooks, tomlPaths := HookTrustConfigFiles(hostKind, profileDir)
	if len(hookPaths) == 0 {
		hookPaths = defaultHooks
	}

	index := collectManagedHookIndex(hostKind, hookPaths, binaryPath)
	if strings.TrimSpace(executable) != "" && isHostExecutable(executable) {
		if report, ok := probeHostHookTrustAppServer(ctx, hostKind, executable, profileDir, binaryPath, hookPaths, index); ok {
			return report
		}
	}
	return probeHostHookTrustTOML(empty, tomlPaths, index.entries, index.home, index.allowedTCC)
}

type managedHookIdentity struct {
	sourcePath string
	event      string
	groupIdx   int
	handlerIdx int
}

type managedHookFileEntry struct {
	managedHookIdentity
	command string
}

func (id managedHookIdentity) stateKey() string {
	return id.sourcePath + ":" + snakeHookEventName(id.event) + ":" + strconv.Itoa(id.groupIdx) + ":" + strconv.Itoa(id.handlerIdx)
}

func SupportsHookTrust(hostKind string) bool {
	def := hostDefinitions[hostKind]
	return def != nil && def.hookFile != ""
}

func canonicalHookPath(p string) string {
	return canonicalHookPathWithTCC(p, CurrentUserHomeDir(), nil)
}

func canonicalHookPathWithTCC(p, home string, allowedTCC map[string]bool) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	cleaned := filepath.Clean(p)
	if filepath.IsAbs(cleaned) {
		if IsUnmanagedTCCPath(cleaned, home, allowedTCC) {
			return cleaned
		}
		_, canon := ResolveExistingAncestorSymlinks(cleaned)
		return canon
	}
	return cleaned
}

func WalkHookCommandEntries(groups map[string]any, visit func(event string, groupIdx, handlerIdx int, entry map[string]any)) {
	for _, rawEvent := range slices.Sorted(maps.Keys(groups)) {
		rows, ok := groups[rawEvent].([]any)
		if !ok {
			continue
		}
		event := DisplayHookEventName(rawEvent)
		if event == "" {
			continue
		}
		for groupIdx, row := range rows {
			if children, nested := object(row)["hooks"].([]any); nested {
				for handlerIdx, child := range children {
					visit(event, groupIdx, handlerIdx, object(child))
				}
			} else {
				visit(event, groupIdx, 0, object(row))
			}
		}
	}
}

type managedHookIndex struct {
	home       string
	allowedTCC map[string]bool
	paths      map[string]bool
	entries    []managedHookFileEntry
	handlers   map[managedHookIdentity]managedHookFileEntry
}

func collectManagedHookIndex(hostKind string, hookPaths []string, binaryPath string) managedHookIndex {
	home := CurrentUserHomeDir()
	allowedTCC := AllowedTCCFolders(hookPaths, home)
	index := managedHookIndex{
		home:       home,
		allowedTCC: allowedTCC,
		paths:      make(map[string]bool, len(hookPaths)*2),
		handlers:   make(map[managedHookIdentity]managedHookFileEntry),
	}

	for _, rawPath := range hookPaths {
		trimmed := strings.TrimSpace(rawPath)
		if trimmed == "" {
			continue
		}
		cleaned := filepath.Clean(trimmed)
		canon := canonicalHookPathWithTCC(cleaned, home, allowedTCC)
		index.paths[cleaned], index.paths[canon] = true, true
		doc, err := readConfig(cleaned, configLimit, ParseJSONC)
		if err != nil || doc == nil {
			continue
		}
		groups := doc
		if wrapped := object(doc["hooks"]); wrapped != nil {
			groups = wrapped
		}
		WalkHookCommandEntries(groups, func(eventName string, groupIdx, handlerIdx int, obj map[string]any) {
			if !validHookEvent(eventName, "") {
				return
			}
			ctx := HookCommandContext{HostKind: hostKind, Event: eventName, BinaryPath: binaryPath}
			command, _ := obj["command"].(string)
			if obj["type"] != "command" || !isTrustHookCommand(command, ctx) {
				return
			}
			entry := managedHookFileEntry{
				managedHookIdentity: managedHookIdentity{cleaned, eventName, groupIdx, handlerIdx},
				command:             strings.TrimSpace(command),
			}
			index.entries = append(index.entries, entry)
			index.handlers[managedHookIdentity{canon, eventName, groupIdx, handlerIdx}] = entry
		})
	}
	return index
}

func buildHookTrustProbeEnv(hostKind, profileDir string) []string {
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool {
		key, _, _ := strings.Cut(kv, "=")
		return key == "CODEX_HOME" || key == "TRAE_HOME" || key == "TRAECLI_HOME"
	})
	// TRAE_HOME retains the host's cli/ subdirectory resolution.
	if def := hostDefinitions[hostKind]; def != nil && def.hookFile != "" {
		if profile := strings.TrimSpace(profileDir); profile != "" {
			env = append(env, def.ProfileEnvironment[0]+"="+profile)
		}
	}
	return env
}

type rpcResponseEnvelope struct {
	ID     json.RawMessage `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  json.RawMessage `json:"error"`
}

type rpcHookItem struct {
	Key               string `json:"key"`
	EventName         string `json:"eventName"`
	EventNameSnake    string `json:"event_name"`
	Command           string `json:"command"`
	SourcePath        string `json:"sourcePath"`
	SourcePathSnk     string `json:"source_path"`
	TrustStatus       string `json:"trustStatus"`
	TrustStatusSnk    string `json:"trust_status"`
	Enabled           *bool  `json:"enabled"`
	GroupIndex        *int   `json:"groupIndex"`
	GroupIndexSnake   *int   `json:"group_index"`
	HandlerIndex      *int   `json:"handlerIndex"`
	HandlerIndexSnake *int   `json:"handler_index"`
}

type rpcHooksListResult struct {
	Data []struct {
		Cwd   string        `json:"cwd"`
		Hooks []rpcHookItem `json:"hooks"`
	} `json:"data"`
	Hooks []rpcHookItem `json:"hooks"`
}

func rpcIDMatches(raw json.RawMessage, want int) bool {
	id := strconv.Itoa(want)
	if strings.TrimSpace(string(raw)) == id {
		return true
	}
	var value string
	return json.Unmarshal(raw, &value) == nil && value == id
}

func killProcessGroup(cmd *exec.Cmd) {
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	_ = cmd.Process.Kill()
}

func probeHostHookTrustAppServer(
	ctx context.Context,
	hostKind, executable, profileDir, binaryPath string,
	hookPaths []string,
	index managedHookIndex,
) (HostHookTrustReport, bool) {
	probeCtx, cancel := context.WithTimeout(ctx, defaultHookTrustProbeTimeout)
	defer cancel()

	cmd := exec.Command(executable, "app-server")
	cmd.Dir = os.TempDir()
	cmd.Env = buildHookTrustProbeEnv(hostKind, profileDir)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return HostHookTrustReport{}, false
	}
	defer stdin.Close()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return HostHookTrustReport{}, false
	}
	defer stdout.Close()
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return HostHookTrustReport{}, false
	}
	defer stderr.Close()
	if err := cmd.Start(); err != nil {
		return HostHookTrustReport{}, false
	}

	var drains sync.WaitGroup
	drains.Go(func() { _, _ = io.Copy(io.Discard, stderr) })

	watchDone := make(chan struct{})
	stopWatch := context.AfterFunc(probeCtx, func() {
		killProcessGroup(cmd)
		close(watchDone)
	})
	defer func() {
		// Join the watchdog before cmd.Wait can release the PID.
		if !stopWatch() {
			<-watchDone
		}
		_ = stdin.Close()

		drains.Go(func() { _, _ = io.Copy(io.Discard, stdout) })
		pipesDone := make(chan struct{})
		go func() {
			drains.Wait()
			close(pipesDone)
		}()

		// Let the client remove its temporary files after stdin EOF.
		grace := time.NewTimer(hookTrustGracefulExitTimeout)
		defer grace.Stop()
		defer cmd.Wait()
		if probeCtx.Err() == nil {
			select {
			case <-pipesDone:
				return
			case <-probeCtx.Done():
			case <-grace.C:
			}
		}
		killProcessGroup(cmd)
		<-pipesDone
	}()

	rawResult, ok := requestHookList(stdin, stdout)
	if !ok {
		return HostHookTrustReport{}, false
	}

	var parsed rpcHooksListResult
	if err := json.Unmarshal(rawResult, &parsed); err != nil {
		return HostHookTrustReport{}, false
	}
	var items []rpcHookItem
	for _, group := range parsed.Data {
		items = append(items, group.Hooks...)
	}
	if len(items) == 0 {
		items = parsed.Hooks
	}

	report, mismatch := evaluateRPCHookTrust(hostKind, binaryPath, items, index)
	if mismatch {
		// A host sync may have replaced the local snapshot while the RPC ran.
		index = collectManagedHookIndex(hostKind, hookPaths, binaryPath)
		report, _ = evaluateRPCHookTrust(hostKind, binaryPath, items, index)
	}
	return report, true
}

func requestHookList(input io.Writer, output io.Reader) (json.RawMessage, bool) {
	scanner := bufio.NewScanner(output)
	scanner.Buffer(make([]byte, 64<<10), hookTrustScanMaxBytes)
	send := func(payload string) bool {
		_, err := io.WriteString(input, payload+"\n")
		return err == nil
	}
	if !send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"clientInfo":{"name":"memlane","version":"1.0"}}}`) {
		return nil, false
	}
	if _, ok := readHookRPCResponse(scanner, 1); !ok {
		return nil, false
	}
	if !send(`{"jsonrpc":"2.0","method":"initialized","params":{}}`) ||
		!send(`{"jsonrpc":"2.0","id":2,"method":"hooks/list","params":{}}`) {
		return nil, false
	}
	return readHookRPCResponse(scanner, 2)
}

func readHookRPCResponse(scanner *bufio.Scanner, id int) (json.RawMessage, bool) {
	for scanner.Scan() {
		var response rpcResponseEnvelope
		if json.Unmarshal(scanner.Bytes(), &response) == nil && rpcIDMatches(response.ID, id) {
			return response.Result, len(response.Error) == 0 || strings.TrimSpace(string(response.Error)) == "null"
		}
	}
	return nil, false
}

func evaluateRPCHookTrust(hostKind, binaryPath string, items []rpcHookItem, index managedHookIndex) (HostHookTrustReport, bool) {
	report := HostHookTrustReport{HostKind: hostKind, Source: "app_server", Evaluated: true}
	seenKeys := map[string]bool{}
	snapshotMismatch := false
	for _, item := range items {
		cmdStr := strings.TrimSpace(item.Command)
		sourcePath := cmp.Or(strings.TrimSpace(item.SourcePath), strings.TrimSpace(item.SourcePathSnk))
		eventName := DisplayHookEventName(cmp.Or(strings.TrimSpace(item.EventName), strings.TrimSpace(item.EventNameSnake)))

		keyID, hasKeyID := parseHookStateKeyWithTCC(item.Key, index.home, index.allowedTCC)
		sourcePath = cmp.Or(sourcePath, keyID.sourcePath)
		eventName = cmp.Or(eventName, keyID.event)
		id, hasID, valid := item.handlerIdentityWithTCC(sourcePath, eventName, keyID, hasKeyID, index.home, index.allowedTCC)
		if !valid {
			continue
		}
		matches, mismatch := matchesManagedRPCHook(hostKind, eventName, item.Command, sourcePath, binaryPath, id, hasID, index)
		snapshotMismatch = snapshotMismatch || mismatch
		if !matches {
			continue
		}
		dedupKey := sourcePath + "|" + eventName + "|" + cmdStr
		if hasID {
			dedupKey = id.stateKey()
		}
		if seenKeys[dedupKey] {
			continue
		}
		seenKeys[dedupKey] = true

		trustStatus := strings.ToLower(cmp.Or(strings.TrimSpace(item.TrustStatus), strings.TrimSpace(item.TrustStatusSnk)))
		recordHookTrustEntry(&report, HostHookTrustEntry{
			Key: item.Key, EventName: eventName, Command: cmdStr, SourcePath: sourcePath,
			TrustStatus: trustStatus, Enabled: item.Enabled == nil || *item.Enabled,
		})
	}
	return report, snapshotMismatch || len(index.handlers) > 0 && report.TotalManaged != len(index.handlers)
}

// handlerIdentity reconciles RPC identity fields with the host's composite key.
func (item rpcHookItem) handlerIdentityWithTCC(sourcePath, event string, keyID managedHookIdentity, hasKeyID bool, home string, allowedTCC map[string]bool) (id managedHookIdentity, complete, valid bool) {
	id = managedHookIdentity{sourcePath: canonicalHookPathWithTCC(sourcePath, home, allowedTCC), event: event, groupIdx: -1, handlerIdx: -1}
	if item.Key != "" && !hasKeyID ||
		item.SourcePathSnk != "" && canonicalHookPathWithTCC(item.SourcePathSnk, home, allowedTCC) != id.sourcePath ||
		item.EventNameSnake != "" && DisplayHookEventName(item.EventNameSnake) != id.event {
		return id, false, false
	}
	if hasKeyID {
		if keyID.sourcePath != id.sourcePath || keyID.event != id.event {
			return id, false, false
		}
		id.groupIdx, id.handlerIdx = keyID.groupIdx, keyID.handlerIdx
	}
	for _, field := range []struct {
		value *int
		index *int
	}{
		{item.GroupIndex, &id.groupIdx}, {item.GroupIndexSnake, &id.groupIdx},
		{item.HandlerIndex, &id.handlerIdx}, {item.HandlerIndexSnake, &id.handlerIdx},
	} {
		if field.value == nil {
			continue
		}
		if *field.value < 0 || *field.index >= 0 && *field.index != *field.value {
			return id, false, false
		}
		*field.index = *field.value
	}
	if id.groupIdx < 0 && id.handlerIdx < 0 {
		return id, false, true
	}
	complete = id.sourcePath != "" && id.event != "" && id.groupIdx >= 0 && id.handlerIdx >= 0
	return id, complete, complete
}

func matchesManagedRPCHook(hostKind, event, command, sourcePath, binaryPath string, id managedHookIdentity, hasID bool, index managedHookIndex) (matches, snapshotMismatch bool) {
	if !validHookEvent(event, "") {
		return false, false
	}
	allowed := index.paths[filepath.Clean(sourcePath)] || index.paths[id.sourcePath]
	if sourcePath != "" && len(index.paths) > 0 && !allowed {
		return false, false
	}
	ctx := HookCommandContext{HostKind: hostKind, Event: event, BinaryPath: binaryPath}
	entry, exists := index.handlers[id]
	if hasID && (!exists || entry.command != strings.TrimSpace(command)) {
		return false, allowed && (exists || isTrustHookCommand(command, ctx))
	}
	return isTrustHookCommand(command, ctx), false
}

func recordHookTrustEntry(report *HostHookTrustReport, entry HostHookTrustEntry) {
	report.TotalManaged++
	report.Entries = append(report.Entries, entry)
	switch {
	case entry.TrustStatus == HookTrustUntrusted:
		report.UntrustedCount++
	case entry.TrustStatus == HookTrustModified:
		report.ModifiedCount++
	case !entry.Enabled:
		report.DisabledCount++
	case entry.TrustStatus == "", entry.TrustStatus == HookTrustTrusted, entry.TrustStatus == HookTrustManaged:
		report.TrustedCount++
		return
	default:
		report.UntrustedCount++
	}
	if event := strings.TrimSpace(entry.EventName); event != "" && !slices.Contains(report.UntrustedEvents, event) {
		report.UntrustedEvents = append(report.UntrustedEvents, event)
	}
}

func probeHostHookTrustTOML(report HostHookTrustReport, tomlPaths []string, managedEntries []managedHookFileEntry, home string, allowedTCC map[string]bool) HostHookTrustReport {
	if len(managedEntries) == 0 {
		return report
	}
	stateByKey := map[string]map[string]any{}
	foundStateTable := false

	for _, path := range tomlPaths {
		doc, err := readConfig(path, configLimit, ParseTOML)
		state := object(object(doc["hooks"])["state"])
		if err != nil || state == nil {
			continue
		}
		foundStateTable = true
		for rawKey, val := range state {
			entryMap := object(val)
			if entryMap == nil {
				continue
			}
			stateByKey[rawKey] = entryMap
			if id, ok := parseHookStateKeyWithTCC(rawKey, home, allowedTCC); ok {
				stateByKey[id.stateKey()] = entryMap
			}
		}
	}
	if !foundStateTable {
		return report
	}
	report.Source, report.Evaluated = "toml_fallback", true

	for _, entry := range managedEntries {
		id := entry.managedHookIdentity
		rawKey := id.stateKey()
		id.sourcePath = canonicalHookPathWithTCC(id.sourcePath, home, allowedTCC)
		canonKey := id.stateKey()
		stateObj := stateByKey[canonKey]
		if stateObj == nil {
			stateObj = stateByKey[rawKey]
		}
		trustedHash, _ := stateObj["trusted_hash"].(string)
		enabledVal, hasEnabled := stateObj["enabled"].(bool)
		trustStatus := HookTrustTrusted
		if strings.TrimSpace(trustedHash) == "" {
			trustStatus = HookTrustUntrusted
		}
		recordHookTrustEntry(&report, HostHookTrustEntry{
			Key: canonKey, EventName: entry.event, Command: entry.command, SourcePath: entry.sourcePath,
			TrustStatus: trustStatus, Enabled: !hasEnabled || enabledVal,
		})
	}
	return report
}

func parseHookStateKey(key string) (managedHookIdentity, bool) {
	return parseHookStateKeyWithTCC(key, CurrentUserHomeDir(), nil)
}

func parseHookStateKeyWithTCC(key, home string, allowedTCC map[string]bool) (managedHookIdentity, bool) {
	parts := [3]string{}
	for i := len(parts) - 1; i >= 0; i-- {
		colon := strings.LastIndexByte(key, ':')
		if colon <= 0 {
			return managedHookIdentity{}, false
		}
		key, parts[i] = key[:colon], key[colon+1:]
	}
	path, event := canonicalHookPathWithTCC(key, home, allowedTCC), DisplayHookEventName(parts[0])
	groupIdx, groupErr := strconv.Atoi(parts[1])
	handlerIdx, handlerErr := strconv.Atoi(parts[2])
	if path == "" || !validHookEvent(event, "") || groupErr != nil || handlerErr != nil || groupIdx < 0 || handlerIdx < 0 {
		return managedHookIdentity{}, false
	}
	return managedHookIdentity{path, event, groupIdx, handlerIdx}, true
}

func snakeHookEventName(event string) string {
	trimmed := strings.TrimSpace(event)
	if strings.Contains(trimmed, "_") {
		return strings.ToLower(trimmed)
	}
	var b strings.Builder
	runes := []rune(trimmed)
	for i, r := range runes {
		if !unicode.IsUpper(r) {
			b.WriteRune(r)
			continue
		}
		if i > 0 {
			prev := runes[i-1]
			nextLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
			if unicode.IsLower(prev) || unicode.IsDigit(prev) || unicode.IsUpper(prev) && nextLower {
				b.WriteByte('_')
			}
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}

var displayHookEvents = func() map[string]string {
	events := map[string]string{"pre_tool_use": "PreToolUse"}
	for _, event := range supportedHookEvents {
		events[snakeHookEventName(event)] = event
	}
	return events
}()

// DisplayHookEventName normalizes host event spellings to their display names.
func DisplayHookEventName(event string) string {
	return cmp.Or(displayHookEvents[snakeHookEventName(event)], strings.TrimSpace(event))
}
