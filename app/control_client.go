package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/app/reading"
	"github.com/zwhu/memlane/app/settings"
)

type (
	ControlResponseError = settings.ControlResponseError
	ControlCapabilities  = settings.ControlCapabilities
	DiscoveredWorkspace  = api.DiscoveredWorkspace
)

const (
	readingContract       = api.ReadingContract
	maxActiveListItems    = reading.MaxActiveListItems
	controlPageLimitBytes = 512 * 1024
)

var categoryLabelToLessonType = map[string]string{
	"项目状态": "state", "踩坑经验": "pitfall", "项目约定": "convention",
	"代码位置与关联": "location", "代码变更": "change", "约束条件": "constraint", "其他": "other",
}

func isControlInvalidCursor(err error) bool {
	return reading.InvalidCursor(err) || settings.IsControlErrorCode(err, http.StatusBadRequest, "invalid_cursor")
}
func isControlNotFound(err error) bool {
	return settings.IsControlErrorCode(err, http.StatusNotFound, "") || reading.Status(err, http.StatusNotFound)
}

func queryPath(base string, pairs ...string) string {
	q := url.Values{}
	for i := 0; i+1 < len(pairs); i += 2 {
		if pairs[i+1] != "" {
			q.Set(pairs[i], pairs[i+1])
		}
	}
	if enc := q.Encode(); enc != "" {
		return base + "?" + enc
	}
	return base
}

func intParam(n, capMax int) string {
	if n <= 0 {
		return ""
	}
	if capMax > 0 && n > capMax {
		n = capMax
	}
	return strconv.Itoa(n)
}

func (c ProjectControlClient) request(ctx context.Context, method, path string, input, output any) error {
	return settings.ProjectControlClient(c).RequestWithHeaders(ctx, method, path, nil, input, output, 2*1024*1024)
}

func doControlJSON[T any](c ProjectControlClient, ctx context.Context, method, path string, input any, maxBytes int64) (T, error) {
	var out T
	return out, settings.ProjectControlClient(c).RequestWithHeaders(ctx, method, path, nil, input, &out, maxBytes)
}

func (c ProjectControlClient) directory(ctx context.Context) (AccessDirectory, error) {
	return doControlJSON[AccessDirectory](c, ctx, http.MethodGet, "/api/projects", nil, 0)
}

func (c ProjectControlClient) create(ctx context.Context, revision int64, name, workspace, dataset string, agentAccess map[string]string) (AccessProject, error) {
	input := map[string]any{"expected_revision": revision, "name": name}
	if workspace != "" {
		input["workspace"] = workspace
	}
	if dataset != "" {
		input["dataset_id"] = dataset
	}
	if agentAccess != nil {
		input["agent_access"] = agentAccess
	}
	return doControlJSON[AccessProject](c, ctx, http.MethodPost, "/api/projects", input, 0)
}

func (c ProjectControlClient) discoveredWorkspaces(ctx context.Context) ([]DiscoveredWorkspace, error) {
	return doControlJSON[[]DiscoveredWorkspace](c, ctx, http.MethodGet, "/api/discovered-workspaces", nil, 0)
}

func (c ProjectControlClient) rename(ctx context.Context, revision int64, project, name string) (AccessProject, error) {
	return doControlJSON[AccessProject](c, ctx, http.MethodPut, "/api/projects/"+url.PathEscape(project)+"/name", map[string]any{"expected_revision": revision, "name": name}, 0)
}

func (c ProjectControlClient) pipelineRuns(ctx context.Context, datasetID string, limit, offset int) ([]activityRow, error) {
	path := queryPath("/api/activity/pipeline-runs", "dataset_id", strings.TrimSpace(datasetID), "limit", intParam(limit, 0), "offset", intParam(offset, 0))
	return doControlJSON[[]activityRow](c, ctx, http.MethodGet, path, nil, 8*1024*1024)
}

func (c ProjectControlClient) listKnowledgePage(ctx context.Context, project, sort, category, agent, event string, limit int, opts api.KnowledgePageOptions) (api.KnowledgePage, error) {
	return reading.FetchKnowledgePage(ctx, api.KnowledgePageOptions{
		ProjectID: project, Sort: sort, Category: category, RecallAgentID: agent, RecallEventID: event,
		Limit: limit, Cursor: opts.Cursor, Direction: opts.Direction, AnchorDocID: opts.AnchorDocID,
	}, func(ctx context.Context, o api.KnowledgePageOptions) (api.KnowledgePage, error) {
		client, err := newAppAPIClient(c)
		if err != nil {
			return api.KnowledgePage{}, err
		}
		return (reading.KnowledgeController{KnowledgeDeps: reading.KnowledgeDeps{Client: client}}).List(ctx, o)
	})
}

func (c ProjectControlClient) commonPage(ctx context.Context, _, category string, limit int, opts api.KnowledgePageOptions) (api.KnowledgePage, error) {
	client, err := newAppAPIClient(c)
	if err != nil {
		return api.KnowledgePage{}, err
	}
	return (reading.CommonController{Client: client}).List(ctx, api.KnowledgePageOptions{
		CommonCategory: category, Limit: limit, Cursor: opts.Cursor, Direction: opts.Direction,
		AnchorDocID: opts.AnchorDocID, RecallAgentID: opts.RecallAgentID, RecallEventID: opts.RecallEventID,
	})
}

func (c ProjectControlClient) readingBody(ctx context.Context, dataset, id string) (api.DocumentBody, error) {
	client, err := newAppAPIClient(c)
	if err != nil {
		return api.DocumentBody{}, err
	}
	return (reading.KnowledgeController{KnowledgeDeps: reading.KnowledgeDeps{Client: client}}).Body(ctx, dataset, id)
}

func (c ProjectControlClient) rawPage(ctx context.Context, project, kind, cursor string) (api.RawRecordsPage, error) {
	client, err := newAppAPIClient(c)
	if err != nil {
		return api.RawRecordsPage{}, err
	}
	return (reading.RawRecordsController{Client: client}).Page(ctx, "", api.RawRecordsOptions{ProjectID: project, Kind: kind, Cursor: cursor})
}

func (c ProjectControlClient) rawChildren(ctx context.Context, project, _, session, user, agent, cursor string) (api.RawRecordsPage, error) {
	client, err := newAppAPIClient(c)
	if err != nil {
		return api.RawRecordsPage{}, err
	}
	return (reading.RawRecordsController{Client: client}).Page(ctx, session, api.RawRecordsOptions{ProjectID: project, UserID: user, AgentID: agent, Cursor: cursor})
}

func (c ProjectControlClient) readingSourceSession(ctx context.Context, dataset, session, user string) (Session, error) {
	client, err := newAppAPIClient(c)
	if err != nil {
		return Session{}, err
	}
	row, err := (reading.KnowledgeController{KnowledgeDeps: reading.KnowledgeDeps{Client: client}}).SourceSession(ctx, dataset, session, user)
	return rawSessionFromAPI(row).Session, err
}

func commonControllerFor(control ProjectControlClient) (reading.CommonController, error) {
	client, err := newAppAPIClient(control)
	return reading.CommonController{Client: client}, err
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
	path := queryPath("/api/raw-records/session-history",
		"dataset_id", item.Dataset, "session_id", item.ID,
		"qa_offset", strconv.Itoa(qa), "trace_offset", strconv.Itoa(trace), "limit", "20",
		"user_id", item.Session.User, "agent_id", agent, "history_cursor", snap)
	page, err := doControlJSON[SessionHistoryPage](c, ctx, http.MethodGet, path, nil, 8*1024*1024)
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
	return c.request(ctx, http.MethodPost, path, map[string]string{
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
	path := queryPath("/api/raw-records/session-message",
		"dataset_id", item.Dataset, "session_id", item.ID, "user_id", item.Session.User,
		"agent_id", item.Session.Agent, "kind", kind, "archive_id", id)
	res, err := doControlJSON[struct {
		Content json.RawMessage `json:"content"`
	}](c, ctx, http.MethodGet, path, nil, 32*1024*1024)
	return res.Content, err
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

func mergeKnowledgeMeta(existing map[string]any, lowerKind, commonCat, category, lessonType, stateKey, sessionID string) map[string]any {
	meta := existing
	if meta == nil {
		meta = map[string]any{}
	}
	set := func(k string, v any) {
		if _, ok := meta[k]; !ok {
			meta[k] = v
		}
	}
	if commonCat != "" {
		set("memlane_kind", "common_knowledge")
		set("category", commonCat)
		set("node_set", []any{"memlane_common"})
		return meta
	}
	if lowerKind == "direct_memory" || lowerKind == "user_context" || lowerKind == "memory" || category == "直接保存" {
		set("node_set", []any{"user_context"})
		return meta
	}
	nodeSets := []any{"session_learnings"}
	if sessionID != "" {
		nodeSets = append(nodeSets, "session_learnings:"+sessionID)
		set("session_id", sessionID)
	}
	set("node_set", nodeSets)
	lt := strings.TrimSpace(lessonType)
	if lt == "" && category != "" {
		lt = categoryLabelToLessonType[strings.TrimSpace(category)]
	}
	if lt != "" {
		set("lesson_type", lt)
	}
	if stateKey != "" {
		set("state_key", stateKey)
	}
	return meta
}

func catalogItemDocID(row api.CatalogItem) string {
	if row.DocID != "" {
		return row.DocID
	}
	return row.DocumentID
}

func catalogItemToItem(row api.CatalogItem, recallStartedAt string) Item {
	docID := catalogItemDocID(row)
	kind, lowerKind := "知识", strings.ToLower(strings.TrimSpace(row.Kind))
	if lowerKind == "raw_doc" || lowerKind == "document" || lowerKind == "raw" || lowerKind == "raw_document" || row.Kind == "文档" {
		kind = "文档"
	}
	meta := map[string]any{}
	if kind == "知识" {
		meta = mergeKnowledgeMeta(meta, lowerKind, row.CommonCategory, row.Category, row.LessonType, row.StateKey, row.SessionID)
	}
	var labelPtr *string
	if row.DocLabel != "" {
		l := row.DocLabel
		labelPtr = &l
	}
	doc := Document{
		FirstSourceDate: row.EffectiveDate, ID: docID, Dataset: row.DatasetID,
		Name: row.DocName, Label: labelPtr, Metadata: meta,
		Created: row.CreatedAt, Updated: row.UpdatedAt, ContentHash: row.ContentHash,
	}
	date := row.EffectiveDate
	if date == "" {
		date = documentDate(doc)
	}
	title := strings.TrimSpace(row.Title)
	if title == "" {
		title = documentTitle(doc)
	}
	readingState := ""
	if title != "" {
		readingState = "ready"
	}
	var stats *KnowledgeRecallStats
	if kind == "知识" {
		stats = &KnowledgeRecallStats{Count: int64(row.RecallCount), StartedAt: recallStartedAt}
	}
	return Item{
		ID: docID, Dataset: row.DatasetID, Kind: kind, Title: title, Date: date,
		Source: row.SessionID, SourceAgent: strings.TrimSpace(row.AgentID), SourceAgentKind: strings.TrimSpace(row.AgentKind),
		CommonCategory: row.CommonCategory, Document: &doc, RecallStats: stats, ReadingState: readingState,
	}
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
	RecallEventsMore    bool                 `json:"recall_events_more"`
	RecallStartedAt     string               `json:"recall_started_at"`
}

func (c ProjectControlClient) overviewBootstrap(ctx context.Context, days, recentLimit, activityLimit, recallLimit int) (overviewBootstrapResponse, error) {
	path := queryPath("/api/overview/bootstrap",
		"days", intParam(days, 0), "recent_limit", intParam(recentLimit, 50),
		"activity_limit", intParam(activityLimit, 50), "recall_limit", intParam(recallLimit, 50))
	return doControlJSON[overviewBootstrapResponse](c, ctx, http.MethodGet, path, nil, controlPageLimitBytes)
}

func buildOverviewFromBootstrap(projects []Project, resp overviewBootstrapResponse, wantActivity int) (overviewSnapshot, map[string]int, []overviewEvent, bool) {
	allowed := make(map[string]bool, len(projects))
	for _, p := range projects {
		allowed[p.Dataset] = true
	}
	allowDS := func(ds string) bool { return len(allowed) == 0 || allowed[ds] }
	recent := make([]Item, 0, len(resp.RecentItems))
	for _, row := range resp.RecentItems {
		if catalogItemDocID(row) != "" && allowDS(row.DatasetID) {
			recent = append(recent, catalogItemToItem(row, resp.RecallStartedAt))
		}
	}
	allAllowed := true
	if len(allowed) > 0 {
		for _, proj := range resp.Projects {
			if proj.DatasetID != "" && !allowed[proj.DatasetID] {
				allAllowed = false
				break
			}
		}
		if allAllowed && resp.Common != nil && resp.Common.DatasetID != "" && !allowed[resp.Common.DatasetID] {
			allAllowed = false
		}
	}
	rawTotal := 0
	if resp.TotalRawCount != nil && allAllowed {
		rawTotal = *resp.TotalRawCount
	} else {
		for _, proj := range resp.Projects {
			if allowDS(proj.DatasetID) {
				rawTotal += proj.RawDocCount + proj.SessionCount
			}
		}
		if resp.Common != nil && allowDS(resp.Common.DatasetID) {
			rawTotal += resp.Common.RawDocCount
		}
	}
	buckets := make(map[string]int, len(resp.DayBuckets))
	for _, b := range resp.DayBuckets {
		if b.Day != "" && b.Count > 0 {
			buckets[b.Day] = b.Count
		}
	}
	events := aggregateActivity(resp.PipelineRuns, projects)
	more := len(events) > wantActivity || resp.PipelineRunsMore
	if len(events) > wantActivity {
		events = events[:wantActivity]
	}
	merged, mergedMore := mergeRecallActivity(events, resp.RecallEvents, projects, wantActivity)
	return overviewSnapshot{Knowledge: recent, Raw: rawTotal}, buckets, merged, more || resp.RecallEventsMore || mergedMore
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
				return nil, fmt.Errorf("官方会话身份不匹配")
			}
			ds := dataset
			if ds == "" {
				ds = row.DatasetID
			}
			item := rawSessionEntryToItem(ds, rawSessionFromAPI(row), true)
			item.SubagentTotalCount, item.SubagentsHasMore = row.ChildCount, row.ChildrenHasMore || row.ChildCount > len(row.ChildrenPreview)
			if len(row.ChildrenPreview) > 0 {
				parentTitle := sessionReadableParentTitle(item)
				kids := make([]Item, 0, len(row.ChildrenPreview))
				for _, childRow := range row.ChildrenPreview {
					if childRow.SessionID != "" {
						child := rawSessionEntryToItem(ds, rawSessionFromAPI(childRow), true)
						child.ParentTitle = parentTitle
						kids = append(kids, child)
					}
				}
				item.Subagents = kids
				item.SubagentTotalCount = max(item.SubagentTotalCount, len(kids))
			}
			out = append(out, item)
		case "document":
			id, label := row.DocID, row.DocLabel
			if id == "" {
				id = row.DocumentID
			}
			if id == "" {
				continue
			}
			if label == "" {
				label = row.Title
			}
			ds := row.DatasetID
			if ds == "" {
				ds = dataset
			}
			if dataset != "" && !api.SameDataset(ds, dataset) {
				return nil, fmt.Errorf("官方内容身份不匹配")
			}
			doc := Document{
				ID: id, Dataset: ds, Label: &label, Name: row.DocName,
				Created: row.CreatedAt, Updated: row.UpdatedAt, FirstSourceDate: row.EffectiveDate,
			}
			if !documentKnowledge(doc) && !derivedMaterial(doc) {
				out = append(out, Item{
					ID: doc.ID, Dataset: doc.Dataset, Kind: "文档",
					Title: documentTitle(doc), Date: documentDate(doc), Document: &doc,
				})
			}
		}
	}
	return out, nil
}
