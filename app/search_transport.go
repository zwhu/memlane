package app

import (
	"context"
	"fmt"
	"strings"

	"github.com/zwhu/memlane/app/api"
)

func searchHitText(i Item, query string) (string, string) {
	title, preview := searchRowText(i)
	if strings.TrimSpace(query) == "" || preview == "" {
		return title, preview
	}
	return title, HitExcerpt(preview, query)
}

func (c Client) search(ctx context.Context, projects []Project, q string, filters ...string) ([]Item, error) {
	validDataset := map[string]bool{}
	for _, p := range projects {
		if p.Dataset != "" {
			validDataset[p.Dataset] = true
		}
	}
	if len(validDataset) == 0 {
		return nil, fmt.Errorf("请先配置项目与数据组关联")
	}
	control, err := c.controlClientOrErr()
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
	resp, err := withAPIClient(control, func(cl *api.Client) (api.SearchResponse, error) { return cl.Search(ctx, req) })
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
			if filter != "知识" {
				sess := Session{ID: row.SessionID, Dataset: row.DatasetID, User: row.UserID, Agent: row.AgentID, AgentKind: row.AgentKind, Started: row.StartedAt, Updated: row.LastActivityAt, IsSubagent: row.ParentSessionID != "", ParentSessionID: row.ParentSessionID, SubagentRole: row.SubagentRole, NestingDepth: row.NestingDepth}
				add(Item{ID: row.SessionID, Dataset: row.DatasetID, Kind: "会话", Title: orDefault(row.Title, row.SessionID), Date: row.LastActivityAt, Session: &sess})
			}
			continue
		}
		if catalogItemDocID(row.CatalogItem) == "" {
			continue
		}
		catRow := row.CatalogItem
		item := catalogItemToItem(catRow, "")
		if (filter == "知识" && item.Kind != "知识") || (filter == "原始材料" && item.Kind == "知识") {
			continue
		}
		if item.Kind == "知识" && row.Title != "" && readableName(row.Title) == "" {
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
		kind := "原始材料片段"
		if documentKnowledge(Document{Metadata: hit.Metadata}) {
			kind = "知识片段"
		}
		if (filter == "知识" && kind != "知识片段") || (filter == "原始材料" && kind == "知识片段") {
			continue
		}
		item := Item{ID: hit.DocumentID, Dataset: hit.DatasetID, Kind: kind, Title: orDefault(hit.Title, "检索片段"), Body: hit.Snippet, Preview: hit.Snippet, SourceDocument: hit.DocumentID, BodyLoaded: true, CommonCategory: commonCategory(Document{Metadata: hit.Metadata})}
		item.Title = itemPresentation(item).DisplayTitle
		add(item)
	}
	return items, nil
}
