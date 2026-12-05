package setupcli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zwhu/memlane/core/hooks"
	"github.com/zwhu/memlane/internal/bootstrap"
	"github.com/zwhu/memlane/internal/controlplane"
	"github.com/zwhu/memlane/kit/agents"
)

const (
	diskMinimum                 = 2 << 30
	doctorCommandTimeout        = 3 * time.Minute
	doctorHookTrustProbeTimeout = 4 * time.Second
)
const unconfiguredProcessingHintFormat = "本机已检测到可用于后台记忆提炼的 %s，但尚未完成登录或未配置默认模型。请先在终端运行对应 CLI 完成登录与默认模型配置，或先进入 Memlane 稍后在设置中改用直连模型 API。"
const processingHint = "本机尚未检测到可用于后台记忆提炼的 CLI（如 codex、traex、pi、agy），也未配置直连模型 API。对话自动采集仍可先接入，但把对话自动整理成记忆需要安装提炼 CLI 或在桌面端设置中配置直连模型 API。"

func (s *session) doctor() {
	ctx, cancel := context.WithTimeout(s.ctx, doctorCommandTimeout)
	defer cancel()
	s.ctx = ctx
	s.checkDisk()
	if !s.loadSelections() {
		return
	}
	owner, ok := s.inspectOwner()
	if ok && s.Environment.StoreMode != "external_readonly" {
		if !oneOf(owner.State, "stale_runtime", "stale_owner", "mismatch") {
			s.inspectLocal()
		}
		if owner.State != "stopped" {
			s.ownerAdvice(owner)
		}
	}
	if s.firstInstall() {
		var err error
		s.Generation.InitializationComplete, err = bootstrap.FirstInitializationComplete(s.configPath)
		s.reject(err != nil && !errors.Is(err, os.ErrNotExist), ExitNeedsReview, "initialization_receipt_unavailable")
		s.Generation.Deferred, err = bootstrap.FirstSetupDeferred(s.configPath)
		s.reject(err != nil && !errors.Is(err, os.ErrNotExist), ExitNeedsReview, "deferred_setup_receipt_unavailable")
	}
	client := s.liveClient(owner)
	genOK := client == nil
	if client != nil {
		_, genOK = s.readGeneration(client)
	} else if owner.OwnerLocked && oneOf(owner.State, "ready", "stale_runtime") {
		s.Block(ExitNeedsReview, "control_origin_unavailable")
	}
	hosts := s.localHosts()
	s.describeHosts(hosts, client == nil, genOK)
	s.inspectHostHooks(hosts)
	if client != nil {
		s.attachHookReceipts(client, hosts, false)
	}
	if s.has("include-logs") {
		s.showLogs(owner, client)
	}
	if genOK && len(s.Generation.AvailableBridges) == 0 && s.Generation.Active == nil {
		s.recommendProcessing()
	}
}

func isProcessingCLI(kind string) bool {
	return oneOf(kind, "codex", "pi", "traex", "antigravity")
}

func (s *session) describeHosts(hosts []agents.DetectedHost, offline, genOK bool) {
	seen := map[string]bool{}
	g := &s.Generation
	for _, host := range hosts {
		kind := host.Kind
		if seen[kind] || !isAgent(kind) {
			continue
		}
		seen[kind] = true
		if host.Detected && host.SupportsProcessingCLI && host.Executable != "" && isProcessingCLI(kind) {
			if offline {
				g.AvailableBridges = append(g.AvailableBridges, kind)
			} else if genOK && !slices.Contains(g.AvailableBridges, kind) {
				g.DetectedUnconfiguredCLIs = append(g.DetectedUnconfiguredCLIs, kind)
			}
		}
		if s.wantsAgent(kind) {
			s.Connections.Hosts = append(s.Connections.Hosts, hostSummary{Kind: kind, Detected: host.Detected})
		}
	}
	slices.Sort(g.AvailableBridges)
	slices.Sort(g.DetectedUnconfiguredCLIs)
}

func (s *session) recommendProcessing() {
	g := &s.Generation
	g.MissingProcessingCLIHint = processingHint
	detected := g.DetectedUnconfiguredCLIs
	if len(detected) > 0 {
		g.MissingProcessingCLIHint = fmt.Sprintf(unconfiguredProcessingHintFormat, strings.Join(detected, "、"))
	}
	for _, rec := range bootstrap.RecommendedProcessingCLIs() {
		if len(detected) == 0 || slices.Contains(detected, rec.Kind) {
			if len(detected) > 0 {
				rec.InstallCommand = ""
			}
			g.RecommendedProcessingCLIs = append(g.RecommendedProcessingCLIs, rec)
		}
	}
}

func (s *session) inspectHostHooks(hosts []agents.DetectedHost) {
	summaries := s.Connections.Hosts
	trust := make([]agents.HostHookTrustReport, len(summaries))
	var probes sync.WaitGroup
	for i, summary := range summaries {
		host, found := findHost(hosts, func(h agents.DetectedHost) bool {
			return h.Kind == summary.Kind && h.Detected && filepath.IsAbs(h.ProfileDir)
		})
		if !found || hooks.CanonicalHost(host.Kind) == "" {
			continue
		}
		report, err := s.ScanConflictsFn(host, s.hookConflictPolicyFor(host))
		if s.reject(err != nil, ExitNeedsReview, "connection_config_unreadable") {
			continue
		}
		if report.Blocked {
			s.showHookConflict()
			continue
		}
		if len(report.ManagedLegacy) > 0 {
			opts, ok := s.hostHookOptions(host)
			repair := !ok
			if ok {
				result, err := s.InstallHostConfigFn(opts)
				if !s.hookResultOK(result, err) {
					continue
				}
				repair = len(result.Previews) != 0
			}
			if repair {
				summaries[i].NeedsHookRepair = true
				s.Block(ExitActionRequired, "hook_repair_required")
				if host.Kind == agents.HostTraeIDE {
					s.action(readOnly, "repair", "trae-hooks", "--dry-run")
				} else {
					s.action(readOnly, "connect", "--agent", host.Kind, "--dry-run")
				}
				continue
			}
		}
		files, _ := agents.HookTrustConfigFiles(host.Kind, host.ProfileDir)
		if supportsHookTrust(host.Kind) && agents.HasManagedHostHooksWithBinary(host.Kind, host.ProfileDir, files, s.hookBinaryPath(host)) {
			probes.Go(func() {
				ctx, cancel := context.WithTimeout(s.ctx, doctorHookTrustProbeTimeout)
				defer cancel()
				trust[i] = s.probeHookTrust(ctx, host, files)
			})
		}
	}
	probes.Wait()
	for i, report := range trust {
		if report.NeedsTrust() {
			summaries[i].recordHookTrust(report)
			s.hookTrustAdvice(summaries[i].Kind)
		}
	}
}

func (s *session) showLogs(owner bootstrap.OwnerRuntimeStatus, client *controlplane.Client) {
	var lines []string
	var err error
	switch {
	case client != nil:
		var res controlplane.ServiceMonitorSnapshot
		res, err = client.RuntimeMonitor(s.ctx, true)
		lines = res.LogTail
	case owner.State == "stopped" && s.firstInstall():
		lines, err = s.ReadLogTailFn(filepath.Join(filepath.Dir(s.configPath), "runtime-logs", "launcher.log"), 50, 64<<10)
	}
	if err != nil {
		return
	}
	for _, line := range lines[max(0, len(lines)-50):] {
		if safe := SanitizeLogLine(line, s.HomeDir); safe != "" {
			s.Artifacts.LogTail = append(s.Artifacts.LogTail, safe)
		}
	}
}
