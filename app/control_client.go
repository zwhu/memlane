package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/app/reading"
	"github.com/zwhu/memlane/app/settings"
)

type (
	ControlResponseError     = settings.ControlResponseError
	ControlCapabilities      = settings.ControlCapabilities
	v2OverviewDayBucket      = api.DayBucket
	v2OverviewProjectSummary = api.ProjectSummary
	v2OverviewCommonSummary  = api.ProjectSummary
)

const (
	readingContract                = settings.ReadingContract
	v2FeatureCatalogIndex          = "catalog_index_v2"
	v2FeatureLocalBodyFastpath     = "local_body_fastpath_v2"
	v2FeatureOverview              = "overview_v2"
	v2FeatureKnowledgeCursor       = "knowledge_cursor_v2"
	v2FeatureCommonKnowledgeCursor = "common_knowledge_cursor_v2"
	v2FeatureRawRecords            = "raw_records_v2"
	v2FeatureSearch                = "search_v2"
	v2FeatureMessageSummary        = "message_summary_v2"
	v2FeatureProvenanceBackfill    = "provenance_backfill_v2"
	maxActiveListItems             = reading.MaxActiveListItems
)

var (
	errCodeIndexUnsupported   = errors.New("静态代码图谱已退役")
	categoryLabelToLessonType = map[string]string{
		"项目状态": "state", "踩坑经验": "pitfall", "项目约定": "convention",
		"代码位置与关联": "location", "代码变更": "change", "约束条件": "constraint", "其他": "other",
	}
)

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

func (c ProjectControlClient) request(ctx context.Context, method, path string, input, output any) error {
	return c.requestWithHeaders(ctx, method, path, nil, input, output, 2*1024*1024)
}
func (c ProjectControlClient) requestWithLimit(ctx context.Context, method, path string, input, output any, maxBytes int64) error {
	return c.requestWithHeaders(ctx, method, path, nil, input, output, maxBytes)
}
func (c ProjectControlClient) requestWithHeaders(ctx context.Context, method, path string, headers map[string]string, input, output any, maxBytes int64) error {
	return settings.ProjectControlClient(c).RequestWithHeaders(ctx, method, path, headers, input, output, maxBytes)
}
func (c ProjectControlClient) requireReadingContract(ctx context.Context) error {
	return settings.ProjectControlClient(c).RequireReadingContract(ctx)
}
func (c ProjectControlClient) probeFeature(ctx context.Context, feature string) (bool, error) {
	return settings.ProjectControlClient(c).ProbeFeature(ctx, feature)
}

type LinkableDataset struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type DiscoveredWorkspace struct {
	Path       string `json:"path"`
	Name       string `json:"name"`
	AgentID    string `json:"agent_id,omitempty"`
	AgentKind  string `json:"agent_kind,omitempty"`
	LastSource string `json:"last_source,omitempty"`
	LastSeenAt string `json:"last_seen_at,omitempty"`
	SeenCount  int    `json:"seen_count"`
}

func (c ProjectControlClient) directory(ctx context.Context) (AccessDirectory, error) {
	var r AccessDirectory
	return r, c.request(ctx, "GET", "/v1/projects", nil, &r)
}
func (c ProjectControlClient) create(ctx context.Context, revision int64, name, workspace, dataset string, agentAccess map[string]string) (AccessProject, error) {
	var r AccessProject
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
	return r, c.request(ctx, "POST", "/v1/projects", input, &r)
}
func (c ProjectControlClient) linkableDatasets(ctx context.Context) ([]LinkableDataset, error) {
	var r []LinkableDataset
	return r, c.request(ctx, "GET", "/v1/linkable-datasets", nil, &r)
}
func (c ProjectControlClient) discoveredWorkspaces(ctx context.Context) ([]DiscoveredWorkspace, error) {
	var r []DiscoveredWorkspace
	return r, c.request(ctx, "GET", "/v1/discovered-workspaces", nil, &r)
}
func (c ProjectControlClient) alias(ctx context.Context, revision int64, project, workspace string) (AccessProject, error) {
	var r AccessProject
	return r, c.request(ctx, "POST", "/v1/projects/"+url.PathEscape(project)+"/aliases", map[string]any{"expected_revision": revision, "workspace": workspace}, &r)
}
func (c ProjectControlClient) rename(ctx context.Context, revision int64, project, name string) (AccessProject, error) {
	var r AccessProject
	return r, c.request(ctx, "PUT", "/v1/projects/"+url.PathEscape(project)+"/name", map[string]any{"expected_revision": revision, "name": name}, &r)
}

type documentLookupV2Response struct {
	Document
	Kind           string  `json:"kind"`
	Title          string  `json:"title"`
	PreviewText    string  `json:"preview_text"`
	Content        *string `json:"content"`
	EffectiveDate  string  `json:"effective_date"`
	Category       string  `json:"category"`
	CommonCategory string  `json:"common_category"`
	LessonType     string  `json:"lesson_type"`
	StateKey       string  `json:"state_key"`
	SessionID      string  `json:"session_id"`
	AgentID        string  `json:"agent_id,omitempty"`
	AgentKind      string  `json:"agent_kind,omitempty"`
	RecallCount    int64   `json:"recall_count"`
}

func (c ProjectControlClient) documentLookupV2(ctx context.Context, datasetID, docID string) (documentLookupV2Response, error) {
	var r documentLookupV2Response
	return r, c.request(ctx, "GET", "/v1/datasets/"+url.PathEscape(datasetID)+"/documents/"+url.PathEscape(docID), nil, &r)
}

type sessionLookupV2Response struct {
	Session
	Status string `json:"status"`
}

func (c ProjectControlClient) sessionLookupV2(ctx context.Context, datasetID, sessionID, userID string) (sessionLookupV2Response, error) {
	var r sessionLookupV2Response
	return r, c.request(ctx, "GET", queryPath("/v1/datasets/"+url.PathEscape(datasetID)+"/sessions/"+url.PathEscape(sessionID), "user_id", userID), nil, &r)
}

type codeActivityV2Response struct {
	ProjectID        string `json:"project_id"`
	CodeDatasetID    string `json:"code_dataset_id"`
	DatasetCreatedAt string `json:"dataset_created_at"`
	Active           bool   `json:"active"`
	Status           string `json:"status"`
	RunID            string `json:"run_id"`
	LatestCreatedAt  string `json:"latest_created_at"`
	LatestStartedAt  string `json:"latest_started_at"`
	LatestEndedAt    string `json:"latest_ended_at"`
}

type codeDatasetV2Response struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	ProjectID string `json:"project_id"`
}

func (c ProjectControlClient) projectCodeActivityV2(ctx context.Context, projectID string) (codeActivityV2Response, error) {
	var r codeActivityV2Response
	if err := c.request(ctx, "GET", "/v1/projects/"+url.PathEscape(projectID)+"/code-activity", nil, &r); err != nil {
		if settings.IsUnsupportedCapabilityError(err) {
			return codeActivityV2Response{}, errCodeIndexUnsupported
		}
		return codeActivityV2Response{}, err
	}
	return r, nil
}

func (c ProjectControlClient) ensureProjectCodeDatasetV2(ctx context.Context, projectID string) (codeDatasetV2Response, error) {
	var r codeDatasetV2Response
	if err := c.request(ctx, "POST", "/v1/projects/"+url.PathEscape(projectID)+"/code-dataset", nil, &r); err != nil {
		if settings.IsUnsupportedCapabilityError(err) {
			return codeDatasetV2Response{}, errCodeIndexUnsupported
		}
		return codeDatasetV2Response{}, err
	}
	return r, nil
}

func (c ProjectControlClient) pipelineRunsV2(ctx context.Context, datasetID string, limit, offset int) ([]activityRow, error) {
	var rows []activityRow
	path := queryPath("/v1/activity/pipeline-runs", "dataset_id", strings.TrimSpace(datasetID), "limit", intParam(limit, 0), "offset", intParam(offset, 0))
	return rows, c.requestWithLimit(ctx, "GET", path, nil, &rows, 8*1024*1024)
}

type v2DocumentBodyResponse struct {
	ID          string  `json:"id"`
	DatasetID   string  `json:"dataset_id"`
	Body        *string `json:"body"`
	MIMEType    string  `json:"mime_type"`
	ContentHash string  `json:"content_hash"`
	Truncated   bool    `json:"truncated"`
	BytesTotal  int64   `json:"bytes_total"`
	Source      string  `json:"source"`
}

func (c ProjectControlClient) documentBodyV2(ctx context.Context, datasetID, docID string) (v2DocumentBodyResponse, error) {
	var out v2DocumentBodyResponse
	path := "/v1/datasets/" + url.PathEscape(datasetID) + "/documents/" + url.PathEscape(docID) + "/body"
	return out, c.requestWithLimit(ctx, "GET", path, nil, &out, 24*1024*1024)
}

type v2KnowledgeItem struct {
	DocID            string `json:"doc_id"`
	DatasetID        string `json:"dataset_id"`
	ProjectID        string `json:"project_id"`
	Title            string `json:"title"`
	DocName          string `json:"doc_name"`
	DocLabel         string `json:"doc_label"`
	EffectiveDate    string `json:"effective_date"`
	CreatedAt        string `json:"created_at"`
	UpdatedAt        string `json:"updated_at"`
	ContentHash      string `json:"content_hash"`
	Kind             string `json:"kind"`
	Category         string `json:"category"`
	CommonCategory   string `json:"common_category"`
	LessonType       string `json:"lesson_type"`
	StateKey         string `json:"state_key"`
	SessionID        string `json:"session_id"`
	AgentID          string `json:"agent_id,omitempty"`
	AgentKind        string `json:"agent_kind,omitempty"`
	RecallCount      int64  `json:"recall_count"`
	PreviewText      string `json:"preview_text"`
	PreviewTruncated bool   `json:"preview_truncated"`
	MatchField       string `json:"match_field,omitempty"`
}

func (row v2KnowledgeItem) toItem(recallStartedAt string) Item {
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
		FirstSourceDate: row.EffectiveDate, ID: row.DocID, Dataset: row.DatasetID,
		Name: row.DocName, Label: labelPtr, Metadata: meta,
		Created: row.CreatedAt, Updated: row.UpdatedAt, ContentHash: row.ContentHash,
	}
	date := row.EffectiveDate
	if date == "" {
		date = documentDate(doc)
	}
	title := strings.TrimSpace(row.Title)
	if title == "" {
		if preview := strings.TrimSpace(row.PreviewText); preview != "" {
			title = firstReadingSentenceLimit(preview, 240)
		}
	}
	if title == "" {
		title = documentTitle(doc)
	}
	readingState := ""
	if row.PreviewText != "" || title != "" {
		readingState = "ready"
	}
	var stats *KnowledgeRecallStats
	if kind == "知识" {
		stats = &KnowledgeRecallStats{Count: row.RecallCount, StartedAt: recallStartedAt}
	}
	return Item{
		ID: row.DocID, Dataset: row.DatasetID, Kind: kind, Title: title, Date: date,
		Preview: row.PreviewText, PreviewTruncated: row.PreviewTruncated,
		Source: row.SessionID, SourceAgent: strings.TrimSpace(row.AgentID), SourceAgentKind: strings.TrimSpace(row.AgentKind),
		CommonCategory: row.CommonCategory, Document: &doc, RecallStats: stats, ReadingState: readingState,
	}
}

type v2KnowledgePageOpts struct {
	Cursor, Direction, AnchorDocID, RecallAgentID, RecallEventID string
}

type v2ProjectKnowledgeResponse struct {
	LatestChange   api.KnowledgeChange `json:"latest_change"`
	ProjectID      string              `json:"project_id"`
	DatasetID      string              `json:"dataset_id"`
	Generation     int64               `json:"generation"`
	CatalogVersion string              `json:"catalog_version"`
	Sort           string              `json:"sort"`
	TotalFiltered  int                 `json:"total_filtered"`
	CategoryCounts map[string]int      `json:"category_counts"`
	Items          []v2KnowledgeItem   `json:"items"`
	NextCursor     string              `json:"next_cursor"`
	HasMore        bool                `json:"has_more"`
	PrevCursor     string              `json:"prev_cursor"`
	HasPrev        bool                `json:"has_prev"`
}

func (c ProjectControlClient) projectKnowledgeV2(ctx context.Context, projectID, sortBy, category, recallAgentID, recallEventID string, limit int, cursor string) (v2ProjectKnowledgeResponse, error) {
	return c.projectKnowledgePageV2(ctx, projectID, sortBy, category, recallAgentID, recallEventID, limit, v2KnowledgePageOpts{Cursor: cursor})
}

func (c ProjectControlClient) projectKnowledgePageV2(ctx context.Context, projectID, sortBy, category, recallAgentID, recallEventID string, limit int, opts v2KnowledgePageOpts) (v2ProjectKnowledgeResponse, error) {
	var out v2ProjectKnowledgeResponse
	dir := ""
	if opts.Direction == "prev" || opts.Direction == "next" {
		dir = opts.Direction
	}
	ra, re := "", ""
	if recallAgentID != "" && recallEventID != "" {
		ra, re = recallAgentID, recallEventID
	}
	path := queryPath("/v1/projects/"+url.PathEscape(projectID)+"/knowledge",
		"sort", sortBy, "category", category, "recall_agent_id", ra, "recall_event_id", re,
		"limit", intParam(limit, 50), "cursor", opts.Cursor, "direction", dir, "anchor_doc_id", opts.AnchorDocID)
	return out, c.requestWithHeaders(ctx, "GET", path, nil, nil, &out, 512*1024)
}

type v2CommonKnowledgeResponse struct {
	DatasetID      string            `json:"dataset_id"`
	Generation     int64             `json:"generation"`
	CatalogVersion string            `json:"catalog_version"`
	CommonCategory string            `json:"common_category"`
	TotalFiltered  int               `json:"total_filtered"`
	CategoryCounts map[string]int    `json:"category_counts"`
	Items          []v2KnowledgeItem `json:"items"`
	NextCursor     string            `json:"next_cursor"`
	HasMore        bool              `json:"has_more"`
	PrevCursor     string            `json:"prev_cursor"`
	HasPrev        bool              `json:"has_prev"`
}

func (c ProjectControlClient) commonKnowledgeV2(ctx context.Context, datasetID, commonCategory string, limit int, cursor string) (v2CommonKnowledgeResponse, error) {
	return c.commonKnowledgePageV2(ctx, datasetID, commonCategory, limit, v2KnowledgePageOpts{Cursor: cursor})
}

func (c ProjectControlClient) commonKnowledgePageV2(ctx context.Context, datasetID, commonCategory string, limit int, opts v2KnowledgePageOpts) (v2CommonKnowledgeResponse, error) {
	var out v2CommonKnowledgeResponse
	if commonCategory == "" {
		commonCategory = "all"
	}
	dir := ""
	if opts.Direction == "prev" || opts.Direction == "next" {
		dir = opts.Direction
	}
	ra, re := "", ""
	if opts.RecallEventID != "" {
		ra, re = opts.RecallAgentID, opts.RecallEventID
	}
	path := queryPath("/v1/common/knowledge",
		"dataset_id", datasetID, "common_category", commonCategory, "limit", intParam(limit, 50),
		"cursor", opts.Cursor, "direction", dir, "anchor_doc_id", opts.AnchorDocID,
		"recall_agent_id", ra, "recall_event_id", re)
	return out, c.requestWithLimit(ctx, "GET", path, nil, &out, 512*1024)
}

type v2OverviewBootstrapResponse struct {
	Generation          int64                      `json:"generation"`
	LocalTZName         string                     `json:"local_tz_name"`
	FirstUseDays        int                        `json:"first_use_days"`
	TotalKnowledgeCount int                        `json:"total_knowledge_count"`
	TotalRawCount       *int                       `json:"total_raw_count,omitempty"`
	DayBuckets          []v2OverviewDayBucket      `json:"day_buckets"`
	Projects            []v2OverviewProjectSummary `json:"projects"`
	Common              *v2OverviewCommonSummary   `json:"common"`
	RecentItems         []v2KnowledgeItem          `json:"recent_items"`
	PipelineRuns        []activityRow              `json:"pipeline_runs"`
	PipelineRunsMore    bool                       `json:"pipeline_runs_more"`
	RecallEvents        []RecallEvent              `json:"recall_events"`
	RecallEventsMore    bool                       `json:"recall_events_more"`
	RecallStartedAt     string                     `json:"recall_started_at"`
}

func (c ProjectControlClient) overviewBootstrap(ctx context.Context, days, recentLimit, activityLimit, recallLimit int) (v2OverviewBootstrapResponse, error) {
	var out v2OverviewBootstrapResponse
	path := queryPath("/v1/overview/bootstrap",
		"days", intParam(days, 0), "recent_limit", intParam(recentLimit, 50),
		"activity_limit", intParam(activityLimit, 50), "recall_limit", intParam(recallLimit, 50))
	return out, c.requestWithHeaders(ctx, "GET", path, nil, nil, &out, 512*1024)
}

type v2OverviewDayResponse struct {
	Day        string            `json:"day"`
	Generation int64             `json:"generation"`
	TotalCount int               `json:"total_count"`
	Items      []v2KnowledgeItem `json:"items"`
	NextCursor string            `json:"next_cursor"`
	HasMore    bool              `json:"has_more"`
}

func (c ProjectControlClient) overviewDayV2(ctx context.Context, day string, limit int, cursor string) (v2OverviewDayResponse, error) {
	var out v2OverviewDayResponse
	return out, c.requestWithHeaders(ctx, "GET", queryPath("/v1/overview/day", "day", day, "limit", intParam(limit, 0), "cursor", cursor), nil, nil, &out, 512*1024)
}

func buildOverviewFromV2Bootstrap(projects []Project, resp v2OverviewBootstrapResponse, wantActivity int) (overviewSnapshot, map[string]int, []overviewEvent, bool) {
	allowed := make(map[string]bool, len(projects))
	for _, p := range projects {
		allowed[p.Dataset] = true
	}
	recent := make([]Item, 0, len(resp.RecentItems))
	for _, row := range resp.RecentItems {
		if row.DocID != "" && (len(allowed) == 0 || allowed[row.DatasetID]) {
			recent = append(recent, row.toItem(resp.RecallStartedAt))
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
			if len(allowed) == 0 || allowed[proj.DatasetID] {
				rawTotal += proj.RawDocCount + proj.SessionCount
			}
		}
		if resp.Common != nil && (len(allowed) == 0 || allowed[resp.Common.DatasetID]) {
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

type v2SearchSessionItem struct {
	HostNamed      bool   `json:"host_named,omitempty"`
	SessionID      string `json:"session_id"`
	DatasetID      string `json:"dataset_id"`
	ProjectID      string `json:"project_id"`
	UserID         string `json:"user_id"`
	AgentID        string `json:"agent_id"`
	AgentKind      string `json:"agent_kind,omitempty"`
	Label          string `json:"label"`
	MsgCount       int    `json:"msg_count"`
	ToolCalls      int    `json:"tool_calls"`
	LastActivityAt string `json:"last_activity_at"`
	StartedAt      string `json:"started_at"`
}

func (row v2SearchSessionItem) toItem() Item {
	sess := Session{
		ID: row.SessionID, Dataset: row.DatasetID, User: row.UserID, Agent: row.AgentID,
		AgentKind: row.AgentKind, Updated: row.LastActivityAt, Started: row.StartedAt,
	}
	title := row.SessionID
	if strings.TrimSpace(row.Label) != "" {
		title = sessionLabelTitle(row.Label, row.HostNamed)
	}
	return Item{
		ID: row.SessionID, Dataset: row.DatasetID, Kind: "会话", Title: title,
		SessionSummary: sessionCoverage(SessionDetail{Count: row.MsgCount, ToolCount: row.ToolCalls}),
		Date: row.LastActivityAt, Session: &sess, ReadingState: "ready",
	}
}

type v2SearchRecentResponse struct {
	Generation     int64                 `json:"generation"`
	KnowledgeItems []v2KnowledgeItem     `json:"knowledge_items"`
	SessionItems   []v2SearchSessionItem `json:"session_items"`
	RecentItems    json.RawMessage       `json:"recent_items,omitempty"`
}

func (c ProjectControlClient) searchRecentV2(ctx context.Context, limit int, projectID, datasetID string) (v2SearchRecentResponse, error) {
	var out v2SearchRecentResponse
	path := queryPath("/v1/search/recent", "limit", intParam(limit, 0), "project_id", projectID, "dataset_id", datasetID)
	return out, c.requestWithHeaders(ctx, "GET", path, nil, nil, &out, 512*1024)
}

type v2SearchMetadataResponse struct {
	Query      string            `json:"query"`
	Generation int64             `json:"generation"`
	Items      []v2KnowledgeItem `json:"items"`
	HasMore    bool              `json:"has_more"`
}

func (c ProjectControlClient) searchMetadataV2(ctx context.Context, query, filter string, limit int, projectID, datasetID string) (v2SearchMetadataResponse, error) {
	var out v2SearchMetadataResponse
	if filter == "" {
		filter = "all"
	}
	path := queryPath("/v1/search/metadata", "q", query, "filter", filter, "limit", intParam(limit, 0), "project_id", projectID, "dataset_id", datasetID)
	return out, c.requestWithHeaders(ctx, "GET", path, nil, nil, &out, 512*1024)
}

type v2RawSessionEntry struct {
	Session
	Label           string            `json:"label"`
	MsgCount        int               `json:"msg_count"`
	ToolCalls       int               `json:"tool_calls"`
	ChildCount      int               `json:"child_count"`
	ChildrenPreview []rawSessionEntry `json:"children_preview"`
	ChildrenHasMore bool              `json:"children_has_more"`
}

type v2RawRecordItem struct {
	ItemKind string             `json:"item_kind"`
	SortTSNS int64              `json:"sort_ts_ns"`
	Session  *v2RawSessionEntry `json:"session,omitempty"`
	Document *Document          `json:"document,omitempty"`
}

type v2RawRecordsResponse struct {
	ProjectID  string            `json:"project_id"`
	DatasetID  string            `json:"dataset_id"`
	Kind       string            `json:"kind"`
	CacheReady bool              `json:"cache_ready"`
	Items      []v2RawRecordItem `json:"items"`
	NextCursor string            `json:"next_cursor"`
	HasMore    bool              `json:"has_more"`
}

func (c ProjectControlClient) rawRecordsV2(ctx context.Context, projectID, kind string, limit int, cursor string) (v2RawRecordsResponse, error) {
	var out v2RawRecordsResponse
	path := queryPath("/v1/projects/"+url.PathEscape(projectID)+"/raw-records", "kind", rawRecordsAPIKind(kind), "limit", intParam(limit, 0), "cursor", cursor)
	return out, c.requestWithLimit(ctx, "GET", path, nil, &out, 512*1024)
}

type v2SessionChildrenResponse struct {
	ProjectID       string            `json:"project_id"`
	DatasetID       string            `json:"dataset_id"`
	ParentSessionID string            `json:"parent_session_id"`
	TotalCount      int               `json:"total_count"`
	Items           []rawSessionEntry `json:"items"`
	NextCursor      string            `json:"next_cursor"`
	HasMore         bool              `json:"has_more"`
}

func (c ProjectControlClient) sessionChildrenV2(ctx context.Context, projectID, sessionID, userID string, limit int, cursor string) (v2SessionChildrenResponse, error) {
	var out v2SessionChildrenResponse
	path := queryPath("/v1/projects/"+url.PathEscape(projectID)+"/raw-records/sessions/"+url.PathEscape(sessionID)+"/children",
		"user_id", userID, "limit", intParam(limit, 0), "cursor", cursor)
	return out, c.requestWithLimit(ctx, "GET", path, nil, &out, 512*1024)
}

func v2RawRecordsToItems(dataset string, resp v2RawRecordsResponse) ([]Item, error) {
	if resp.DatasetID != "" && dataset != "" && !api.SameDataset(resp.DatasetID, dataset) {
		return nil, fmt.Errorf("官方数据组不匹配")
	}
	ds := dataset
	if ds == "" {
		ds = resp.DatasetID
	}
	out := make([]Item, 0, len(resp.Items))
	for _, entry := range resp.Items {
		switch entry.ItemKind {
		case "session":
			if entry.Session == nil || entry.Session.ID == "" {
				continue
			}
			if entry.Session.Dataset != "" && ds != "" && !api.SameDataset(entry.Session.Dataset, ds) {
				return nil, fmt.Errorf("官方会话身份不匹配")
			}
			item := rawSessionEntryToItem(ds, rawSessionEntry{
				Session: entry.Session.Session, Label: entry.Session.Label,
				MsgCount: entry.Session.MsgCount, ToolCalls: entry.Session.ToolCalls,
			}, resp.CacheReady)
			item.SubagentTotalCount, item.SubagentsHasMore = entry.Session.ChildCount, entry.Session.ChildrenHasMore
			if len(entry.Session.ChildrenPreview) > 0 {
				parentTitle := sessionReadableParentTitle(item)
				kids := make([]Item, 0, len(entry.Session.ChildrenPreview))
				for _, childEntry := range entry.Session.ChildrenPreview {
					if childEntry.ID == "" {
						continue
					}
					child := rawSessionEntryToItem(ds, childEntry, resp.CacheReady)
					child.ParentTitle = parentTitle
					kids = append(kids, child)
				}
				item.Subagents = kids
				item.SubagentTotalCount = max(item.SubagentTotalCount, len(kids))
			}
			out = append(out, item)
		case "document":
			if entry.Document == nil || entry.Document.ID == "" {
				continue
			}
			docCopy := *entry.Document
			if docCopy.Dataset == "" {
				docCopy.Dataset = ds
			}
			if ds != "" && !api.SameDataset(docCopy.Dataset, ds) {
				return nil, fmt.Errorf("官方内容身份不匹配")
			}
			if documentKnowledge(docCopy) || derivedMaterial(docCopy) {
				continue
			}
			out = append(out, Item{
				ID: docCopy.ID, Dataset: docCopy.Dataset, Kind: "文档",
				Title: documentTitle(docCopy), Date: documentDate(docCopy), Document: &docCopy,
			})
		}
	}
	return out, nil
}
