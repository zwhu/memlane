package mcp

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/gateway/recall"
	"github.com/zwhu/memlane/core/hooks"
	"github.com/zwhu/memlane/kit/agents"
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
	AllAuthorized   bool   `json:"all_authorized"`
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
	return toolDefinition{
		Name:        "read_archive",
		Description: "Read exact archived QA turns or tool traces (slow query) by archive_id, entry_id, document_id, or session_id within authorized projects. Pass project_id or project_path to keep reads strictly project-scoped; session_id queries require either project_id/project_path or explicit all_authorized=true (mutually exclusive). Unique provenance anchors (archive_id, entry_id, document_id) may omit the project selector to follow recall citations across authorized projects with anti-probing isolation. Enforces ACL, tombstone filtering, max 10 messages, and 32 KiB payload budget.",
		InputSchema: schema(map[string]any{
			"project_id":        map[string]any{"type": "string", "description": "Target project ID for single-project isolation. Mutually exclusive with all_authorized=true."},
			"project_path":      map[string]any{"type": "string", "description": "Absolute workspace path of the active project. Mutually exclusive with all_authorized=true."},
			"all_authorized":    map[string]any{"type": "boolean", "default": false, "description": "Explicit opt-in to resolve a session_id across all authorized projects (required when querying by session_id without project_id/project_path). Mutually exclusive with project_id/project_path."},
			"archive_id":        map[string]any{"type": "string", "description": "Exact archived message row ID from a previous read_archive."},
			"entry_id":          map[string]any{"type": "string", "description": "Source entry ID from recall source_entry_ids or rawqa:<id>."},
			"document_id":       map[string]any{"type": "string", "description": "Distilled memory document_id from recall; resolves its cited source entries."},
			"session_id":        map[string]any{"type": "string", "description": "Session ID to inspect chronologically (requires project_id/project_path or all_authorized=true)."},
			"context_turns":     map[string]any{"type": "integer", "minimum": 0, "maximum": 5, "default": 2},
			"limit":             map[string]any{"type": "integer", "minimum": 1, "maximum": 10, "default": 6},
			"before_archive_id": map[string]any{"type": "string", "description": "Cursor to read older messages strictly before this archive_id."},
			"after_archive_id":  map[string]any{"type": "string", "description": "Cursor to read newer messages strictly after this archive_id."},
			"include_traces":    map[string]any{"type": "string", "enum": []string{"none", "errors", "summary", "full"}, "default": "none"},
			"contains":          map[string]any{"type": "string", "maxLength": 200, "description": "Optional case-insensitive substring filter within the authorized session."},
		}),
	}
}

func authorizedArchiveProjects(ctx context.Context, store *domain.Store, agent domain.Agent, projectID, projectPath string) ([]domain.Project, error) {
	projectID = strings.TrimSpace(projectID)
	projectPath = strings.TrimSpace(projectPath)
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

type parsedReadArchiveRequest struct {
	req         ReadArchiveRequest
	archiveID   string
	entryID     string
	documentID  string
	sessionID   string
	before      string
	after       string
	traces      string
	anchorType  string
	projectID   string
	projectPath string
	hasProject  bool
	cursor      int64
}

func validateReadArchiveRequest(req ReadArchiveRequest) (parsedReadArchiveRequest, error) {
	p := parsedReadArchiveRequest{
		req:         req,
		archiveID:   strings.TrimSpace(req.ArchiveID),
		entryID:     strings.TrimSpace(req.EntryID),
		documentID:  strings.TrimSpace(req.DocumentID),
		sessionID:   strings.TrimSpace(req.SessionID),
		before:      strings.TrimSpace(req.BeforeArchiveID),
		after:       strings.TrimSpace(req.AfterArchiveID),
		traces:      cmp.Or(strings.ToLower(strings.TrimSpace(req.IncludeTraces)), "none"),
		projectID:   strings.TrimSpace(req.ProjectID),
		projectPath: strings.TrimSpace(req.ProjectPath),
	}
	switch p.traces {
	case "none", "errors", "summary", "full":
	default:
		return parsedReadArchiveRequest{}, domain.ErrInvalidArgument
	}
	switch {
	case p.archiveID != "":
		p.anchorType = "archive_id"
	case p.entryID != "":
		p.anchorType = "entry_id"
	case p.documentID != "":
		p.anchorType = "document_id"
	case p.sessionID == "":
		return parsedReadArchiveRequest{}, domain.ErrInvalidArgument
	}
	if p.before != "" && p.after != "" || utf8.RuneCountInString(req.Contains) > 200 {
		return parsedReadArchiveRequest{}, domain.ErrInvalidArgument
	}
	p.hasProject = p.projectID != "" || p.projectPath != ""
	if p.hasProject && req.AllAuthorized {
		return parsedReadArchiveRequest{}, domain.ErrInvalidArgument
	}
	// Session scans require explicit project scoping or deliberate all_authorized=true opt-in.
	// Unique provenance anchors (archive_id/entry_id/document_id) may omit the project selector
	// while keeping strict ACL and anti-probing semantics intact.
	if p.anchorType == "" && !p.hasProject && !req.AllAuthorized {
		return parsedReadArchiveRequest{}, domain.ErrInvalidArgument
	}
	switch p.anchorType {
	case "":
		cursor, err := parseArchiveCursor(cmp.Or(p.before, p.after))
		if err != nil {
			return parsedReadArchiveRequest{}, err
		}
		p.cursor = cursor
	case "archive_id":
		if _, err := parseArchiveCursor(p.archiveID); err != nil {
			return parsedReadArchiveRequest{}, err
		}
	case "entry_id":
		if strings.TrimSpace(strings.TrimPrefix(p.entryID, "rawqa:")) == "" {
			return parsedReadArchiveRequest{}, domain.ErrInvalidArgument
		}
	}
	return p, nil
}

func (svc *DefaultArchiveService) ReadArchive(ctx context.Context, agent domain.Agent, req ReadArchiveRequest) (ReadArchiveResponse, error) {
	parsed, err := validateReadArchiveRequest(req)
	if err != nil {
		return ReadArchiveResponse{}, err
	}
	projects, err := authorizedArchiveProjects(ctx, svc.store, agent, parsed.projectID, parsed.projectPath)
	if err != nil {
		return ReadArchiveResponse{}, err
	}
	return svc.readArchiveAuthorized(ctx, agent, parsed, projects)
}

func (svc *DefaultArchiveService) readArchiveAuthorized(ctx context.Context, agent domain.Agent, parsed parsedReadArchiveRequest, projects []domain.Project) (ReadArchiveResponse, error) {
	req := parsed.req
	anchorType := parsed.anchorType
	var provenanceIDs []string
	var provenanceSession string
	var err error
	if anchorType == "document_id" {
		// Resolve engine provenance before acquiring the archive connection.
		var project domain.Project
		project, provenanceIDs, provenanceSession, err = svc.resolveDocumentSourceEntries(ctx, agent, parsed.documentID, projects)
		if err != nil || len(provenanceIDs) == 0 {
			return ReadArchiveResponse{}, domain.ErrNotFound
		}
		projects = []domain.Project{project}
	}

	agentKinds := svc.loadAgentKinds(ctx)
	transaction, err := svc.store.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return ReadArchiveResponse{}, err
	}
	defer transaction.Rollback()
	tx := archiveReadTx{
		Tx: transaction, source: domain.GatewayArchiveSource(), traces: parsed.traces,
		contains: strings.ToLower(req.Contains), agentKinds: agentKinds,
	}

	if anchorType == "" {
		return tx.readSessionPage(ctx, projects, parsed.sessionID, parsed.cursor, parsed.before != "", archiveCount(req.Limit, 6, 1, maxArchiveMessagesPerCall))
	}
	byDataset := make(map[string]domain.Project, len(projects))
	for _, project := range projects {
		byDataset[domain.CatalogIdentityKey(project.DatasetID)] = project
	}
	if anchorType != "document_id" {
		row, project, err := tx.lookupAnchor(ctx, parsed.archiveID, parsed.entryID, byDataset)
		if err != nil {
			return ReadArchiveResponse{}, err
		}
		return tx.expandAroundAnchor(ctx, project, row, anchorType, archiveCount(req.ContextTurns, 2, 0, 5))
	}

	var rows []archiveRow
	for _, id := range provenanceIDs[:min(len(provenanceIDs), maxDocumentSourceEntries)] {
		row, _, err := tx.lookupEntryID(ctx, id, provenanceSession, byDataset)
		if errors.Is(err, domain.ErrNotFound) {
			continue
		}
		if err != nil {
			return ReadArchiveResponse{}, err
		}
		if !slices.ContainsFunc(rows, func(existing archiveRow) bool { return existing.rowID == row.rowID }) {
			rows = append(rows, row)
		}
	}
	if len(rows) == 0 {
		return ReadArchiveResponse{}, domain.ErrNotFound
	}
	project := projects[0]
	if turns := archiveCount(req.ContextTurns, 1, 0, 3); len(rows) == 1 && turns > 0 {
		return tx.expandAroundAnchor(ctx, project, rows[0], anchorType, turns)
	}
	slices.SortFunc(rows, func(a, b archiveRow) int {
		if order := strings.Compare(a.eventAt, b.eventAt); order != 0 {
			return order
		}
		return cmp.Compare(a.rowID, b.rowID)
	})
	return tx.response(ctx, project, anchorType, rows, 0, len(rows), false, false, false)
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

func (tx archiveReadTx) lookupAnchor(ctx context.Context, archiveID, entryID string, projects map[string]domain.Project) (archiveRow, domain.Project, error) {
	if archiveID != "" {
		id, err := parseArchiveCursor(archiveID)
		if err != nil {
			return archiveRow{}, domain.Project{}, err
		}
		return tx.lookup(ctx, projects, " AND message_row_id=?", id)
	}
	cleanID := strings.TrimPrefix(entryID, "rawqa:")
	if strings.TrimSpace(cleanID) == "" {
		return archiveRow{}, domain.Project{}, domain.ErrInvalidArgument
	}
	row, project, err := tx.lookupEntryID(ctx, entryID, "", projects)
	if cleanID != entryID && errors.Is(err, domain.ErrNotFound) {
		return tx.lookupEntryID(ctx, cleanID, "", projects)
	}
	return row, project, err
}

func (tx archiveReadTx) lookupEntryID(ctx context.Context, entryID, sessionID string, projects map[string]domain.Project) (archiveRow, domain.Project, error) {
	row, project, err := tx.lookup(ctx, projects, " AND entry_id=? AND entry_id<>'' ORDER BY message_row_id", entryID)
	if !errors.Is(err, domain.ErrNotFound) {
		return row, project, err
	}
	return tx.lookup(ctx, projects, ` AND kind='capture_qa' AND COALESCE(entry_id,'')<>'' AND
		(?='' OR session_id=?) AND CASE WHEN json_valid(payload_json)
		THEN json_extract(payload_json, '$.content.qa_id') END=? ORDER BY message_row_id`, sessionID, sessionID, entryID)
}

func (tx archiveReadTx) lookup(ctx context.Context, projects map[string]domain.Project, filter string, args ...any) (archiveRow, domain.Project, error) {
	rows, err := tx.QueryContext(ctx, archiveSelect+tx.source+filter, args...)
	if err != nil {
		return archiveRow{}, domain.Project{}, err
	}
	defer rows.Close()
	for rows.Next() {
		r, err := scanArchiveRow(rows)
		if err != nil {
			return archiveRow{}, domain.Project{}, err
		}
		if p, ok := projects[domain.CatalogIdentityKey(r.datasetID)]; ok {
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

func fallbackArchiveAgentKind(raw string) string {
	cleaned := strings.ToLower(strings.TrimSpace(raw))
	switch cleaned {
	case "claude-code":
		cleaned = agents.HostClaudeCode
	case "trae-ide":
		cleaned = agents.HostTraeIDE
	case "agy":
		cleaned = agents.HostAntigravity
	}
	if slices.Contains(agents.AllowedKinds(), cleaned) {
		return cleaned
	}
	return hooks.CanonicalHost(raw)
}

func (tx archiveReadTx) response(ctx context.Context, project domain.Project, anchorType string, rows []archiveRow, lo, hi int, hasPrev, hasNext, reverse bool) (ReadArchiveResponse, error) {
	messages := make([]ArchiveMessage, len(rows))
	for i, r := range rows {
		messages[i] = decodeArchiveMessage(r, lo <= i && i < hi, tx.traces, cmp.Or(tx.agentKinds[r.agentID], fallbackArchiveAgentKind(r.agentID)))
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
		if !fitArchiveMessages(ctx, response(lo, hi, true)) {
			return ReadArchiveResponse{}, domain.ErrInvalidArgument
		}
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

type archiveTextField struct {
	text       *string
	truncated  *bool
	name, flag string
}

func (msg *ArchiveMessage) textFields() [7]archiveTextField {
	return [7]archiveTextField{
		{&msg.Question, &msg.QuestionTruncated, "question", "question_truncated"},
		{&msg.Answer, &msg.AnswerTruncated, "answer", "answer_truncated"},
		{&msg.Params, &msg.ParamsTruncated, "params", "params_truncated"},
		{&msg.Result, &msg.ResultTruncated, "result", "result_truncated"},
		{&msg.ErrorMessage, &msg.ErrorTruncated, "error_message", "error_truncated"},
		{&msg.ToolName, &msg.ToolNameTruncated, "tool_name", "tool_name_truncated"},
		{&msg.Status, &msg.StatusTruncated, "status", "status_truncated"},
	}
}

// Size the envelope once with the text fields empty. Then measure the
// change at each rune boundary across both copies of the archive payload.
func fitArchiveMessages(ctx context.Context, resp ReadArchiveResponse) bool {
	empty := resp
	empty.Messages = slices.Clone(resp.Messages)
	var changes [maxAnswerRunes + 1]int
	for i := range resp.Messages {
		original := resp.Messages[i].textFields()
		for j, field := range empty.Messages[i].textFields() {
			text := *field.text
			if text == "" {
				continue
			}
			*field.text, *field.truncated = "", true
			count := 0
			for _, r := range text {
				count++
				if count > maxAnswerRunes {
					break
				}
				changes[count] += archiveRuneBytes(r)
			}
			// Comma, key, colon and empty string in both copies.
			changes[1] += 2*(len(field.name)+6) + 4
			if count <= maxAnswerRunes && !*original[j].truncated {
				changes[count] -= 2*(len(field.flag)+8) + 2
			}
		}
	}
	id, _ := ctx.Value(archiveRPCIDKey{}).(json.RawMessage)
	raw, err := json.Marshal(rpcResponse{JSONRPC: "2.0", ID: id, Result: toolResult(empty, "")})
	size := len(raw) + 5
	if err != nil || size > maxArchivePayloadBytes {
		return false
	}
	cap := 0
	for i, delta := range changes {
		size += delta
		if size <= maxArchivePayloadBytes {
			cap = i
		}
	}
	for i := range resp.Messages {
		for _, field := range resp.Messages[i].textFields() {
			text, clipped := truncateRunes(*field.text, cap)
			*field.text, *field.truncated = text, *field.truncated || clipped
		}
	}
	return true
}

func archiveRuneBytes(r rune) int {
	switch r {
	case '"', 92:
		return 6
	case 8, 9, 10, 12, 13:
		return 5
	case '<', '>', '&', 0x2028, 0x2029:
		return 13
	}
	if r < ' ' {
		return 13
	}
	return 2 * utf8.RuneLen(r)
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

func truncateRunes(s string, limit int) (string, bool) {
	for index := range s {
		if limit == 0 {
			return s[:index], true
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
