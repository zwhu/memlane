package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/zwhu/memlane/app/api"
	appsearch "github.com/zwhu/memlane/app/search"
	"github.com/zwhu/memlane/app/settings"
)

var (
	lexicalSearchSoftTimeout = 3 * time.Second
	errGatewaySearchResponse = errors.New("search recent uses the gateway response contract")
)

func keywordMatch(i Item, query string) bool {
	title, body := searchRowText(i)
	return appsearch.KeywordMatch(title, body, query)
}

func searchHitText(i Item, query string) (string, string) {
	title, preview := searchRowText(i)
	if i.SearchMatch != "关键词匹配" || preview == "" {
		return title, preview
	}
	return title, appsearch.HitExcerpt(preview, query)
}

type searchLaneResult struct {
	Metadata, Keyword, Semantic                []Item
	MetadataOK, KeywordOK, SemanticOK          bool
	MetadataError, KeywordError, SemanticError error
	KeywordTimedOut                            bool
}

func (r searchLaneResult) err() error {
	return errors.Join(r.MetadataError, r.KeywordError, r.SemanticError)
}
func (r searchLaneResult) hasAnySuccess() bool { return r.MetadataOK || r.KeywordOK || r.SemanticOK }

func (r searchLaneResult) message() string {
	switch {
	case r.KeywordTimedOut && (r.MetadataOK || r.SemanticOK):
		if r.SemanticError != nil && !r.MetadataOK {
			return "词法全文检索超时，请稍后重试"
		}
		return "词法全文检索超时，已展示元数据与语义结果"
	case r.MetadataOK && r.KeywordError != nil && r.SemanticError != nil:
		return "语义与词法检索暂不可用，已展示元数据匹配"
	case r.KeywordError != nil && r.SemanticError != nil:
		return "搜索失败"
	case r.SemanticError != nil:
		return "暂时只能按关键词查找"
	case r.KeywordError != nil:
		return "暂时无法按关键词匹配"
	case r.MetadataError != nil && !r.KeywordOK && !r.SemanticOK:
		return settings.ControlUserError(r.MetadataError)
	default:
		return ""
	}
}

func (r searchLaneResult) rows(query string) []Item {
	rows, seen := []Item{}, map[string]bool{}
	add := func(i Item, match string) {
		if seen[i.Key()] {
			return
		}
		i.SearchMatch, seen[i.Key()] = match, true
		rows = append(rows, i)
	}
	for _, i := range r.Metadata {
		add(i, "关键词匹配")
	}
	for _, i := range r.Keyword {
		if keywordMatch(i, query) {
			add(i, "关键词匹配")
		}
	}
	for _, i := range r.Semantic {
		match := "语义相关"
		if keywordMatch(i, query) {
			match = "关键词匹配"
		}
		add(i, match)
	}
	return rows
}

func (c Client) search(ctx context.Context, projects []Project, q string, filters ...string) ([]Item, error) {
	return c.searchType(ctx, projects, q, "CHUNKS", filters...)
}

func (c Client) searchType(ctx context.Context, projects []Project, q, searchType string, filters ...string) ([]Item, error) {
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
	req := api.SearchRequest{Query: q, Filter: apiFilter, Limit: 30, Semantic: searchType != "CHUNKS_LEXICAL"}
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
		catRow := catalogRowFromAPI(row.CatalogItem)
		if catRow.DocID == "" {
			continue
		}
		item := catRow.toItem("")
		isKnowledge := item.Kind == "知识"
		if (filter == "知识" && !isKnowledge) || (filter == "原始材料" && isKnowledge) {
			continue
		}
		if isKnowledge && catRow.Title != "" && readableName(catRow.Title) == "" {
			catRow.Title = ""
			item = catRow.toItem("")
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

func (c Client) searchLanes(ctx context.Context, projects []Project, query string, previous searchLaneResult) searchLaneResult {
	r := previous
	var wg sync.WaitGroup
	if !r.KeywordOK {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.Keyword, r.KeywordError = c.searchType(ctx, projects, query, "CHUNKS_LEXICAL")
			r.KeywordOK = r.KeywordError == nil
		}()
	}
	if !r.SemanticOK {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.Semantic, r.SemanticError = c.search(ctx, projects, query)
			r.SemanticOK = r.SemanticError == nil
		}()
	}
	wg.Wait()
	return r
}

func searchScopeTargets(projects []Project, scope string) (projectID, datasetID string, allowed map[string]bool) {
	if len(projects) == 1 {
		if scope == "@common" {
			datasetID = projects[0].Dataset
		} else if scope != "" {
			projectID = projects[0].ID
		}
	}
	allowed = make(map[string]bool, len(projects))
	for _, p := range projects {
		allowed[p.Dataset] = true
	}
	return
}

func (a *App) searchFetch(scope string) appsearch.Fetcher[Item, searchLaneResult] {
	projects, client := a.searchCatalog(scope), a.Client
	control, hasControl := a.accessClient()
	recallStartedAt, page := a.overviewState.V2RecallStartedAt, a.searchPage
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
		publishRows := func(seq uint64, lanes searchLaneResult, rows []Item, err error, done bool) {
			msg := ""
			if err != nil {
				if query == "" {
					msg = "最近内容读取失败：" + settings.ControlUserError(err)
				} else if done || lanes.KeywordTimedOut {
					msg = lanes.message()
				}
			}
			publish(appsearch.Publication[Item, searchLaneResult]{Sequence: seq, Lanes: lanes, Rows: rows, Err: err, Message: msg,
				Loaded: err == nil || query != "" && lanes.hasAnySuccess(), Done: done})
		}
		if len(projects) == 0 {
			publishRows(1, searchLaneResult{MetadataOK: true, SemanticOK: true, KeywordOK: true}, []Item{}, nil, true)
			return
		}
		if query == "" {
			if !hasControl {
				publishRows(1, searchLaneResult{}, nil, fmt.Errorf("控制面服务不可用，无法加载最近记忆"), true)
				return
			}
			rows, err := searchRecentItemsV2(ctx, control, projects, scope, recallStartedAt)
			if errors.Is(err, errGatewaySearchResponse) || isControlNotFound(err) {
				modern(ctx, query, previous, publish)
				return
			}
			publishRows(1, searchLaneResult{}, rows, err, true)
			return
		}
		if hasControl {
			if err := control.requireReadingContract(ctx); err != nil {
				if isControlNotFound(err) {
					modern(ctx, query, previous, publish)
					return
				}
				publishRows(1, searchLaneResult{MetadataError: err}, nil, err, true)
				return
			}
			if useGateway, err := control.probeFeature(ctx, "async_capture"); err != nil {
				publishRows(1, searchLaneResult{MetadataError: err}, nil, err, true)
				return
			} else if useGateway {
				modern(ctx, query, previous, publish)
				return
			}
			projectID, datasetID, allowedDatasets := searchScopeTargets(projects, scope)
			var mu sync.Mutex
			var seq uint64
			lanes := previous
			publishProgressive := func(done bool) {
				mu.Lock()
				seq++
				mySeq, snap := seq, lanes
				mu.Unlock()
				publishRows(mySeq, snap, snap.rows(query), snap.err(), done)
			}
			var wg sync.WaitGroup
			if !lanes.MetadataOK {
				wg.Add(1)
				go func() {
					defer wg.Done()
					resp, err := control.searchMetadataV2(ctx, query, "all", 30, projectID, datasetID)
					var items []Item
					if err == nil {
						for _, row := range resp.Items {
							if row.DocID != "" && allowedDatasets[row.DatasetID] {
								items = append(items, row.toItem(recallStartedAt))
							}
						}
					}
					mu.Lock()
					lanes.Metadata, lanes.MetadataError, lanes.MetadataOK = items, err, err == nil
					mu.Unlock()
					publishProgressive(false)
				}()
			}
			if !lanes.SemanticOK {
				wg.Add(1)
				go func() {
					defer wg.Done()
					items, err := client.search(ctx, projects, query)
					mu.Lock()
					lanes.Semantic, lanes.SemanticError, lanes.SemanticOK = items, err, err == nil
					mu.Unlock()
					publishProgressive(false)
				}()
			}
			if !lanes.KeywordOK {
				wg.Add(1)
				go func() {
					defer wg.Done()
					lexCtx, lexCancel := context.WithTimeout(ctx, lexicalSearchSoftTimeout)
					items, err := client.searchType(lexCtx, projects, query, "CHUNKS_LEXICAL")
					timedOut := err != nil && ctx.Err() == nil && (lexCtx.Err() == context.DeadlineExceeded || strings.Contains(err.Error(), context.DeadlineExceeded.Error()))
					lexCancel()
					mu.Lock()
					lanes.Keyword, lanes.KeywordError, lanes.KeywordOK, lanes.KeywordTimedOut = items, err, err == nil, timedOut
					mu.Unlock()
					publishProgressive(false)
				}()
			}
			wg.Wait()
			publishProgressive(true)
			return
		}
		lanes := client.searchLanes(ctx, projects, query, previous)
		publishRows(1, lanes, lanes.rows(query), lanes.err(), true)
	}
}

func searchRecentItemsV2(ctx context.Context, control ProjectControlClient, projects []Project, scope, recallStartedAt string) ([]Item, error) {
	if len(projects) == 0 {
		return []Item{}, nil
	}
	projectID, datasetID, allowed := searchScopeTargets(projects, scope)
	resp, err := control.searchRecentV2(ctx, 20, projectID, datasetID)
	if err != nil {
		return nil, err
	}
	if len(resp.RecentItems) != 0 && string(resp.RecentItems) != "null" {
		return nil, errGatewaySearchResponse
	}
	result, seen := make([]Item, 0, 12), map[string]bool{}
	appendUpTo := func(items []Item, maxN int) {
		for _, item := range items {
			if maxN <= 0 {
				break
			}
			if !seen[item.Key()] {
				seen[item.Key()] = true
				result = append(result, item)
				maxN--
			}
		}
	}
	var kItems, sItems []Item
	for _, row := range resp.KnowledgeItems {
		if row.DocID != "" && allowed[row.DatasetID] {
			kItems = append(kItems, row.toItem(recallStartedAt))
		}
	}
	for _, row := range resp.SessionItems {
		if row.SessionID != "" && allowed[row.DatasetID] {
			sItems = append(sItems, row.toItem())
		}
	}
	appendUpTo(kItems, 6)
	appendUpTo(sItems, 6)
	return result, nil
}
