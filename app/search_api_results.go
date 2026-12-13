package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"github.com/zwhu/memlane/app/api"
)

func (c *searchPageController) APIFetcher(scope string) searchFetcher {
	searcher := c.searchClient
	if searcher == nil && c.Client != nil {
		searcher = c.Client
	}
	projects := c.catalog(scope)
	allowed := make(map[string]bool, len(projects))
	for _, p := range projects {
		if p.DatasetID != "" {
			allowed[p.DatasetID] = true
		}
	}
	request := api.SearchRequest{Filter: "all", Limit: 30, Semantic: true}
	if scope != "" && len(projects) == 1 {
		request.DatasetID = projects[0].DatasetID
		if !projects[0].Common && scope != "@common" {
			request.ProjectID = projects[0].ID
		}
	}
	var hasControl bool
	var makeClient func() (*api.Client, error)
	if searcher == nil && c.app != nil {
		_, hasControl = c.app.accessClient()
		makeClient = c.app.readingClientFactory("控制面服务不可用，无法加载最近记忆")
	}
	return func(ctx context.Context, query string, publish func(searchPublication)) {
		p := searchPublication{Sequence: 1, Loaded: true, Done: true}
		defer func() { publish(p) }()
		if len(allowed) == 0 {
			return
		}
		if searcher == nil && c.app != nil && !hasControl {
			p.Loaded = false
			p.Err = fmt.Errorf("控制面服务不可用，无法加载最近记忆")
			p.Message = p.Err.Error()
			return
		}
		client := searcher
		if client == nil && makeClient != nil {
			client, p.Err = makeClient()
		}
		if p.Err == nil {
			p.Rows, p.Err = readAPIResults(ctx, client, request, query, allowed)
		}
		p.Loaded = p.Err == nil
		if p.Err != nil {
			p.Message = formatSearchError(query, p.Err)
		}
	}
}

func formatSearchError(query string, err error) string {
	if err == nil {
		return ""
	}
	recent := strings.TrimSpace(query) == ""
	var apiErr *api.APIError
	if errors.As(err, &apiErr) {
		if mapped := api.ControlUserError(err); mapped != "" && mapped != err.Error() {
			if recent {
				return "最近内容读取失败：" + mapped
			}
			return "搜索失败：" + mapped
		}
		switch {
		case apiErr.Status == http.StatusGatewayTimeout || apiErr.Code == "engine_timeout":
			if recent {
				return "最近内容读取超时，本地记忆服务响应较慢，请稍后重试"
			}
			return "搜索超时，本地记忆服务响应较慢，请稍后重试"
		case apiErr.Status == http.StatusServiceUnavailable || apiErr.Code == "engine_unavailable":
			if recent {
				return "记忆引擎暂不可用，暂时无法读取最近内容"
			}
			return "记忆引擎暂不可用，请稍后重试"
		case apiErr.Status == http.StatusBadRequest:
			if !recent {
				return "搜索条件无效，请缩短关键词后重试"
			}
		}
	}
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
		if recent {
			return "最近内容读取超时，本地记忆服务响应较慢，请稍后重试"
		}
		return "搜索超时，本地记忆服务响应较慢，请稍后重试"
	}
	var opErr *net.OpError
	if errors.Is(err, syscall.ECONNREFUSED) || errors.As(err, &opErr) {
		if recent {
			return "无法连接本地记忆服务，暂时无法读取最近内容"
		}
		return "无法连接本地记忆服务，请检查服务状态后重试"
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		if recent {
			return "最近内容读取失败，连接本地服务异常，请重试"
		}
		return "搜索失败，连接本地服务异常，请重试"
	}
	lower := strings.ToLower(err.Error())
	switch {
	case strings.Contains(lower, "deadline exceeded") || strings.Contains(lower, "timed out") || strings.Contains(lower, "engine_timeout"):
		if recent {
			return "最近内容读取超时，本地记忆服务响应较慢，请稍后重试"
		}
		return "搜索超时，本地记忆服务响应较慢，请稍后重试"
	case strings.Contains(lower, "connection refused"):
		if recent {
			return "无法连接本地记忆服务，暂时无法读取最近内容"
		}
		return "无法连接本地记忆服务，请检查服务状态后重试"
	}
	if recent {
		return "最近内容读取失败：" + err.Error()
	}
	return "搜索失败：" + err.Error()
}

func readAPIResults(ctx context.Context, client searchClient, request api.SearchRequest, query string, allowed map[string]bool) ([]Item, error) {
	if client == nil {
		return nil, fmt.Errorf("控制面服务不可用")
	}
	if query == "" {
		resp, err := client.RecentSearch(ctx, 20)
		if err != nil {
			return nil, err
		}
		return MapRecentResponse(resp, allowed), nil
	}
	request.Query = query
	resp, err := client.Search(ctx, request)
	if err != nil {
		return nil, err
	}
	return MapSearchResponse(resp, query, allowed), nil
}

func MapSearchResponse(resp api.SearchResponse, query string, allowedDatasets map[string]bool) []Item {
	type rankedItem struct {
		item  Item
		docID string
		tier  int     // 0: BM25-scored FTS hit, 1: unscored catalog match, 2: unscored FTS hit
		score float64 // descending within tier 0
		order int     // original arrival order for stable tie-breaks
	}
	var entries []rankedItem
	findExisting := func(dataset, docID string) int {
		if docID == "" {
			return -1
		}
		for idx := range entries {
			if entries[idx].docID == docID && api.SameDataset(entries[idx].item.Dataset, dataset) {
				return idx
			}
		}
		return -1
	}
	for _, row := range resp.Items {
		i := mapCatalogItem(row.CatalogItem)
		if !datasetAllowed(allowedDatasets, i.Dataset) || i.ID == "" {
			continue
		}
		if i.Session != nil {
			i.Session.User = row.UserID
			if row.LastActivityAt != "" {
				i.Date = row.LastActivityAt
			}
		}
		i.SearchMatch = "关键词匹配"
		docID := cmp.Or(i.SourceDocument, i.ID)
		entries = append(entries, rankedItem{item: i, docID: docID, tier: 1, order: len(entries)})
	}
	for _, hit := range resp.SemanticHits {
		if !datasetAllowed(allowedDatasets, hit.DatasetID) || hit.DocumentID == "" {
			continue
		}
		if index := findExisting(hit.DatasetID, hit.DocumentID); index >= 0 {
			if entries[index].item.Preview == "" {
				entries[index].item.Preview = hit.Snippet
			}
			if hit.Score > 0 {
				entries[index].tier = 0
				if hit.Score > entries[index].score {
					entries[index].score = hit.Score
				}
			}
			continue
		}
		i := mapSemanticHit(hit)
		if KeywordMatch(i.Title, i.Preview, query) {
			i.SearchMatch = "关键词匹配"
		}
		tier := 2
		if hit.Score > 0 {
			tier = 0
		}
		entries = append(entries, rankedItem{item: i, docID: i.ID, tier: tier, score: hit.Score, order: len(entries)})
	}
	slices.SortStableFunc(entries, func(a, b rankedItem) int {
		if c := cmp.Compare(a.tier, b.tier); c != 0 {
			return c
		}
		if a.tier == 0 && a.score != b.score {
			return cmp.Compare(b.score, a.score)
		}
		return cmp.Compare(a.order, b.order)
	})
	out := make([]Item, len(entries))
	for i, e := range entries {
		out[i] = e.item
	}
	return out
}

// datasetAllowed follows the gateway's dataset identity rules (UUID spelling
// variants of one dataset are equal), not just exact string equality.
func datasetAllowed(allowed map[string]bool, dataset string) bool {
	if dataset == "" {
		return false
	}
	if allowed[dataset] {
		return true
	}
	for id := range allowed {
		if api.SameDataset(id, dataset) {
			return true
		}
	}
	return false
}

// MapRecentResponse merges recently distilled memories with recent raw
// sessions. The gateway returns the two groups in separate arrays, so reading
// only recent_items would show an empty list whenever nothing has been
// distilled yet.
func MapRecentResponse(resp api.RecentSearchResponse, allowedDatasets map[string]bool) []Item {
	var out []Item
	seen := make(map[string]bool, len(resp.RecentItems)+len(resp.SessionItems))
	add := func(i Item) {
		if i.ID == "" || !datasetAllowed(allowedDatasets, i.Dataset) || seen[itemKey(i)] {
			return
		}
		seen[itemKey(i)] = true
		out = append(out, i)
	}
	for _, row := range resp.RecentItems {
		add(mapCatalogItem(row))
	}
	for _, row := range resp.SessionItems {
		i := mapCatalogItem(row.CatalogItem)
		if i.Kind != "会话" && i.Kind != "文档" && i.Kind != "知识" {
			i.Kind = "会话"
			if i.ID == "" {
				i.ID = row.SessionID
			}
		}
		if i.Kind == "会话" {
			if i.Session == nil {
				i.Session = &api.Session{ID: i.ID, Dataset: row.DatasetID, Agent: row.AgentID, AgentKind: row.AgentKind}
			}
			i.Session.User = row.UserID
			if row.LastActivityAt != "" {
				i.Date = row.LastActivityAt
			}
		}
		add(i)
	}
	return out
}

var searchMachineName = regexp.MustCompile(`^(?:text_[0-9a-fA-F]{32}(?:\.(?:md|txt))?|(?:user_context|memory)-[0-9a-fA-F]{32}(?:\.txt)?|[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})$`)

func readableCatalogTitle(s string) string {
	s = strings.TrimSpace(s)
	if searchMachineName.MatchString(s) {
		return ""
	}
	return s
}

func mapCatalogItem(row api.CatalogItem) Item {
	rawKind := strings.TrimSpace(row.Kind)
	kind := rawKind
	switch strings.ToLower(rawKind) {
	case "knowledge", "lesson", "common", "direct_memory", "user_context", "memory", "知识":
		kind = "知识"
	case "session", "raw_session", "会话":
		kind = "会话"
	case "raw", "raw_doc", "raw_document", "document", "文档":
		kind = "文档"
	default:
		if strings.TrimSpace(row.CommonCategory) != "" {
			kind = "知识"
		}
	}
	id := row.DocID
	if id == "" {
		id = row.DocumentID
	}
	if id == "" && kind == "会话" {
		id = row.SessionID
	}
	title := readableCatalogTitle(row.Title)
	if title == "" {
		title = readableCatalogTitle(row.DocLabel)
	}
	if title == "" {
		title = readableCatalogTitle(row.DocName)
	}
	item := Item{
		ID: id, Dataset: row.DatasetID, Kind: kind,
		SourceDocument: row.DocumentID, Source: row.SessionID,
		SourceAgent: row.AgentID, SourceAgentKind: row.AgentKind,
		Title: title, Date: row.EffectiveDate, CommonCategory: row.CommonCategory,
	}
	if kind == "会话" {
		item.Session = &api.Session{ID: id, Dataset: row.DatasetID, Agent: row.AgentID, AgentKind: row.AgentKind}
	}
	return item
}

// Item kinds for hits that are not whole catalog rows. KindRawQA marks a raw
// question-and-answer chunk (`rawqa:<entry>`): it belongs to 「原始记录」 and opens
// the session it was captured in, never the 「记忆」 reader.
const (
	KindRawQA        = "原始问答"
	KindKnowledgeHit = "知识片段"
	KindRawDocument  = "文档"
)

// IsRawQA reports whether the item is a raw QA chunk.
func IsRawQA(i Item) bool { return i.Kind == KindRawQA }

const rawQAPrefix = "rawqa:"

// classifyHit decides between distilled memory and raw record using the
// strongest signal the gateway sent: source_type, then native_kind (top level
// or metadata), and only then the `rawqa:` document id prefix.
func classifyHit(hit api.SearchHit) string {
	switch strings.ToLower(strings.TrimSpace(hit.SourceType)) {
	case "memory":
		return "memory"
	case "raw_qa", "qa":
		return "qa"
	case "file", "raw_doc", "raw_document":
		return "file"
	}
	kind := strings.ToLower(strings.TrimSpace(hit.NativeKind))
	if kind == "" {
		kind = metaString(hit.Metadata, "native_kind")
	}
	switch kind {
	case "qa", "raw_qa", "rawqa":
		return "qa"
	case "file", "raw_doc":
		return "file"
	case "memory", "direct", "common", "lesson", "user_context":
		return "memory"
	}
	if strings.HasPrefix(hit.DocumentID, rawQAPrefix) && len(hit.DocumentID) > len(rawQAPrefix) {
		return "qa"
	}
	return "memory"
}

func metaString(meta map[string]any, key string) string {
	v, _ := meta[key].(string)
	return strings.ToLower(strings.TrimSpace(v))
}

func metaText(meta map[string]any, key string) string {
	v, _ := meta[key].(string)
	return strings.TrimSpace(v)
}

func metaStrings(meta map[string]any, key string) []string {
	var out []string
	switch v := meta[key].(type) {
	case []string:
		out = append(out, v...)
	case []any:
		for _, e := range v {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
	}
	return out
}

func hitSourceEntries(hit api.SearchHit) []string {
	ids := append([]string(nil), hit.SourceEntryIDs...)
	if len(ids) == 0 {
		ids = metaStrings(hit.Metadata, "source_entry_ids")
	}
	if len(ids) == 0 {
		if id := metaText(hit.Metadata, "entry_id"); id != "" {
			ids = []string{id}
		}
	}
	if len(ids) == 0 {
		if id, ok := strings.CutPrefix(hit.DocumentID, rawQAPrefix); ok && id != "" {
			ids = []string{id}
		}
	}
	out := ids[:0]
	for _, id := range ids {
		if id = strings.TrimPrefix(strings.TrimSpace(id), rawQAPrefix); id != "" {
			out = append(out, id)
		}
	}
	return out
}

func mapSemanticHit(hit api.SearchHit) Item {
	i := Item{ID: hit.DocumentID, Dataset: hit.DatasetID, SourceDocument: hit.DocumentID,
		Title: readableCatalogTitle(hit.Title), Preview: hit.Snippet, SearchMatch: "正文/关联命中",
		Date: metaText(hit.Metadata, "effective_date")}
	switch classifyHit(hit) {
	case "qa":
		i.Kind = KindRawQA
		i.Source = strings.TrimSpace(hit.SessionID)
		if i.Source == "" {
			i.Source = metaText(hit.Metadata, "session_id")
		}
		i.SourceAgent = strings.TrimSpace(hit.AgentID)
		if i.SourceAgent == "" {
			i.SourceAgent = metaText(hit.Metadata, "agent_id")
		}
		i.SourceUser = strings.TrimSpace(hit.UserID)
		if i.SourceUser == "" {
			i.SourceUser = metaText(hit.Metadata, "user_id")
		}
		i.SourceEntryIDs = hitSourceEntries(hit)
	case "file":
		i.Kind = KindRawDocument
	default:
		i.Kind = KindKnowledgeHit
	}
	return i
}
