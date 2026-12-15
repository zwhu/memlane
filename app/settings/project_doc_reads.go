package settings

import (
	"context"
	"fmt"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/core/wire"
	kitui "github.com/zwhu/memlane/kit/ui"
)

const docReadsCollapsedLimit = 20

// ProjectDocReadsState holds per-project document & skill reach telemetry
// displayed in the Project「管理」page.
type ProjectDocReadsState struct {
	ProjectID string
	DatasetID string
	LoadSeq   uint64
	EnrichSeq uint64
	Loading   bool
	Loaded    bool
	Enriching bool
	EnrichMsg string
	Tab       int // 0 = 常读文档, 1 = 0 次读取文档
	Expanded  bool
	Resp      api.ProjectDocReadsResponse
	Error     string
}

func (a *Controller) projectDocReadsState(p AccessProject) *ProjectDocReadsState {
	if a.access.DocReads == nil {
		a.access.DocReads = make(map[string]*ProjectDocReadsState)
	}
	st := a.access.DocReads[p.ID]
	if st == nil || st.DatasetID != p.Dataset {
		st = &ProjectDocReadsState{
			ProjectID: p.ID,
			DatasetID: p.Dataset,
		}
		a.access.DocReads[p.ID] = st
	}
	return st
}

func (a *Controller) loadProjectDocReads(p AccessProject, force bool) {
	if p.ID == "" || p.Dataset == "" || p.IsProtected() || !a.canDispatch() {
		return
	}
	control, ok := a.accessClient()
	if !ok {
		return
	}
	st := a.projectDocReadsState(p)
	if !force && (st.Loading || st.Loaded) {
		return
	}
	st.LoadSeq++
	seq, authEpoch, projectID, datasetID := st.LoadSeq, a.authEpoch(), p.ID, p.Dataset
	st.Loading = true
	st.Error = ""

	var resp api.ProjectDocReadsResponse
	a.runControl(15*time.Second, control, func(ctx context.Context, apiCl *api.Client) error {
		var err error
		resp, err = apiCl.ProjectDocReads(ctx, projectID)
		return err
	}, func(err error) {
		cur := a.access.DocReads[projectID]
		if cur == nil || cur.DatasetID != datasetID || cur.LoadSeq != seq {
			return
		}
		cur.Loading = false
		if a.authEpoch() != authEpoch {
			cur.Loaded = false
			cur.Resp = api.ProjectDocReadsResponse{}
			return
		}
		if !directoryHasExactProject(a.access.Directory.Projects, projectID, datasetID) {
			delete(a.access.DocReads, projectID)
			return
		}
		if err != nil {
			cur.Error = readableFailure(err.Error(), "读取项目文档触达统计失败，请稍后重试。")
			if IsControlAuthDenied(err) {
				a.invalidateReading("")
			}
			return
		}
		cur.Error = ""
		cur.Loaded = true
		cur.Resp = resp
	})
}

func (a *Controller) runProjectEnrichReadPaths(p AccessProject) {
	if p.ID == "" || p.Dataset == "" || p.IsProtected() || !a.canDispatch() {
		return
	}
	control, ok := a.accessClient()
	if !ok {
		return
	}
	st := a.projectDocReadsState(p)
	histSt := a.access.HistoryImports[p.ID]
	if st.Enriching || a.access.Busy || (histSt != nil && (histSt.Importing || histSt.Scanning)) {
		return
	}
	st.EnrichSeq++
	seq, authEpoch, projectID, datasetID := st.EnrichSeq, a.authEpoch(), p.ID, p.Dataset
	st.Enriching = true
	st.EnrichMsg = ""
	st.Error = ""

	var runResp wire.HistoryImportRunResponse
	a.runControl(60*time.Second, control, func(ctx context.Context, apiCl *api.Client) error {
		var err error
		runResp, err = apiCl.RunHistoryImport(ctx, wire.HistoryImportRunRequest{
			ProjectIDs:      []string{projectID},
			EnrichReadPaths: true,
			Async:           false,
		})
		return err
	}, func(err error) {
		cur := a.access.DocReads[projectID]
		if cur == nil || cur.DatasetID != datasetID || cur.EnrichSeq != seq {
			return
		}
		cur.Enriching = false
		if a.authEpoch() != authEpoch || !directoryHasExactProject(a.access.Directory.Projects, projectID, datasetID) {
			return
		}
		if err != nil {
			cur.Error = formatHistoryImportError(err, "补齐历史文件读取记录失败，请稍后重试。")
			return
		}
		if statusErr := formatHistoryRunStatusError(runResp.Run); statusErr != "" {
			cur.Error = statusErr
			return
		}
		if (runResp.Run.EnrichedTurnCount > 0 || runResp.Run.ImportedQACount > 0) && a.host.InvalidateDataset != nil {
			a.host.InvalidateDataset(datasetID)
		}
		cur = a.projectDocReadsState(p)
		cur.Error = ""
		cur.EnrichMsg = fmt.Sprintf("已补齐 %d 场会话 / %d 轮文件读取记录", runResp.Run.EnrichedSessions, runResp.Run.EnrichedTurnCount)
		a.loadProjectDocReads(p, true)
		if a.access.HistoryImports[projectID] != nil {
			a.scanProjectHistoryImport(p)
		}
	})
}

func (a *Controller) projectDocReadsSection(c *ui.Context, p AccessProject) {
	tok := a.tokens()
	st := a.projectDocReadsState(p)
	if !st.Loaded && !st.Loading && st.Error == "" {
		a.loadProjectDocReads(p, false)
	}

	var readItems, unreadItems []api.ProjectDocReadItem
	for _, item := range st.Resp.Items {
		if item.RootSessionCount > 0 {
			readItems = append(readItems, item)
		} else if item.ExistsOnDisk {
			unreadItems = append(unreadItems, item)
		}
	}

	histSt := a.access.HistoryImports[p.ID]
	busy := st.Enriching || a.access.Busy || (histSt != nil && (histSt.Importing || histSt.Scanning))
	showEnrich := st.Enriching ||
		st.Resp.LegacyWatermarksWithoutReadPaths > 0 ||
		(histSt != nil && histSt.Preview != nil && (histSt.Preview.LegacyWatermarksWithoutReadPaths > 0 || histSt.Preview.EnrichableSessions > 0))

	subtitle := "统计各编码会话直接读取的项目文档与 Skill"
	if st.Loaded {
		subtitle = fmt.Sprintf("已触达 %d 篇文档 · 未读取 %d 篇", len(readItems), len(unreadItems))
		if st.Resp.DiskTruncated {
			subtitle += "（磁盘目录已截断）"
		}
	}

	actions := func() {
		ui.Row(c).AlignItems(ui.Center).Gap(kitui.Sp2).Children(func() {
			if showEnrich {
				kitui.SmallButton(c, tok, ternary(st.Enriching, "补齐中…", "补齐历史文件读取记录"), nil, func() {
					a.runProjectEnrichReadPaths(p)
				}).Disabled(busy)
			}
			kitui.SmallButton(c, tok, "刷新", kitui.IconRefresh, func() {
				a.loadProjectDocReads(p, true)
			}).Disabled(st.Loading || busy)
		})
	}

	kitui.Group(c, tok, "项目文档与 Skill 触达", subtitle, actions, func() {
		if st.EnrichMsg != "" {
			paddedMetaRow(c, tok, st.EnrichMsg, tok.OK)
		}
		if st.Error != "" {
			paddedMetaRow(c, tok, st.Error, tok.Danger)
		}
		if st.Loading && !st.Loaded {
			paddedMetaRow(c, tok, "正在加载项目文档触达统计…", tok.Text3)
			return
		}
		if !st.Loaded {
			paddedMetaRow(c, tok, "尚未加载文档触达统计，点击右上角刷新重试。", tok.Text3)
			return
		}

		ui.Row(c.Key("doc-reads-tabs-"+p.ID)).FillWidth().Padding(kitui.Sp2, kitui.Sp4).AlignItems(ui.Center).Gap(kitui.Sp3).Children(func() {
			kitui.Segmented(c, tok, "doc-reads-seg-"+p.ID, "文档触达分类", &st.Tab, []string{
				fmt.Sprintf("常读文档 (%d)", len(readItems)),
				fmt.Sprintf("0 次读取文档 (%d)", len(unreadItems)),
			}, func() { st.Expanded = false })
			ui.Spacer(c)
		})

		active := readItems
		emptyMsg := "暂无被 Agent 直接读取的项目文档记录。"
		if st.Tab == 1 {
			active = unreadItems
			emptyMsg = "磁盘中的项目文档均已被读取过。"
		}
		if len(active) == 0 {
			paddedMetaRow(c, tok, emptyMsg, tok.Text3)
			return
		}
		visible := active
		if !st.Expanded && len(visible) > docReadsCollapsedLimit {
			visible = visible[:docReadsCollapsedLimit]
		}
		for _, item := range visible {
			doc := item
			tip := fmt.Sprintf("主会话 %d / 子会话 %d · 首轮主动读 %d / 后续或报错后读 %d",
				doc.TopLevelSessionCount, doc.SubagentSessionCount, doc.EarlyTurnCount, doc.LateOrPostErrorTurnCount)
			countLabel := "未读取"
			countColor := tok.Text3
			if doc.RootSessionCount > 0 {
				countLabel = fmt.Sprintf("%d 场会话", doc.RootSessionCount)
				countColor = tok.Text2
			}
			rowKey := "doc-read-row-" + p.ID + "-" + doc.Path
			btn := ui.ButtonBase(c.Key(rowKey)).Role(ui.RoleButton).Label(doc.Path).Tooltip(tip).
				FillWidth().Padding(kitui.Sp2, kitui.Sp4).Gap(kitui.Sp2).AlignItems(ui.Center).Justify(ui.Start).BorderWidth(0)
			if doc.RootSessionCount > 0 {
				btn.Cursor(ui.CursorPointer).Background(kitui.HoverColor(btn, "doc-read-bg-"+rowKey, ui.Transparent, tok.Hover))
			} else {
				btn.Disabled(true).Background(ui.Transparent)
			}
			btn.Children(func() {
				pathColor := tok.Text1
				if !doc.ExistsOnDisk {
					pathColor = tok.Text3
				}
				ui.Text(c, doc.Path).Font(kitui.FontMono).FontSize(kitui.FSFootnote).FontWeight(400).TextColor(pathColor).SingleLine().Grow(1).MinWidth(0)
				if !doc.ExistsOnDisk {
					ui.Text(c, "已移除").Font(kitui.FontUI).FontSize(kitui.FSCaption).FontWeight(500).TextColor(tok.Text3).SingleLine().Shrink(0)
				}
				ui.Text(c, countLabel).Font(kitui.FontUI).FontSize(kitui.FSCaption).FontWeight(500).TextColor(countColor).FontFeatures("tnum").SingleLine().Shrink(0)
			}).OnClick(func() {
				if doc.RootSessionCount > 0 && a.host.OpenProjectRawWithReadPath != nil {
					a.host.OpenProjectRawWithReadPath(p.ID, doc.Path)
				}
			})
		}
		if len(active) > docReadsCollapsedLimit {
			label := fmt.Sprintf("展开全部 (%d)", len(active))
			if st.Expanded {
				label = "收起"
			}
			ui.Row(c.Key("doc-reads-more-"+p.ID)).FillWidth().Padding(kitui.Sp2, kitui.Sp4).AlignItems(ui.Center).Children(func() {
				kitui.TextButton(c, tok, label, func() { st.Expanded = !st.Expanded })
			})
		}
	})
}
