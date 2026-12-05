package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/app/reading"
	"github.com/zwhu/memlane/app/settings"
	"github.com/zwhu/memlane/internal/controlplane"
)

var sharedHTTPTransport = controlplane.NewLoopbackTransport()

type OfficialHTTPError = settings.OfficialHTTPError

func newHTTPClient(override *http.Client, timeout time.Duration) *http.Client {
	c := controlplane.NewLoopbackHTTPClient(override, timeout)
	if override == nil || override.Transport == nil {
		c.Transport = sharedHTTPTransport
	}
	return c
}

func httpStatusCode(err error) (int, bool) { return settings.HTTPStatusCode(err) }

func readCachedToken(path string, minLen int, requirePrivate bool) (string, error) {
	return settings.ReadCredential(path, minLen, requirePrivate)
}

type Config = settings.Config
type Project = settings.Project
type ProjectControlConfig = settings.ProjectControlConfig

func LoadConfig(path string) (Config, error) { return settings.LoadConfig(path) }

type Client struct {
	Config         Config
	HTTP           *http.Client
	PolicyRevision string
}

func (c Client) controlClient() (ProjectControlClient, bool) {
	if c.Config.ProjectControl == nil || strings.TrimSpace(c.Config.ProjectControl.URL) == "" {
		return ProjectControlClient{}, false
	}
	return ProjectControlClient{Config: *c.Config.ProjectControl, HTTP: c.HTTP}, true
}

func documentTitle(d Document) string {
	if documentKnowledge(d) {
		return presentKnowledge(d, "").DisplayTitle
	}
	if s := readableDocumentTitle(d); s != "" {
		return s
	}
	return d.Name
}

func documentKnowledge(d Document) bool {
	if commonCategory(d) != "" {
		return true
	}
	for _, n := range nodeSets(d) {
		if n == "session_learnings" || n == "user_context" || n == "memory" {
			return true
		}
	}
	return false
}

func documentDirectMemory(d Document) bool {
	if commonCategory(d) != "" {
		return false
	}
	sets := nodeSets(d)
	return !slices.Contains(sets, "session_learnings") &&
		(slices.Contains(sets, "user_context") || slices.Contains(sets, "memory"))
}

func documentSession(d Document) string { return uniqueLearningSession(d) }

var sourceCalendarDate = reading.SourceCalendarDate

func documentKnowledgeDay(d Document, location *time.Location) (string, bool) {
	return reading.KnowledgeDay(location, d.Created, d.FirstSourceDate, metadataString(d, "first_source_date"), metadataString(d, "session_date"))
}

func metadataString(d Document, key string) string {
	value, _ := d.Metadata[key].(string)
	return value
}

func documentDate(d Document) string {
	if documentKnowledge(d) {
		if day, ok := documentKnowledgeDay(d, time.Local); ok {
			return day
		}
		return ""
	}
	if d.Updated != "" {
		return d.Updated
	}
	return d.Created
}

func sessionLabelTitle(label string, hostNamed bool) string {
	if hostNamed {
		return label
	}
	return sessionTitle(label)
}

func sessionTitle(question string) string {
	text := strings.TrimSpace(question)
	for _, sep := range []string{"\n", "。", "！", "？"} {
		if before, _, ok := strings.Cut(text, sep); ok {
			text = before
		}
	}
	if chars := []rune(text); len(chars) > 64 {
		return string(chars[:64]) + "…"
	}
	return text
}

func collectCursorPage(offset int, fetch func(cursor string) ([]Item, string, bool, error)) ([]Item, bool, error) {
	if offset < 0 {
		offset = 0
	}
	const pageSize = 30
	cursor, seen, collected, hasMore := "", map[string]bool{}, make([]Item, 0, offset+pageSize), false
	for page := 0; page <= offset/pageSize+10; page++ {
		items, next, more, err := fetch(cursor)
		if err != nil {
			return nil, false, err
		}
		collected = append(collected, items...)
		hasMore = more
		if len(collected) >= offset+pageSize || !more {
			break
		}
		if next == "" || seen[next] {
			return nil, false, fmt.Errorf("分页游标无效或重复，无法继续翻页")
		}
		seen[next], cursor = true, next
	}
	if offset >= len(collected) {
		return []Item{}, hasMore, nil
	}
	end := min(offset+pageSize, len(collected))
	return collected[offset:end], end < len(collected) || hasMore, nil
}

func (c Client) documents(ctx context.Context, p Project, offset int, raw bool) ([]Item, bool, error) {
	control, ok := c.controlClient()
	if !ok {
		return nil, false, fmt.Errorf("本地网关尚未配置")
	}
	if raw {
		return collectCursorPage(offset, func(cursor string) ([]Item, string, bool, error) {
			resp, err := control.rawPage(ctx, p.ID, "文档", cursor)
			if err != nil {
				return nil, "", false, err
			}
			items, err := rawRecordsToItems(p.Dataset, resp)
			return items, resp.NextCursor, resp.HasMore, err
		})
	}
	return collectCursorPage(offset, func(cursor string) ([]Item, string, bool, error) {
		resp, err := control.listKnowledgePage(ctx, p.ID, "date", "", "", "", 30, api.KnowledgePageOptions{Cursor: cursor})
		if err != nil {
			return nil, "", false, err
		}
		items := make([]Item, 0, len(resp.Items))
		for _, row := range resp.Items {
			if catalogItemDocID(row) == "" {
				continue
			}
			if row.DatasetID != "" && p.Dataset != "" && row.DatasetID != p.Dataset {
				return nil, "", false, fmt.Errorf("official document dataset changed")
			}
			item := catalogItemToItem(row, "")
			if row.Title == "" && row.DocLabel == "" {
				item.ReadingState = ""
			}
			items = append(items, item)
		}
		return items, resp.NextCursor, resp.HasMore, nil
	})
}

func (c Client) sessions(ctx context.Context, p Project, offset int) ([]Item, bool, error) {
	control, ok := c.controlClient()
	if !ok {
		return nil, false, fmt.Errorf("本地网关尚未配置")
	}
	return collectCursorPage(offset, func(cursor string) ([]Item, string, bool, error) {
		resp, err := control.rawPage(ctx, p.ID, "会话", cursor)
		if err != nil {
			return nil, "", false, err
		}
		items, err := rawRecordsToItems(p.Dataset, resp)
		return items, resp.NextCursor, resp.HasMore, err
	})
}

func (c Client) read(ctx context.Context, i Item) (Item, error) {
	if i.Document != nil {
		control, ok := c.controlClient()
		if !ok {
			return i, fmt.Errorf("本地网关尚未配置")
		}
		if i.Dataset == "" || i.ID == "" {
			return i, fmt.Errorf("文档身份缺失")
		}
		res, err := control.readingBody(ctx, i.Dataset, i.ID)
		if err == nil {
			if err := reading.ValidateBody(i.Dataset, i.ID, res.DatasetID, res.DocumentID, &res.Content); err != nil {
				return i, err
			}
			i.Body, i.BodyLoaded = res.Content, true
			if i.Kind == "知识" {
				i.Title = itemPresentation(i).DisplayTitle
			}
			return i, nil
		}
		if settings.IsControlAuthDenied(err) {
			return i, err
		}
		if reading.Status(err, http.StatusNotFound) || settings.IsControlErrorCode(err, http.StatusNotFound, "document_not_found") {
			return i, &OfficialHTTPError{Status: http.StatusNotFound, Body: "document_not_found"}
		}
		return i, err
	}
	if i.Session != nil {
		item, _, err := c.readSessionHistory(ctx, i)
		return item, err
	}
	return i, nil
}

func (c Client) source(ctx context.Context, i Item) (Item, error) {
	control, ok := c.controlClient()
	if !ok {
		return i, fmt.Errorf("本地网关尚未配置")
	}
	if i.Dataset == "" || i.Source == "" {
		return i, fmt.Errorf("官方未保留此记忆关联的会话")
	}
	userID := ""
	if i.Session != nil {
		userID = i.Session.User
	}
	s, err := control.readingSourceSession(ctx, i.Dataset, i.Source, userID)
	if err == nil {
		if s.ID != i.Source || (s.Dataset != "" && s.Dataset != i.Dataset) {
			return i, fmt.Errorf("官方会话身份不匹配")
		}
		if s.Dataset == "" {
			s.Dataset = i.Dataset
		}
		return Item{ID: s.ID, Dataset: s.Dataset, Kind: "会话", Title: s.ID, Date: s.Updated, Session: &s}, nil
	}
	if settings.IsControlAuthDenied(err) {
		return i, err
	}
	var apiErr *api.APIError
	if (errors.As(err, &apiErr) && apiErr.Code == "session_not_found") || settings.IsControlErrorCode(err, http.StatusNotFound, "session_not_found") {
		return i, fmt.Errorf("官方未保留此记忆关联的会话")
	}
	return i, err
}

func (c Client) documentByID(ctx context.Context, dataset, id string) (Item, error) {
	i, err := c.documentInfoByID(ctx, dataset, id)
	if err != nil || i.BodyLoaded {
		return i, err
	}
	return c.read(ctx, i)
}

func (c Client) documentInfoByID(ctx context.Context, dataset, id string) (Item, error) {
	control, ok := c.controlClient()
	if !ok {
		return Item{}, fmt.Errorf("本地网关尚未配置")
	}
	if dataset == "" || id == "" {
		return Item{}, fmt.Errorf("官方未提供可定位的文档出处")
	}
	apiClient, err := newAppAPIClient(control)
	if err != nil {
		return Item{}, err
	}
	res, err := apiClient.GetKnowledgeDocument(ctx, dataset, id)
	if err != nil {
		if reading.Status(err, http.StatusUnauthorized, http.StatusForbidden) || settings.IsControlAuthDenied(err) {
			return Item{}, err
		}
		var apiErr *api.APIError
		if (errors.As(err, &apiErr) && apiErr.Code == "document_not_found") || settings.IsControlErrorCode(err, http.StatusNotFound, "document_not_found") {
			return Item{}, fmt.Errorf("官方未提供可定位的文档出处")
		}
		return Item{}, err
	}
	docID := catalogItemDocID(res.CatalogItem)
	if res.DatasetID != dataset || docID != id {
		return Item{}, fmt.Errorf("official document dataset changed")
	}
	item := catalogItemToItem(res.CatalogItem, "")
	if res.Content != "" {
		content := res.Content
		if err := reading.ValidateBody(dataset, id, res.DatasetID, docID, &content); err != nil {
			return Item{}, err
		}
		item.Body, item.BodyLoaded = content, true
		if item.Kind == "知识" && strings.TrimSpace(res.Title) == "" {
			item.Title = itemPresentation(item).DisplayTitle
		}
	}
	return item, nil
}
