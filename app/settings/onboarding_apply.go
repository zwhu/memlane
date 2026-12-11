package settings

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/internal/bootstrap"
	"github.com/zwhu/memlane/internal/controlplane"
	kitui "github.com/zwhu/memlane/kit/ui"
)

func onboardingFallbackSkillPath() string {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return compactHomePath(filepathJoin(home, ".agents", "skills", "memlane-recall", "SKILL.md"))
	}
	return "~/.agents/skills/memlane-recall/SKILL.md"
}

func filepathJoin(parts ...string) string {
	return strings.Join(parts, "/")
}

func (a *Controller) buildOnboardingApplyItems() []onboardingApplyItem {
	pendingAgents := a.onboardingSelectedPendingAgents()
	pendingProjects := a.onboardingSelectedPendingProjects()
	procPending := a.onboardingProcPending()
	var items []onboardingApplyItem

	if len(pendingAgents) > 0 {
		items = append(items, onboardingApplyItem{
			ID:     "skill",
			Kind:   "skill",
			Label:  "安装 memlane-recall Skill",
			Sub:    onboardingFallbackSkillPath(),
			Status: applyWait,
		})
	}
	for _, ag := range pendingAgents {
		files := compactHomePath(ag.Profile)
		if prev, ok := a.integrations.ConnectionPreviews[ag.ID]; ok && len(prev.Files) > 0 {
			compact := make([]string, 0, len(prev.Files))
			for _, f := range prev.Files {
				compact = append(compact, compactHomePath(f))
			}
			files = strings.Join(compact, " · ")
		}
		items = append(items, onboardingApplyItem{
			ID:     "agent:" + ag.ID,
			Kind:   "agent",
			Ref:    ag.ID,
			Label:  "连接 " + connectionName(ag.Kind),
			Sub:    "备份并写入 " + firstNonEmptyText(files, "内置 Hooks 与 MCP 配置"),
			Status: applyWait,
		})
	}
	totalAgents := len(pendingAgents)
	for _, row := range a.integrations.Connections.Connections {
		if isAgentVisibleInBeta(row) && onboardingConnectionConnected(row) && !needsHookRepair(row) {
			totalAgents++
		}
	}
	for _, proj := range pendingProjects {
		sub := compactHomePath(proj.Path)
		if totalAgents > 0 {
			sub += fmt.Sprintf(" · 授权 %d 个 Agent 读写", totalAgents)
		}
		items = append(items, onboardingApplyItem{
			ID:     "project:" + proj.Path,
			Kind:   "project",
			Ref:    proj.Path,
			Label:  "加入 " + proj.Name,
			Sub:    sub,
			Status: applyWait,
		})
	}
	if procPending {
		items = append(items,
			onboardingApplyItem{
				ID:     "verify",
				Kind:   "verify",
				Label:  "验证 " + firstNonEmptyText(a.onboardingProcSummaryLabel(), "提炼模型"),
				Sub:    "发送一次测试请求，检查连通性与结构化输出",
				Status: applyWait,
			},
			onboardingApplyItem{
				ID:     "enable",
				Kind:   "enable",
				Label:  "启用记忆提炼",
				Sub:    "之后采集的对话会在后台自动整理",
				Status: applyWait,
			},
		)
	}
	return items
}

func (a *Controller) startOnboardingApply() {
	if !a.canDispatch() {
		return
	}
	items := a.buildOnboardingApplyItems()
	if len(items) == 0 {
		a.goOnboardingStage(onboardingStageTry)
		return
	}
	a.cancelOnboardingApply()
	ap := &a.onboarding.Apply
	ap.Run++
	run := ap.Run
	ap.Items = items
	ap.Current = 0
	ap.Running = true
	ap.Done = false
	ap.Failed = false
	a.onboarding.Stage = onboardingStageApply
	a.onboarding.Scroll.Y = 0
	a.ensureOnboardingFirstMemorySince()

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	ap.Cancel = cancel
	go a.runOnboardingApplySequence(ctx, run, 0)
}

func (a *Controller) retryOnboardingVerify() {
	ap := &a.onboarding.Apply
	if ap.Running || !a.canDispatch() {
		return
	}
	idx := -1
	for i := range ap.Items {
		if ap.Items[i].Kind == "verify" {
			idx = i
			break
		}
	}
	if idx < 0 {
		return
	}
	ap.Items[idx].Label = "验证 " + firstNonEmptyText(a.onboardingProcSummaryLabel(), "提炼模型")
	ap.Items[idx].Status = applyWait
	ap.Items[idx].Err = ""
	ap.Items[idx].Note = ""
	ap.Items[idx].Elapsed = 0
	for j := idx + 1; j < len(ap.Items); j++ {
		if ap.Items[j].Kind == "enable" {
			ap.Items[j].Status = applyWait
			ap.Items[j].Err = ""
			ap.Items[j].Note = ""
		}
	}
	ap.Run++
	run := ap.Run
	ap.Current = idx
	ap.Running = true
	ap.Failed = false
	ap.Done = false
	ctx, cancel := context.WithTimeout(context.Background(), 7*time.Minute)
	ap.Cancel = cancel
	go a.runOnboardingApplySequence(ctx, run, idx)
}

func (a *Controller) stopOnboardingVerify() {
	ap := &a.onboarding.Apply
	if !ap.Running {
		return
	}
	if ap.Cancel != nil {
		ap.Cancel()
		ap.Cancel = nil
	}
	for i := range ap.Items {
		if ap.Items[i].Kind == "verify" && ap.Items[i].Status == applyRun {
			ap.Items[i].Status = applyFail
			ap.Items[i].Err = "已停止验证。配置已保存，可以换一种方式或稍后再配。"
			if !ap.Items[i].StartedAt.IsZero() {
				ap.Items[i].Elapsed = time.Since(ap.Items[i].StartedAt)
			}
			break
		}
	}
	ap.Running = false
	ap.Failed = true
}

func (a *Controller) skipOnboardingVerify() {
	ap := &a.onboarding.Apply
	if ap.Running {
		return
	}
	for i := range ap.Items {
		if (ap.Items[i].Kind == "verify" || ap.Items[i].Kind == "enable") && ap.Items[i].Status != applyOK {
			ap.Items[i].Status = applySkip
			ap.Items[i].Err = ""
			ap.Items[i].Note = "已跳过 · 对话会先保存为原始记录，设置提炼后自动整理"
		}
	}
	ap.Failed = false
	ap.Running = false
	ap.Done = true
}

func (a *Controller) runOnboardingApplySequence(ctx context.Context, run uint64, startIdx int) {
	client, ok := a.accessClient()
	if !ok {
		a.dispatch(func() {
			if a.onboarding.Apply.Run != run {
				return
			}
			a.onboarding.Apply.Running = false
			a.onboarding.Apply.Failed = true
		})
		return
	}
	apiCl, err := client.apiClient()
	if err != nil {
		msg := ControlUserError(err)
		a.dispatch(func() {
			if a.onboarding.Apply.Run != run {
				return
			}
			if startIdx < len(a.onboarding.Apply.Items) {
				a.onboarding.Apply.Items[startIdx].Status = applyFail
				a.onboarding.Apply.Items[startIdx].Err = msg
			}
			a.onboarding.Apply.Running = false
			a.onboarding.Apply.Failed = true
		})
		return
	}

	// Snapshot items & draft on UI goroutine? They are already set before goroutine launch.
	// Read current count safely.
	var total int
	doneCh := make(chan struct{})
	a.dispatch(func() {
		total = len(a.onboarding.Apply.Items)
		close(doneCh)
	})
	<-doneCh

	var savedRef GenerationRef
	var savedDir GenerationDirectory
	skillDone := false

	for idx := startIdx; idx < total; idx++ {
		if ctx.Err() != nil {
			return
		}
		var item onboardingApplyItem
		ch := make(chan struct{})
		a.dispatch(func() {
			if a.onboarding.Apply.Run == run && idx < len(a.onboarding.Apply.Items) {
				a.onboarding.Apply.Current = idx
				a.onboarding.Apply.Items[idx].Status = applyRun
				a.onboarding.Apply.Items[idx].StartedAt = time.Now()
				item = a.onboarding.Apply.Items[idx]
			}
			close(ch)
		})
		<-ch
		if item.ID == "" {
			return
		}

		switch item.Kind {
		case "skill":
			// Shared skill is installed atomically during the first agent apply; mark ready immediately.
			skillDone = true
			a.dispatch(func() {
				if a.onboarding.Apply.Run != run {
					return
				}
				a.onboarding.Apply.Items[idx].Status = applyOK
			})

		case "agent":
			a.applyOnboardingAgentItem(ctx, run, idx, item.Ref, apiCl)
			_ = skillDone

		case "project":
			a.applyOnboardingProjectItem(ctx, run, idx, item.Ref, apiCl)

		case "verify":
			ref, dir, ok := a.applyOnboardingVerifyItem(ctx, run, idx, client, apiCl)
			if !ok {
				return
			}
			savedRef, savedDir = ref, dir

		case "enable":
			if !a.applyOnboardingEnableItem(ctx, run, idx, savedRef, savedDir, apiCl) {
				return
			}
		}
	}

	a.dispatch(func() {
		if a.onboarding.Apply.Run != run {
			return
		}
		a.onboarding.Apply.Cancel = nil
		a.onboarding.Apply.Running = false
		a.onboarding.Apply.Done = true
		a.RefreshIntegrations()
		a.RefreshProjectDirectory()
	})
}

func (a *Controller) applyOnboardingAgentItem(ctx context.Context, run uint64, idx int, agentID string, apiCl *api.Client) {
	var row AgentConnection
	var found bool
	ch := make(chan struct{})
	a.dispatch(func() {
		for _, r := range a.integrations.Connections.Connections {
			if r.ID == agentID {
				row, found = r, true
				break
			}
		}
		close(ch)
	})
	<-ch
	if !found {
		a.dispatch(func() {
			if a.onboarding.Apply.Run == run {
				a.onboarding.Apply.Items[idx].Status = applyOK
			}
		})
		return
	}
	action := ternary(needsHookRepair(row), "repair", "connect")
	wasRepair := needsHookRepair(row)
	var preview controlplane.ConnectionPreview
	if err := apiCl.ControlConnectionAction(ctx, http.MethodGet, agentID, "preview", nil, &preview); err != nil {
		msg := ControlUserError(err)
		a.dispatch(func() {
			if a.onboarding.Apply.Run == run {
				a.onboarding.Apply.Items[idx].Status = applyWarn
				a.onboarding.Apply.Items[idx].Note = "预览失败：" + msg
			}
		})
		return
	}
	if !preview.OK {
		reason := "配置预览存在阻塞项，请稍后在设置页查看"
		if len(preview.Blockers) > 0 {
			reason = "无法写入（" + strings.Join(preview.Blockers, "、") + "）"
		}
		a.dispatch(func() {
			if a.onboarding.Apply.Run == run {
				setMap(&a.integrations.ConnectionPreviews, agentID, preview)
				a.onboarding.Apply.Items[idx].Status = applyWarn
				a.onboarding.Apply.Items[idx].Note = reason
			}
		})
		return
	}
	payload := map[string]any{"action": action}
	if preview.Revision > 0 {
		payload["expected_revision"] = preview.Revision
	}
	var out controlplane.ConnectionActionResult
	if err := apiCl.ControlConnectionAction(ctx, http.MethodPost, agentID, "apply", payload, &out); err != nil {
		msg := ControlUserError(err)
		a.dispatch(func() {
			if a.onboarding.Apply.Run == run {
				a.onboarding.Apply.Items[idx].Status = applyWarn
				a.onboarding.Apply.Items[idx].Note = "连接未完成：" + msg
			}
		})
		return
	}
	var dir ConnectionsDirectory
	readErr := apiCl.ControlConnections(ctx, false, &dir)
	a.dispatch(func() {
		if a.onboarding.Apply.Run != run {
			return
		}
		if readErr == nil {
			a.integrations.Connections = dir
			a.integrations.ConnectionsLoaded = true
		}
		setMap(&a.integrations.ConnectionPreviews, agentID, preview)
		delete(a.onboarding.SelectedAgents, agentID)
		if row.Kind == "trae_ide" {
			a.onboarding.Apply.Items[idx].Status = applyWarn
			a.onboarding.Apply.Items[idx].Note = "⌘Q 完全退出并重启 TRAE CN，确认「设置 → Hooks → 全局开关」已开启后生效"
		} else {
			a.onboarding.Apply.Items[idx].Status = applyOK
			if wasRepair {
				a.onboarding.Apply.Items[idx].Note = "已修复旧版 Hooks 条目"
			}
		}
	})
}

func (a *Controller) applyOnboardingProjectItem(ctx context.Context, run uint64, idx int, path string, apiCl *api.Client) {
	var name string
	var rev int64
	ch := make(chan struct{})
	a.dispatch(func() {
		rev = a.access.Directory.Revision
		for _, cand := range a.onboardingProjectCandidates() {
			if cand.Path == path {
				name = cand.Name
				break
			}
		}
		close(ch)
	})
	<-ch
	if name == "" {
		parts := strings.Split(strings.TrimRight(path, "/"), "/")
		name = parts[len(parts)-1]
	}
	// Refresh latest project revision before creating
	var curDir AccessDirectory
	if err := apiCl.ControlProjects(ctx, &curDir); err == nil {
		rev = curDir.Revision
	}
	var created struct {
		Project AccessProject `json:"project"`
	}
	if err := apiCl.ControlCreateProject(ctx, rev, name, path, "", nil, &created); err != nil {
		msg := ControlUserError(err)
		a.dispatch(func() {
			if a.onboarding.Apply.Run == run {
				a.onboarding.Apply.Items[idx].Status = applyWarn
				a.onboarding.Apply.Items[idx].Note = "加入失败：" + msg
			}
		})
		return
	}
	var updatedDir AccessDirectory
	dirErr := apiCl.ControlProjects(ctx, &updatedDir)
	a.dispatch(func() {
		if a.onboarding.Apply.Run != run {
			return
		}
		delete(a.onboarding.SelectedProjects, path)
		if dirErr == nil {
			a.ApplyAccessDirectory(updatedDir)
		}
		a.onboarding.Apply.Items[idx].Status = applyOK
	})
}

func (a *Controller) applyOnboardingVerifyItem(ctx context.Context, run uint64, idx int, client ProjectControlClient, apiCl *api.Client) (GenerationRef, GenerationDirectory, bool) {
	var profile GenerationProfile
	var profileID, key string
	var revision int64
	var preErr string
	ch := make(chan struct{})
	a.dispatch(func() {
		s := &a.integrations
		profile = s.draftProfile()
		if profile.Mode == "agent_bridge" && !s.Generation.agentProfileAvailable(profile) {
			preErr = "所选本机 Agent CLI 当前不可用，请确认已登录并重试，或换一种提炼方式。"
		} else if profile.Mode == "agent_bridge" && profile.Model == "" {
			preErr = "尚未读取到所选 CLI 的模型，请确认已登录或换一种提炼方式。"
		} else if err := s.generationParameterError(); err != nil {
			preErr = err.Error()
		} else if profile.Mode == "provider" && (strings.TrimSpace(profile.Model) == "" || strings.TrimSpace(profile.Endpoint) == "" || (profile.Provider != "ollama" && s.APIKey == "" && !s.CredentialConfigured)) {
			preErr = "请先填写接口地址、模型 ID" + ternary(profile.Provider == "ollama", "。", "和 API Key。")
		}
		if preErr == "" {
			profileID = s.ProfileID
			if profileID == "" {
				profileID = ternary(profile.Mode == "agent_bridge", "agent-"+profile.BridgeKind, "api-"+integrationOperation())
				s.ProfileID = profileID
			}
			key = ternary(profile.Provider == "ollama", "", s.APIKey)
			s.APIKey = ""
			s.KeyEpoch++
			revision = s.Generation.Revision
		}
		close(ch)
	})
	<-ch

	failVerify := func(msg string) {
		a.dispatch(func() {
			if a.onboarding.Apply.Run != run {
				return
			}
			it := &a.onboarding.Apply.Items[idx]
			it.Status = applyFail
			it.Err = msg
			if !it.StartedAt.IsZero() {
				it.Elapsed = time.Since(it.StartedAt)
			}
			a.onboarding.Apply.Running = false
			a.onboarding.Apply.Failed = true
			a.onboarding.Apply.Cancel = nil
		})
	}

	if preErr != "" {
		failVerify(preErr)
		return GenerationRef{}, GenerationDirectory{}, false
	}

	started := time.Now()
	// 1. Save profile candidate
	saveCtx, saveCancel := context.WithTimeout(ctx, 25*time.Second)
	payload := map[string]any{"expected_revision": revision, "operation_id": integrationOperation(), "profile": profile}
	if key != "" {
		payload["api_key"] = key
	}
	var saveResp struct {
		Result GenerationRef `json:"result"`
	}
	err := apiCl.ControlSaveGenerationProfile(saveCtx, profileID, payload, &saveResp)
	saveCancel()
	key = ""
	delete(payload, "api_key")
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return GenerationRef{}, GenerationDirectory{}, false
		}
		failVerify("保存配置失败：" + ControlUserError(err))
		return GenerationRef{}, GenerationDirectory{}, false
	}
	var dir GenerationDirectory
	if err = apiCl.ControlGeneration(ctx, &dir); err != nil {
		failVerify("读取已保存配置失败：" + ControlUserError(err))
		return GenerationRef{}, GenerationDirectory{}, false
	}

	// 2. Real model validation
	validateClient := client
	hc := controlplane.NewLoopbackHTTPClient(client.HTTP, 0)
	hc.Timeout = 7 * time.Minute
	validateClient.HTTP = hc
	validateAPICl, err := validateClient.apiClient()
	if err != nil {
		failVerify("模型验证请求失败：" + ControlUserError(err))
		return GenerationRef{}, GenerationDirectory{}, false
	}
	var receipt GenerationValidation
	err = validateAPICl.ControlValidateGeneration(ctx, map[string]any{
		"expected_revision": dir.Revision, "operation_id": integrationOperation(), "profile": saveResp.Result,
	}, &receipt)
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return GenerationRef{}, GenerationDirectory{}, false
		}
		failVerify("模型验证请求失败：" + ControlUserError(err))
		return GenerationRef{}, GenerationDirectory{}, false
	}
	if receipt.Status != "passed" || !receipt.Plain || !receipt.Schema || !receipt.Quality {
		detail := firstNonEmptyText(generationValidationMessages[receipt.ErrorCode], generationValidationDiagnosticLine(receipt), "所选模型未通过结构化输出测试，请检查模型配置或换一种提炼方式。")
		failVerify(detail)
		return GenerationRef{}, GenerationDirectory{}, false
	}
	if err = apiCl.ControlGeneration(ctx, &dir); err != nil {
		failVerify("刷新验证状态失败：" + ControlUserError(err))
		return GenerationRef{}, GenerationDirectory{}, false
	}
	elapsed := time.Since(started)
	a.dispatch(func() {
		if a.onboarding.Apply.Run != run {
			return
		}
		a.integrations.Generation = dir
		a.integrations.Validation = receipt
		it := &a.onboarding.Apply.Items[idx]
		it.Status = applyOK
		it.Elapsed = elapsed
		it.Note = fmt.Sprintf("%.1f 秒 · 结构化输出正常", elapsed.Seconds())
	})
	return saveResp.Result, dir, true
}

func (a *Controller) applyOnboardingEnableItem(ctx context.Context, run uint64, idx int, ref GenerationRef, dir GenerationDirectory, apiCl *api.Client) bool {
	actCtx, actCancel := context.WithTimeout(ctx, 25*time.Second)
	err := apiCl.ControlActivateGeneration(actCtx, map[string]any{
		"profile": ref, "expected_revision": dir.Revision, "operation_id": integrationOperation(),
	}, nil)
	actCancel()
	if err != nil {
		msg := "启用模型失败：" + ControlUserError(err)
		a.dispatch(func() {
			if a.onboarding.Apply.Run != run {
				return
			}
			a.onboarding.Apply.Items[idx].Status = applyFail
			a.onboarding.Apply.Items[idx].Err = msg
			a.onboarding.Apply.Running = false
			a.onboarding.Apply.Failed = true
			a.onboarding.Apply.Cancel = nil
		})
		return false
	}

	var finalDir GenerationDirectory
	readErr := apiCl.ControlGeneration(ctx, &finalDir)
	var reloaded *Config
	configPath := a.config.ConfigFile
	syncFirstInstall := a.config.FirstInstall != nil && configPath != "" && (a.config.FirstInstall.Setup || a.config.GenerationSetupOnly)
	if syncFirstInstall {
		if activeRow, ok := finalDir.row(&ref); ok && len(activeRow.Digest) == 64 {
			if exe, exeErr := os.Executable(); exeErr == nil {
				if prepared, openErr := bootstrap.OpenLocalRuntime(configPath, exe); openErr == nil {
					if actErr := bootstrap.ActivateFirstRuntime(ctx, prepared, bootstrap.FirstGenerationReference{ID: ref.ID, Revision: int64(ref.Revision)}, activeRow.Digest, int64(finalDir.Revision)); actErr == nil {
						_ = bootstrap.ClearFirstSetupDeferred(configPath)
						if cfg, loadErr := LoadConfig(configPath); loadErr == nil {
							reloaded = &cfg
						}
					}
				}
			}
		}
	}

	a.dispatch(func() {
		if a.onboarding.Apply.Run != run {
			return
		}
		if readErr == nil {
			a.integrations.Generation = finalDir
		}
		if reloaded != nil {
			a.setConfig(*reloaded)
			a.setupDeferredMode = false
			if a.host.RuntimeConfigLoaded != nil {
				a.host.RuntimeConfigLoaded(*reloaded)
			}
		}
		a.onboarding.Apply.Items[idx].Status = applyOK
	})
	return true
}

func (a *Controller) onboardingApplyBody(c *ui.Context, tok *kitui.Tokens) {
	ap := &a.onboarding.Apply
	if len(ap.Items) == 0 {
		ui.Text(c, "没有需要应用的改动").Font(kitui.FontUI).FontSize(kitui.FSTitle).FontWeight(600).TextColor(tok.Text1)
		return
	}
	if ap.Running {
		c.After(500 * time.Millisecond)
	}

	doneCount, warnCount := 0, 0
	for _, it := range ap.Items {
		if it.Status == applyOK || it.Status == applyWarn || it.Status == applySkip {
			doneCount++
		}
		if it.Status == applyWarn {
			warnCount++
		}
	}
	title := "正在应用设置"
	lead := "每一步都在本机完成，改动前自动备份原配置。"
	if ap.Failed {
		title = "提炼验证没有通过"
		lead = "其他设置已经生效，不受影响。换一种提炼方式或稍后再配都可以。"
	} else if ap.Done {
		title = "设置好了"
		if warnCount > 0 {
			lead = fmt.Sprintf("有 %d 项需要你稍后顺手处理，不影响继续。", warnCount)
		} else {
			lead = "接下来花一分钟，亲眼看看它怎么工作。"
		}
	}

	pct := float32(doneCount) / float32(max(1, len(ap.Items)))
	meterCol := tok.Accent
	if ap.Done {
		meterCol = tok.OK
	}

	ui.Column(c.Key("ob-apply-root")).FillWidth().Children(func() {
		ui.Text(c, title).Font(kitui.FontUI).FontSize(kitui.FSTitle).FontWeight(600).TextColor(tok.Text1).LineHeight(1.3)
		ui.Text(c, lead).Font(kitui.FontUI).FontSize(kitui.FSBody).FontWeight(400).TextColor(tok.Text2).LineHeight(1.6).Margin(kitui.Sp1, 0, 0, 0)

		// 3px progress meter
		ui.Box(c.Key("ob-apply-meter")).FillWidth().Height(3).Radius(2).Background(tok.Fill2).Margin(kitui.Sp5, 0, 0, 0).
			DrawOver(func(p *ui.Painter, r ui.Rect) {
				if pct > 0 {
					p.Fill(ui.Rect{X: r.X, Y: r.Y, W: r.W * pct, H: r.H}, meterCol, 2)
				}
			})

		// Checklist group
		ui.Column(c.Key("ob-apply-list")).FillWidth().Margin(kitui.Sp5, 0, 0, 0).
			Radius(kitui.RadiusCard).Background(tok.Fill1).Border(1, tok.Border).
			Clip().Gap(1).Dividers(1, tok.Border).Children(func() {
			for i := range ap.Items {
				it := ap.Items[i]
				dimmed := it.Status == applyWait || it.Status == applySkip
				elapsed := it.Elapsed
				if it.Status == applyRun && !it.StartedAt.IsZero() {
					elapsed = time.Since(it.StartedAt)
				}

				ui.Column(c.Key("ob-apply-entry-"+it.ID)).FillWidth().Gap(0).Children(func() {
					row := ui.Row(c.Key("ob-apply-row-"+it.ID)).FillWidth().MinHeight(48).Padding(kitui.Sp2, kitui.Sp4).
						AlignItems(ui.Center).Gap(kitui.Sp3)
					if dimmed {
						row.Opacity(0.55)
					}
					row.Children(func() {
						onboardingStatusCircle(c, tok, string(it.Status))
						ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
							ui.Text(c, it.Label).Font(kitui.FontUI).FontSize(kitui.FSBody).FontWeight(500).TextColor(tok.Text1).SingleLine()
							descText := firstNonEmptyText(it.Note, it.Sub)
							descCol := tok.Text3
							if it.Status == applyWarn {
								descCol = tok.Warning
							}
							descEl := ui.Text(c, descText).FontSize(kitui.FSCaption).TextColor(descCol).LineHeight(1.5)
							if it.Note == "" && (it.Kind == "skill" || it.Kind == "agent") {
								descEl.Font(kitui.FontMono)
							} else {
								descEl.Font(kitui.FontUI)
							}
						})
						if it.Kind == "verify" && (it.Status == applyRun || it.Status == applyFail) {
							ui.Text(c, fmt.Sprintf("%.1f 秒", elapsed.Seconds())).
								Font(kitui.FontMono).FontSize(kitui.FSCaption).FontFeatures("tnum").TextColor(tok.Text3).Shrink(0).SingleLine()
						}
					})

					// Slow verification warning (> 15s) with "停止验证"
					if it.Kind == "verify" && it.Status == applyRun && elapsed >= 15*time.Second {
						ui.Row(c.Key("ob-apply-slow")).FillWidth().Padding(0, kitui.Sp4, kitui.Sp3, kitui.Sp4+30).
							AlignItems(ui.Center).Gap(kitui.Sp2).Children(func() {
							ui.Text(c, "模型响应较慢，仍在等待结构化输出。").Font(kitui.FontUI).FontSize(kitui.FSFootnote).TextColor(tok.Warning).Grow(1).MinWidth(0)
							kitui.SmallButton(c, tok, "停止验证", nil, a.stopOnboardingVerify)
						})
					}

					// Inline failure recovery box
					if it.Err != "" {
						ui.Column(c.Key("ob-apply-err-"+it.ID)).FillWidth().Padding(0, kitui.Sp4, kitui.Sp3, kitui.Sp4+30).Children(func() {
							ui.Column(c).FillWidth().Padding(kitui.Sp3).Gap(kitui.Sp2).Radius(kitui.Radius).
								Background(tok.Danger.Alpha(0.10)).Children(func() {
								errTitle := ternary(strings.HasPrefix(it.Err, "已停止"), "已停止", "验证未通过")
								ui.Text(c, errTitle).Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(600).TextColor(tok.Danger).SingleLine()
								ui.Text(c, it.Err).Font(kitui.FontUI).FontSize(kitui.FSFootnote).TextColor(tok.Text2).LineHeight(1.6)
								ui.Row(c).Gap(kitui.Sp2).Children(func() {
									kitui.SmallButton(c, tok, "换一种提炼方式…", nil, func() {
										a.openOnboardingProcSheet(true)
									})
								})
							})
						})
					}
				})
			}
		})
	})
}
