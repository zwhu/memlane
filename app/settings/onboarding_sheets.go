package settings

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"
	kitui "github.com/zwhu/memlane/kit/ui"
)

type onboardingProviderPreset struct {
	Base  string
	Model string
}

var onboardingProviderPresets = map[string]onboardingProviderPreset{
	"OpenAI":      {Base: "https://api.openai.com/v1", Model: "gpt-4.1-mini"},
	"Anthropic":   {Base: "https://api.anthropic.com", Model: "claude-sonnet-4-5"},
	"Gemini":      {Base: "https://generativelanguage.googleapis.com/v1beta", Model: "gemini-2.5-flash"},
	"OpenAI 兼容":   {Base: "", Model: ""},
	"Ollama":      {Base: "http://127.0.0.1:11434", Model: "qwen2.5:14b"},
}

func (a *Controller) onboardingFilesSheet(c *ui.Context, tok *kitui.Tokens) {
	ob := &a.onboarding
	if !ob.FilesSheetOpen {
		return
	}
	s := &a.integrations
	available, _ := a.onboardingVisibleAgents()
	var list []AgentConnection
	for _, row := range available {
		if ob.SelectedAgents[row.ID] || onboardingConnectionConnected(row) {
			list = append(list, row)
		}
	}
	if len(list) == 0 {
		list = available
	}
	skillPath := ""
	for _, row := range list {
		if prev, ok := s.ConnectionPreviews[row.ID]; ok && prev.SkillPath != "" {
			skillPath = compactHomePath(prev.SkillPath)
			break
		}
	}
	if skillPath == "" {
		skillPath = onboardingFallbackSkillPath()
	}

	kitui.Dialog(c, tok, &ob.FilesSheetOpen, kitui.DialogOptions{
		Key: "ob-files-dialog", Title: "将写入的文件", Width: kitui.DialogLarge, ScrollBody: true,
		HideCancel: true, ConfirmText: "好", OnConfirm: func() { ob.FilesSheetOpen = false },
		Body: func() {
			ui.Text(c, "只增删带 Memlane 标识的条目，不改动其他插件；写入前把原文件备份到 "+onboardingBackupDir+"。").
				Font(kitui.FontUI).FontSize(kitui.FSFootnote).TextColor(tok.Text2).LineHeight(1.6)

			ui.Text(c, "共享召回 Skill（所有 Agent 按需调用）").
				Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(500).TextColor(tok.Text2).Margin(kitui.Sp3, 0, 0, 0)
			ui.Column(c).FillWidth().Padding(kitui.Sp2, kitui.Sp3).Radius(kitui.RadiusCard).
				Background(tok.Fill1).Border(1, tok.Border).Children(func() {
				ui.Text(c, skillPath).Font(kitui.FontMono).FontSize(kitui.FSCaption).TextColor(tok.Text3)
			})

			for _, row := range list {
				prev := s.ConnectionPreviews[row.ID]
				files := prev.Files
				if len(files) == 0 && prev.Target != "" {
					files = []string{prev.Target}
				}
				if len(files) == 0 && row.Profile != "" {
					files = []string{row.Profile}
				}
				ui.Row(c).AlignItems(ui.Center).Gap(6).Margin(kitui.Sp3, 0, 0, 0).Children(func() {
					agentLogo(tok, c, agentOriginalIcon(row.Kind), 14)
					ui.Text(c, connectionName(row.Kind)+" · Hooks / MCP / 扩展").
						Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(500).TextColor(tok.Text2).SingleLine()
				})
				ui.Column(c.Key("ob-file-grp-"+row.ID)).FillWidth().Radius(kitui.RadiusCard).
					Background(tok.Fill1).Border(1, tok.Border).Clip().Gap(1).Dividers(1, tok.Border).Children(func() {
					if len(files) == 0 {
						ui.Row(c).FillWidth().Padding(kitui.Sp2, kitui.Sp3).Children(func() {
							ui.Text(c, "正在读取精确配置路径…").Font(kitui.FontMono).FontSize(kitui.FSCaption).TextColor(tok.Text3)
						})
					}
					for _, f := range files {
						ui.Row(c).FillWidth().Padding(kitui.Sp2, kitui.Sp3).Children(func() {
							ui.Text(c, compactHomePath(f)).Font(kitui.FontMono).FontSize(kitui.FSCaption).TextColor(tok.Text3)
						})
					}
				})
			}
		},
	})
}

func (a *Controller) openOnboardingProcSheet(fromApply bool) {
	s, ob := &a.integrations, &a.onboarding
	clis := a.onboardingAvailableCLIs()
	mode := s.DraftMode
	if mode == "" {
		if len(clis) > 0 {
			mode = "agent_bridge"
		} else {
			mode = "provider"
		}
	}
	draft := onboardingProcSheetDraft{
		Mode:            mode,
		ProfileID:       s.ProfileID,
		BridgeKind:      s.BridgeKind,
		BridgeProvider:  s.BridgeProvider,
		AgentModelMode:  s.AgentModelMode,
		Model:           s.Model,
		ReasoningEffort: s.ReasoningEffort,
		ProviderLabel:   firstNonEmptyText(s.ProviderLabel, "OpenAI"),
		Endpoint:        s.Endpoint,
		APIKey:          s.APIKey,
		Temperature:     s.Temperature,
		MaxOutputTokens: s.MaxOutputTokens,
		FromApply:       fromApply,
	}
	if draft.Mode == "agent_bridge" && draft.BridgeKind == "" && len(clis) > 0 {
		draft.ProfileID = clis[0].ID
		draft.BridgeKind = clis[0].Icon
		draft.BridgeProvider = clis[0].Row.Profile.BridgeProvider
		draft.Model = clis[0].Row.Profile.Model
	}
	if draft.Mode == "provider" && strings.TrimSpace(draft.Endpoint) == "" {
		if preset, ok := onboardingProviderPresets[draft.ProviderLabel]; ok {
			draft.Endpoint = preset.Base
			if strings.TrimSpace(draft.Model) == "" {
				draft.Model = preset.Model
			}
		}
	}
	ob.ProcDraft = draft
	ob.ProcSheetOpen = true
}

func (a *Controller) syncOnboardingProcSheetPicker(d *onboardingProcSheetDraft) {
	p := &a.integrations.AgentModelPicker
	if p.ID == "" || p.ID != d.ProfileID {
		return
	}
	d.AgentModelMode = p.Draft.AgentModelMode
	if p.Draft.AgentModelMode == "custom" {
		d.Model = p.Draft.Model
		d.BridgeProvider = p.Draft.BridgeProvider
		d.ReasoningEffort = p.Draft.ReasoningEffort
	} else {
		d.ReasoningEffort = ""
		if defaults, ok := a.integrations.Generation.AgentBridges[p.Draft.BridgeKind]; ok {
			d.Model = defaults.Model
			d.BridgeProvider = defaults.BridgeProvider
		}
	}
}

func (a *Controller) saveOnboardingProcSheet() {
	s, ob := &a.integrations, &a.onboarding
	d := &ob.ProcDraft
	if d.Mode == "agent_bridge" {
		a.syncOnboardingProcSheetPicker(d)
		s.DraftMode = "agent_bridge"
		s.GenerationDraftMode = "agent_bridge"
		s.ProfileID = firstNonEmptyText(d.ProfileID, "agent-"+d.BridgeKind)
		s.BridgeKind = d.BridgeKind
		s.BridgeProvider = d.BridgeProvider
		s.AgentModelMode = d.AgentModelMode
		s.Model = d.Model
		s.ReasoningEffort = d.ReasoningEffort
		if s.AgentModelMode != "custom" {
			if def, ok := s.Generation.AgentBridges[s.BridgeKind]; ok {
				s.Model = def.Model
				s.BridgeProvider = def.BridgeProvider
			}
		}
	} else {
		s.DraftMode = "provider"
		s.GenerationDraftMode = "provider"
		if s.ProfileID == "" || strings.HasPrefix(s.ProfileID, "agent-") {
			s.ProfileID = "api-" + integrationOperation()
		}
		s.ProviderLabel = firstNonEmptyText(d.ProviderLabel, "OpenAI")
		s.Endpoint = strings.TrimSpace(d.Endpoint)
		s.Model = strings.TrimSpace(d.Model)
		s.APIKey = d.APIKey
		s.Temperature = strings.TrimSpace(d.Temperature)
		s.MaxOutputTokens = strings.TrimSpace(d.MaxOutputTokens)
	}
	a.closeAgentModelPicker()
	ob.ProcChosen = true
	ob.ProcSheetOpen = false
	if d.FromApply && a.onboardingStage() == onboardingStageApply {
		a.retryOnboardingVerify()
	}
}

func (a *Controller) onboardingProcSheet(c *ui.Context, tok *kitui.Tokens) {
	ob := &a.onboarding
	if !ob.ProcSheetOpen {
		return
	}
	d := &ob.ProcDraft
	clis := a.onboardingAvailableCLIs()
	segIdx := ternary(d.Mode == "provider", 1, 0)
	canSave := d.Mode == "provider" || (len(clis) > 0 && d.BridgeKind != "")
	hint := ternary(d.FromApply, "保存后立即重新验证", "点「应用」时会发一次测试请求验证")

	kitui.Dialog(c, tok, &ob.ProcSheetOpen, kitui.DialogOptions{
		Key: "ob-proc-dialog", Title: "选择提炼方式", Width: kitui.DialogLarge, ScrollBody: true,
		Hint: hint, CancelText: "取消", ConfirmText: "使用此方式", ConfirmDisabled: !canSave,
		OnConfirm: a.saveOnboardingProcSheet,
		Body: func() {
			ui.Row(c.Key("ob-proc-mode-row")).FillWidth().AlignItems(ui.Center).Children(func() {
				kitui.Segmented(c, tok, "ob-proc-seg", "提炼方式", &segIdx, []string{"本机 Agent CLI", "模型 API"}, func() {
					a.closeAgentModelPicker()
					if segIdx == 0 {
						d.Mode = "agent_bridge"
						if d.BridgeKind == "" && len(clis) > 0 {
							d.ProfileID = clis[0].ID
							d.BridgeKind = clis[0].Icon
							d.BridgeProvider = clis[0].Row.Profile.BridgeProvider
							d.Model = clis[0].Row.Profile.Model
						}
					} else {
						d.Mode = "provider"
						if strings.TrimSpace(d.ProviderLabel) == "" {
							d.ProviderLabel = "OpenAI"
						}
						if strings.TrimSpace(d.Endpoint) == "" {
							if preset, ok := onboardingProviderPresets[d.ProviderLabel]; ok {
								d.Endpoint = preset.Base
								if strings.TrimSpace(d.Model) == "" {
									d.Model = preset.Model
								}
							}
						}
					}
				})
			})

			if d.Mode == "agent_bridge" {
				a.onboardingProcSheetCLIBody(c, tok, d, clis)
			} else {
				a.onboardingProcSheetProviderBody(c, tok, d)
			}
		},
	})
}

func (a *Controller) onboardingProcSheetCLIBody(c *ui.Context, tok *kitui.Tokens, d *onboardingProcSheetDraft, clis []generationProfileItem) {
	s := &a.integrations
	if len(clis) == 0 {
		ui.Row(c.Key("ob-proc-cli-empty")).FillWidth().Padding(kitui.Sp3, kitui.Sp4).Gap(kitui.Sp3).
			AlignItems(ui.Center).Radius(kitui.RadiusCard).Background(tok.Fill1).Border(1, tok.Border).Children(func() {
			ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
				ui.Text(c, "没有检测到可用于提炼的 CLI").Font(kitui.FontUI).FontSize(kitui.FSBody).FontWeight(500).TextColor(tok.Text1)
				ui.Text(c, "安装并登录 Codex、TRAE CLI、pi 或 Antigravity（agy）后即可复用").Font(kitui.FontUI).FontSize(kitui.FSCaption).TextColor(tok.Text3)
			})
			kitui.SmallButton(c, tok, "改用模型 API", nil, func() {
				d.Mode = "provider"
				if preset, ok := onboardingProviderPresets[firstNonEmptyText(d.ProviderLabel, "OpenAI")]; ok && strings.TrimSpace(d.Endpoint) == "" {
					d.ProviderLabel = firstNonEmptyText(d.ProviderLabel, "OpenAI")
					d.Endpoint = preset.Base
					d.Model = preset.Model
				}
			})
		})
		return
	}

	ui.Column(c.Key("ob-proc-cli-list")).FillWidth().Radius(kitui.RadiusCard).Background(tok.Fill1).
		Border(1, tok.Border).Clip().Gap(1).Dividers(1, tok.Border).Children(func() {
		for _, item := range clis {
			it := item
			selected := d.BridgeKind == it.Icon
			pickerOpen := selected && s.AgentModelPicker.ID == it.ID
			canCustomize := supportsAgentModelPicker(it.Icon)
			modelLine := generationDefaultModel(s.Generation, it.Icon)
			if selected && d.AgentModelMode == "custom" && d.Model != "" {
				modelLine = d.Model
				if d.ReasoningEffort != "" {
					modelLine += " · " + d.ReasoningEffort
				}
			}

			ui.Column(c.Key("ob-sheet-cli-"+it.Icon)).FillWidth().Gap(0).Children(func() {
				row := ui.Row(c.Key("ob-sheet-cli-row-"+it.Icon)).FillWidth().MinHeight(52).Padding(kitui.Sp2, kitui.Sp4).
					AlignItems(ui.Center).Gap(kitui.Sp3).Cursor(ui.CursorPointer)
				row.Background(kitui.HoverColor(row, "ob-sh-cli-bg", ui.Transparent, tok.Hover)).OnClick(func() {
					if !selected {
						a.closeAgentModelPicker()
						d.ProfileID = it.ID
						d.BridgeKind = it.Icon
						d.BridgeProvider = it.Row.Profile.BridgeProvider
						d.AgentModelMode = it.Row.Profile.AgentModelMode
						d.Model = it.Row.Profile.Model
						d.ReasoningEffort = it.Row.Profile.ReasoningEffort
						if !canCustomize {
							d.AgentModelMode, d.ReasoningEffort = "", ""
							if def, ok := s.Generation.AgentBridges[it.Icon]; ok {
								d.Model, d.BridgeProvider = def.Model, def.BridgeProvider
							}
						}
					}
				})
				row.Children(func() {
					onboardingRadioDot(c, tok, selected)
					ui.Box(c).Size(24, 24).Shrink(0).AlignItems(ui.Center).Justify(ui.Center).Children(func() {
						agentLogo(tok, c, agentCLIIcon(it.Icon), 20)
					})
					ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
						ui.Text(c, it.Title).Font(kitui.FontUI).FontSize(kitui.FSBody).FontWeight(500).TextColor(tok.Text1).SingleLine()
						if modelLine != "" {
							ui.Text(c, "已登录 · "+modelLine).Font(kitui.FontMono).FontSize(kitui.FSCaption).TextColor(tok.Text3).SingleLine()
						}
					})
					if selected && canCustomize {
						kitui.SmallButton(c, tok, ternary(pickerOpen, "收起", "自定义模型"), nil, func() {
							if pickerOpen {
								a.syncOnboardingProcSheetPicker(d)
								a.closeAgentModelPicker()
							} else {
								rowCopy := it.Row
								if d.AgentModelMode == "custom" {
									rowCopy.Profile.AgentModelMode = "custom"
									rowCopy.Profile.Model = d.Model
									rowCopy.Profile.BridgeProvider = d.BridgeProvider
									rowCopy.Profile.ReasoningEffort = d.ReasoningEffort
								}
								a.toggleAgentModelPicker(it.ID, rowCopy)
							}
						}).Label(ternary(pickerOpen, "收起模型设置：", "自定义模型：") + it.Title)
					}
				})
				if pickerOpen {
					p := &s.AgentModelPicker
					ui.Column(c.Key("ob-sheet-picker-"+p.ID)).FillWidth().Padding(0, kitui.Sp4, kitui.Sp3, kitui.Sp4+36).Children(func() {
						ui.Column(c).FillWidth().Padding(kitui.Sp3, kitui.Sp4).Gap(kitui.Sp3).
							Background(tok.Bg).Border(1, tok.Border).Radius(kitui.Radius).Children(func() {
							ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(kitui.Sp2).Children(func() {
								ui.Text(c, "模型设置").Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(500).TextColor(tok.Text1).SingleLine()
								ui.Spacer(c)
								mode := ternary(p.Draft.AgentModelMode == "custom", 1, 0)
								kitui.Segmented(c, tok, "ob-sh-model-mode", "提炼模型设置", &mode, []string{"跟随 CLI 设置", "为提炼单独选择"}, func() {
									p.Draft.AgentModelMode = ternary(mode == 1, "custom", "")
									a.syncOnboardingProcSheetPicker(d)
								})
							})
							if p.Draft.AgentModelMode == "custom" {
								a.agentModelPickerFields(c, false)
								a.syncOnboardingProcSheetPicker(d)
							}
							hint, warn := agentPickerEffortHint(s.Generation, p, true)
							ui.Text(c, hint).Font(kitui.FontUI).FontSize(kitui.FSCaption).TextColor(ternary(warn, tok.Warning, tok.Text3)).LineHeight(1.5)
						})
					})
				}
			})
		}
	})

	ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Start).Children(func() {
		ui.Icon(c, onboardingLockIcon).FontSize(12).TextColor(tok.Text3).Shrink(0)
		ui.Text(c, "通过所选 CLI 当前登录的账号调用模型，Memlane 不保存账号密码；这里的选择只影响后台提炼，不会改动 CLI 自己的默认模型。").
			Font(kitui.FontUI).FontSize(kitui.FSFootnote).TextColor(tok.Text3).LineHeight(1.55)
	})
}

func (a *Controller) onboardingProcSheetProviderBody(c *ui.Context, tok *kitui.Tokens, d *onboardingProcSheetDraft) {
	isOllama := d.ProviderLabel == "Ollama"
	prevProvider := d.ProviderLabel
	fieldKey := func(name string) *ui.Context {
		return c.Key(fmt.Sprintf("ob-sh-api-%s-%s", name, d.ProviderLabel))
	}
	labeledInput := func(label, key, a11y, placeholder string, value *string, password, mono bool) {
		ui.Column(c).Grow(1).MinWidth(0).Gap(kitui.Sp1).Children(func() {
			ui.Text(c, label).Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(500).TextColor(tok.Text2).SingleLine()
			inp := ui.TextInput(fieldKey(key), value).Label(a11y).Placeholder(placeholder).FillWidth().Background(tok.Bg)
			if password {
				inp.Password()
			}
			if mono {
				inp.Font(kitui.FontMono).FontSize(kitui.FSFootnote)
			}
		})
	}

	ui.Column(c.Key("ob-sh-api-form")).FillWidth().Gap(kitui.Sp3).Children(func() {
		ui.Column(c).FillWidth().Gap(kitui.Sp1).Children(func() {
			ui.Text(c, "服务类型").Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(500).TextColor(tok.Text2).SingleLine()
			ui.Select(c.Key("ob-sh-api-provider"), &d.ProviderLabel, []string{"OpenAI", "Anthropic", "Gemini", "OpenAI 兼容", "Ollama"}).FillWidth().Background(tok.Bg)
			if d.ProviderLabel != prevProvider {
				if preset, ok := onboardingProviderPresets[d.ProviderLabel]; ok {
					d.Endpoint = preset.Base
					d.Model = preset.Model
					d.APIKey = ""
				}
			}
		})

		epPlaceholder := ternary(isOllama, "http://127.0.0.1:11434", "https://api.example.com/v1")
		labeledInput("接口地址", "base", "Provider 接口地址", epPlaceholder, &d.Endpoint, false, true)

		ui.Row(c).FillWidth().Gap(kitui.Sp3).Children(func() {
			modelPlaceholder := ternary(isOllama, "例如 qwen2.5:14b", "例如 gpt-4.1-mini")
			labeledInput("模型 ID", "model", "提炼模型 ID", modelPlaceholder, &d.Model, false, true)
			if !isOllama {
				keyPlaceholder := ternary(a.integrations.CredentialConfigured, "已保存密钥，留空保持不变", "只保存在本机受管凭据中")
				labeledInput("API Key", "key", "Provider API Key", keyPlaceholder, &d.APIKey, true, true)
			}
		})

		ui.Column(c.Key("ob-sh-api-adv")).FillWidth().Gap(kitui.Sp2).Children(func() {
			toggle := ui.Row(c.Key("ob-sh-adv-toggle")).AlignItems(ui.Center).Gap(kitui.Sp1).Padding(kitui.Sp1, 0).
				Cursor(ui.CursorPointer).OnClick(func() { d.ShowAdvanced = !d.ShowAdvanced })
			toggle.Children(func() {
				ui.Icon(c, ternary(d.ShowAdvanced, kitui.IconDown, kitui.IconChev)).FontSize(12).TextColor(tok.Text3)
				ui.Text(c, "高级参数（采样温度、最大输出 Token）").Font(kitui.FontUI).FontSize(kitui.FSFootnote).TextColor(tok.Text2).SingleLine()
			})
			if d.ShowAdvanced {
				ui.Row(c).FillWidth().Gap(kitui.Sp3).Children(func() {
					labeledInput("采样温度（可选）", "temp", "采样温度", "留空使用默认，例如 0.6", &d.Temperature, false, true)
					labeledInput("最大输出 Token（可选）", "maxtok", "最大输出 Token", "留空使用默认，例如 16384", &d.MaxOutputTokens, false, true)
				})
			}
		})

		note := fmt.Sprintf("对话和工具轨迹会发送到 %s，费用按该服务的规则计算。", onboardingHostOf(d.Endpoint))
		if isOllama {
			note = "提炼请求只发送到本机 Ollama，无需 API Key。"
		}
		ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Start).Children(func() {
			ui.Icon(c, onboardingLockIcon).FontSize(12).TextColor(tok.Text3).Shrink(0)
			ui.Text(c, note).Font(kitui.FontUI).FontSize(kitui.FSFootnote).TextColor(tok.Text3).LineHeight(1.55)
		})
	})
}
