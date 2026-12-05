package mcp

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/gateway/recall"
)

const (
	maxArchiveMessagesPerCall = 10
	maxArchivePayloadBytes    = 32 * 1024
	maxQuestionRunes          = 4000
	maxAnswerRunes            = 6000
	maxTraceParamsRunes       = 2000
	maxTraceResultRunes       = 2000
	maxTraceErrorRunes        = 3000
	maxDocumentSourceEntries  = 5
)

type ReadArchiveRequest struct {
	ProjectID       string `json:"project_id"`
	ProjectPath     string `json:"project_path"`
	ArchiveID       string `json:"archive_id"`
	EntryID         string `json:"entry_id"`
	DocumentID      string `json:"document_id"`
	SessionID       string `json:"session_id"`
	ContextTurns    *int   `json:"context_turns"`
	Limit           *int   `json:"limit"`
	BeforeArchiveID string `json:"before_archive_id"`
	AfterArchiveID  string `json:"after_archive_id"`
	IncludeTraces   string `json:"include_traces"`
	Contains        string `json:"contains"`
}

type ArchiveMessage struct {
	ArchiveID         string `json:"archive_id"`
	EntryID           string `json:"entry_id,omitempty"`
	SessionID         string `json:"session_id"`
	AgentID           string `json:"agent_id"`
	AgentKind         string `json:"agent_kind,omitempty"`
	Kind              string `json:"kind"`
	EventAt           string `json:"event_at"`
	IsAnchor          bool   `json:"is_anchor,omitempty"`
	Question          string `json:"question,omitempty"`
	Answer            string `json:"answer,omitempty"`
	QuestionTruncated bool   `json:"question_truncated,omitempty"`
	AnswerTruncated   bool   `json:"answer_truncated,omitempty"`
	ToolName          string `json:"tool_name,omitempty"`
	ToolNameTruncated bool   `json:"tool_name_truncated,omitempty"`
	StatusTruncated   bool   `json:"status_truncated,omitempty"`
	Status            string `json:"status,omitempty"`
	Params            string `json:"params,omitempty"`
	Result            string `json:"result,omitempty"`
	ErrorMessage      string `json:"error_message,omitempty"`
	ParamsTruncated   bool   `json:"params_truncated,omitempty"`
	ResultTruncated   bool   `json:"result_truncated,omitempty"`
	ErrorTruncated    bool   `json:"error_truncated,omitempty"`
}

type ReadArchiveResponse struct {
	ProjectID           string           `json:"project_id"`
	DatasetID           string           `json:"dataset_id"`
	AnchorType          string           `json:"anchor_type"`
	Messages            []ArchiveMessage `json:"messages"`
	Truncated           bool             `json:"truncated"`
	BudgetTruncated     bool             `json:"budget_truncated"`
	HasPrev             bool             `json:"has_prev"`
	HasNext             bool             `json:"has_next"`
	PrevBeforeArchiveID string           `json:"prev_before_archive_id,omitempty"`
	NextAfterArchiveID  string           `json:"next_after_archive_id,omitempty"`
}

type ArchiveReader interface {
	ReadArchive(ctx context.Context, agent domain.Agent, req ReadArchiveRequest) (ReadArchiveResponse, error)
}

type DefaultArchiveService struct {
	store  *domain.Store
	engine engine.MemoryEngine
}

func NewDefaultArchiveService(store *domain.Store, eng engine.MemoryEngine) *DefaultArchiveService {
	return &DefaultArchiveService{store: store, engine: eng}
}

func readArchiveToolDef() toolDefinition {
	text := map[string]string{"type": "string"}
	return toolDefinition{
		Name:        "read_archive",
		Description: "Read exact archived QA turns or tool traces (slow query) by archive_id, entry_id, document_id, or session_id within authorized projects. Enforces ACL, tombstone filtering, max 10 messages, and 32 KiB payload budget.",
		InputSchema: schema(map[string]any{
			"project_id":        text,
			"project_path":      text,
			"archive_id":        map[string]any{"type": "string", "description": "Exact archived message row ID from a previous read_archive."},
			"entry_id":          map[string]any{"type": "string", "description": "Source entry ID from recall metadata.source_entry_ids or rawqa:<id>."},
			"document_id":       map[string]any{"type": "string", "description": "Distilled memory document_id from recall; resolves its cited source entries."},
			"session_id":        map[string]any{"type": "string", "description": "Session ID to inspect chronologically."},
			"context_turns":     map[string]any{"type": "integer", "minimum": 0, "maximum": 5, "default": 2},
			"limit":             map[string]any{"type": "integer", "minimum": 1, "maximum": 10, "default": 6},
			"before_archive_id": map[string]any{"type": "string", "description": "Cursor to read older messages strictly before this archive_id."},
			"after_archive_id":  map[string]any{"type": "string", "description": "Cursor to read newer messages strictly after this archive_id."},
			"include_traces":    map[string]any{"type": "string", "enum": []string{"none", "errors", "summary", "full"}, "default": "none"},
			"contains":          map[string]any{"type": "string", "maxLength": 200, "description": "Optional case-insensitive substring filter within the authorized session."},
		}),
	}
}

func (svc *DefaultArchiveService) authorizedProjects(ctx context.Context, agent domain.Agent, projectID, projectPath string) ([]domain.Project, error) {
	projectID = strings.TrimSpace(projectID)
	projectPath = strings.TrimSpace(projectPath)
	store := svc.store
	var projects []domain.Project
	var err error
	if projectID != "" || projectPath != "" {
		project, selectErr := selectProject(ctx, store, projectSelector{ProjectID: projectID, ProjectPath: projectPath})
		if selectErr != nil {
			return nil, selectErr
		}
		projects = []domain.Project{project}
	} else {
		projects, err = store.ListProjects(ctx)
		if err != nil {
			return nil, err
		}
	}
	allowed := make([]domain.Project, 0, len(projects))
	for _, p := range projects {
		acl, _, err := store.GatewayAccess(ctx, p.ID, p.DatasetID, agent.ID)
		if err == nil && !recall.IsProtectedProject(p) && (acl.Access == domain.AccessRead || acl.Access == domain.AccessMaintain) {
			allowed = append(allowed, p)
		} else if err != nil && !errors.Is(err, domain.ErrForbidden) {
			return nil, err
		}
	}
	if len(allowed) == 0 {
		return nil, domain.ErrForbidden
	}
	return allowed, nil
}

type archiveRow struct {
	rowID       int64
	datasetID   string
	entryID     string
	sessionID   string
	agentID     string
	userID      string
	kind        string
	eventAt     string
	payloadJSON string
	payload     map[string]any
}

func (r *archiveRow) content() map[string]any {
	if r.payload == nil {
		r.payload = unpackArchivePayloadContent(r.payloadJSON)
	}
	return r.payload
}

func archiveCount(value *int, fallback, low, high int) int {
	if value == nil {
		return fallback
	}
	return min(max(*value, low), high)
}

func (svc *DefaultArchiveService) ReadArchive(ctx context.Context, agent domain.Agent, req ReadArchiveRequest) (ReadArchiveResponse, error) {
	archiveIDStr := strings.TrimSpace(req.ArchiveID)
	entryID := strings.TrimSpace(req.EntryID)
	docID := strings.TrimSpace(req.DocumentID)
	sessionID := strings.TrimSpace(req.SessionID)
	beforeStr := strings.TrimSpace(req.BeforeArchiveID)
	afterStr := strings.TrimSpace(req.AfterArchiveID)
	includeTraces := strings.ToLower(strings.TrimSpace(req.IncludeTraces))
	if includeTraces == "" {
		includeTraces = "none"
	}
	switch includeTraces {
	case "none", "errors", "summary", "full":
	default:
		return ReadArchiveResponse{}, domain.ErrInvalidArgument
	}
	if beforeStr != "" && afterStr != "" || utf8.RuneCountInString(req.Contains) > 200 ||
		archiveIDStr == "" && entryID == "" && docID == "" && sessionID == "" {
		return ReadArchiveResponse{}, domain.ErrInvalidArgument
	}

	projects, err := svc.authorizedProjects(ctx, agent, req.ProjectID, req.ProjectPath)
	if err != nil {
		return ReadArchiveResponse{}, err
	}
	byDataset := make(map[string]domain.Project, len(projects))
	for _, p := range projects {
		byDataset[domain.CatalogIdentityKey(p.DatasetID)] = p
	}

	agentKinds := svc.loadAgentKinds(ctx)
	var sourceProject domain.Project
	var sourceEntryIDs []string
	var sourceSessionID string
	if archiveIDStr == "" && entryID == "" && docID != "" {
		// Resolve engine provenance before acquiring the archive connection.
		sourceProject, sourceEntryIDs, sourceSessionID, err = svc.resolveDocumentSourceEntries(ctx, agent, docID, projects)
		if err != nil || len(sourceEntryIDs) == 0 {
			return ReadArchiveResponse{}, domain.ErrNotFound
		}
	}

	transaction, err := svc.store.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return ReadArchiveResponse{}, err
	}
	defer transaction.Rollback()
	tx := archiveReadTx{
		Tx: transaction, source: domain.GatewayArchiveSource(), traces: includeTraces,
		contains: strings.ToLower(req.Contains), agentKinds: agentKinds,
	}

	switch {
	case archiveIDStr != "" || entryID != "":
		anchor, project, anchorType, err := tx.lookupAnchor(ctx, archiveIDStr, entryID, byDataset)
		if err != nil {
			return ReadArchiveResponse{}, err
		}
		return tx.expandAroundAnchor(ctx, project, anchor, anchorType, archiveCount(req.ContextTurns, 2, 0, 5))

	case docID != "":
		project := sourceProject
		anchorIDs := make(map[int64]bool)
		var allRows []archiveRow
		singleMap := map[string]domain.Project{domain.CatalogIdentityKey(project.DatasetID): project}
		for _, eid := range sourceEntryIDs[:min(len(sourceEntryIDs), maxDocumentSourceEntries)] {
			row, _, lookupErr := lookupArchiveByEntryID(ctx, tx, eid, sourceSessionID, singleMap)
			if errors.Is(lookupErr, domain.ErrNotFound) {
				continue
			}
			if lookupErr != nil {
				return ReadArchiveResponse{}, lookupErr
			}
			if !anchorIDs[row.rowID] {
				anchorIDs[row.rowID] = true
				allRows = append(allRows, row)
			}
		}
		if len(allRows) == 0 {
			return ReadArchiveResponse{}, domain.ErrNotFound
		}
		if turns := archiveCount(req.ContextTurns, 1, 0, 3); len(allRows) == 1 && turns > 0 {
			return tx.expandAroundAnchor(ctx, project, allRows[0], "document_id", turns)
		}
		sort.Slice(allRows, func(i, j int) bool {
			if allRows[i].eventAt != allRows[j].eventAt {
				return allRows[i].eventAt < allRows[j].eventAt
			}
			return allRows[i].rowID < allRows[j].rowID
		})
		return tx.response(ctx, project, "document_id", allRows, 0, len(allRows), false, false, false)

	default:
		reverse := beforeStr != ""
		cursor := afterStr
		if reverse {
			cursor = beforeStr
		}
		cursorID, err := parseArchiveCursor(cursor)
		if err != nil {
			return ReadArchiveResponse{}, err
		}
		return tx.readSessionPage(ctx, projects, sessionID, cursorID, reverse, archiveCount(req.Limit, 6, 1, maxArchiveMessagesPerCall))
	}
}

func (svc *DefaultArchiveService) resolveDocumentSourceEntries(ctx context.Context, agent domain.Agent, docID string, projects []domain.Project) (domain.Project, []string, string, error) {
	if svc.engine == nil {
		return domain.Project{}, nil, "", domain.ErrNotFound
	}
	userID := recall.AgentUserID(agent)
	for _, p := range projects {
		if recall.IsProtectedProject(p) || strings.TrimSpace(p.DatasetID) == "" {
			continue
		}
		item, err := svc.engine.GetItem(ctx, engine.Scope{DatasetID: p.DatasetID, UserID: userID}, docID)
		if err != nil {
			continue
		}
		ids, err := engine.ResolveSourceEntryIDs(item.Metadata, nil)
		sessionID, _ := item.Metadata["session_id"].(string)
		return p, ids, sessionID, err
	}
	return domain.Project{}, nil, "", domain.ErrNotFound
}

type archiveReadTx struct {
	*sql.Tx
	source, traces, contains string
	agentKinds               map[string]string
}

const archiveSelect = `SELECT message_row_id, dataset_id, COALESCE(entry_id,''), session_id, agent_id, user_id, kind, event_at, payload_json`

func scanArchiveRow(row interface{ Scan(...any) error }) (archiveRow, error) {
	var r archiveRow
	err := row.Scan(&r.rowID, &r.datasetID, &r.entryID, &r.sessionID, &r.agentID, &r.userID, &r.kind, &r.eventAt, &r.payloadJSON)
	return r, err
}

func (tx archiveReadTx) lookupAnchor(ctx context.Context, archiveID, entryID string, byDataset map[string]domain.Project) (archiveRow, domain.Project, string, error) {
	if archiveID != "" {
		rowID, err := parseArchiveCursor(archiveID)
		if err != nil {
			return archiveRow{}, domain.Project{}, "", err
		}
		row, project, err := lookupArchiveEntry(ctx, tx, byDataset, "message_row_id=?", rowID)
		return row, project, "archive_id", err
	}
	cleanEntryID := strings.TrimPrefix(entryID, "rawqa:")
	if strings.TrimSpace(cleanEntryID) == "" {
		return archiveRow{}, domain.Project{}, "", domain.ErrInvalidArgument
	}
	row, project, err := lookupArchiveByEntryID(ctx, tx, entryID, "", byDataset)
	if cleanEntryID != entryID && errors.Is(err, domain.ErrNotFound) {
		row, project, err = lookupArchiveByEntryID(ctx, tx, cleanEntryID, "", byDataset)
	}
	return row, project, "entry_id", err
}

func lookupArchiveByEntryID(ctx context.Context, tx archiveReadTx, entryID, sessionID string, byDataset map[string]domain.Project) (archiveRow, domain.Project, error) {
	row, project, err := lookupArchiveEntry(ctx, tx, byDataset, "entry_id=? AND entry_id<>''", entryID)
	if !errors.Is(err, domain.ErrNotFound) {
		return row, project, err
	}
	predicate := "kind='capture_qa' AND COALESCE(entry_id,'')<>'' AND CASE WHEN json_valid(payload_json) THEN json_extract(payload_json, '$.content.qa_id') END=?"
	args := []any{entryID}
	if sessionID != "" {
		predicate += " AND session_id=?"
		args = append(args, sessionID)
	}
	return lookupArchiveEntry(ctx, tx, byDataset, predicate, args...)
}

func lookupArchiveEntry(ctx context.Context, tx archiveReadTx, byDataset map[string]domain.Project, predicate string, args ...any) (archiveRow, domain.Project, error) {
	rows, err := tx.QueryContext(ctx, archiveSelect+tx.source+` AND `+predicate+`
			ORDER BY message_row_id ASC`, args...)
	if err != nil {
		return archiveRow{}, domain.Project{}, err
	}
	defer rows.Close()
	for rows.Next() {
		r, err := scanArchiveRow(rows)
		if err != nil {
			return archiveRow{}, domain.Project{}, err
		}
		if p, ok := byDataset[domain.CatalogIdentityKey(r.datasetID)]; ok {
			return r, p, nil
		}
	}
	if err := rows.Err(); err != nil {
		return archiveRow{}, domain.Project{}, err
	}
	return archiveRow{}, domain.Project{}, domain.ErrNotFound
}

func (tx archiveReadTx) expandAroundAnchor(ctx context.Context, project domain.Project, anchor archiveRow, anchorType string, turns int) (ReadArchiveResponse, error) {
	scope := archiveSessionFilter(tx.source, anchor.datasetID, anchor.sessionID)
	scope.where += " AND agent_id=? AND user_id=?"
	scope.args = append(scope.args, anchor.agentID, anchor.userID)
	prev, hasPrev, err := tx.page(ctx, scope, anchor, true, turns)
	if err != nil {
		return ReadArchiveResponse{}, err
	}
	next, hasNext, err := tx.page(ctx, scope, anchor, false, turns)
	if err != nil {
		return ReadArchiveResponse{}, err
	}
	rows := append(prev, anchor)
	rows = append(rows, next...)
	return tx.response(ctx, project, anchorType, rows, len(prev), len(prev)+1, hasPrev, hasNext, false)
}

func (tx archiveReadTx) readSessionPage(ctx context.Context, projects []domain.Project, sessionID string, cursorID int64, reverse bool, limit int) (ReadArchiveResponse, error) {
	var project domain.Project
	var scope archiveFilter
	for _, p := range projects {
		candidate := archiveSessionFilter(tx.source, p.DatasetID, sessionID)
		var exists bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1"+candidate.where+")", candidate.args...).Scan(&exists); err != nil {
			return ReadArchiveResponse{}, err
		}
		if exists {
			if project.ID != "" {
				return ReadArchiveResponse{}, domain.ErrForbidden
			}
			project, scope = p, candidate
		}
	}
	if project.ID == "" {
		return ReadArchiveResponse{}, domain.ErrNotFound
	}

	cursor := archiveRow{rowID: cursorID}
	if cursorID > 0 {
		args := append(slices.Clone(scope.args), cursorID)
		err := tx.QueryRowContext(ctx, "SELECT event_at"+scope.where+" AND message_row_id=?", args...).Scan(&cursor.eventAt)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				err = domain.ErrNotFound
			}
			return ReadArchiveResponse{}, err
		}
	}

	rows, hasMore, err := tx.page(ctx, scope, cursor, reverse, limit)
	if err != nil {
		return ReadArchiveResponse{}, err
	}
	hasPrev, hasNext := cursorID > 0, hasMore
	if reverse {
		hasPrev, hasNext = hasMore, true
	}
	return tx.response(ctx, project, "session_id", rows, 0, 0, hasPrev, hasNext, reverse)
}

type archiveFilter struct {
	where string
	args  []any
}

func archiveSessionFilter(source, datasetID, sessionID string) archiveFilter {
	return archiveFilter{
		where: source + ` AND memlane_catalog_identity(dataset_id)=memlane_catalog_identity(?) AND session_id=?`,
		args:  []any{datasetID, sessionID},
	}
}

func (tx archiveReadTx) page(ctx context.Context, f archiveFilter, cursor archiveRow, reverse bool, limit int) ([]archiveRow, bool, error) {
	op, order := ">", " ORDER BY event_at ASC, message_row_id ASC"
	if reverse {
		op, order = "<", " ORDER BY event_at DESC, message_row_id DESC"
	}
	if tx.traces == "none" {
		f.where += " AND kind<>'capture_trace'"
	}
	want := limit + 1
	result := make([]archiveRow, 0, want)
	for len(result) < want {
		where, args := f.where, slices.Clone(f.args)
		if cursor.rowID > 0 {
			where += " AND (event_at, message_row_id) " + op + " (?, ?)"
			args = append(args, cursor.eventAt, cursor.rowID)
		}
		batchSize := want - len(result)
		if tx.traces == "errors" || tx.contains != "" {
			batchSize = max(32, batchSize)
		}
		scanned, err := tx.scanPage(ctx, archiveSelect+where+order+" LIMIT ?", append(args, batchSize), want, &cursor, &result)
		if err != nil {
			return nil, false, err
		}
		if scanned < batchSize {
			break
		}
	}
	hasMore := len(result) > limit
	result = result[:min(len(result), limit)]
	if reverse {
		slices.Reverse(result)
	}
	return result, hasMore, nil
}

func (tx archiveReadTx) scanPage(ctx context.Context, query string, args []any, limit int, cursor *archiveRow, result *[]archiveRow) (int, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	scanned := 0
	for rows.Next() {
		r, err := scanArchiveRow(rows)
		if err != nil {
			return 0, err
		}
		cursor.eventAt, cursor.rowID = r.eventAt, r.rowID
		scanned++
		if tx.matches(&r) {
			*result = append(*result, r)
			if len(*result) == limit {
				break
			}
		}
	}
	return scanned, rows.Err()
}

func (svc *DefaultArchiveService) loadAgentKinds(ctx context.Context) map[string]string {
	out := make(map[string]string)
	agents, err := svc.store.ListAgents(ctx, false)
	if err != nil {
		return out
	}
	for _, a := range agents {
		out[a.ID] = a.Kind
	}
	return out
}

func (tx archiveReadTx) response(ctx context.Context, project domain.Project, anchorType string, rows []archiveRow, lo, hi int, hasPrev, hasNext, reverse bool) (ReadArchiveResponse, error) {
	messages := make([]ArchiveMessage, len(rows))
	for i, r := range rows {
		messages[i] = decodeArchiveMessage(r, lo <= i && i < hi, tx.traces, tx.agentKinds[r.agentID])
	}
	response := func(lo, hi int, truncated bool) ReadArchiveResponse {
		resp := ReadArchiveResponse{
			ProjectID: project.ID, DatasetID: project.DatasetID, AnchorType: anchorType,
			Messages: messages[lo:hi], Truncated: truncated, BudgetTruncated: truncated,
			HasPrev: hasPrev || lo > 0, HasNext: hasNext || hi < len(messages),
		}
		if lo < hi && resp.HasPrev {
			resp.PrevBeforeArchiveID = messages[lo].ArchiveID
		}
		if lo < hi && resp.HasNext {
			resp.NextAfterArchiveID = messages[hi-1].ArchiveID
		}
		return resp
	}
	if len(messages) == 0 {
		resp := response(0, 0, false)
		if !archiveResponseFits(ctx, resp) {
			return ReadArchiveResponse{}, domain.ErrInvalidArgument
		}
		return resp, nil
	}

	// Explicit anchors take priority. Session pages start from the row nearest
	// the cursor so a budget-limited page still advances in its requested direction.
	if lo == hi {
		lo, hi = 0, 1
		if reverse {
			lo, hi = len(messages)-1, len(messages)
		}
	}
	if !archiveResponseFits(ctx, response(lo, hi, false)) {
		original := slices.Clone(messages[lo:hi])
		// Binary search a rune cap using the actual JSON size, including escape
		// sequences, field truncation flags, and boundary cursors.
		capText := func(limit int) {
			for i, msg := range original {
				messages[lo+i] = clipArchiveMessage(msg, limit)
			}
		}
		capText(0)
		if !archiveResponseFits(ctx, response(lo, hi, true)) {
			return ReadArchiveResponse{}, domain.ErrInvalidArgument
		}
		low, high := 0, maxAnswerRunes
		for low < high {
			mid := (low + high + 1) / 2
			capText(mid)
			if archiveResponseFits(ctx, response(lo, hi, true)) {
				low = mid
			} else {
				high = mid - 1
			}
		}
		capText(low)
		return response(lo, hi, true), nil
	}

	previous := !reverse
	for lo > 0 || hi < len(messages) {
		nextLo, nextHi := lo, hi
		if lo > 0 && (previous || hi == len(messages)) {
			nextLo--
		} else {
			nextHi++
		}
		if nextHi-nextLo > maxArchiveMessagesPerCall || !archiveResponseFits(ctx, response(nextLo, nextHi, false)) {
			return response(lo, hi, true), nil
		}
		lo, hi = nextLo, nextHi
		previous = !previous
	}
	return response(lo, hi, false), nil
}

func archiveResponseFits(ctx context.Context, resp ReadArchiveResponse) bool {
	id, _ := ctx.Value(archiveRPCIDKey{}).(json.RawMessage)
	return archiveToolResultFits(id, toolResult(resp, ""))
}

func clipArchiveMessage(msg ArchiveMessage, limit int) ArchiveMessage {
	fields := []struct {
		value     *string
		truncated *bool
	}{
		{&msg.Question, &msg.QuestionTruncated}, {&msg.Answer, &msg.AnswerTruncated},
		{&msg.Params, &msg.ParamsTruncated}, {&msg.Result, &msg.ResultTruncated},
		{&msg.ErrorMessage, &msg.ErrorTruncated}, {&msg.ToolName, &msg.ToolNameTruncated},
		{&msg.Status, &msg.StatusTruncated},
	}
	for _, field := range fields {
		value, clipped := clipRunes(*field.value, limit)
		*field.value = value
		*field.truncated = *field.truncated || clipped
	}
	return msg
}

func unpackArchivePayloadContent(payloadJSON string) map[string]any {
	var top map[string]any
	if err := json.Unmarshal([]byte(payloadJSON), &top); err != nil || top == nil {
		return nil
	}
	switch content := top["content"].(type) {
	case map[string]any:
		return content
	case string:
		var nested map[string]any
		if json.Unmarshal([]byte(content), &nested) == nil && nested != nil {
			return nested
		}
	}
	return top
}

func decodeArchiveMessage(r archiveRow, isAnchor bool, includeTraces, agentKind string) ArchiveMessage {
	msg := ArchiveMessage{
		ArchiveID: strconv.FormatInt(r.rowID, 10),
		EntryID:   r.entryID,
		SessionID: r.sessionID,
		AgentID:   r.agentID,
		AgentKind: agentKind,
		Kind:      r.kind,
		EventAt:   r.eventAt,
		IsAnchor:  isAnchor,
	}
	payload := r.content()
	switch r.kind {
	case "capture_qa":
		q, _ := payload["question"].(string)
		a, _ := payload["answer"].(string)
		msg.Question, msg.QuestionTruncated = truncateRunes(q, maxQuestionRunes)
		msg.Answer, msg.AnswerTruncated = truncateRunes(a, maxAnswerRunes)
	case "capture_trace":
		msg.ToolName, _ = payload["origin_function"].(string)
		if msg.ToolName == "" {
			msg.ToolName, _ = payload["tool_name"].(string)
		}
		msg.Status, _ = payload["status"].(string)
		errMsg, _ := payload["error_message"].(string)
		msg.ErrorMessage, msg.ErrorTruncated = truncateRunes(errMsg, maxTraceErrorRunes)
		if payload != nil && (includeTraces == "full" || isAnchor) {
			msg.Params, msg.ParamsTruncated = archiveTraceField(payload, maxTraceParamsRunes, false, "method_params", "tool_input", "params", "arguments")
			msg.Result, msg.ResultTruncated = archiveTraceField(payload, maxTraceResultRunes, true, "method_return_value", "result", "output", "tool_output")
		}
	}
	return msg
}

func archiveTraceField(payload map[string]any, limit int, plainString bool, keys ...string) (string, bool) {
	for _, key := range keys {
		value := payload[key]
		if value == nil {
			continue
		}
		if text, ok := value.(string); ok && plainString {
			return truncateRunes(text, limit)
		}
		if raw, err := json.Marshal(value); err == nil {
			return truncateRunes(string(raw), limit)
		}
		break
	}
	return "", false
}

func (tx archiveReadTx) matches(r *archiveRow) bool {
	if r.kind == "capture_trace" {
		switch tx.traces {
		case "errors":
			payload := r.content()
			status := strings.ToLower(strings.TrimSpace(fmt.Sprint(payload["status"])))
			errMsg, _ := payload["error_message"].(string)
			if status != "error" && status != "failed" && strings.TrimSpace(errMsg) == "" {
				return false
			}
		case "summary", "full":
		default:
			return false
		}
	}
	if tx.contains == "" {
		return true
	}
	if payload := r.content(); payload != nil {
		if b, err := json.Marshal(payload); err == nil {
			return strings.Contains(strings.ToLower(string(b)), tx.contains)
		}
	}
	return strings.Contains(strings.ToLower(r.payloadJSON), tx.contains)
}

func truncateRunes(s string, maxRunes int) (string, bool) {
	if maxRunes <= 0 {
		return s, false
	}
	prefix, clipped := clipRunes(s, maxRunes)
	if clipped && !utf8.ValidString(prefix) {
		prefix = string([]rune(prefix))
	}
	return prefix, clipped
}

func clipRunes(s string, limit int) (string, bool) {
	for i := range s {
		if limit == 0 {
			return s[:i], true
		}
		limit--
	}
	return s, false
}

func parseArchiveCursor(raw string) (int64, error) {
	if raw == "" {
		return 0, nil
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0, domain.ErrInvalidArgument
	}
	return id, nil
}
