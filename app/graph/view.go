package graph

import (
	"encoding/json"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/shell"
	kitui "github.com/zwhu/memlane/kit/ui"
)

func (g *Controller) toolbar(c *ui.Context, tok *kitui.Tokens) {
	p, ok := g.project()
	code := g.Mode == ModeCode
	ui.Row(c).Shrink(0).Padding(kitui.Sp3, kitui.Sp4, kitui.Sp2, kitui.Sp4).Gap(kitui.Sp3).AlignItems(ui.Center).
		BorderWidth(0, 0, 1, 0).BorderColor(tok.Border).Children(func() {
		selected := 0
		if code {
			selected = 1
		}
		kitui.Segmented(c, tok, "graph-mode-seg", "图谱类型", &selected, []string{"实体关系", "代码图谱"}, func() {
			g.ResetView([]string{ModeEntity, ModeCode}[selected])
			if selected == 1 && ok && !p.CodeEnabled {
				return
			}
			g.Load()
			if selected == 1 {
				run(g.OnRestoreCodeState)
			}
		})
		ui.Spacer(c.Key("graph-toolbar-spacer"))
		if !code && ok && flag(g.HasControl) && g.OnPreviewToolGraph != nil && (g.ToolGraphSupported == nil || g.ToolGraphSupported()) {
			kitui.SmallButton(c, tok, "预览建图范围", nil, func() { g.OnPreviewToolGraph(p.ID) })
		}
		if code && ok && !p.CodeEnabled {
			return
		}
		if code && ok && (g.CodeSearchSupported == nil || g.CodeSearchSupported()) {
			kitui.SmallButton(c, tok, "关闭代码索引", nil, func() { runToggle(g.OnToggleCode, false) })
			kitui.SmallPrimaryButton(c, tok, "更新代码图谱", func() { run(g.OnIndexCode) }).Disabled(g.CodeIndexBlocked())
		}
		kitui.SmallButton(c.Key("graph-refresh"), tok, "刷新图谱", kitui.IconRefresh, func() {
			g.Load()
			run(g.OnRestoreCodeState)
		}).Disabled(g.Loading)
	})
	if !code && ok && g.RenderPendingHint != nil {
		g.RenderPendingHint(c, p)
	}
}

func (g *Controller) codeGraphEmpty(c *ui.Context, tok *kitui.Tokens) {
	ui.Column(c).Grow(1).MinHeight(0).FillWidth().Background(tok.Bg).Padding(kitui.Sp8).AlignItems(ui.Center).Justify(ui.Center).Children(func() {
		ui.Column(c).MaxWidth(480).FillWidth().AlignItems(ui.Center).Gap(kitui.Sp3).Children(func() {
			ui.Column(c).FillWidth().MaxHeight(200).AlignItems(ui.Center).Children(func() {
				kitui.EmptyState(c, tok, "code-graph-empty", "代码图谱尚未开启", "从文件、函数与调用关系，了解这个项目的代码结构。首次开启会建立代码索引，后续由你手动更新。")
			})
			if g.CodeSearchSupported != nil && !g.CodeSearchSupported() {
				kitui.Text(c, tok, "当前引擎暂不支持静态代码索引", kitui.RoleMeta).MaxLines(2).TextAlign(ui.Center)
			} else {
				label := "开启代码图谱"
				if g.CodeBusy {
					label = "正在开启…"
				}
				ui.PrimaryButton(c, label).Disabled(g.CodeIndexBlocked()).OnClick(func() { runToggle(g.OnToggleCode, true) })
			}
			if g.Error != "" {
				ui.Text(c, g.Error).Font(kitui.FontUI).FontSize(kitui.FSFootnote).TextColor(tok.Danger).MaxLines(4).TextAlign(ui.Center)
			}
			// Restored index activity is cached globally and is not scoped to this
			// disabled project. Do not present it as this project's enable result.
			if g.CodeStatus != "" && !isRestoredCodeStatus(g.CodeStatus) {
				kitui.Text(c, tok, g.CodeStatus, kitui.RoleMeta).MaxLines(4).TextAlign(ui.Center)
			}
		})
	})
	ui.Row(c).Label("图谱状态栏").Height(48).Shrink(0).BorderWidth(1, 0, 0, 0).BorderColor(tok.Border).AlignItems(ui.Center).Padding(0, kitui.Sp4).Children(func() {
		kitui.Text(c, tok, "仅当前项目 · 由你选择是否开启", kitui.RoleMeta)
	})
}

type PendingHintRenderer func(*ui.Context, shell.ProjectRef)

func isRestoredCodeStatus(status string) bool {
	return strings.HasPrefix(status, "官方代码索引状态：") ||
		strings.HasPrefix(status, "代码图谱") ||
		strings.HasPrefix(status, "上次代码图谱") ||
		strings.HasPrefix(status, "尚未生成代码图谱")
}

func codeStatusDotState(g *Controller) string {
	switch {
	case g.CodeBusy || g.CodeRemoteActive || strings.Contains(g.CodeStatus, "正在"):
		return "run"
	case g.CodeUnknown || strings.Contains(g.CodeStatus, "失败") || strings.Contains(g.CodeStatus, "未确认"):
		return "warn"
	case strings.Contains(g.CodeStatus, "尚未生成"):
		return "idle"
	default:
		return "ok"
	}
}

func humanizeGraphError(raw string) string {
	trimmed := strings.TrimSpace(raw)
	lower := strings.ToLower(trimmed)
	switch {
	case trimmed == "":
		return ""
	case strings.Contains(lower, "engine_unavailable") || strings.Contains(lower, "engine unavailable"):
		return "记忆引擎暂不可用或返回数据异常，请稍后重试。"
	case strings.Contains(lower, "engine_timeout") || strings.Contains(lower, "deadline exceeded") || strings.Contains(lower, "timed out"):
		return "图谱数据读取超时，记忆引擎可能正在处理后台提炼任务，请稍后重试。"
	default:
		return trimmed
	}
}

func (g *Controller) RenderView(c *ui.Context) {
	var tok *kitui.Tokens
	if g.Theme != nil {
		tok = g.Theme.Tokens()
	}
	if tok == nil {
		tok = kitui.TokensFor(c.Theme().Dark)
	}
	if flag(g.IsSetupOnly) {
		ui.Column(c.Key("graph-setup-notice")).Margin(kitui.Sp3, kitui.PageInset).
			Padding(kitui.Sp4).Gap(kitui.Sp2).Radius(kitui.Radius).Background(tok.Fill1).Border(1, tok.Border).Children(func() {
			kitui.Text(c, tok, "配置记忆提炼后可查看图谱", kitui.RoleBody)
			open := g.OnOpenSettings
			if open == nil && g.Router != nil {
				open = func() { g.Router.NavigateSettings("记忆提炼") }
			}
			kitui.SmallButton(c, tok, "前往配置", nil, open).AlignSelf(ui.Start)
		})
		return
	}
	hasFrame := g.Host != nil && g.Host.View() != nil && g.Host.HasFrame()
	emptyFrame := hasFrame && g.Host.NodeCount() == 0
	ui.Column(c).Grow(1).MinHeight(0).FillWidth().Children(func() {
		g.toolbar(c, tok)
		if p, ok := g.project(); ok && g.Mode == ModeCode && !p.CodeEnabled {
			g.codeGraphEmpty(c, tok)
			return
		}
		if g.Mode == ModeCode && g.CodeStatus != "" {
			ui.Row(c.Key("graph-code-status-strip")).FillWidth().Shrink(0).MinHeight(32).
				Padding(kitui.Sp1, kitui.Sp4).Gap(kitui.Sp2).AlignItems(ui.Center).
				Background(tok.Fill1).BorderWidth(0, 0, 1, 0).BorderColor(tok.Border).Children(func() {
				kitui.StatusDot(c, tok, codeStatusDotState(g))
				ui.Text(c, g.CodeStatus).Font(kitui.FontUI).FontSize(kitui.FSCaption).FontWeight(400).
					TextColor(tok.Text2).Grow(1).MinWidth(0).MaxLines(2)
			})
		}
		if g.Error != "" && hasFrame && !emptyFrame {
			ui.Row(c.Key("graph-inline-error")).FillWidth().Shrink(0).Padding(kitui.Sp2, kitui.Sp4).Gap(kitui.Sp2).AlignItems(ui.Center).
				Background(tok.Danger.Alpha(0.08)).BorderWidth(0, 0, 1, 0).BorderColor(tok.Danger.Alpha(0.24)).Children(func() {
				kitui.StatusDot(c, tok, "fail")
				ui.Text(c, humanizeGraphError(g.Error)).Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(400).TextColor(tok.Text1).Grow(1).MinWidth(0).MaxLines(2)
				kitui.SmallButton(c, tok, "重试", kitui.IconRefresh, g.Load).Disabled(g.Loading)
			})
		}
		switch {
		case hasFrame && !emptyFrame:
			ui.Column(c.Key("graph-canvas-wrap")).Grow(1).MinHeight(0).FillWidth().
				Padding(kitui.Sp3, kitui.Sp4, kitui.Sp4, kitui.Sp4).Children(func() {
				ui.Column(c.Key("graph-canvas-container")).Grow(1).MinHeight(0).FillWidth().
					Radius(kitui.RadiusCard).Border(1, tok.Border).Clip().Children(func() {
					ui.WebView(c.Key("official-graph-canvas"), g.Host.View()).Grow(1).MinHeight(0).FillWidth()
				})
			})
		case g.Loading:
			ui.Column(c.Key("graph-loading-state")).Grow(1).MinHeight(0).FillWidth().Background(tok.Bg).
				Padding(kitui.Sp8).Gap(kitui.Sp3).AlignItems(ui.Center).Justify(ui.Center).Children(func() {
				ui.Row(c).AlignItems(ui.Center).Gap(kitui.Sp2).Children(func() {
					kitui.Spinner(c, tok)
					ui.Text(c, "正在加载图谱…").Font(kitui.FontUI).FontSize(kitui.FSBody).FontWeight(500).TextColor(tok.Text2).SingleLine()
				})
			})
		case g.Error != "":
			ui.Column(c.Key("graph-error-state")).Grow(1).MinHeight(0).FillWidth().Background(tok.Bg).
				Padding(kitui.Sp8).Gap(kitui.Sp3).AlignItems(ui.Center).Justify(ui.Center).Children(func() {
				ui.Column(c).MaxWidth(440).FillWidth().Padding(kitui.Sp5).Gap(kitui.Sp3).Radius(kitui.RadiusCard).
					Background(tok.Fill1).Border(1, tok.Border).AlignItems(ui.Center).Children(func() {
					ui.Row(c).AlignItems(ui.Center).Gap(kitui.Sp2).Children(func() {
						kitui.StatusDot(c, tok, "fail")
						ui.Text(c, "图谱加载失败").Font(kitui.FontUI).FontSize(kitui.FSBody).FontWeight(600).TextColor(tok.Text1)
					})
					ui.Text(c, humanizeGraphError(g.Error)).Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(400).
						TextColor(tok.Text2).LineHeight(1.5).TextAlign(ui.Center).MaxLines(4)
					kitui.SmallPrimaryButton(c, tok, "重新加载", g.Load).Disabled(g.Loading)
				})
			})
		default:
			emptyTitle, emptyDesc := "当前项目还没有可展示的图谱", "新对话完成记忆提炼后，实体与关系会自动呈现在这里。"
			if g.Mode == ModeCode {
				emptyTitle, emptyDesc = "当前项目还没有代码图谱数据", "点击右上角「更新代码图谱」扫描仓库后，文件与调用关系会呈现在这里。"
			}
			ui.Column(c.Key("graph-empty-state")).Grow(1).MinHeight(0).FillWidth().Background(tok.Bg).
				Padding(kitui.Sp8).AlignItems(ui.Center).Justify(ui.Center).Children(func() {
				ui.Column(c).MaxWidth(480).FillWidth().MaxHeight(220).AlignItems(ui.Center).Children(func() {
					kitui.EmptyState(c, tok, "entity-graph-empty", emptyTitle, emptyDesc)
				})
			})
		}
		if g.Selection != "" {
			g.renderSelectionBar(c, tok)
		}
	})
}

type selectedNodeInfo struct {
	Title       string
	TypeTag     string
	Desc        string
	SourceHint  string
	SourceDocID string
}

// SourceDocumentID returns the backing memory engine document/data ID when a selected
// graph node directly corresponds to a readable document or chunk; concept/entity
// nodes without a direct document ID return empty string.
func SourceDocumentID(raw string) string {
	return parseSelectedNode(raw).SourceDocID
}

func parseSelectedNode(raw string) selectedNodeInfo {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return selectedNodeInfo{}
	}
	var obj struct {
		ID           string   `json:"id"`
		Name         string   `json:"name"`
		Label        string   `json:"label"`
		Type         string   `json:"type"`
		EntityType   string   `json:"entity_type"`
		Stage        string   `json:"stage"`
		Description  string   `json:"description"`
		DocumentID   string   `json:"document_id"`
		DataID       string   `json:"data_id"`
		BelongsToSet []string `json:"belongs_to_set"`
	}
	if err := json.Unmarshal([]byte(trimmed), &obj); err != nil {
		return selectedNodeInfo{Title: trimmed}
	}
	info := selectedNodeInfo{
		Title: strings.TrimSpace(obj.Name),
		Desc:  strings.TrimSpace(strings.ReplaceAll(obj.Description, "\n", " ")),
	}
	if info.Title == "" {
		info.Title = strings.TrimSpace(obj.Label)
	}
	if info.Title == "" {
		info.Title = strings.TrimSpace(obj.ID)
	}
	switch {
	case strings.TrimSpace(obj.EntityType) != "":
		info.TypeTag = strings.TrimSpace(obj.EntityType)
	case strings.TrimSpace(obj.Type) != "":
		info.TypeTag = strings.TrimSpace(obj.Type)
	case strings.TrimSpace(obj.Stage) != "":
		info.TypeTag = strings.TrimSpace(obj.Stage)
	}
	switch {
	case strings.TrimSpace(obj.DocumentID) != "":
		info.SourceDocID = strings.TrimSpace(obj.DocumentID)
	case strings.TrimSpace(obj.DataID) != "":
		info.SourceDocID = strings.TrimSpace(obj.DataID)
	case strings.EqualFold(strings.TrimSpace(obj.Stage), "document") || strings.EqualFold(strings.TrimSpace(obj.Type), "TextDocument"):
		info.SourceDocID = strings.TrimSpace(obj.ID)
	}
	var sources []string
	for _, s := range obj.BelongsToSet {
		switch strings.TrimSpace(s) {
		case "agent_trace_feedbacks":
			sources = append(sources, "工具调用消息")
		case "user_sessions_from_cache":
			sources = append(sources, "会话对话")
		default:
			if strings.HasPrefix(s, "session_learnings") {
				sources = append(sources, "会话提炼记忆")
			}
		}
	}
	if len(sources) > 0 {
		info.SourceHint = "来源：" + strings.Join(dedupStrings(sources), " · ")
	}
	return info
}

func dedupStrings(in []string) []string {
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, s := range in {
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

func (g *Controller) renderSelectionBar(c *ui.Context, tok *kitui.Tokens) {
	info := parseSelectedNode(g.Selection)
	ui.Row(c.Key("graph-selection-bar")).FillWidth().Shrink(0).Padding(kitui.Sp2, kitui.Sp4).Gap(kitui.Sp3).AlignItems(ui.Center).
		Background(tok.Fill1).BorderWidth(1, 0, 0, 0).BorderColor(tok.Border).Children(func() {
		ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
			ui.Row(c).FillWidth().Gap(kitui.Sp2).AlignItems(ui.Center).Children(func() {
				ui.Text(c, info.Title).Font(kitui.FontUI).FontSize(kitui.FSFootnote).FontWeight(500).TextColor(tok.Text1).SingleLine().Shrink(1)
				if info.TypeTag != "" {
					kitui.Badge(c, tok, info.TypeTag, "")
				}
				if info.SourceHint != "" {
					kitui.Text(c, tok, info.SourceHint, kitui.RoleMeta).SingleLine()
				}
			})
			switch {
			case g.SourceError != "":
				ui.Text(c, g.SourceError).Font(kitui.FontUI).FontSize(kitui.FSCaption).FontWeight(400).TextColor(tok.Danger).SingleLine()
			case info.Desc != "":
				ui.Text(c, info.Desc).Font(kitui.FontUI).FontSize(kitui.FSCaption).FontWeight(400).TextColor(tok.Text2).SingleLine()
			}
		})
		ui.Row(c).Shrink(0).Gap(kitui.Sp2).AlignItems(ui.Center).Children(func() {
			if info.SourceDocID != "" && g.OnOpenNodeSource != nil {
				kitui.SmallButton(c.Key("graph-open-source"), tok, "查看来源记忆", nil, g.OnOpenNodeSource)
			} else {
				kitui.Text(c, tok, "概念节点 · 无直接文档出处", kitui.RoleMeta).SingleLine()
			}
			kitui.SmallButton(c.Key("graph-selection-close"), tok, "收起", nil, func() {
				g.Selection = ""
				g.SourceError = ""
			})
		})
	})
}

func run(fn func()) {
	if fn != nil {
		fn()
	}
}
func runToggle(fn func(bool), enabled bool) {
	if fn != nil {
		fn(enabled)
	}
}
