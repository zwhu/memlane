package app

import (
	"context"
	"fmt"
	"strings"

	"github.com/zwhu/memlane/app/api"
	appsearch "github.com/zwhu/memlane/app/search"
	"github.com/zwhu/memlane/app/settings"
)

func searchHitText(i Item, query string) (string, string) {
	title, preview := searchRowText(i)
	if i.SearchMatch != "关键词匹配" || preview == "" {
		return title, preview
	}
	return title, appsearch.HitExcerpt(preview, query)
}

type searchLaneResult struct{}

func (c Client) search(ctx context.Context, projects []Project, q string, filters ...string) ([]Item, error) {
	validDataset := map[string]bool{}
	for _, p := range projects {
		if p.Dataset != "" {
			validDataset[p.Dataset] = true
		}
	}
	if len(validDataset) == 0 {
		return nil, fmt.Errorf("请先配置项目与官方数据组关联")
	}
	control, ok := c.controlClient()
	if !ok {
		return nil, fmt.Errorf("本地网关尚未配置")
	}
	apiClient, err := newAppAPIClient(control)
	if err != nil {
		return nil, err
	}
	filter, apiFilter := "", "all"
	if len(filters) > 0 {
		filter = filters[0]
	}
	if filter == "原始材料" {
		apiFilter = "raw"
	}
	req := api.SearchRequest{Query: q, Filter: apiFilter, Limit: 30, Semantic: true}
	if len(projects) == 1 {
		req.DatasetID = projects[0].Dataset
	}
	resp, err := apiClient.Search(ctx, req)
	if err != nil {
		return nil, err
	}
	items, seen := []Item{}, map[string]bool{}
	add := func(item Item) {
		if !seen[item.Key()] {
			seen[item.Key()] = true
			items = append(items, item)
		}
	}
	for _, row := range resp.Items {
		if !validDataset[row.DatasetID] {
			continue
		}
		lk := strings.ToLower(strings.TrimSpace(row.Kind))
		if lk == "session" || lk == "raw_session" || lk == "会话" || (row.SessionID != "" && row.DocID == "" && row.DocumentID == "") {
			if filter == "知识" {
				continue
			}
			sess := Session{
				ID: row.SessionID, Dataset: row.DatasetID, User: row.UserID, Agent: row.AgentID, AgentKind: row.AgentKind,
				Started: row.StartedAt, Updated: row.LastActivityAt, IsSubagent: row.ParentSessionID != "",
				ParentSessionID: row.ParentSessionID, SubagentRole: row.SubagentRole, NestingDepth: row.NestingDepth,
			}
			title := row.Title
			if title == "" {
				title = row.SessionID
			}
			add(Item{ID: row.SessionID, Dataset: row.DatasetID, Kind: "会话", Title: title, Date: row.LastActivityAt, Session: &sess})
			continue
		}
		if catalogItemDocID(row.CatalogItem) == "" {
			continue
		}
		item := catalogItemToItem(row.CatalogItem, "")
		isKnowledge := item.Kind == "知识"
		if (filter == "知识" && !isKnowledge) || (filter == "原始材料" && isKnowledge) {
			continue
		}
		if isKnowledge && row.Title != "" && readableName(row.Title) == "" {
			catRow := row.CatalogItem
			catRow.Title = ""
			item = catalogItemToItem(catRow, "")
		}
		add(item)
	}
	for _, hit := range resp.SemanticHits {
		if !validDataset[hit.DatasetID] {
			return nil, fmt.Errorf("official search dataset changed")
		}
		if hit.DocumentID == "" || hit.Snippet == "" {
			continue
		}
		title, contentType := hit.Title, "原始材料片段"
		if title == "" {
			title = "检索片段"
		}
		if documentKnowledge(Document{Metadata: hit.Metadata}) {
			contentType = "知识片段"
		}
		if (filter == "知识" && contentType != "知识片段") || (filter == "原始材料" && contentType == "知识片段") {
			continue
		}
		item := Item{
			ID: hit.DocumentID, Dataset: hit.DatasetID, Kind: contentType, Title: title,
			Body: hit.Snippet, Preview: hit.Snippet, SourceDocument: hit.DocumentID, BodyLoaded: true,
			CommonCategory: commonCategory(Document{Metadata: hit.Metadata}),
		}
		item.Title = itemPresentation(item).DisplayTitle
		add(item)
	}
	return items, nil
}

func (a *App) searchFetch(scope string) appsearch.Fetcher[Item, searchLaneResult] {
	projects, client := a.searchCatalog(scope), a.Client
	control, hasControl := a.accessClient()
	page := a.searchPage
	if hasControl {
		page.ClientFactory = func() (appsearch.Searcher, error) {
			if _, err := readingIdentity(Client{Config: client.Config}); err != nil {
				return nil, err
			}
			return newAppAPIClient(control)
		}
	}
	modern := page.APIFetcher(scope)
	return func(ctx context.Context, query string, previous searchLaneResult, publish func(appsearch.Publication[Item, searchLaneResult])) {
		if len(projects) == 0 {
			publish(appsearch.Publication[Item, searchLaneResult]{Sequence: 1, Rows: []Item{}, Loaded: true, Done: true})
			return
		}
		if !hasControl {
			err := fmt.Errorf("控制面服务不可用，无法加载最近记忆")
			publish(appsearch.Publication[Item, searchLaneResult]{Sequence: 1, Err: err, Message: settings.ControlUserError(err), Done: true})
			return
		}
		modern(ctx, query, previous, publish)
	}
}
