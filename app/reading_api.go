package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/app/reading"
)

type rawSessionEntry struct {
	Session
	Label     string `json:"label"`
	MsgCount  int    `json:"msg_count"`
	ToolCalls int    `json:"tool_calls"`
}

func rawRecordsAPIKind(kind string) string {
	switch kind {
	case "会话":
		return "session"
	case "文档":
		return "document"
	default:
		return "all"
	}
}

func withAPIFallback[T any](c ProjectControlClient, modern func(*api.Client) (T, error), legacy func() (T, error)) (T, error) {
	client, err := newAppAPIClient(c)
	if err != nil {
		var zero T
		return zero, err
	}
	res, err := modern(client)
	if legacyReadingRouteMissing(err) {
		return legacy()
	}
	return res, err
}

func catalogRowFromAPI(row api.CatalogItem) v2KnowledgeItem {
	id := row.DocID
	if id == "" {
		id = row.DocumentID
	}
	return v2KnowledgeItem{
		DocID: id, DatasetID: row.DatasetID, ProjectID: row.ProjectID,
		Title: row.Title, DocName: row.DocName, DocLabel: row.DocLabel,
		EffectiveDate: row.EffectiveDate, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
		ContentHash: row.ContentHash, Kind: row.Kind, Category: row.Category,
		CommonCategory: row.CommonCategory, LessonType: row.LessonType, StateKey: row.StateKey,
		SessionID: row.SessionID, AgentID: row.AgentID, AgentKind: row.AgentKind, RecallCount: int64(row.RecallCount),
	}
}

func catalogRowsFromAPI(rows []api.CatalogItem) []v2KnowledgeItem {
	if rows == nil {
		return nil
	}
	out := make([]v2KnowledgeItem, 0, len(rows))
	for _, row := range rows {
		out = append(out, catalogRowFromAPI(row))
	}
	return out
}

func (c ProjectControlClient) knowledgePage(ctx context.Context, opts api.KnowledgePageOptions) (v2ProjectKnowledgeResponse, error) {
	return reading.FetchKnowledgePage(ctx, opts, func(ctx context.Context, opts api.KnowledgePageOptions) (v2ProjectKnowledgeResponse, error) {
		return withAPIFallback(c, func(client *api.Client) (v2ProjectKnowledgeResponse, error) {
			page, err := (reading.KnowledgeController{KnowledgeDeps: reading.KnowledgeDeps{Client: client}}).List(ctx, opts)
			return v2ProjectKnowledgeResponse{
				ProjectID: page.ProjectID, DatasetID: page.DatasetID, CatalogVersion: page.CatalogVersion, LatestChange: page.LatestChange,
				TotalFiltered: page.TotalFiltered, CategoryCounts: page.CategoryCounts, Items: catalogRowsFromAPI(page.Items),
				NextCursor: page.NextCursor, HasMore: page.HasMore, PrevCursor: page.PrevCursor, HasPrev: page.HasPrev,
			}, err
		}, func() (v2ProjectKnowledgeResponse, error) {
			return c.projectKnowledgePageV2(ctx, opts.ProjectID, opts.Sort, opts.Category,
				opts.RecallAgentID, opts.RecallEventID, opts.Limit, v2KnowledgePageOpts{
					Cursor: opts.Cursor, Direction: opts.Direction, AnchorDocID: opts.AnchorDocID,
				})
		})
	})
}

func (c ProjectControlClient) commonPage(ctx context.Context, dataset, category string, limit int, opts v2KnowledgePageOpts) (v2CommonKnowledgeResponse, error) {
	return withAPIFallback(c, func(client *api.Client) (v2CommonKnowledgeResponse, error) {
		page, err := (reading.CommonController{Client: client}).List(ctx, api.KnowledgePageOptions{
			CommonCategory: category, Limit: limit, Cursor: opts.Cursor, Direction: opts.Direction,
			AnchorDocID: opts.AnchorDocID, RecallAgentID: opts.RecallAgentID, RecallEventID: opts.RecallEventID,
		})
		return v2CommonKnowledgeResponse{
			DatasetID: page.DatasetID, CatalogVersion: page.CatalogVersion, TotalFiltered: page.TotalFiltered,
			CategoryCounts: page.CategoryCounts, Items: catalogRowsFromAPI(page.Items),
			NextCursor: page.NextCursor, HasMore: page.HasMore, PrevCursor: page.PrevCursor, HasPrev: page.HasPrev,
		}, err
	}, func() (v2CommonKnowledgeResponse, error) {
		return c.commonKnowledgePageV2(ctx, dataset, category, limit, opts)
	})
}

func (c ProjectControlClient) listKnowledgePage(ctx context.Context, project, sort, category, agent, event string, limit int, opts v2KnowledgePageOpts) (v2ProjectKnowledgeResponse, error) {
	return c.knowledgePage(ctx, api.KnowledgePageOptions{
		ProjectID: project, Sort: sort, Category: category, RecallAgentID: agent, RecallEventID: event,
		Limit: limit, Cursor: opts.Cursor, Direction: opts.Direction, AnchorDocID: opts.AnchorDocID,
	})
}

func (c ProjectControlClient) readingBody(ctx context.Context, dataset, id string) (v2DocumentBodyResponse, error) {
	return withAPIFallback(c, func(client *api.Client) (v2DocumentBodyResponse, error) {
		body, err := (reading.KnowledgeController{KnowledgeDeps: reading.KnowledgeDeps{Client: client}}).Body(ctx, dataset, id)
		return v2DocumentBodyResponse{ID: body.DocumentID, DatasetID: body.DatasetID, Body: &body.Content, MIMEType: body.MimeType}, err
	}, func() (v2DocumentBodyResponse, error) {
		return c.documentBodyV2(ctx, dataset, id)
	})
}

func rawSessionFromAPI(row api.RawItem) rawSessionEntry {
	label := row.Label
	if label == "" && row.Title != row.SessionID {
		label = row.Title
	}
	return rawSessionEntry{
		Session: Session{
			ID: row.SessionID, Dataset: row.DatasetID, User: row.UserID, Agent: row.AgentID, AgentKind: row.AgentKind,
			ArchiveBacked: row.ArchiveBacked, AuxiliaryKind: row.AuxiliaryKind, HostNamed: row.HostNamed,
			Started: row.StartedAt, Updated: row.LastActivityAt, IsSubagent: row.IsSubagent || row.ParentSessionID != "",
			ParentSessionID: row.ParentSessionID, SubagentRole: row.SubagentRole, NestingDepth: row.NestingDepth,
		},
		Label: label, MsgCount: row.MsgCount, ToolCalls: row.ToolCalls,
	}
}

func (c ProjectControlClient) rawPage(ctx context.Context, project, kind, cursor string) (v2RawRecordsResponse, error) {
	return withAPIFallback(c, func(client *api.Client) (v2RawRecordsResponse, error) {
		page, err := (reading.RawRecordsController{Client: client}).Page(ctx, "", api.RawRecordsOptions{ProjectID: project, Kind: kind, Cursor: cursor})
		out := v2RawRecordsResponse{CacheReady: true, NextCursor: page.NextCursor, HasMore: page.HasMore}
		for _, row := range page.Items {
			entry := v2RawRecordItem{ItemKind: row.Kind}
			switch row.Kind {
			case "session":
				session := rawSessionFromAPI(row)
				var childrenPreview []rawSessionEntry
				for _, childRow := range row.ChildrenPreview {
					childrenPreview = append(childrenPreview, rawSessionFromAPI(childRow))
				}
				entry.Session = &v2RawSessionEntry{
					Session: session.Session, Label: session.Label, MsgCount: session.MsgCount, ToolCalls: session.ToolCalls,
					ChildCount: row.ChildCount, ChildrenPreview: childrenPreview,
					ChildrenHasMore: row.ChildrenHasMore || row.ChildCount > len(childrenPreview),
				}
			case "document":
				id, label := row.DocID, row.DocLabel
				if id == "" {
					id = row.DocumentID
				}
				if label == "" {
					label = row.Title
				}
				entry.Document = &Document{ID: id, Dataset: row.DatasetID, Label: &label, Name: row.DocName,
					Created: row.CreatedAt, Updated: row.UpdatedAt, FirstSourceDate: row.EffectiveDate}
			}
			out.Items = append(out.Items, entry)
		}
		return out, err
	}, func() (v2RawRecordsResponse, error) {
		return c.rawRecordsV2(ctx, project, kind, reading.RawBatchSize, cursor)
	})
}

func (c ProjectControlClient) rawChildren(ctx context.Context, project, dataset, session, user, agent, cursor string) (v2SessionChildrenResponse, error) {
	return withAPIFallback(c, func(client *api.Client) (v2SessionChildrenResponse, error) {
		page, err := (reading.RawRecordsController{Client: client}).Page(ctx, session, api.RawRecordsOptions{ProjectID: project, UserID: user, AgentID: agent, Cursor: cursor})
		out := v2SessionChildrenResponse{ProjectID: project, DatasetID: dataset, ParentSessionID: session, NextCursor: page.NextCursor, HasMore: page.HasMore}
		for _, item := range page.Items {
			out.Items = append(out.Items, rawSessionFromAPI(item))
		}
		return out, err
	}, func() (v2SessionChildrenResponse, error) {
		return c.sessionChildrenV2(ctx, project, session, user, reading.RawBatchSize, cursor)
	})
}

func commonControllerFor(control ProjectControlClient) (reading.CommonController, error) {
	client, err := newAppAPIClient(control)
	return reading.CommonController{Client: client}, err
}

func (c ProjectControlClient) readingSourceSession(ctx context.Context, dataset, session, user string) (Session, error) {
	return withAPIFallback(c, func(client *api.Client) (Session, error) {
		row, err := (reading.KnowledgeController{KnowledgeDeps: reading.KnowledgeDeps{Client: client}}).SourceSession(ctx, dataset, session, user)
		return rawSessionFromAPI(row).Session, err
	}, func() (Session, error) {
		old, err := c.sessionLookupV2(ctx, dataset, session, user)
		return old.Session, err
	})
}

func (c ProjectControlClient) rawSessionHistory(ctx context.Context, item Item, qa, trace int, snapshots ...string) (SessionHistoryPage, error) {
	if item.Session == nil || item.Dataset == "" || item.ID == "" || qa < 0 || trace < 0 {
		return SessionHistoryPage{}, fmt.Errorf("来源会话身份无效")
	}
	agent, snap := "", ""
	if item.Session.ArchiveBacked {
		agent = item.Session.Agent
	}
	if len(snapshots) != 0 {
		snap = snapshots[0]
	}
	path := queryPath("/v1/raw-records/session-history",
		"dataset_id", item.Dataset, "session_id", item.ID,
		"qa_offset", fmt.Sprintf("%d", qa), "trace_offset", fmt.Sprintf("%d", trace), "limit", "20",
		"user_id", item.Session.User, "agent_id", agent, "history_cursor", snap)
	page, err := doControlJSON[SessionHistoryPage](c, ctx, "GET", path, nil, 8*1024*1024)
	if err != nil {
		return page, err
	}
	if err := validateSessionHistoryPage(page, item.Dataset, item.ID, item.Session.User, qa, trace); err != nil {
		return SessionHistoryPage{}, err
	}
	return page, nil
}

func (c ProjectControlClient) extractRawSessionQA(ctx context.Context, projectID string, item Item, archiveID string) error {
	path := "/api/projects/" + url.PathEscape(projectID) + "/raw-records/sessions/" + url.PathEscape(item.ID) + "/extract-qa"
	return c.request(ctx, "POST", path, map[string]string{
		"agent_id": item.Session.Agent, "user_id": item.Session.User, "archive_id": archiveID,
	}, nil)
}

func (c ProjectControlClient) deleteRawSession(ctx context.Context, projectID string, item Item) (string, error) {
	return c.rawSessionCleanup(ctx, http.MethodDelete, projectID, item)
}
func (c ProjectControlClient) rawSessionCleanupStatus(ctx context.Context, projectID string, item Item) (string, error) {
	return c.rawSessionCleanup(ctx, http.MethodGet, projectID, item)
}

func (c ProjectControlClient) rawSessionCleanup(ctx context.Context, method, projectID string, item Item) (string, error) {
	path := queryPath("/api/projects/"+url.PathEscape(projectID)+"/raw-records/sessions/"+url.PathEscape(item.ID),
		"dataset_id", item.Dataset, "agent_id", item.Session.Agent, "user_id", item.Session.User)
	res, err := doControlJSON[struct {
		Deleted bool   `json:"archive_deleted"`
		Cleanup string `json:"cache_cleanup"`
	}](c, ctx, method, path, nil, 0)
	if err != nil {
		return "", err
	}
	if !res.Deleted {
		return "", fmt.Errorf("会话清除回执未确认")
	}
	return res.Cleanup, nil
}

func (c ProjectControlClient) fullSessionMessage(ctx context.Context, item Item, id, kind string) (json.RawMessage, error) {
	path := queryPath("/v1/raw-records/session-message",
		"dataset_id", item.Dataset, "session_id", item.ID, "user_id", item.Session.User,
		"agent_id", item.Session.Agent, "kind", kind, "archive_id", id)
	res, err := doControlJSON[struct {
		Content json.RawMessage `json:"content"`
	}](c, ctx, "GET", path, nil, 32*1024*1024)
	return res.Content, err
}

func rawSessionEntryToItem(dataset string, entry rawSessionEntry, cacheReady bool) Item {
	sess := entry.Session
	if sess.Dataset == "" {
		sess.Dataset = dataset
	}
	title, summary, readingState := entry.ID, "", ""
	if cacheReady {
		readingState = "ready"
		summary = sessionCoverage(SessionDetail{Count: entry.MsgCount, ToolCount: entry.ToolCalls})
	}
	if (cacheReady || entry.HostNamed) && strings.TrimSpace(entry.Label) != "" {
		title = sessionLabelTitle(entry.Label, entry.HostNamed)
	}
	return Item{
		ID: entry.ID, Dataset: sess.Dataset, Kind: "会话", Title: title,
		SessionSummary: summary, Date: entry.Updated, Session: &sess, ReadingState: readingState,
	}
}

func rawSessionEntriesToItems(dataset string, entries []rawSessionEntry, cacheReady bool) []Item {
	out := make([]Item, 0, len(entries))
	for _, entry := range entries {
		if entry.ID != "" {
			out = append(out, rawSessionEntryToItem(dataset, entry, cacheReady))
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, _ := officialTime(out[i].Date)
		b, _ := officialTime(out[j].Date)
		if a.Equal(b) {
			return out[i].Key() < out[j].Key()
		}
		return a.After(b)
	})
	return out
}

func shouldFallbackFromRawControlError(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	var ce *ControlResponseError
	return !(errors.As(err, &ce) && (ce.Status == 401 || ce.Status == 403 || ce.Status >= 500))
}
