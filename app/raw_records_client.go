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

func (c ProjectControlClient) rawSessionHistory(ctx context.Context, item Item, qa, trace int, snapshots ...string) (SessionHistoryPage, error) {
	var page SessionHistoryPage
	if item.Session == nil || item.Dataset == "" || item.ID == "" || qa < 0 || trace < 0 {
		return page, fmt.Errorf("来源会话身份无效")
	}
	path := fmt.Sprintf("/v1/raw-records/session-history?dataset_id=%s&session_id=%s&qa_offset=%d&trace_offset=%d&limit=20",
		url.QueryEscape(item.Dataset), url.QueryEscape(item.ID), qa, trace)
	if item.Session.User != "" {
		path += "&user_id=" + url.QueryEscape(item.Session.User)
	}
	if item.Session.ArchiveBacked && item.Session.Agent != "" {
		path += "&agent_id=" + url.QueryEscape(item.Session.Agent)
	}
	if len(snapshots) != 0 && snapshots[0] != "" {
		path += "&history_cursor=" + url.QueryEscape(snapshots[0])
	}
	if err := c.requestWithLimit(ctx, "GET", path, nil, &page, 8*1024*1024); err != nil {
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
	var response struct {
		Deleted bool   `json:"archive_deleted"`
		Cleanup string `json:"cache_cleanup"`
	}
	q := url.Values{"dataset_id": {item.Dataset}, "agent_id": {item.Session.Agent}, "user_id": {item.Session.User}}
	path := "/api/projects/" + url.PathEscape(projectID) + "/raw-records/sessions/" + url.PathEscape(item.ID) + "?" + q.Encode()
	if err := c.request(ctx, method, path, nil, &response); err != nil {
		return "", err
	}
	if !response.Deleted {
		return "", fmt.Errorf("会话清除回执未确认")
	}
	return response.Cleanup, nil
}

func (c ProjectControlClient) fullSessionMessage(ctx context.Context, item Item, id, kind string) (json.RawMessage, error) {
	var response struct {
		Content json.RawMessage `json:"content"`
	}
	q := url.Values{"dataset_id": {item.Dataset}, "session_id": {item.ID}, "user_id": {item.Session.User},
		"agent_id": {item.Session.Agent}, "kind": {kind}, "archive_id": {id}}
	const maxSingleMessageBytes = 32 * 1024 * 1024
	err := c.requestWithLimit(ctx, "GET", "/v1/raw-records/session-message?"+q.Encode(), nil, &response, maxSingleMessageBytes)
	return response.Content, err
}

func rawSessionEntryToItem(dataset string, entry rawSessionEntry, cacheReady bool) Item {
	sess := entry.Session
	if sess.Dataset == "" {
		sess.Dataset = dataset
	}
	title := entry.ID
	var summary, readingState string
	if cacheReady {
		readingState = "ready"
		summary = sessionCoverage(SessionDetail{Count: entry.MsgCount, ToolCount: entry.ToolCalls})
	}
	if (cacheReady || entry.HostNamed) && strings.TrimSpace(entry.Label) != "" {
		title = sessionLabelTitle(entry.Label, entry.HostNamed)
	}
	return Item{
		ID:             entry.ID,
		Dataset:        sess.Dataset,
		Kind:           "会话",
		Title:          title,
		SessionSummary: summary,
		Date:           entry.Updated,
		Session:        &sess,
		ReadingState:   readingState,
	}
}

func rawSessionEntriesToItems(dataset string, entries []rawSessionEntry, cacheReady bool) []Item {
	out := make([]Item, 0, len(entries))
	for _, entry := range entries {
		if entry.ID == "" {
			continue
		}
		out = append(out, rawSessionEntryToItem(dataset, entry, cacheReady))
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
	if errors.As(err, &ce) && (ce.Status == 401 || ce.Status == 403 || ce.Status >= 500) {
		return false
	}
	return true
}
