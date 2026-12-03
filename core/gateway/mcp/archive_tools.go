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

type QueryFileReadsRequest struct {
	ProjectID   string `json:"project_id"`
	ProjectPath string `json:"project_path"`
	Path        string `json:"path"`
	SessionID   string `json:"session_id"`
	Limit       int    `json:"limit"`
}

type FileReadSessionItem struct {
	SessionID    string   `json:"session_id"`
	AgentID      string   `json:"agent_id"`
	AgentKind    string   `json:"agent_kind,omitempty"`
	SessionTitle string   `json:"session_title,omitempty"`
	ReadCount    int      `json:"read_count"`
	FirstReadAt  string   `json:"first_read_at,omitempty"`
	LastReadAt   string   `json:"last_read_at,omitempty"`
	ArchiveIDs   []string `json:"archive_ids"`
}

type FileReadFileItem struct {
	RelPath     string   `json:"rel_path"`
	ToolNames   []string `json:"tool_names,omitempty"`
	ReadCount   int      `json:"read_count"`
	FirstReadAt string   `json:"first_read_at,omitempty"`
	LastReadAt  string   `json:"last_read_at,omitempty"`
	ArchiveIDs  []string `json:"archive_ids"`
}

type QueryFileReadsResponse struct {
	Mode      string                `json:"mode"`
	ProjectID string                `json:"project_id"`
	Path      string                `json:"path,omitempty"`
	SessionID string                `json:"session_id,omitempty"`
	Sessions  []FileReadSessionItem `json:"sessions,omitempty"`
	Files     []FileReadFileItem    `json:"files,omitempty"`
}

type ArchiveReader interface {
	ReadArchive(ctx context.Context, agent domain.Agent, req ReadArchiveRequest) (ReadArchiveResponse, error)
}

type FileReadReader interface {
	QueryFileReads(ctx context.Context, agent domain.Agent, req QueryFileReadsRequest) (QueryFileReadsResponse, error)
}

type DefaultArchiveService struct {
	store  *domain.Store
	engine engine.MemoryEngine
}

func NewDefaultArchiveService(store *domain.Store, eng engine.MemoryEngine) *DefaultArchiveService {
	return &DefaultArchiveService{store: store, engine: eng}
}

func (s *Server) readArchiveToolDef() toolDefinition {
	text := map[string]string{"type": "string"}
	return toolDefinition{
		Name:        "read_archive",
		Description: "Read exact archived QA turns or tool traces (slow query) by archive_id, entry_id, document_id, or session_id within authorized projects. Enforces ACL, tombstone filtering, max 10 messages, and 32 KiB payload budget.",
		InputSchema: schema(map[string]any{
			"project_id":        text,
			"project_path":      text,
			"archive_id":        map[string]any{"type": "string", "description": "Exact archived message row ID from query_file_reads or previous read_archive."},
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

func (s *Server) queryFileReadsToolDef() toolDefinition {
	text := map[string]string{"type": "string"}
	return toolDefinition{
		Name:        "query_file_reads",
		Description: "Bidirectional lookup of repo-relative files read in authorized projects (works even for archive_only sessions). Pass path (exact or directory prefix ending with '/') to find sessions, or session_id to list files read.",
		InputSchema: schema(map[string]any{
			"project_id":   text,
			"project_path": text,
			"path":         map[string]any{"type": "string", "maxLength": 512, "description": "Repo-relative file path (or directory prefix ending with '/')."},
			"session_id":   map[string]any{"type": "string", "maxLength": 256, "description": "Session ID to list which repo-relative files were read."},
			"limit":        map[string]any{"type": "integer", "minimum": 1, "maximum": 50, "default": 20},
		}),
	}
}

func (s *Server) readArchive(ctx context.Context, agent domain.Agent, raw json.RawMessage) (any, error) {
	var req ReadArchiveRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, domain.ErrInvalidArgument
	}
	reader := s.cfg.Archive
	if reader == nil {
		reader = NewDefaultArchiveService(s.cfg.Store, s.cfg.Engine)
	}
	return reader.ReadArchive(ctx, agent, req)
}

func (s *Server) queryFileReads(ctx context.Context, agent domain.Agent, raw json.RawMessage) (any, error) {
	var req QueryFileReadsRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, domain.ErrInvalidArgument
	}
	reader := s.cfg.FileReads
	if reader == nil {
		reader = NewDefaultArchiveService(s.cfg.Store, s.cfg.Engine)
	}
	return reader.QueryFileReads(ctx, agent, req)
}

func (svc *DefaultArchiveService) authorizedProjects(ctx context.Context, agent domain.Agent, projectID, projectPath string) ([]domain.Project, error) {
	projectID = strings.TrimSpace(projectID)
	projectPath = strings.TrimSpace(projectPath)
	if projectID != "" || projectPath != "" {
		p, err := selectProject(ctx, svc.store, projectSelector{ProjectID: projectID, ProjectPath: projectPath})
		if err != nil {
			return nil, err
		}
		if protected(p) {
			return nil, domain.ErrForbidden
		}
		acl, err := svc.store.EvaluateProjectACL(ctx, p.ID, agent.ID)
		if err != nil {
			return nil, err
		}
		if acl.Access == domain.AccessNone {
			return nil, domain.ErrForbidden
		}
		return []domain.Project{p}, nil
	}

	resolved, err := recall.ResolveScopes(ctx, recall.ResolveInput{
		Store:  svc.store,
		Agent:  agent,
		UserID: recall.AgentUserID(agent),
	})
	if err != nil {
		return nil, err
	}
	seen := make(map[string]struct{})
	out := make([]domain.Project, 0, len(resolved.Scopes))
	for _, sc := range resolved.Scopes {
		if sc.Kind != recall.ScopeKindProject || strings.TrimSpace(sc.ProjectID) == "" {
			continue
		}
		p, err := svc.store.GetProject(ctx, sc.ProjectID)
		if err != nil || protected(p) {
			continue
		}
		if _, dup := seen[p.ID]; dup {
			continue
		}
		seen[p.ID] = struct{}{}
		out = append(out, p)
	}
	if len(out) == 0 {
		return nil, domain.ErrForbidden
	}
	return out, nil
}

type archiveRow struct {
	rowID       int64
	projectID   string
	datasetID   string
	entryID     string
	sessionID   string
	agentID     string
	userID      string
	kind        string
	eventAt     string
	payloadJSON string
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
	if beforeStr != "" && afterStr != "" {
		return ReadArchiveResponse{}, domain.ErrInvalidArgument
	}
	if utf8.RuneCountInString(req.Contains) > 200 {
		return ReadArchiveResponse{}, domain.ErrInvalidArgument
	}

	// Explicitly reject blank entry_id if caller passed empty string with no other anchor.
	if archiveIDStr == "" && entryID == "" && docID == "" && sessionID == "" {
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
	if archiveIDStr == "" && entryID == "" && docID != "" {
		// Resolve engine provenance before acquiring the archive connection.
		sourceProject, sourceEntryIDs, err = svc.resolveDocumentSourceEntries(ctx, agent, docID, projects)
		if err != nil || len(sourceEntryIDs) == 0 {
			return ReadArchiveResponse{}, domain.ErrNotFound
		}
	}

	tx, err := svc.store.DB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return ReadArchiveResponse{}, err
	}
	defer tx.Rollback()

	switch {
	case archiveIDStr != "":
		rowID, err := strconv.ParseInt(archiveIDStr, 10, 64)
		if err != nil || rowID <= 0 {
			return ReadArchiveResponse{}, domain.ErrInvalidArgument
		}
		anchor, project, err := lookupArchiveByRowID(ctx, tx, rowID, byDataset)
		if err != nil {
			return ReadArchiveResponse{}, err
		}
		turns := 2
		if req.ContextTurns != nil {
			turns = clampInt(*req.ContextTurns, 0, 5)
		}
		return expandAroundAnchor(ctx, tx, project, anchor, "archive_id", turns, includeTraces, req.Contains, agentKinds)

	case entryID != "":
		cleanEntryID := strings.TrimPrefix(entryID, "rawqa:")
		if strings.TrimSpace(cleanEntryID) == "" {
			return ReadArchiveResponse{}, domain.ErrInvalidArgument
		}
		anchor, project, err := lookupArchiveByEntryID(ctx, tx, entryID, byDataset)
		if cleanEntryID != entryID && errors.Is(err, domain.ErrNotFound) {
			anchor, project, err = lookupArchiveByEntryID(ctx, tx, cleanEntryID, byDataset)
		}
		if err != nil {
			return ReadArchiveResponse{}, err
		}
		turns := 2
		if req.ContextTurns != nil {
			turns = clampInt(*req.ContextTurns, 0, 5)
		}
		return expandAroundAnchor(ctx, tx, project, anchor, "entry_id", turns, includeTraces, req.Contains, agentKinds)

	case docID != "":
		project := sourceProject
		if len(sourceEntryIDs) > maxDocumentSourceEntries {
			sourceEntryIDs = sourceEntryIDs[:maxDocumentSourceEntries]
		}
		turns := 1
		if req.ContextTurns != nil {
			turns = clampInt(*req.ContextTurns, 0, 3)
		}
		var firstAnchor archiveRow
		foundFirst := false
		anchorIDs := make(map[int64]bool)
		allRows := make([]archiveRow, 0)
		seenRow := make(map[int64]bool)
		singleMap := map[string]domain.Project{domain.CatalogIdentityKey(project.DatasetID): project}
		for _, eid := range sourceEntryIDs {
			row, _, lookupErr := lookupArchiveByEntryID(ctx, tx, eid, singleMap)
			if errors.Is(lookupErr, domain.ErrNotFound) {
				continue
			}
			if lookupErr != nil {
				return ReadArchiveResponse{}, lookupErr
			}
			if !foundFirst {
				firstAnchor = row
				foundFirst = true
			}
			anchorIDs[row.rowID] = true
			if !seenRow[row.rowID] {
				seenRow[row.rowID] = true
				allRows = append(allRows, row)
			}
		}
		if !foundFirst {
			return ReadArchiveResponse{}, domain.ErrNotFound
		}
		if len(allRows) == 1 && turns > 0 {
			return expandAroundAnchor(ctx, tx, project, firstAnchor, "document_id", turns, includeTraces, req.Contains, agentKinds)
		}
		sort.Slice(allRows, func(i, j int) bool {
			if allRows[i].eventAt != allRows[j].eventAt {
				return allRows[i].eventAt < allRows[j].eventAt
			}
			return allRows[i].rowID < allRows[j].rowID
		})
		return buildBudgetedArchiveResponse(project, "document_id", allRows, anchorIDs, includeTraces, agentKinds, false, false, false)

	default:
		// Session paging mode.
		limit := 6
		if req.Limit != nil {
			limit = clampInt(*req.Limit, 1, maxArchiveMessagesPerCall)
		}
		var beforeID, afterID int64
		if beforeStr != "" {
			v, err := strconv.ParseInt(beforeStr, 10, 64)
			if err != nil || v <= 0 {
				return ReadArchiveResponse{}, domain.ErrInvalidArgument
			}
			beforeID = v
		}
		if afterStr != "" {
			v, err := strconv.ParseInt(afterStr, 10, 64)
			if err != nil || v <= 0 {
				return ReadArchiveResponse{}, domain.ErrInvalidArgument
			}
			afterID = v
		}
		return readSessionPage(ctx, tx, projects, sessionID, beforeID, afterID, limit, includeTraces, req.Contains, agentKinds)
	}
}

func (svc *DefaultArchiveService) resolveDocumentSourceEntries(ctx context.Context, agent domain.Agent, docID string, projects []domain.Project) (domain.Project, []string, error) {
	if svc.engine == nil {
		return domain.Project{}, nil, domain.ErrNotFound
	}
	userID := recall.AgentUserID(agent)
	for _, p := range projects {
		if protected(p) || strings.TrimSpace(p.DatasetID) == "" {
			continue
		}
		item, err := svc.engine.GetItem(ctx, engine.Scope{DatasetID: p.DatasetID, UserID: userID}, docID)
		if err != nil {
			continue
		}
		raw, present := item.Metadata["source_entry_ids"]
		ids := extractStringSlice(raw)
		if !present {
			legacy, exists := item.Metadata["source_qa_ids"]
			if !exists {
				legacy = item.Metadata["qa_ids"]
			}
			ids = slices.Clone(extractStringSlice(legacy))
			for i := range ids {
				ids[i] = strings.TrimPrefix(ids[i], "rawqa:")
			}
		}
		return p, dedupeStrings(ids), nil
	}
	return domain.Project{}, nil, domain.ErrNotFound
}

func lookupArchiveByRowID(ctx context.Context, tx *sql.Tx, rowID int64, byDataset map[string]domain.Project) (archiveRow, domain.Project, error) {
	var r archiveRow
	err := tx.QueryRowContext(ctx, `SELECT message_row_id, project_id, dataset_id, COALESCE(entry_id,''), session_id, agent_id, user_id, kind, event_at, payload_json
		FROM conversation
		WHERE record_kind='message' AND archive_state='available' AND message_row_id=?`, rowID).
		Scan(&r.rowID, &r.projectID, &r.datasetID, &r.entryID, &r.sessionID, &r.agentID, &r.userID, &r.kind, &r.eventAt, &r.payloadJSON)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return archiveRow{}, domain.Project{}, domain.ErrNotFound
		}
		return archiveRow{}, domain.Project{}, err
	}
	p, ok := byDataset[domain.CatalogIdentityKey(r.datasetID)]
	if !ok {
		return archiveRow{}, domain.Project{}, domain.ErrNotFound
	}
	return r, p, nil
}

func lookupArchiveByEntryID(ctx context.Context, tx *sql.Tx, entryID string, byDataset map[string]domain.Project) (archiveRow, domain.Project, error) {
	rows, err := tx.QueryContext(ctx, `SELECT message_row_id, project_id, dataset_id, COALESCE(entry_id,''), session_id, agent_id, user_id, kind, event_at, payload_json
		FROM conversation
		WHERE record_kind='message' AND entry_id=? AND entry_id<>'' AND archive_state='available'
		ORDER BY message_row_id ASC`, entryID)
	if err != nil {
		return archiveRow{}, domain.Project{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var r archiveRow
		if err := rows.Scan(&r.rowID, &r.projectID, &r.datasetID, &r.entryID, &r.sessionID, &r.agentID, &r.userID, &r.kind, &r.eventAt, &r.payloadJSON); err != nil {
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

func expandAroundAnchor(
	ctx context.Context,
	tx *sql.Tx,
	project domain.Project,
	anchor archiveRow,
	anchorType string,
	contextTurns int,
	includeTraces string,
	contains string,
	agentKinds map[string]string,
) (ReadArchiveResponse, error) {
	scope := archiveSessionFilter(anchor.datasetID, anchor.sessionID)
	scope.where += " AND agent_id=? AND user_id=?"
	scope.args = append(scope.args, anchor.agentID, anchor.userID)
	prev, err := scope.page(ctx, tx, anchor, true, contextTurns+1, includeTraces, contains)
	if err != nil {
		return ReadArchiveResponse{}, err
	}
	next, err := scope.page(ctx, tx, anchor, false, contextTurns+1, includeTraces, contains)
	if err != nil {
		return ReadArchiveResponse{}, err
	}
	hasPrev, hasNext := len(prev) > contextTurns, len(next) > contextTurns
	prev = prev[:min(len(prev), contextTurns)]
	slices.Reverse(prev)
	selected := append(prev, anchor)
	selected = append(selected, next[:min(len(next), contextTurns)]...)
	return buildBudgetedArchiveResponse(project, anchorType, selected, map[int64]bool{anchor.rowID: true},
		includeTraces, agentKinds, hasPrev, hasNext, false)
}

func readSessionPage(
	ctx context.Context,
	tx *sql.Tx,
	projects []domain.Project,
	sessionID string,
	beforeID, afterID int64,
	limit int,
	includeTraces string,
	contains string,
	agentKinds map[string]string,
) (ReadArchiveResponse, error) {
	var project domain.Project
	var scope archiveFilter
	for _, p := range projects {
		candidate := archiveSessionFilter(p.DatasetID, sessionID)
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

	var cursor archiveRow
	if rowID := max(beforeID, afterID); rowID > 0 {
		cursor.rowID = rowID
		args := append(slices.Clone(scope.args), rowID)
		err := tx.QueryRowContext(ctx, "SELECT event_at"+scope.where+" AND message_row_id=?", args...).Scan(&cursor.eventAt)
		if errors.Is(err, sql.ErrNoRows) {
			return ReadArchiveResponse{}, domain.ErrNotFound
		}
		if err != nil {
			return ReadArchiveResponse{}, err
		}
	}

	reverse := beforeID > 0
	rows, err := scope.page(ctx, tx, cursor, reverse, limit+1, includeTraces, contains)
	if err != nil {
		return ReadArchiveResponse{}, err
	}
	hasMore := len(rows) > limit
	rows = rows[:min(len(rows), limit)]
	hasPrev, hasNext := afterID > 0, hasMore
	if reverse {
		hasPrev, hasNext = hasMore, true
		slices.Reverse(rows)
	}
	return buildBudgetedArchiveResponse(project, "session_id", rows, nil, includeTraces, agentKinds, hasPrev, hasNext, reverse)
}

type archiveFilter struct {
	where string
	args  []any
}

func archiveSessionFilter(datasetID, sessionID string) archiveFilter {
	return archiveFilter{
		where: ` FROM conversation WHERE record_kind='message' AND archive_state='available'
          AND memlane_catalog_identity(dataset_id)=memlane_catalog_identity(?) AND session_id=?`,
		args: []any{datasetID, sessionID},
	}
}

func (f archiveFilter) page(ctx context.Context, tx *sql.Tx, cursor archiveRow, reverse bool, limit int, traces, contains string) ([]archiveRow, error) {
	op, order := ">", " ORDER BY event_at ASC, message_row_id ASC"
	if reverse {
		op, order = "<", " ORDER BY event_at DESC, message_row_id DESC"
	}
	if traces == "none" {
		f.where += " AND kind<>'capture_trace'"
	}
	const columns = `SELECT message_row_id, project_id, dataset_id, COALESCE(entry_id,''), session_id, agent_id, user_id, kind, event_at, payload_json`
	result := make([]archiveRow, 0, limit)
	for len(result) < limit {
		where, args := f.where, slices.Clone(f.args)
		if cursor.rowID > 0 {
			where += " AND (event_at, message_row_id) " + op + " (?, ?)"
			args = append(args, cursor.eventAt, cursor.rowID)
		}
		batchSize := limit - len(result)
		if traces == "errors" || contains != "" {
			batchSize = max(32, batchSize)
		}
		scanned, err := scanArchivePage(ctx, tx, columns+where+order+" LIMIT ?", append(args, batchSize),
			traces, contains, limit, &cursor, &result)
		if err != nil || scanned < batchSize {
			return result, err
		}
	}
	return result, nil
}

func scanArchivePage(ctx context.Context, tx *sql.Tx, query string, args []any, traces, contains string, limit int, cursor *archiveRow, result *[]archiveRow) (int, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	scanned := 0
	for rows.Next() {
		var r archiveRow
		if err := rows.Scan(&r.rowID, &r.projectID, &r.datasetID, &r.entryID, &r.sessionID, &r.agentID, &r.userID, &r.kind, &r.eventAt, &r.payloadJSON); err != nil {
			return 0, err
		}
		cursor.eventAt, cursor.rowID = r.eventAt, r.rowID
		scanned++
		if matchesTraceFilter(r, traces) && (contains == "" || rowContainsText(r, contains)) {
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

func buildBudgetedArchiveResponse(
	project domain.Project,
	anchorType string,
	rows []archiveRow,
	anchorIDs map[int64]bool,
	includeTraces string,
	agentKinds map[string]string,
	hasPrev, hasNext, reverse bool,
) (ReadArchiveResponse, error) {
	messages := make([]ArchiveMessage, len(rows))
	for i, r := range rows {
		messages[i] = decodeArchiveMessage(r, anchorIDs[r.rowID], includeTraces, agentKinds[r.agentID])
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
		if !archiveResponseFits(resp) {
			return ReadArchiveResponse{}, domain.ErrInvalidArgument
		}
		return resp, nil
	}

	// Explicit anchors take priority. Session pages start from the row nearest
	// the cursor so a budget-limited page still advances in its requested direction.
	lo, hi := len(messages), 0
	for i, msg := range messages {
		if msg.IsAnchor {
			lo, hi = min(lo, i), i+1
		}
	}
	if hi == 0 {
		lo, hi = 0, 1
		if reverse {
			lo, hi = len(messages)-1, len(messages)
		}
	}
	if !archiveResponseFits(response(lo, hi, false)) {
		original := slices.Clone(messages[lo:hi])
		// Binary search a rune cap using the actual JSON size, including escape
		// sequences, field truncation flags, and boundary cursors.
		capText := func(limit int) {
			for i, msg := range original {
				messages[lo+i] = clipArchiveMessage(msg, limit)
			}
		}
		capText(0)
		if !archiveResponseFits(response(lo, hi, true)) {
			return ReadArchiveResponse{}, domain.ErrInvalidArgument
		}
		low, high := 0, maxAnswerRunes
		for low < high {
			mid := (low + high + 1) / 2
			capText(mid)
			if archiveResponseFits(response(lo, hi, true)) {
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
		if nextHi-nextLo > maxArchiveMessagesPerCall || !archiveResponseFits(response(nextLo, nextHi, false)) {
			return response(lo, hi, true), nil
		}
		lo, hi = nextLo, nextHi
		previous = !previous
	}
	return response(lo, hi, false), nil
}

func archiveResponseFits(resp ReadArchiveResponse) bool {
	encoded, err := json.Marshal(resp)
	return err == nil && len(encoded) <= maxArchivePayloadBytes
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
		remaining := limit
		for i := range *field.value {
			if remaining == 0 {
				*field.value = (*field.value)[:i]
				*field.truncated = true
				break
			}
			remaining--
		}
	}
	return msg
}

func unpackArchivePayloadContent(payloadJSON string) map[string]any {
	var top map[string]any
	if err := json.Unmarshal([]byte(payloadJSON), &top); err != nil || top == nil {
		return nil
	}
	if rawContent, ok := top["content"]; ok && rawContent != nil {
		switch typed := rawContent.(type) {
		case map[string]any:
			return typed
		case string:
			var nested map[string]any
			if err := json.Unmarshal([]byte(typed), &nested); err == nil && nested != nil {
				return nested
			}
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
	payload := unpackArchivePayloadContent(r.payloadJSON)
	if payload == nil {
		return msg
	}
	if r.kind == "capture_qa" {
		q, _ := payload["question"].(string)
		a, _ := payload["answer"].(string)
		msg.Question, msg.QuestionTruncated = truncateRunes(q, maxQuestionRunes)
		msg.Answer, msg.AnswerTruncated = truncateRunes(a, maxAnswerRunes)
		return msg
	}
	if r.kind == "capture_trace" {
		if v, ok := payload["origin_function"].(string); ok && v != "" {
			msg.ToolName = v
		} else if v, ok := payload["tool_name"].(string); ok {
			msg.ToolName = v
		}
		msg.Status, _ = payload["status"].(string)
		if errMsg, ok := payload["error_message"].(string); ok && errMsg != "" {
			msg.ErrorMessage, msg.ErrorTruncated = truncateRunes(errMsg, maxTraceErrorRunes)
		}
		if includeTraces == "full" || isAnchor {
			for _, k := range []string{"method_params", "tool_input", "params", "arguments"} {
				if v, ok := payload[k]; ok && v != nil {
					if b, err := json.Marshal(v); err == nil {
						msg.Params, msg.ParamsTruncated = truncateRunes(string(b), maxTraceParamsRunes)
					}
					break
				}
			}
			for _, k := range []string{"method_return_value", "result", "output", "tool_output"} {
				if v, ok := payload[k]; ok && v != nil {
					if s, ok := v.(string); ok {
						msg.Result, msg.ResultTruncated = truncateRunes(s, maxTraceResultRunes)
					} else if b, err := json.Marshal(v); err == nil {
						msg.Result, msg.ResultTruncated = truncateRunes(string(b), maxTraceResultRunes)
					}
					break
				}
			}
		}
	}
	return msg
}

func matchesTraceFilter(r archiveRow, includeTraces string) bool {
	if r.kind != "capture_trace" {
		return true
	}
	switch includeTraces {
	case "none":
		return false
	case "errors":
		payload := unpackArchivePayloadContent(r.payloadJSON)
		if payload == nil {
			return false
		}
		status := strings.ToLower(strings.TrimSpace(fmt.Sprint(payload["status"])))
		errMsg, _ := payload["error_message"].(string)
		return status == "error" || status == "failed" || strings.TrimSpace(errMsg) != ""
	case "summary", "full":
		return true
	default:
		return false
	}
}

func rowContainsText(r archiveRow, needle string) bool {
	lowerNeedle := strings.ToLower(needle)
	if payload := unpackArchivePayloadContent(r.payloadJSON); payload != nil {
		if b, err := json.Marshal(payload); err == nil {
			return strings.Contains(strings.ToLower(string(b)), lowerNeedle)
		}
	}
	return strings.Contains(strings.ToLower(r.payloadJSON), lowerNeedle)
}

func truncateRunes(s string, maxRunes int) (string, bool) {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s, false
	}
	runes := []rune(s)
	return string(runes[:maxRunes]), true
}

func normalizeQueryFileReadPath(raw string) string {
	p := strings.TrimSpace(raw)
	p = strings.ReplaceAll(p, "\\", "/")
	for strings.HasPrefix(p, "./") {
		p = strings.TrimPrefix(p, "./")
	}
	return p
}

func (svc *DefaultArchiveService) QueryFileReads(ctx context.Context, agent domain.Agent, req QueryFileReadsRequest) (QueryFileReadsResponse, error) {
	relPath := normalizeQueryFileReadPath(req.Path)
	sessionID := strings.TrimSpace(req.SessionID)
	if relPath == "" && sessionID == "" {
		return QueryFileReadsResponse{}, domain.ErrInvalidArgument
	}
	if utf8.RuneCountInString(relPath) > 512 || utf8.RuneCountInString(sessionID) > 256 {
		return QueryFileReadsResponse{}, domain.ErrInvalidArgument
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 50 {
		limit = 50
	}

	projects, err := svc.authorizedProjects(ctx, agent, req.ProjectID, req.ProjectPath)
	if err != nil {
		return QueryFileReadsResponse{}, err
	}
	agentKinds := svc.loadAgentKinds(ctx)

	if relPath != "" && sessionID == "" {
		var matchedProjects []domain.Project
		var allItems []FileReadSessionItem
		for _, p := range projects {
			sessions, err := svc.store.QueryFileReadSessionsByPath(ctx, p.DatasetID, relPath, "", limit)
			if err != nil {
				return QueryFileReadsResponse{}, err
			}
			if len(sessions) == 0 {
				continue
			}
			matchedProjects = append(matchedProjects, p)
			for _, s := range sessions {
				allItems = append(allItems, FileReadSessionItem{
					SessionID:    s.SessionID,
					AgentID:      s.AgentID,
					AgentKind:    agentKinds[s.AgentID],
					SessionTitle: s.SessionTitle,
					ReadCount:    s.ReadCount,
					FirstReadAt:  s.FirstReadAt,
					LastReadAt:   s.LastReadAt,
					ArchiveIDs:   s.ArchiveIDs,
				})
			}
		}
		sort.Slice(allItems, func(i, j int) bool {
			if allItems[i].LastReadAt != allItems[j].LastReadAt {
				return allItems[i].LastReadAt > allItems[j].LastReadAt
			}
			return allItems[i].SessionID < allItems[j].SessionID
		})
		if len(allItems) > limit {
			allItems = allItems[:limit]
		}
		respProjectID := ""
		if len(matchedProjects) == 1 {
			respProjectID = matchedProjects[0].ID
		} else if len(projects) == 1 {
			respProjectID = projects[0].ID
		}
		return QueryFileReadsResponse{
			Mode:      "sessions_for_path",
			ProjectID: respProjectID,
			Path:      relPath,
			Sessions:  allItems,
		}, nil
	}

	var matchedProject domain.Project
	var matchedFiles []domain.FileReadFileSummary
	matchedCount := 0
	for _, p := range projects {
		files, err := svc.store.QueryFileReadsBySession(ctx, p.DatasetID, sessionID, relPath, limit)
		if err != nil {
			return QueryFileReadsResponse{}, err
		}
		if len(files) > 0 {
			matchedProject = p
			matchedFiles = files
			matchedCount++
		}
	}
	if matchedCount > 1 {
		return QueryFileReadsResponse{}, domain.ErrForbidden
	}
	respProjectID := matchedProject.ID
	if respProjectID == "" && len(projects) == 1 {
		respProjectID = projects[0].ID
	}
	items := make([]FileReadFileItem, 0, len(matchedFiles))
	for _, f := range matchedFiles {
		items = append(items, FileReadFileItem{
			RelPath:     f.RelPath,
			ToolNames:   f.ToolNames,
			ReadCount:   f.ReadCount,
			FirstReadAt: f.FirstReadAt,
			LastReadAt:  f.LastReadAt,
			ArchiveIDs:  f.ArchiveIDs,
		})
	}
	return QueryFileReadsResponse{
		Mode:      "files_for_session",
		ProjectID: respProjectID,
		Path:      relPath,
		SessionID: sessionID,
		Files:     items,
	}, nil
}

func extractStringSlice(raw any) []string {
	switch v := raw.(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, elem := range v {
			if s, ok := elem.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
		return out
	default:
		return nil
	}
}

func dedupeStrings(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
