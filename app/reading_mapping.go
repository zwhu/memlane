package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/app/settings"
)

type (
	ControlResponseError = settings.ControlResponseError
	ControlCapabilities  = settings.ControlCapabilities
	DiscoveredWorkspace  = api.DiscoveredWorkspace
)

const (
	readingContract    = api.ReadingContract
)

var categoryLabelToLessonType = map[string]string{
	"项目状态": "state", "踩坑经验": "pitfall", "项目约定": "convention",
	"代码位置与关联": "location", "代码变更": "change", "约束条件": "constraint", "其他": "other",
}

func isControlInvalidCursor(err error) bool {
	return InvalidCursor(err) || settings.IsControlErrorCode(err, http.StatusBadRequest, "invalid_cursor")
}
func isControlNotFound(err error) bool {
	return settings.IsControlErrorCode(err, http.StatusNotFound, "") || readingAPIStatus(err, http.StatusNotFound)
}
func catalogItemDocID(row api.CatalogItem) string { return orDefault(row.DocID, row.DocumentID) }
func shouldFallbackFromRawControlError(ctx context.Context, err error) bool {
	var ce *ControlResponseError
	return err != nil && ctx.Err() == nil && !(errors.As(err, &ce) && (ce.Status == 401 || ce.Status == 403 || ce.Status >= 500))
}

func withAPIClient[T any](c ProjectControlClient, fn func(*api.Client) (T, error)) (T, error) {
	cl, err := newAppAPIClient(c)
	if err != nil {
		var zero T
		return zero, err
	}
	return fn(cl)
}

func withControlDecode[T any](c ProjectControlClient, fn func(*api.Client, *T) error) (T, error) {
	var out T
	cl, err := newControlAPIClient(c)
	if err != nil {
		return out, err
	}
	return out, fn(cl, &out)
}

func (c ProjectControlClient) directory(ctx context.Context) (AccessDirectory, error) {
	return withControlDecode(c, func(cl *api.Client, out *AccessDirectory) error { return cl.ControlProjects(ctx, out) })
}
func (c ProjectControlClient) create(ctx context.Context, rev int64, name, ws, ds string, access map[string]string) (AccessProject, error) {
	return withControlDecode(c, func(cl *api.Client, out *AccessProject) error {
		return cl.ControlCreateProject(ctx, rev, name, ws, ds, access, out)
	})
}
func (c ProjectControlClient) discoveredWorkspaces(ctx context.Context) ([]DiscoveredWorkspace, error) {
	return withAPIClient(c, func(cl *api.Client) ([]DiscoveredWorkspace, error) { return cl.DiscoveredWorkspaces(ctx) })
}
func (c ProjectControlClient) rename(ctx context.Context, rev int64, project, name string) (AccessProject, error) {
	return withControlDecode(c, func(cl *api.Client, out *AccessProject) error {
		return cl.ControlRenameProject(ctx, rev, project, name, out)
	})
}
func (c ProjectControlClient) commonPage(ctx context.Context, _, category string, limit int, opts api.KnowledgePageOptions) (api.KnowledgePage, error) {
	opts.CommonCategory, opts.Limit = category, limit
	return withAPIClient(c, func(cl *api.Client) (api.KnowledgePage, error) {
		return FetchKnowledgePage(ctx, opts, cl.ListCommonMemory)
	})
}
func (c ProjectControlClient) listKnowledgePage(ctx context.Context, project, sortMode, category, agent, event string, limit int, opts api.KnowledgePageOptions) (api.KnowledgePage, error) {
	opts.ProjectID, opts.Sort, opts.Category, opts.RecallAgentID, opts.RecallEventID, opts.Limit = project, sortMode, category, agent, event, limit
	return withAPIClient(c, func(cl *api.Client) (api.KnowledgePage, error) {
		return FetchKnowledgePage(ctx, opts, cl.ListKnowledge)
	})
}
func (c ProjectControlClient) readingBody(ctx context.Context, dataset, id string) (api.DocumentBody, error) {
	return withAPIClient(c, func(cl *api.Client) (api.DocumentBody, error) {
		body, err := cl.GetKnowledgeDocumentBody(ctx, dataset, id)
		if err == nil {
			err = ValidateBody(dataset, id, body.DatasetID, body.DocumentID, &body.Content)
		}
		return body, err
	})
}
func (c ProjectControlClient) rawPage(ctx context.Context, project, kind, cursor string, readPath ...string) (api.RawRecordsPage, error) {
	opts := api.RawRecordsOptions{ProjectID: project, Kind: RawKind(kind), Cursor: cursor, Limit: RawBatchSize}
	if len(readPath) > 0 {
		opts.ReadPath = strings.TrimSpace(readPath[0])
	}
	return withAPIClient(c, func(cl *api.Client) (api.RawRecordsPage, error) { return cl.ListRawRecords(ctx, opts) })
}
func (c ProjectControlClient) rawChildren(ctx context.Context, project, _, session, user, agent, cursor string) (api.RawRecordsPage, error) {
	opts := api.RawRecordsOptions{ProjectID: project, Kind: "session", UserID: user, AgentID: agent, Cursor: cursor, Limit: RawBatchSize}
	return withAPIClient(c, func(cl *api.Client) (api.RawRecordsPage, error) {
		return cl.ListSessionChildren(ctx, project, session, opts)
	})
}
func (c ProjectControlClient) readingSourceSession(ctx context.Context, dataset, session, user string) (Session, error) {
	row, err := withAPIClient(c, func(cl *api.Client) (api.RawItem, error) { return cl.GetSession(ctx, dataset, session, user) })
	return rawSessionFromAPI(row).Session, err
}
func (c ProjectControlClient) extractRawSessionQA(ctx context.Context, projectID string, item Item, archiveID string) error {
	_, err := withAPIClient(c, func(cl *api.Client) (struct{}, error) {
		return struct{}{}, cl.ExtractRawSessionQA(ctx, projectID, item.ID, item.Session.Agent, item.Session.User, archiveID)
	})
	return err
}
func (c ProjectControlClient) deleteRawSession(ctx context.Context, projectID string, item Item) (string, error) {
	return withAPIClient(c, func(cl *api.Client) (string, error) {
		return cl.RawSessionCleanup(ctx, http.MethodDelete, projectID, item.ID, item.Dataset, item.Session.Agent, item.Session.User)
	})
}
func (c ProjectControlClient) rawSessionCleanupStatus(ctx context.Context, projectID string, item Item) (string, error) {
	return withAPIClient(c, func(cl *api.Client) (string, error) {
		return cl.RawSessionCleanup(ctx, http.MethodGet, projectID, item.ID, item.Dataset, item.Session.Agent, item.Session.User)
	})
}
func (c ProjectControlClient) fullSessionMessage(ctx context.Context, item Item, id, kind string) (json.RawMessage, error) {
	return withAPIClient(c, func(cl *api.Client) (json.RawMessage, error) {
		return cl.FullSessionMessage(ctx, item.Dataset, item.ID, item.Session.User, item.Session.Agent, kind, id)
	})
}
func (c ProjectControlClient) overviewBootstrap(ctx context.Context, days, recentLimit, activityLimit, recallLimit int) (overviewBootstrapResponse, error) {
	return withControlDecode(c, func(cl *api.Client, out *overviewBootstrapResponse) error {
		return cl.ControlOverviewBootstrap(ctx, days, recentLimit, activityLimit, recallLimit, out)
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
	page, err := withControlDecode(c, func(cl *api.Client, out *SessionHistoryPage) error {
		return cl.ControlSessionHistory(ctx, item.Dataset, item.ID, item.Session.User, agent, snap, qa, trace, 20, out)
	})
	if err == nil {
		err = validateSessionHistoryPage(page, item.Dataset, item.ID, item.Session.User, qa, trace)
	}
	if err != nil {
		return SessionHistoryPage{}, err
	}
	return page, nil
}

type rawSessionEntry struct {
	Session
	Label     string `json:"label"`
	MsgCount  int    `json:"msg_count"`
	ToolCalls int    `json:"tool_calls"`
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

func rawSessionEntryToItem(dataset string, entry rawSessionEntry, cacheReady bool) Item {
	sess := entry.Session
	sess.Dataset = orDefault(sess.Dataset, dataset)
	title, summary, state := entry.ID, "", ""
	if cacheReady {
		state, summary = "ready", sessionCoverage(SessionDetail{Count: entry.MsgCount, ToolCount: entry.ToolCalls})
	}
	if (cacheReady || entry.HostNamed) && strings.TrimSpace(entry.Label) != "" {
		title = sessionLabelTitle(entry.Label, entry.HostNamed)
	}
	return Item{ID: entry.ID, Dataset: sess.Dataset, Kind: "会话", Title: title, SessionSummary: summary, Date: entry.Updated, Session: &sess, ReadingState: state}
}

func mapRawSubagents(dataset, parentTitle string, rows []api.RawItem) []Item {
	out := make([]Item, 0, len(rows))
	for _, raw := range rows {
		if entry := rawSessionFromAPI(raw); entry.ID != "" {
			child := rawSessionEntryToItem(dataset, entry, true)
			child.ParentTitle = parentTitle
			out = append(out, child)
		}
	}
	return out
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

// nativeDirectCatalogRow recognises memories saved via `remember` (memories.kind
// = 'direct'): the gateway reports every non-common memory as "knowledge", but a
// distilled lesson always carries a lesson type, a direct save never does.
func nativeDirectCatalogRow(row api.CatalogItem) bool {
	return strings.TrimSpace(row.SessionID) == "" && strings.TrimSpace(row.LessonType) == "" &&
		strings.TrimSpace(row.StateKey) == "" && strings.TrimSpace(row.Category) == "" && row.CommonCategory == ""
}

func catalogItemToItem(row api.CatalogItem, recallStartedAt string) Item {
	docID, kind, lowerKind := catalogItemDocID(row), "知识", strings.ToLower(strings.TrimSpace(row.Kind))
	if lowerKind == "raw_doc" || lowerKind == "document" || lowerKind == "raw" || lowerKind == "raw_document" || row.Kind == "文档" {
		kind = "文档"
	}
	var meta map[string]any
	var stats *KnowledgeRecallStats
	if kind == "知识" {
		meta = map[string]any{}
		switch {
		case row.CommonCategory != "":
			meta["memlane_kind"], meta["category"], meta["node_set"] = "common_knowledge", row.CommonCategory, []any{"memlane_common"}
		case row.MemoryKind == "direct" || (row.MemoryKind == "" && (lowerKind == "direct_memory" || lowerKind == "user_context" || lowerKind == "direct")) || row.Category == "直接保存" || (row.MemoryKind == "" && nativeDirectCatalogRow(row)):
			meta["node_set"] = []any{"user_context"}
		default:
			ns := []any{"session_learnings"}
			if row.SessionID != "" {
				ns = append(ns, "session_learnings:"+row.SessionID)
				meta["session_id"] = row.SessionID
			}
			meta["node_set"] = ns
			if lt := orDefault(strings.TrimSpace(row.LessonType), categoryLabelToLessonType[strings.TrimSpace(row.Category)]); lt != "" {
				meta["lesson_type"] = lt
			}
			if row.StateKey != "" {
				meta["state_key"] = row.StateKey
			}
		}
		stats = &KnowledgeRecallStats{Count: int64(row.RecallCount), StartedAt: recallStartedAt}
	}
	var labelPtr *string
	if row.DocLabel != "" {
		l := row.DocLabel
		labelPtr = &l
	}
	doc := Document{FirstSourceDate: row.EffectiveDate, ID: docID, Dataset: row.DatasetID, Name: row.DocName, Label: labelPtr, Metadata: meta, Created: row.CreatedAt, Updated: row.UpdatedAt, ContentHash: row.ContentHash}
	title, state := firstNonEmptyTrimmed(row.Title, documentTitle(doc)), ""
	if title != "" {
		state = "ready"
	}
	return Item{ID: docID, Dataset: row.DatasetID, Kind: kind, Title: title, Date: firstNonEmptyTrimmed(row.EffectiveDate, documentDate(doc)), Source: row.SessionID, SourceAgent: strings.TrimSpace(row.AgentID), SourceAgentKind: strings.TrimSpace(row.AgentKind), SourceEntryIDs: append([]string(nil), row.SourceEntryIDs...), CommonCategory: row.CommonCategory, Document: &doc, RecallStats: stats, ReadingState: state}
}

type overviewBootstrapResponse struct {
	Generation          int64                `json:"generation"`
	LocalTZName         string               `json:"local_tz_name"`
	FirstUseDays        int                  `json:"first_use_days"`
	TotalKnowledgeCount int                  `json:"total_knowledge_count"`
	TotalRawCount       *int                 `json:"total_raw_count,omitempty"`
	DayBuckets          []api.DayBucket      `json:"day_buckets"`
	Projects            []api.ProjectSummary `json:"projects"`
	Common              *api.ProjectSummary  `json:"common"`
	RecentItems         []api.CatalogItem    `json:"recent_items"`
	PipelineRuns        []activityRow        `json:"pipeline_runs"`
	PipelineRunsMore    bool                 `json:"pipeline_runs_more"`
	RecallEvents        []RecallEvent        `json:"recall_events"`
	RecallEventsMore    bool                   `json:"recall_events_more"`
	RecallStartedAt     string                 `json:"recall_started_at"`
	ActiveExtraction    *api.ExtractionSummary `json:"active_extraction,omitempty"`
}

func buildOverviewFromBootstrap(projects []Project, resp overviewBootstrapResponse, wantActivity int) (overviewSnapshot, map[string]int, []overviewEvent, bool) {
	allowed := make(map[string]bool, len(projects))
	for _, p := range projects {
		allowed[p.Dataset] = true
	}
	allowDS := func(ds string) bool { return len(allowed) == 0 || allowed[ds] }
	recent, buckets := make([]Item, 0, len(resp.RecentItems)), make(map[string]int, len(resp.DayBuckets))
	for _, row := range resp.RecentItems {
		if catalogItemDocID(row) != "" && allowDS(row.DatasetID) {
			recent = append(recent, catalogItemToItem(row, resp.RecallStartedAt))
		}
	}
	allAllowed, rawSum := resp.Common == nil || resp.Common.DatasetID == "" || allowDS(resp.Common.DatasetID), 0
	for _, proj := range resp.Projects {
		if proj.DatasetID != "" && !allowDS(proj.DatasetID) {
			allAllowed = false
		} else {
			rawSum += proj.RawDocCount + proj.SessionCount
		}
	}
	if resp.Common != nil && allowDS(resp.Common.DatasetID) {
		rawSum += resp.Common.RawDocCount
	}
	if resp.TotalRawCount != nil && allAllowed {
		rawSum = *resp.TotalRawCount
	}
	for _, b := range resp.DayBuckets {
		if b.Day != "" && b.Count > 0 {
			buckets[b.Day] = b.Count
		}
	}
	events := aggregateActivity(resp.PipelineRuns, projects)
	more := len(events) > wantActivity || resp.PipelineRunsMore
	merged, mergedMore := mergeRecallActivity(events[:min(len(events), wantActivity)], resp.RecallEvents, projects, wantActivity)
	return overviewSnapshot{Knowledge: recent, Raw: rawSum}, buckets, merged, more || resp.RecallEventsMore || mergedMore
}

func rawRecordsToItems(dataset string, page api.RawRecordsPage) ([]Item, error) {
	out := make([]Item, 0, len(page.Items))
	for _, row := range page.Items {
		switch row.Kind {
		case "session":
			if row.SessionID == "" {
				continue
			}
			if row.DatasetID != "" && dataset != "" && !api.SameDataset(row.DatasetID, dataset) {
				return nil, fmt.Errorf("会话身份不匹配")
			}
			ds := firstNonEmptyTrimmed(dataset, row.DatasetID)
			item := rawSessionEntryToItem(ds, rawSessionFromAPI(row), true)
			item.Subagents = mapRawSubagents(ds, sessionReadableParentTitle(item), row.ChildrenPreview)
			item.SubagentTotalCount, item.SubagentsHasMore = max(row.ChildCount, len(item.Subagents)), row.ChildrenHasMore || row.ChildCount > len(row.ChildrenPreview)
			out = append(out, item)
		case "document":
			id, ds := firstNonEmptyTrimmed(row.DocID, row.DocumentID), firstNonEmptyTrimmed(row.DatasetID, dataset)
			if id == "" {
				continue
			}
			if dataset != "" && !api.SameDataset(ds, dataset) {
				return nil, fmt.Errorf("内容身份不匹配")
			}
			label := firstNonEmptyTrimmed(row.DocLabel, row.Title)
			doc := Document{ID: id, Dataset: ds, Label: &label, Name: row.DocName, Created: row.CreatedAt, Updated: row.UpdatedAt, FirstSourceDate: row.EffectiveDate}
			if !documentKnowledge(doc) && !derivedMaterial(doc) {
				out = append(out, Item{ID: doc.ID, Dataset: doc.Dataset, Kind: "文档", Title: documentTitle(doc), Date: documentDate(doc), Document: &doc})
			}
		}
	}
	sortRawRecordItems(out)
	return out, nil
}

func sortRawRecordItems(items []Item) {
	sort.SliceStable(items, func(i, j int) bool {
		a, okA := officialTime(items[i].Date)
		b, okB := officialTime(items[j].Date)
		if okA != okB {
			return okA
		}
		if okA && !a.Equal(b) {
			return a.After(b)
		}
		return false
	})
}
