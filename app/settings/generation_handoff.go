package settings

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	kitui "github.com/zwhu/memlane/kit/ui"
)

type GenerationHandoffReceipt struct {
	Operation string        `json:"operation_id"`
	Reference GenerationRef `json:"reference"`
	Status    string        `json:"status"`
	Reason    string        `json:"reason"`
	Cancelled int           `json:"cancelled_sessions"`
}

type GenerationHandoffDirectory struct {
	Handoff *GenerationHandoffReceipt `json:"handoff"`
	Pending int                       `json:"pending_sessions"`
	Running int                       `json:"running_sessions"`
	Unknown int                       `json:"unconfirmed_sessions"`
}

func (a *Controller) openGenerationHandoff(ref *GenerationRef) {
	s := &a.integrations
	if !s.Generation.HandoffAvailable || s.Busy || s.HandoffOperation != "" {
		return
	}
	s.HandoffOpen, s.HandoffLoading = true, true
	s.HandoffReady = false
	s.HandoffRequest++
	request := s.HandoffRequest
	s.HandoffRef = nil
	if ref != nil {
		chosen := *ref
		s.HandoffRef = &chosen
	}
	client, ok := a.accessClient()
	if !ok {
		s.HandoffLoading = false
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		var value GenerationHandoffDirectory
		err := client.request(ctx, "GET", "/v1/generation/handoffs", nil, &value)
		a.dispatch(func() {
			if request != s.HandoffRequest || !s.HandoffOpen {
				return
			}
			s.HandoffLoading = false
			if err != nil {
				s.Error = "无法读取待提炼数量"
				return
			}
			s.Handoff = value
			s.HandoffReady = true
			s.Error = ""
		})
	}()
}

func (a *Controller) generationHandoffPanel(c *ui.Context) {
	tok := a.tokens()
	s := &a.integrations
	if !s.HandoffOpen {
		return
	}
	confirmDisabled := s.Busy || !s.HandoffReady || s.HandoffLoading || s.HandoffRef == nil ||
		(s.HandoffRef != nil && s.Generation.Active != nil && *s.HandoffRef == *s.Generation.Active)
	kitui.Dialog(c, tok, &s.HandoffOpen, kitui.DialogOptions{
		Key:             "generation-enable-review",
		Title:           "切换提炼方式？",
		Width:           kitui.DialogSmall,
		CancelText:      "取消",
		ConfirmText:     "确认启用",
		CancelDisabled:  s.Busy,
		ConfirmDisabled: confirmDisabled,
		OnCancel: func() {
			s.HandoffOpen = false
			if s.AgentModelPicker.UsingSaved {
				a.closeAgentModelPicker()
			}
		},
		OnConfirm: a.startGenerationHandoff,
		Body: func() {
			kitui.Text(c, tok, generationLabel(s.Generation, s.HandoffRef), kitui.RoleBody).FontSize(fsBody).TextColor(tok.Text1).MaxLines(2)
			if s.HandoffLoading {
				kitui.SkeletonRow(c, tok, 1, false, false)
				kitui.Text(c, tok, "正在读取任务状态…", kitui.RoleMeta)
			} else {
				if s.Handoff.Running > 0 {
					kitui.Text(c, tok, fmt.Sprintf("正在提炼 %d 个会话，切换后将接续提炼。", s.Handoff.Running), kitui.RoleMeta)
				}
				if s.Handoff.Unknown > 0 {
					kitui.Text(c, tok, fmt.Sprintf("另有 %d 个会话结果待核对。", s.Handoff.Unknown), kitui.RoleMeta)
				}
			}
			if s.Error != "" {
				kitui.Text(c, tok, s.Error, kitui.RoleMeta).TextColor(tok.Danger).MaxLines(3)
			}
		},
	})
}

func isConfirmingHandoffStatus(status string) bool {
	switch status {
	case "queued", "preparing", "stopping", "applying", "reconciling", "unknown", "result_unknown":
		return true
	}
	return false
}

func (s *IntegrationState) activeHandoffReceipt() *GenerationHandoffReceipt {
	local := s.Handoff.Handoff
	if remote := s.Generation.ActiveHandoff; remote != nil && (isConfirmingHandoffStatus(remote.Status) || local == nil || remote.Operation != local.Operation) {
		return remote
	}
	for _, op := range s.PendingOperations {
		if op.Kind == "handoffs" && (local == nil || local.Operation != op.Operation) {
			return &GenerationHandoffReceipt{Operation: op.Operation, Reference: GenerationRef{ID: op.Profile, Revision: op.Revision}, Status: "unknown"}
		}
	}
	return local
}

// The ordinary Agent list shows one row per profile, even when the switch
// targets a different revision from the one currently active.
func (a *Controller) inlineAgentHandoff() *GenerationHandoffReceipt {
	s := &a.integrations
	row := s.activeHandoffReceipt()
	if row == nil || s.DraftMode != "agent_bridge" || a.initialSetup || a.canActivateFirstRuntimeFromSettings() ||
		(!s.hasAvailableProcessingBridge() && len(s.Generation.AgentCatalogKinds) == 0) {
		return nil
	}
	target, ok := s.Generation.row(&row.Reference)
	if !ok || target.Profile.Mode != "agent_bridge" || !supportsAgentModelPicker(target.Profile.BridgeKind) {
		return nil
	}
	return row
}

func (a *Controller) agentSwitchDetail(receipt *GenerationHandoffReceipt) string {
	g := a.integrations.Generation
	row, _ := g.row(&receipt.Reference)
	model := agentSwitchModel(g, row.Profile)
	switch receipt.Status {
	case "queued", "preparing", "stopping", "applying", "unknown", "result_unknown":
		return "正在切换到 " + model + "，可离开此页"
	case "reconciling":
		return "已切换到 " + model + "，正在恢复提炼"
	case "not_registered":
		return "服务尚未收到切换到 " + model + " 的请求"
	case "not_applied":
		if g.Active != nil && *g.Active == receipt.Reference {
			return ""
		}
		detail := "本次未切换"
		if receipt.Reason == "generation_stop_unconfirmed" {
			detail = "旧任务尚未确认结束，本次未切换"
		}
		if active, ok := g.row(g.Active); ok {
			name := g.handoffTarget(*g.Active)
			if active.Profile.BridgeKind == row.Profile.BridgeKind && active.Profile.Mode == "agent_bridge" {
				name = agentSwitchModel(g, active.Profile)
			}
			detail += "，仍使用 " + name
		}
		return detail
	}
	return ""
}

func agentSwitchModel(g GenerationDirectory, profile GenerationProfile) string {
	return strings.ReplaceAll(generationAgentModelLabel(g, profile), " / ", " · ")
}

func (a *Controller) retryAgentHandoff(receipt *GenerationHandoffReceipt) {
	s := &a.integrations
	current := a.inlineAgentHandoff()
	client, ok := a.accessClient()
	if !ok || s.Busy || current == nil || *current != *receipt {
		return
	}
	if receipt.Status == "not_registered" {
		for _, op := range s.PendingOperations {
			if s.missingHandoff(op) {
				a.reviewPendingGeneration(op)
				return
			}
		}
	}
	if receipt.Status == "not_applied" && s.HandoffOperation == "" && s.Generation.HandoffAvailable &&
		!s.hasPendingGeneration() && a.generationCanUse(&receipt.Reference) && (s.Generation.Active == nil || *s.Generation.Active != receipt.Reference) {
		a.recordAndSendGenerationHandoff(client, receipt.Reference)
	}
}

func (g GenerationDirectory) handoffTarget(ref GenerationRef) string {
	if row, ok := g.row(&ref); ok {
		if row.Profile.Mode == "agent_bridge" {
			return generationBridgeLabel(row.Profile.BridgeKind)
		}
		if row.Profile.Model != "" {
			return row.Profile.Model
		}
	}
	if ref.ID != "" {
		return ref.ID
	}
	return "新模型"
}

func (a *Controller) generationHandoffStatus(c *ui.Context) {
	tok := a.tokens()
	s := &a.integrations
	row := s.activeHandoffReceipt()
	if row == nil {
		return
	}
	target := s.Generation.handoffTarget(row.Reference)
	label := map[string]string{
		"queued":         "切换已登记",
		"preparing":      "正在准备新模型",
		"stopping":       "正在等待旧模型任务结束",
		"applying":       "正在切换到 " + target,
		"reconciling":    "正在恢复剩余会话提炼",
		"applied":        "已切换，剩余会话继续提炼",
		"not_applied":    "未切换，仍使用原模型",
		"not_registered": "服务尚未收到上次切换，可重试原操作",
		"unknown":        "等待引擎确认 " + target + " 是否已生效",
		"result_unknown": "等待引擎确认 " + target + " 是否已生效",
	}[row.Status]
	if row.Status == "not_applied" && row.Reason == "generation_stop_unconfirmed" {
		label = "引擎尚未确认旧任务已结束，本次未切换。稍后可以重试。"
	}
	if label == "" {
		return
	}
	if row.Status == "not_applied" && row.Reason == "generation_provider_unavailable" {
		label = "新模型服务无法连接，仍使用原模型"
	}
	ui.Row(c).FillWidth().Gap(12).AlignItems(ui.Center).Children(func() {
		kitui.Text(c, tok, label, kitui.RoleMeta)
	})
}

func (s *IntegrationState) missingHandoff(op generationUIOperation) bool {
	row := s.Handoff.Handoff
	return op.Kind == "handoffs" && s.HandoffOperation == op.Operation && row != nil &&
		row.Operation == op.Operation && row.Reference == (GenerationRef{ID: op.Profile, Revision: op.Revision}) && row.Status == "not_registered"
}

func (s *IntegrationState) pendingActionLabel(op generationUIOperation) string {
	if s.missingHandoff(op) {
		return "重试原切换"
	}
	return "核对原操作"
}

func (a *Controller) startGenerationHandoff() {
	s := &a.integrations
	client, ok := a.accessClient()
	if !ok || s.Busy || !s.HandoffReady || s.HandoffLoading || s.HandoffOperation != "" || s.HandoffRef == nil || !a.generationCanUse(s.HandoffRef) {
		return
	}
	a.recordAndSendGenerationHandoff(client, *s.HandoffRef)
}

func (a *Controller) recordAndSendGenerationHandoff(client ProjectControlClient, ref GenerationRef) {
	s := &a.integrations
	op := generationUIOperation{Operation: integrationOperation(), Kind: "handoffs", Profile: ref.ID, Revision: ref.Revision}
	if err := a.recordGenerationOperation(op); err != nil {
		s.Error = "无法记录切换操作，尚未发送"
		return
	}
	s.AgentChoiceID, s.ProviderChoiceID = "", ""
	a.sendGenerationHandoff(client, op)
}

func (a *Controller) sendGenerationHandoff(client ProjectControlClient, op generationUIOperation) {
	s := &a.integrations
	ref := GenerationRef{ID: op.Profile, Revision: op.Revision}
	s.Busy = true
	s.HandoffOpen, s.HandoffReady = false, false
	s.HandoffOperation = op.Operation
	s.Handoff.Handoff = &GenerationHandoffReceipt{Operation: op.Operation, Reference: ref, Status: "applying"}
	revision := s.Generation.Revision
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		var value GenerationHandoffDirectory
		err := client.request(ctx, "POST", "/v1/generation/handoffs", map[string]any{"profile": ref, "expected_revision": revision, "operation_id": op.Operation}, &value)
		a.dispatch(func() {
			s.Busy = false
			if err != nil {
				var rejected *ControlResponseError
				if errors.As(err, &rejected) && rejected.Status >= 400 && rejected.Status < 500 {
					s.Error = err.Error()
					s.Handoff.Handoff = &GenerationHandoffReceipt{Operation: op.Operation, Reference: ref, Status: "not_applied", Reason: rejected.Code}
					if a.finishGenerationOperation(op.Operation) {
						s.HandoffOperation = ""
					}
					return
				}
				s.Error = ""
				s.Handoff.Handoff = &GenerationHandoffReceipt{Operation: op.Operation, Reference: ref, Status: "unknown"}
			} else {
				s.Handoff = value
				s.HandoffOpen = false
				s.Error = ""
			}
			a.pollGenerationHandoff(op.Operation)
		})
	}()
}

// A switch can finish in the gateway after the desktop receives an unknown result.
func (a *Controller) refreshGenerationHandoffIfDue(now time.Time) {
	s := &a.integrations
	if s.Busy || s.Loading || now.Before(s.NextHandoffCheck) || !a.canDispatch() {
		return
	}
	op := s.HandoffOperation
	if op == "" {
		if receipt := s.activeHandoffReceipt(); receipt != nil && isConfirmingHandoffStatus(receipt.Status) {
			op = receipt.Operation
		}
	}
	if op == "" {
		for _, pending := range s.PendingOperations {
			if pending.Kind == "handoffs" {
				op = pending.Operation
				break
			}
		}
	}
	if op != "" {
		a.pollGenerationHandoff(op)
	}
}

func (a *Controller) pollGenerationHandoff(operation string) {
	s := &a.integrations
	client, ok := a.accessClient()
	if !ok || s.Busy {
		return
	}
	s.Busy = true
	s.HandoffOperation = operation
	s.NextHandoffCheck = time.Now().Add(10 * time.Second)
	go func() {
		var value GenerationHandoffDirectory
		var directory GenerationDirectory
		var err error
		for n := 0; n < 180; n++ {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			err = client.request(ctx, "GET", "/v1/generation/handoffs/"+url.PathEscape(operation), nil, &value)
			cancel()
			if err != nil || value.Handoff == nil {
				break
			}
			snapshot := value
			a.dispatch(func() { s.Handoff = snapshot })
			if value.Handoff.Status == "applied" || value.Handoff.Status == "not_applied" || value.Handoff.Status == "unknown" || value.Handoff.Status == "result_unknown" {
				break
			}
			time.Sleep(time.Second)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		readErr := client.request(ctx, "GET", "/v1/generation", nil, &directory)
		a.dispatch(func() {
			s.Busy = false
			if readErr == nil {
				s.Generation = directory
			}
			if err != nil || value.Handoff == nil {
				var missing *ControlResponseError
				if readErr == nil && errors.As(err, &missing) && missing.Status == http.StatusNotFound && missing.Code == "not_found" {
					for _, op := range s.PendingOperations {
						if op.Kind == "handoffs" && op.Operation == operation {
							s.Handoff.Handoff = &GenerationHandoffReceipt{Operation: operation, Reference: GenerationRef{ID: op.Profile, Revision: op.Revision}, Status: "not_registered"}
							s.Error = ""
							return
						}
					}
				}
				s.Error = "暂时无法读取切换结果，服务恢复后会自动核对"
				return
			}
			s.Handoff = value
			if readErr != nil {
				s.Error = "暂时无法读取当前模型，将继续核对切换结果"
				return
			}
			terminal := value.Handoff.Status == "applied" || value.Handoff.Status == "not_applied"
			if !terminal {
				if directory.ActiveHandoff != nil || directory.Active == nil || *directory.Active != value.Handoff.Reference {
					return
				}
				s.Handoff = GenerationHandoffDirectory{}
			}
			if !a.finishGenerationOperation(operation) {
				return
			}
			s.HandoffOperation = ""
			s.HandoffOpen = false
			if s.AgentModelPicker.ID == value.Handoff.Reference.ID && (terminal || (directory.Active != nil && *directory.Active == value.Handoff.Reference)) {
				a.closeAgentModelPicker()
			}
			s.Error = ""
			if s.MessageScope == "generation" {
				s.Message, s.MessageScope = "", ""
			}
		})
	}()
}
