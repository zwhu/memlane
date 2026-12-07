package app

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
	appsearch "github.com/zwhu/memlane/app/search"
	"github.com/zwhu/memlane/app/shell"
	kitui "github.com/zwhu/memlane/kit/ui"
)

type unifiedSearchState = appsearch.State

var v4IconUpload = kitui.IconSVG(`<path d="M10 13V4.5M6.5 8L10 4.5 13.5 8M4 15.5h12"/>`)

func v4DangerSoftBg() ui.Color                    { return appsearch.DangerSoftBg(&tok.Tokens) }
func v4KbdHint(c *ui.Context, key, desc string)   { appsearch.KeyboardHint(c, &tok.Tokens, key, desc) }
func looksLikeBareUUID(s string) bool             { return appsearch.LooksLikeBareUUID(s) }
func stripSearchWrapperPrefixes(s string) string  { return appsearch.StripWrapperPrefixes(s) }
func (a *App) searchDialog(c *ui.Context)         { a.searchPage.RenderDialog(c) }
func (a *App) unifiedSearchTrigger(c *ui.Context) { a.searchPage.RenderTrigger(c) }
func (a *App) searchSignature() string            { return a.searchPage.Signature() }
func (a *App) submitUnifiedSearch()               { a.searchPage.Submit() }
func (a *App) searchSubmitOrOpen()                { a.searchPage.SubmitOrOpen() }
func (a *App) visibleSearchRows() []Item          { return a.searchPage.VisibleRows() }
func (a *App) returnToSearch()                    { a.searchPage.ReturnToSearch() }
func containsReadingItem(rows []Item, key string) bool {
	return slices.ContainsFunc(rows, func(i Item) bool { return i.Key() == key })
}

func (a *App) runUnifiedSearch(retry bool) {
	if retry {
		a.searchPage.Retry()
	} else {
		a.searchPage.Submit()
	}
}

func (a *App) searchCatalog(scope string) []Project {
	switch scope {
	case "@common":
		return slices.Clone(a.Config.Common)
	case "":
		return overviewProjects(a.Config)
	default:
		for _, p := range a.Config.Projects {
			if p.ID == scope {
				return []Project{p}
			}
		}
		return nil
	}
}

func (a *App) searchProjectName(dataset string) string {
	for _, list := range [][]Project{overviewProjects(a.Config), a.Config.Common} {
		for _, p := range list {
			if p.Dataset == dataset {
				return p.Name
			}
		}
	}
	return ""
}

func (a *App) searchTargetProject() (Project, bool) {
	if (a.page == "知识" || a.page == "图谱") && a.project >= 0 && a.project < len(a.Config.Projects) {
		return a.Config.Projects[a.project], true
	}
	for _, p := range a.Config.Projects {
		if !a.projectIsHidden(p) {
			return p, true
		}
	}
	return Project{}, false
}

func (a *App) openUnifiedSearch(restore bool) {
	a.projectUI.InfoOpen, a.projectUI.MenuOpen = false, false
	a.loadProjectVisibility()
	p, ok := a.current()
	a.searchPage.Open(restore, a.page, projectRef(p), ok)
}

func (c *searchController) closeUnifiedSearch() {
	if c.searchPage.State != nil {
		c.searchPage.Close()
	}
}

func (c *searchController) invalidateUnifiedSearch(dataset string) {
	if c.searchPage.State == nil {
		c.searchPage.State = &c.searchUI
	}
	c.searchPage.Invalidate(dataset)
}

func (a *App) openSearchResult(i Item) error {
	origin := a.searchOrigin
	if origin == nil {
		origin = a.readingLocation()
	}
	return a.openReadingResult(i, origin)
}

func (a *App) openReadingResult(i Item, searchOrigin *readingLocation) error {
	if i.ReadingState == "unavailable" {
		return fmt.Errorf("结果暂不可读取")
	}
	if appsearch.IsRawQA(i) {
		return a.openRawQAResult(i, searchOrigin)
	}
	page, index, kind := "知识", -1, "原始记录"
	if strings.Contains(i.Kind, "知识") {
		kind = "知识"
	}
	for n, p := range a.Config.Projects {
		if api.SameDataset(p.Dataset, i.Dataset) {
			index = n
			break
		}
	}
	if index < 0 {
		for n, p := range a.Config.Common {
			if api.SameDataset(p.Dataset, i.Dataset) {
				page, index = "通用知识", n
				break
			}
		}
	}
	if index < 0 {
		return fmt.Errorf("结果范围已失效，请重新搜索")
	}
	a.navigateKind(page, index, kind)
	target := a.state()
	a.searchOrigin, a.searchPane, a.searchAnchor = searchOrigin, target, &i
	if !containsReadingItem(target.Items, i.Key()) {
		target.Items = append([]Item{i}, target.Items...)
	}
	a.selectItem(target, i)
	if i.SourceDocument != "" && i.Document == nil {
		a.resolveSearchDocument(target, i)
	}
	return nil
}

func (a *App) resolveSearchDocument(s *pane, i Item) {
	if a.Update == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	a.searchResolveCancel = cancel
	adapter := appShellAdapter{a}
	fence, client, update := shell.CaptureFence(adapter), a.Client, a.Update
	go func() {
		defer cancel()
		result, err := client.documentInfoByID(ctx, i.Dataset, i.SourceDocument)
		update(func() {
			if !fence.Valid(adapter) || a.searchPane != s || a.searchAnchor == nil || a.searchAnchor.Key() != i.Key() || s.Selected == nil || s.Selected.Key() != i.Key() {
				return
			}
			if err != nil {
				if readingUnavailable(err) {
					a.InvalidateReading(i.Dataset)
				}
				return
			}
			a.searchAnchor = &result
			rows := []Item{result}
			for _, row := range s.Items {
				if row.Key() != i.Key() && row.Key() != result.Key() {
					rows = append(rows, row)
				}
			}
			s.Items = rows
			a.selectItem(s, result)
		})
	}()
}

func searchRowText(i Item) (string, string) {
	body := orDefault(i.Preview, itemPresentation(i).VisibleBody)
	lines := strings.Split(body, "\n")
	clean := make([]string, 0, len(lines))
	for _, line := range lines {
		v := strings.TrimSpace(line)
		if rest := stripSearchWrapperPrefixes(v); rest != v {
			if rest != "" {
				clean = append(clean, rest)
			}
			continue
		}
		clean = append(clean, line)
	}
	preview, title := stripSearchWrapperPrefixes(strings.Join(clean, "\n")), i.Title
	if title == "检索片段" || readableName(title) == "" || strings.HasPrefix(title, "Session ID: ") || stripSearchWrapperPrefixes(title) != strings.TrimSpace(title) {
		title = appsearch.TruncateText(appsearch.CleanMarkdownText(firstReadingSentenceLimit(preview, 400)), 80)
	}
	title, preview = appsearch.CleanMarkdownText(title), appsearch.CleanMarkdownText(preview)
	if title == "" {
		if strings.Contains(i.Kind, "知识") {
			title = "记忆"
		} else {
			title = "原始记录"
		}
	}
	if strings.TrimSpace(preview) == strings.TrimSpace(title) {
		preview = ""
	}
	return title, preview
}

func searchItemPrimaryText(i Item, query string) (string, string) {
	if i.Session != nil {
		topic := strings.TrimSpace(i.Title)
		if topic == "" || topic == i.ID || topic == "来源会话" || looksLikeBareUUID(topic) {
			topic = itemSessionIdentity(i)
		}
		_, preview := searchHitText(i, query)
		if strings.TrimSpace(preview) == strings.TrimSpace(topic) {
			preview = ""
		}
		return topic, preview
	}
	title, preview := searchHitText(i, query)
	if preview != "" {
		trimmedTitle := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(title), "…"))
		if strings.Contains(i.Kind, "知识") || title == "记忆" || title == "原始记录" || title == "检索片段" ||
			(trimmedTitle != "" && strings.HasPrefix(strings.TrimSpace(preview), trimmedTitle)) {
			return preview, ""
		}
	}
	if looksLikeBareUUID(title) {
		if preview != "" {
			return appsearch.TruncateText(appsearch.CleanMarkdownText(firstReadingSentenceLimit(preview, 400)), 80), preview
		}
		if strings.Contains(i.Kind, "知识") {
			return "记忆", ""
		}
		return "原始记录", ""
	}
	return title, preview
}

func (a *App) initSearch() {
	a.searchType = "全部类型"
	a.searchPage = appsearch.Controller{
		State: &a.searchUI,
		Deps: appsearch.Deps{
			Shell: a.shellContext(),
			Catalog: func(scope string) []shell.ProjectRef {
				projects := a.searchCatalog(scope)
				rows := make([]shell.ProjectRef, 0, len(projects))
				for _, p := range projects {
					ref := projectRef(p)
					ref.Common = scope == "@common"
					rows = append(rows, ref)
				}
				return rows
			},
			TargetProject:   func() (shell.ProjectRef, bool) { p, ok := a.searchTargetProject(); return projectRef(p), ok },
			ProjectName:     a.searchProjectName,
			OnRememberQuery: func(_, _ string) { a.rememberManualSearch() },
			OnOpenItem:      a.openSearchResult,
			OnRestoreOrigin: func() { a.restoreReadingLocation(a.searchOrigin) },
			OnTrigger:       a.OpenSearch,
			Fetch:           a.searchFetch,
			RenderIcon:      func(c *ui.Context, i Item) { agentLogo(c, recentAgentIcon(i), 20) },
			RenderMetadata:  renderSearchMetadata,
			ItemText:        searchItemPrimaryText,
			ItemDate: func(i Item) string {
				if appsearch.IsRawQA(i) && i.Date == "" {
					return ""
				}
				if strings.Contains(i.Kind, "知识") {
					return knowledgeDateLabel(i)
				}
				return displayDate(i.Date)
			},
		},
	}
}

func renderSearchMetadata(c *ui.Context, i Item) {
	if strings.Contains(i.Kind, "知识") {
		v4ListRecallChip(c, i)
		if cat := knowledgeCategoryLabel(i); cat != "" {
			v4CategoryChip(c, cat).Shrink(1).MinWidth(0)
		}
		return
	}
	rawTag := "会话"
	if appsearch.IsRawQA(i) {
		rawTag = "问答"
	} else if i.Session == nil && !strings.Contains(i.Kind, "会话") {
		rawTag = "文档"
	}
	v4CategoryChip(c, rawTag)
	if i.SessionSummary != "" {
		ui.Text(c, i.SessionSummary).Font(fontUI).FontSize(fsCaption).TextColor(tok.Text3).SingleLine().MinWidth(0)
	}
}

// openRawQAResult opens a raw question-and-answer hit in 「原始记录」 of the
// owning project. When the gateway reports the session (and entry) the reader
// jumps straight to that session and reveals the answer; otherwise it still
// lands in the project's raw records with the "unavailable" banner instead of
// an empty 「记忆」 tab.
func (a *App) openRawQAResult(i Item, searchOrigin *readingLocation) error {
	index := -1
	for n, p := range a.Config.Projects {
		if api.SameDataset(p.Dataset, i.Dataset) {
			index = n
			break
		}
	}
	if index < 0 {
		return fmt.Errorf("结果范围已失效，请重新搜索")
	}
	hit := api.ActivityRecallHit{Dataset: i.Dataset, Document: i.SourceDocument, Kind: "qa",
		SessionID: strings.TrimSpace(i.Source), AgentID: strings.TrimSpace(i.SourceAgent), UserID: strings.TrimSpace(i.SourceUser)}
	if len(i.SourceEntryIDs) > 0 {
		hit.EntryID = i.SourceEntryIDs[0]
	}
	if hit.Document == "" {
		hit.Document = i.ID
	}
	a.openRecalledQA(RecallEvent{Hits: []api.ActivityRecallHit{hit}}, i.Dataset)
	if target := a.state(); a.page == "知识" && a.kind == "原始记录" {
		a.searchOrigin, a.searchPane, a.searchAnchor = searchOrigin, target, nil
	}
	return nil
}
