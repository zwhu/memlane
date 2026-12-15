package domain

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/hooks"
)

const (
	// CaptureOriginHistoryImport stamps messages.meta_json.$.capture_origin on
	// archive-only rows imported from local Coding Agent transcripts.
	CaptureOriginHistoryImport = engine.CaptureOriginHistoryImport

	// HistoryLocalUserID is the non-empty fallback user_id used when an imported
	// session has neither an existing session owner nor a single active agent row.
	HistoryLocalUserID = "local_history"

	// OpsKindLegacyHistory is the pre-provisioned ops_records kind for historical
	// conversation import watermarks and run receipts in Unified Schema v31.
	OpsKindLegacyHistory = "legacy_history"

	// MaxTurnReadPaths bounds the unique repo-relative read paths persisted per
	// QA turn in messages.meta_json.read_paths (overflow counted in read_paths_truncated).
	MaxTurnReadPaths = 64

	// HistoryReadPathsVersion is the current watermark read_paths extraction schema version.
	HistoryReadPathsVersion = 1

	HistoryStatusPending          = "pending"
	HistoryStatusRunning          = "running"
	HistoryStatusStaged           = "staged"
	HistoryStatusCommitted        = "committed"
	HistoryStatusSucceeded        = "succeeded"
	HistoryStatusPartialFailed    = "partial_failed"
	HistoryStatusFailed           = "failed"
	HistoryStatusRejectedConflict = "rejected_conflict"
	HistoryStatusInterrupted      = "interrupted"
	HistoryStatusCancelled        = "cancelled"
	HistoryStatusAbortedUnbind    = "aborted_unbind"

	historySubjectRunPrefix       = "run"
	historySubjectWatermarkPrefix = "watermark:"
)

// HistorySourceWatermark persists per-source incremental import progress and
// diagnostic state in ops_records (kind='legacy_history').
type HistorySourceWatermark struct {
	ID        string `json:"id,omitempty"`
	DatasetID string `json:"dataset_id"`
	ProjectID string `json:"project_id,omitempty"`
	AgentKind string `json:"agent_kind"`
	AgentID   string `json:"agent_id,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	RefID     string `json:"ref_id,omitempty"`

	Status       string `json:"status"`
	ErrorCode    string `json:"error_code,omitempty"`
	AttemptCount int    `json:"attempt_count"`

	SourcePath          string `json:"source_path"`
	Device              uint64 `json:"device,omitempty"`
	Inode               uint64 `json:"inode,omitempty"`
	FileSize            int64  `json:"file_size"`
	MtimeNS             int64  `json:"mtime_ns"`
	HeadFingerprint     string `json:"head_fingerprint,omitempty"`
	ResumeByteOffset    int64  `json:"resume_byte_offset"`
	BoundaryFingerprint string `json:"boundary_fingerprint,omitempty"`
	NextTurnIndex       int    `json:"next_turn_index"`
	LastMessageID       string `json:"last_message_id,omitempty"`
	LastEventAt         string `json:"last_event_at,omitempty"`
	CurrentCWD          string `json:"current_cwd,omitempty"`
	HasOpenTurn         bool   `json:"has_open_turn,omitempty"`
	IncludeToolTraces   bool   `json:"include_tool_traces,omitempty"`
	ReadPathsVersion    int    `json:"read_paths_ver,omitempty"`

	ImportedQACount    int    `json:"imported_qa_count"`
	ImportedTraceCount int    `json:"imported_trace_count"`
	DedupSkippedCount  int    `json:"dedup_skipped_count"`
	FilteredCount      int    `json:"filtered_count"`
	MalformedCount     int    `json:"malformed_count"`
	Tombstoned         bool   `json:"tombstoned,omitempty"`
	LastRunID          string `json:"last_run_id,omitempty"`
	LastPhase          string `json:"last_phase,omitempty"`

	CreatedAt string `json:"created_at,omitempty"`
	UpdatedAt string `json:"updated_at,omitempty"`
}

// HistorySourceErrorSummary aggregates sanitized per-host source failures in a run receipt.
type HistorySourceErrorSummary struct {
	AgentKind string `json:"agent_kind,omitempty"`
	ErrorCode string `json:"error_code"`
	Count     int    `json:"count"`
}

// HistoryImportProjectSummary persists per-project totals inside a batch import run receipt.
type HistoryImportProjectSummary struct {
	ProjectID          string `json:"project_id"`
	ProjectName        string `json:"project_name"`
	DatasetID          string `json:"dataset_id"`
	FilesScanned       int    `json:"files_scanned"`
	FilesUnchanged     int    `json:"files_unchanged"`
	SessionsTouched    int    `json:"sessions_touched"`
	ImportedQACount    int    `json:"imported_qa_count"`
	ImportedTraceCount int    `json:"imported_trace_count"`
	EnrichedSessions   int    `json:"enriched_sessions,omitempty"`
	EnrichedTurnCount  int    `json:"enriched_turn_count,omitempty"`
	DedupSkippedCount  int    `json:"dedup_skipped_count"`
	FilteredCount      int    `json:"filtered_count"`
}

// HistoryImportRun persists batch/run execution receipts in ops_records (kind='legacy_history').
type HistoryImportRun struct {
	RunID                   string                        `json:"run_id"`
	ScopeID                 string                        `json:"scope_id,omitempty"`
	ProjectID               string                        `json:"project_id,omitempty"`
	Trigger                 string                        `json:"trigger,omitempty"`
	RequestedProjectID      string                        `json:"requested_project_id,omitempty"`
	RequestedProjectIDs     []string                      `json:"requested_project_ids,omitempty"`
	RequestedAgentKinds     []string                      `json:"requested_agent_kinds,omitempty"`
	IncludeToolTraces       bool                          `json:"include_tool_traces,omitempty"`
	EnrichReadPaths         bool                          `json:"enrich_read_paths,omitempty"`
	DiscoverWorkspaces      bool                          `json:"discover_workspaces,omitempty"`
	Status                  string                        `json:"status"`
	Phase                   string                        `json:"phase,omitempty"`
	ErrorCode               string                        `json:"error_code,omitempty"`
	AttemptCount            int                           `json:"attempt_count"`
	StartedAt               string                        `json:"started_at,omitempty"`
	FinishedAt              string                        `json:"finished_at,omitempty"`
	FilesScanned            int                           `json:"files_scanned"`
	FilesUnchanged          int                           `json:"files_unchanged"`
	SessionsTouched         int                           `json:"sessions_touched"`
	ImportedQACount         int                           `json:"imported_qa_count"`
	ImportedTraceCount      int                           `json:"imported_trace_count"`
	EnrichedSessions        int                           `json:"enriched_sessions,omitempty"`
	EnrichedTurnCount       int                           `json:"enriched_turn_count,omitempty"`
	DedupSkippedCount       int                           `json:"dedup_skipped_count"`
	FilteredCount           int                           `json:"filtered_count"`
	MalformedCount          int                           `json:"malformed_count"`
	UnmatchedWorkspaceCount int                           `json:"unmatched_workspace_count"`
	DiscoveredRecordedCount int                           `json:"discovered_recorded_count"`
	FailedSourceCount       int                           `json:"failed_source_count"`
	TouchedProjectIDs       []string                      `json:"touched_project_ids,omitempty"`
	TouchedDatasetIDs       []string                      `json:"touched_dataset_ids,omitempty"`
	Projects                []HistoryImportProjectSummary `json:"projects,omitempty"`
	SourceErrors            []HistorySourceErrorSummary   `json:"source_errors,omitempty"`
	CreatedAt               string                        `json:"created_at,omitempty"`
	UpdatedAt               string                        `json:"updated_at,omitempty"`
}

// HistoryTurnInput describes one parsed historical user/assistant Q&A turn.
type HistoryTurnInput struct {
	MessageID          string
	TurnID             string
	TurnIndex          int
	Question           string
	Answer             string
	PromptAt           string
	EventAt            string
	ContextDate        string
	AuxiliaryKind      string
	ReadPaths          []string
	PostErrorReadPaths []string
	ReadPathsTruncated int
	ExtraContent       map[string]any
	ExtraMeta          map[string]any
}

// HistoryTraceInput describes one parsed historical tool invocation trace.
type HistoryTraceInput struct {
	MessageID   string
	CallID      string
	ToolName    string
	Status      string
	Params      any
	Result      any
	Error       string
	EventAt     string
	ExtraFields map[string]any
}

// HistorySessionBatchInput carries a batch of turns/traces for a single session
// and an optional watermark to commit atomically in one WriteCoordinator transaction.
type HistorySessionBatchInput struct {
	ProjectID                  string
	DatasetID                  string
	SessionID                  string
	AgentKind                  string
	AgentID                    string
	UserID                     string
	Title                      string
	ParentSessionID            string
	SubagentRole               string
	AuxiliaryKind              string
	Turns                      []HistoryTurnInput
	Traces                     []HistoryTraceInput
	TrailingReadPaths          []string
	TrailingPostErrorReadPaths []string
	TrailingReadPathsTruncated int
	Watermark                  *HistorySourceWatermark
	AccumulateWatermarkCounts  bool
}

// HistorySessionBatchResult reports the atomic outcome of ImportHistoricalSessionBatch.
type HistorySessionBatchResult struct {
	DatasetID          string
	ProjectID          string
	SessionID          string
	AgentID            string
	UserID             string
	ImportedQACount    int
	ImportedTraceCount int
	IndexedQACount     int
	EnrichedTurnCount  int
	DedupSkippedCount  int
	TombstoneSkipped   bool
	AbortedUnbind      bool
	Watermark          *HistorySourceWatermark
}

func sha256HexString(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func historyTupleDigest(parts ...string) string {
	raw, _ := json.Marshal(parts)
	return sha256HexString(string(raw))
}

func canonicalHistorySourcePath(sourcePath string) string {
	trimmed := strings.TrimSpace(sourcePath)
	if trimmed == "" {
		return ""
	}
	if canon := CanonicalWorkspacePath(trimmed); canon != "" {
		return canon
	}
	return filepath.Clean(trimmed)
}

// HistoryWatermarkRefID returns the deterministic ops_records ref_id ("src:<sha256>")
// for a source transcript path and optional sub-session discriminator.
func HistoryWatermarkRefID(sourcePath string, subKey ...string) string {
	canon := canonicalHistorySourcePath(sourcePath)
	if canon == "" {
		return ""
	}
	if len(subKey) > 0 && strings.TrimSpace(subKey[0]) != "" {
		return "src:" + sha256HexString(canon+"\x00"+strings.TrimSpace(subKey[0]))
	}
	return "src:" + sha256HexString(canon)
}

func validHistoryOpsStatus(status string) bool {
	switch status {
	case HistoryStatusPending, HistoryStatusRunning, HistoryStatusStaged,
		HistoryStatusCommitted, HistoryStatusSucceeded, HistoryStatusPartialFailed,
		HistoryStatusFailed, HistoryStatusRejectedConflict, HistoryStatusInterrupted,
		HistoryStatusCancelled, HistoryStatusAbortedUnbind:
		return true
	default:
		return false
	}
}

func normalizeHistoryAgentKind(raw string) string {
	cleaned := strings.ToLower(strings.TrimSpace(raw))
	switch cleaned {
	case "claude-code", "claude":
		return "claude_code"
	case "agy":
		return "antigravity"
	default:
		return cleaned
	}
}

type historyWatermarkPayload struct {
	RecordType          string `json:"record_type"`
	ProjectID           string `json:"project_id,omitempty"`
	AgentKind           string `json:"agent_kind"`
	AgentID             string `json:"agent_id,omitempty"`
	SessionID           string `json:"session_id,omitempty"`
	SourcePath          string `json:"source_path"`
	Device              uint64 `json:"device,omitempty"`
	Inode               uint64 `json:"inode,omitempty"`
	FileSize            int64  `json:"file_size"`
	MtimeNS             int64  `json:"mtime_ns"`
	HeadFingerprint     string `json:"head_fingerprint,omitempty"`
	ResumeByteOffset    int64  `json:"resume_byte_offset"`
	BoundaryFingerprint string `json:"boundary_fingerprint,omitempty"`
	NextTurnIndex       int    `json:"next_turn_index"`
	LastMessageID       string `json:"last_message_id,omitempty"`
	LastEventAt         string `json:"last_event_at,omitempty"`
	CurrentCWD          string `json:"current_cwd,omitempty"`
	HasOpenTurn         bool   `json:"has_open_turn,omitempty"`
	IncludeToolTraces   bool   `json:"include_tool_traces,omitempty"`
	ReadPathsVersion    int    `json:"read_paths_ver,omitempty"`
	ImportedQACount     int    `json:"imported_qa_count"`
	ImportedTraceCount  int    `json:"imported_trace_count"`
	DedupSkippedCount   int    `json:"dedup_skipped_count"`
	FilteredCount       int    `json:"filtered_count"`
	MalformedCount      int    `json:"malformed_count"`
	Tombstoned          bool   `json:"tombstoned,omitempty"`
	LastRunID           string `json:"last_run_id,omitempty"`
	LastPhase           string `json:"last_phase,omitempty"`
}

const historyWatermarkSelectCols = `id,scope_id,subject_id,ref_id,status,error_code,attempt_count,payload_json,created_at,updated_at`

func scanHistoryWatermark(row scanner) (wm HistorySourceWatermark, err error) {
	var subjectID, payloadRaw string
	if err = row.Scan(&wm.ID, &wm.DatasetID, &subjectID, &wm.RefID, &wm.Status, &wm.ErrorCode, &wm.AttemptCount, &payloadRaw, &wm.CreatedAt, &wm.UpdatedAt); err != nil {
		return wm, rowError(err)
	}
	var p historyWatermarkPayload
	if jsonErr := json.Unmarshal([]byte(payloadRaw), &p); jsonErr != nil {
		return wm, fmt.Errorf("decode history watermark payload: %w", jsonErr)
	}
	wm.ProjectID = p.ProjectID
	wm.AgentKind = normalizeHistoryAgentKind(cmp.Or(p.AgentKind, strings.TrimPrefix(subjectID, historySubjectWatermarkPrefix)))
	wm.AgentID = p.AgentID
	wm.SessionID = p.SessionID
	wm.SourcePath = p.SourcePath
	wm.Device = p.Device
	wm.Inode = p.Inode
	wm.FileSize = p.FileSize
	wm.MtimeNS = p.MtimeNS
	wm.HeadFingerprint = p.HeadFingerprint
	wm.ResumeByteOffset = p.ResumeByteOffset
	wm.BoundaryFingerprint = p.BoundaryFingerprint
	wm.NextTurnIndex = p.NextTurnIndex
	wm.LastMessageID = p.LastMessageID
	wm.LastEventAt = p.LastEventAt
	wm.CurrentCWD = p.CurrentCWD
	wm.HasOpenTurn = p.HasOpenTurn
	wm.IncludeToolTraces = p.IncludeToolTraces
	wm.ReadPathsVersion = p.ReadPathsVersion
	wm.ImportedQACount = p.ImportedQACount
	wm.ImportedTraceCount = p.ImportedTraceCount
	wm.DedupSkippedCount = p.DedupSkippedCount
	wm.FilteredCount = p.FilteredCount
	wm.MalformedCount = p.MalformedCount
	wm.Tombstoned = p.Tombstoned
	wm.LastRunID = p.LastRunID
	wm.LastPhase = p.LastPhase
	return wm, nil
}

// GetHistoryWatermark fetches a single source watermark by (datasetID, agentKind, sourcePath).
func (s *UnifiedStore) GetHistoryWatermark(ctx context.Context, datasetID, agentKind, sourcePath string, subKey ...string) (HistorySourceWatermark, error) {
	datasetID = strings.TrimSpace(datasetID)
	agentKind = normalizeHistoryAgentKind(agentKind)
	canonPath := canonicalHistorySourcePath(sourcePath)
	if err := requireIDs(datasetID, agentKind, canonPath); err != nil {
		return HistorySourceWatermark{}, err
	}
	subject := historySubjectWatermarkPrefix + agentKind
	refID := HistoryWatermarkRefID(canonPath, subKey...)
	wm, err := queryRow(ctx, s.Reader(), scanHistoryWatermark,
		`SELECT `+historyWatermarkSelectCols+` FROM ops_records
		 WHERE kind=? AND scope_id=? AND subject_id=? AND ref_id=?`,
		OpsKindLegacyHistory, datasetID, subject, refID)
	if err == nil || !errors.Is(err, ErrNotFound) || len(subKey) > 0 {
		return wm, err
	}
	return queryRow(ctx, s.Reader(), scanHistoryWatermark,
		`SELECT `+historyWatermarkSelectCols+` FROM ops_records
		 WHERE kind=? AND scope_id=? AND subject_id=? AND json_extract(payload_json,'$.source_path')=?
		 ORDER BY updated_at DESC, id ASC LIMIT 1`,
		OpsKindLegacyHistory, datasetID, subject, canonPath)
}

// LoadHistoryWatermarks lists stored source watermarks filtered by optional datasetID and agentKind.
func (s *UnifiedStore) LoadHistoryWatermarks(ctx context.Context, datasetID, agentKind string) ([]HistorySourceWatermark, error) {
	datasetID = strings.TrimSpace(datasetID)
	agentKind = normalizeHistoryAgentKind(agentKind)
	subject := ""
	if agentKind != "" {
		subject = historySubjectWatermarkPrefix + agentKind
	}
	return queryList(ctx, s.Reader(), scanHistoryWatermark,
		`SELECT `+historyWatermarkSelectCols+` FROM ops_records
		 WHERE kind=? AND (?='' OR scope_id=?)
		   AND ((?='' AND subject_id LIKE 'watermark:%') OR (?<>'' AND subject_id=?))
		 ORDER BY updated_at DESC, id ASC`,
		OpsKindLegacyHistory, datasetID, datasetID, subject, subject, subject)
}

func upsertHistoryWatermarkTx(ctx context.Context, tx *sql.Tx, wm HistorySourceWatermark, now string) (HistorySourceWatermark, error) {
	wm.DatasetID = strings.TrimSpace(wm.DatasetID)
	wm.AgentKind = normalizeHistoryAgentKind(wm.AgentKind)
	wm.SourcePath = canonicalHistorySourcePath(wm.SourcePath)
	if err := requireIDs(wm.DatasetID, wm.AgentKind, wm.SourcePath); err != nil {
		return HistorySourceWatermark{}, err
	}
	wm.Status = cmp.Or(strings.TrimSpace(wm.Status), HistoryStatusCommitted)
	if !validHistoryOpsStatus(wm.Status) {
		return HistorySourceWatermark{}, ErrInvalidArgument
	}
	if strings.TrimSpace(wm.RefID) == "" {
		wm.RefID = HistoryWatermarkRefID(wm.SourcePath)
	}
	wm.ID = "lh:wm:" + wm.DatasetID + ":" + wm.RefID
	subject := historySubjectWatermarkPrefix + wm.AgentKind
	wm.LastPhase = cmp.Or(strings.TrimSpace(wm.LastPhase), wm.Status)

	payload := historyWatermarkPayload{
		RecordType:          "source_watermark",
		ProjectID:           strings.TrimSpace(wm.ProjectID),
		AgentKind:           wm.AgentKind,
		AgentID:             strings.TrimSpace(wm.AgentID),
		SessionID:           strings.TrimSpace(wm.SessionID),
		SourcePath:          wm.SourcePath,
		Device:              wm.Device,
		Inode:               wm.Inode,
		FileSize:            wm.FileSize,
		MtimeNS:             wm.MtimeNS,
		HeadFingerprint:     strings.TrimSpace(wm.HeadFingerprint),
		ResumeByteOffset:    wm.ResumeByteOffset,
		BoundaryFingerprint: strings.TrimSpace(wm.BoundaryFingerprint),
		NextTurnIndex:       wm.NextTurnIndex,
		LastMessageID:       strings.TrimSpace(wm.LastMessageID),
		LastEventAt:         strings.TrimSpace(wm.LastEventAt),
		CurrentCWD:          strings.TrimSpace(wm.CurrentCWD),
		HasOpenTurn:         wm.HasOpenTurn,
		IncludeToolTraces:   wm.IncludeToolTraces,
		ReadPathsVersion:    wm.ReadPathsVersion,
		ImportedQACount:     wm.ImportedQACount,
		ImportedTraceCount:  wm.ImportedTraceCount,
		DedupSkippedCount:   wm.DedupSkippedCount,
		FilteredCount:       wm.FilteredCount,
		MalformedCount:      wm.MalformedCount,
		Tombstoned:          wm.Tombstoned,
		LastRunID:           strings.TrimSpace(wm.LastRunID),
		LastPhase:           wm.LastPhase,
	}
	rawPayload, err := json.Marshal(payload)
	if err != nil {
		return HistorySourceWatermark{}, err
	}

	initialAttempts := wm.AttemptCount
	autoIncrement := wm.AttemptCount <= 0 && wm.Status == HistoryStatusRunning
	if autoIncrement {
		initialAttempts = 1
	} else if initialAttempts < 0 {
		initialAttempts = 0
	}

	return queryRow(ctx, tx, scanHistoryWatermark,
		`INSERT INTO ops_records(id,kind,scope_id,subject_id,ref_id,status,error_code,attempt_count,schema_ver,payload_json,created_at,updated_at)
		 VALUES(?,?,?,?,?,?,?,?,1,?,?,?)`+opsRecordConflict+`
		 status=excluded.status,
		 error_code=excluded.error_code,
		 attempt_count=CASE
		   WHEN ? THEN ops_records.attempt_count + 1
		   WHEN excluded.attempt_count > 0 THEN excluded.attempt_count
		   ELSE ops_records.attempt_count
		 END,
		 payload_json=excluded.payload_json,
		 updated_at=excluded.updated_at
		 RETURNING `+historyWatermarkSelectCols,
		wm.ID, OpsKindLegacyHistory, wm.DatasetID, subject, wm.RefID, wm.Status, strings.TrimSpace(wm.ErrorCode),
		initialAttempts, string(rawPayload), now, now, autoIncrement)
}

// UpsertHistoryWatermark creates or updates a per-source import progress watermark.
func (s *UnifiedStore) UpsertHistoryWatermark(ctx context.Context, wm HistorySourceWatermark) (HistorySourceWatermark, error) {
	return writeValue(ctx, s, func(tx *sql.Tx) (HistorySourceWatermark, error) {
		return upsertHistoryWatermarkTx(ctx, tx, wm, NowUTCMicro())
	})
}

type historyRunPayload struct {
	RecordType              string                        `json:"record_type"`
	RunID                   string                        `json:"run_id"`
	ProjectID               string                        `json:"project_id,omitempty"`
	Trigger                 string                        `json:"trigger,omitempty"`
	RequestedProjectID      string                        `json:"requested_project_id,omitempty"`
	RequestedProjectIDs     []string                      `json:"requested_project_ids,omitempty"`
	RequestedAgentKinds     []string                      `json:"requested_agent_kinds,omitempty"`
	IncludeToolTraces       bool                          `json:"include_tool_traces,omitempty"`
	EnrichReadPaths         bool                          `json:"enrich_read_paths,omitempty"`
	DiscoverWorkspaces      bool                          `json:"discover_workspaces,omitempty"`
	Phase                   string                        `json:"phase,omitempty"`
	StartedAt               string                        `json:"started_at,omitempty"`
	FinishedAt              string                        `json:"finished_at,omitempty"`
	FilesScanned            int                           `json:"files_scanned"`
	FilesUnchanged          int                           `json:"files_unchanged"`
	SessionsTouched         int                           `json:"sessions_touched"`
	ImportedQACount         int                           `json:"imported_qa_count"`
	ImportedTraceCount      int                           `json:"imported_trace_count"`
	EnrichedSessions        int                           `json:"enriched_sessions,omitempty"`
	EnrichedTurnCount       int                           `json:"enriched_turn_count,omitempty"`
	DedupSkippedCount       int                           `json:"dedup_skipped_count"`
	FilteredCount           int                           `json:"filtered_count"`
	MalformedCount          int                           `json:"malformed_count"`
	UnmatchedWorkspaceCount int                           `json:"unmatched_workspace_count"`
	DiscoveredRecordedCount int                           `json:"discovered_recorded_count"`
	FailedSourceCount       int                           `json:"failed_source_count"`
	TouchedProjectIDs       []string                      `json:"touched_project_ids,omitempty"`
	TouchedDatasetIDs       []string                      `json:"touched_dataset_ids,omitempty"`
	Projects                []HistoryImportProjectSummary `json:"projects,omitempty"`
	SourceErrors            []HistorySourceErrorSummary   `json:"source_errors,omitempty"`
}

const historyRunSelectCols = `scope_id,ref_id,status,error_code,attempt_count,payload_json,created_at,updated_at`

func scanHistoryImportRun(row scanner) (run HistoryImportRun, err error) {
	var payloadRaw string
	if err = row.Scan(&run.ScopeID, &run.RunID, &run.Status, &run.ErrorCode, &run.AttemptCount, &payloadRaw, &run.CreatedAt, &run.UpdatedAt); err != nil {
		return run, rowError(err)
	}
	var p historyRunPayload
	if jsonErr := json.Unmarshal([]byte(payloadRaw), &p); jsonErr != nil {
		return run, fmt.Errorf("decode history import run payload: %w", jsonErr)
	}
	run.RunID = cmp.Or(p.RunID, run.RunID)
	run.ProjectID = p.ProjectID
	run.Trigger = p.Trigger
	run.RequestedProjectID = p.RequestedProjectID
	run.RequestedProjectIDs = p.RequestedProjectIDs
	run.RequestedAgentKinds = p.RequestedAgentKinds
	run.IncludeToolTraces = p.IncludeToolTraces
	run.EnrichReadPaths = p.EnrichReadPaths
	run.DiscoverWorkspaces = p.DiscoverWorkspaces
	run.Phase = p.Phase
	run.StartedAt = p.StartedAt
	run.FinishedAt = p.FinishedAt
	run.FilesScanned = p.FilesScanned
	run.FilesUnchanged = p.FilesUnchanged
	run.SessionsTouched = p.SessionsTouched
	run.ImportedQACount = p.ImportedQACount
	run.ImportedTraceCount = p.ImportedTraceCount
	run.EnrichedSessions = p.EnrichedSessions
	run.EnrichedTurnCount = p.EnrichedTurnCount
	run.DedupSkippedCount = p.DedupSkippedCount
	run.FilteredCount = p.FilteredCount
	run.MalformedCount = p.MalformedCount
	run.UnmatchedWorkspaceCount = p.UnmatchedWorkspaceCount
	run.DiscoveredRecordedCount = p.DiscoveredRecordedCount
	run.FailedSourceCount = p.FailedSourceCount
	run.TouchedProjectIDs = p.TouchedProjectIDs
	run.TouchedDatasetIDs = p.TouchedDatasetIDs
	run.Projects = p.Projects
	run.SourceErrors = p.SourceErrors
	return run, nil
}

// SaveHistoryImportRun inserts or updates an import batch/run receipt in ops_records.
func (s *UnifiedStore) SaveHistoryImportRun(ctx context.Context, run HistoryImportRun) (HistoryImportRun, error) {
	run.RunID = cmp.Or(strings.TrimSpace(run.RunID), rand.Text())
	run.ScopeID = cmp.Or(strings.TrimSpace(run.ScopeID), "global")
	run.Status = cmp.Or(strings.TrimSpace(run.Status), HistoryStatusRunning)
	if !validHistoryOpsStatus(run.Status) {
		return HistoryImportRun{}, ErrInvalidArgument
	}
	return writeValue(ctx, s, func(tx *sql.Tx) (HistoryImportRun, error) {
		now := NowUTCMicro()
		started := cmp.Or(strings.TrimSpace(run.StartedAt), now)
		phase := cmp.Or(strings.TrimSpace(run.Phase), run.Status)
		payload := historyRunPayload{
			RecordType:              "import_run",
			RunID:                   run.RunID,
			ProjectID:               strings.TrimSpace(run.ProjectID),
			Trigger:                 strings.TrimSpace(run.Trigger),
			RequestedProjectID:      strings.TrimSpace(run.RequestedProjectID),
			RequestedProjectIDs:     run.RequestedProjectIDs,
			RequestedAgentKinds:     run.RequestedAgentKinds,
			IncludeToolTraces:       run.IncludeToolTraces,
			EnrichReadPaths:         run.EnrichReadPaths,
			DiscoverWorkspaces:      run.DiscoverWorkspaces,
			Phase:                   phase,
			StartedAt:               started,
			FinishedAt:              strings.TrimSpace(run.FinishedAt),
			FilesScanned:            run.FilesScanned,
			FilesUnchanged:          run.FilesUnchanged,
			SessionsTouched:         run.SessionsTouched,
			ImportedQACount:         run.ImportedQACount,
			ImportedTraceCount:      run.ImportedTraceCount,
			EnrichedSessions:        run.EnrichedSessions,
			EnrichedTurnCount:       run.EnrichedTurnCount,
			DedupSkippedCount:       run.DedupSkippedCount,
			FilteredCount:           run.FilteredCount,
			MalformedCount:          run.MalformedCount,
			UnmatchedWorkspaceCount: run.UnmatchedWorkspaceCount,
			DiscoveredRecordedCount: run.DiscoveredRecordedCount,
			FailedSourceCount:       run.FailedSourceCount,
			TouchedProjectIDs:       run.TouchedProjectIDs,
			TouchedDatasetIDs:       run.TouchedDatasetIDs,
			Projects:                run.Projects,
			SourceErrors:            run.SourceErrors,
		}
		rawPayload, err := json.Marshal(payload)
		if err != nil {
			return HistoryImportRun{}, err
		}
		attempts := run.AttemptCount
		if attempts <= 0 {
			attempts = 1
		}
		id := "lh:run:" + run.RunID
		return queryRow(ctx, tx, scanHistoryImportRun,
			`INSERT INTO ops_records(id,kind,scope_id,subject_id,ref_id,status,error_code,attempt_count,schema_ver,payload_json,created_at,updated_at)
			 VALUES(?,?,?,?,?,?,?,?,1,?,?,?)
			 ON CONFLICT(id) DO UPDATE SET
			   scope_id=excluded.scope_id,
			   status=excluded.status,
			   error_code=excluded.error_code,
			   attempt_count=max(ops_records.attempt_count, excluded.attempt_count),
			   payload_json=excluded.payload_json,
			   updated_at=excluded.updated_at
			 RETURNING `+historyRunSelectCols,
			id, OpsKindLegacyHistory, run.ScopeID, historySubjectRunPrefix, run.RunID,
			run.Status, strings.TrimSpace(run.ErrorCode), attempts, string(rawPayload), now, now)
	})
}

// GetHistoryImportRun fetches one import run receipt by runID.
func (s *UnifiedStore) GetHistoryImportRun(ctx context.Context, runID string) (HistoryImportRun, error) {
	runID = strings.TrimSpace(runID)
	if err := requireIDs(runID); err != nil {
		return HistoryImportRun{}, err
	}
	return queryRow(ctx, s.Reader(), scanHistoryImportRun,
		`SELECT `+historyRunSelectCols+` FROM ops_records
		 WHERE kind=? AND subject_id=? AND ref_id=?`,
		OpsKindLegacyHistory, historySubjectRunPrefix, runID)
}

// LatestHistoryImportRuns lists recent import run receipts ordered by newest first.
// When filterScopeOrProject is non-empty, runs matching scope_id, project_id,
// requested_project_id, requested_project_ids, touched_project_ids, touched_dataset_ids,
// or projects[*].dataset_id/project_id are returned.
func (s *UnifiedStore) LatestHistoryImportRuns(ctx context.Context, filterScopeOrProject string, limit int) ([]HistoryImportRun, error) {
	filter := strings.TrimSpace(filterScopeOrProject)
	return queryList(ctx, s.Reader(), scanHistoryImportRun,
		`SELECT `+historyRunSelectCols+` FROM ops_records
		 WHERE kind=? AND subject_id=?
		   AND (?='' OR scope_id=?
		        OR coalesce(json_extract(payload_json,'$.project_id'),'')=?
		        OR coalesce(json_extract(payload_json,'$.requested_project_id'),'')=?
		        OR (json_type(payload_json,'$.requested_project_ids')='array'
		            AND EXISTS(SELECT 1 FROM json_each(payload_json,'$.requested_project_ids') WHERE value=?))
		        OR (json_type(payload_json,'$.touched_project_ids')='array'
		            AND EXISTS(SELECT 1 FROM json_each(payload_json,'$.touched_project_ids') WHERE value=?))
		        OR (json_type(payload_json,'$.touched_dataset_ids')='array'
		            AND EXISTS(SELECT 1 FROM json_each(payload_json,'$.touched_dataset_ids') WHERE value=?))
		        OR (json_type(payload_json,'$.projects')='array'
		            AND EXISTS(SELECT 1 FROM json_each(payload_json,'$.projects')
		                       WHERE json_extract(value,'$.dataset_id')=? OR json_extract(value,'$.project_id')=?)))
		 ORDER BY created_at DESC, id DESC LIMIT ?`,
		OpsKindLegacyHistory, historySubjectRunPrefix,
		filter, filter, filter, filter, filter, filter, filter, filter, filter, pageLimit(limit))
}

// LatestHistoryImportRunsForDataset lists recent import run receipts strictly scoped
// to the immutable datasetID (matching single-project scope_id, touched_dataset_ids,
// or multi-project run.projects[*].dataset_id so recreated projects with a new dataset_id
// never inherit stale runs while zero-new projects in a multi-project run still match).
func (s *UnifiedStore) LatestHistoryImportRunsForDataset(ctx context.Context, datasetID string, limit int) ([]HistoryImportRun, error) {
	ds := strings.TrimSpace(datasetID)
	if ds == "" {
		return s.LatestHistoryImportRuns(ctx, "", limit)
	}
	return queryList(ctx, s.Reader(), scanHistoryImportRun,
		`SELECT `+historyRunSelectCols+` FROM ops_records
		 WHERE kind=? AND subject_id=?
		   AND (scope_id=?
		        OR (scope_id='global' AND json_type(payload_json,'$.touched_dataset_ids')='array'
		            AND EXISTS(SELECT 1 FROM json_each(payload_json,'$.touched_dataset_ids') WHERE value=?))
		        OR (scope_id='global' AND json_type(payload_json,'$.projects')='array'
		            AND EXISTS(SELECT 1 FROM json_each(payload_json,'$.projects')
		                       WHERE json_extract(value,'$.dataset_id')=?)))
		 ORDER BY created_at DESC, id DESC LIMIT ?`,
		OpsKindLegacyHistory, historySubjectRunPrefix,
		ds, ds, ds, pageLimit(limit))
}

// RecoverStaleHistoryImports transitions orphaned 'running' historical import
// watermarks and run receipts (updated at or before cutoff, or all when cutoff=="")
// to 'interrupted' so crashes are directly inspectable in SQLite.
func (s *UnifiedStore) RecoverStaleHistoryImports(ctx context.Context, cutoff string) (watermarks, runs int, err error) {
	cutoff = strings.TrimSpace(cutoff)
	err = s.WriteTx(ctx, func(tx *sql.Tx) error {
		now := NowUTCMicro()
		wmCount, wmErr := execAffected(ctx, tx,
			`UPDATE ops_records
			 SET status=?, error_code=coalesce(nullif(error_code,''), ?),
			     payload_json=json_set(payload_json,'$.last_phase',?), updated_at=?
			 WHERE kind=? AND subject_id LIKE 'watermark:%' AND status=?
			   AND (?='' OR updated_at<=?)`,
			HistoryStatusInterrupted, HistoryStatusInterrupted, HistoryStatusInterrupted, now,
			OpsKindLegacyHistory, HistoryStatusRunning, cutoff, cutoff)
		if wmErr != nil {
			return wmErr
		}
		watermarks = int(wmCount)

		runCount, runErr := execAffected(ctx, tx,
			`UPDATE ops_records
			 SET status=?, error_code=coalesce(nullif(error_code,''), ?),
			     payload_json=json_set(payload_json,'$.phase',?,'$.finished_at',?), updated_at=?
			 WHERE kind=? AND subject_id=? AND status=?
			   AND (?='' OR updated_at<=?)`,
			HistoryStatusInterrupted, HistoryStatusInterrupted, HistoryStatusInterrupted, now, now,
			OpsKindLegacyHistory, historySubjectRunPrefix, HistoryStatusRunning, cutoff, cutoff)
		if runErr != nil {
			return runErr
		}
		runs = int(runCount)
		return nil
	})
	return
}

func normalizeHistoryStamp(raw, fallback string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fallback
	}
	if t, ok := ParseUTCMicro(raw); ok {
		return FormatUTCMicro(t)
	}
	normalized := strings.Replace(raw, " ", "T", 1)
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05.999999999", "2006-01-02T15:04:05"} {
		if t, err := time.Parse(layout, normalized); err == nil && !t.IsZero() {
			return FormatUTCMicro(t)
		}
	}
	return fallback
}

func normalizeHistoryWhitespace(text string) string {
	return strings.Join(strings.Fields(strings.ReplaceAll(text, "\r\n", "\n")), " ")
}

func historyQAFingerprints(question, answer string) (exactHash, unwrappedHash string) {
	normA := normalizeHistoryWhitespace(answer)
	normQ := normalizeHistoryWhitespace(question)
	exactHash = sha256HexString(normQ + "\x00" + normA)
	unwrappedQ := normalizeHistoryWhitespace(engine.UnwrapQAPrompt(question))
	unwrappedHash = sha256HexString(unwrappedQ + "\x00" + normA)
	return exactHash, unwrappedHash
}

func canonicalTraceFieldJSON(val any) string {
	if val == nil {
		return ""
	}
	switch v := val.(type) {
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return ""
		}
		var parsed any
		if json.Unmarshal([]byte(trimmed), &parsed) == nil {
			if raw, err := json.Marshal(parsed); err == nil {
				return string(raw)
			}
		}
		return normalizeHistoryWhitespace(trimmed)
	case json.RawMessage:
		var parsed any
		if json.Unmarshal(v, &parsed) == nil {
			if raw, err := json.Marshal(parsed); err == nil {
				return string(raw)
			}
		}
		return normalizeHistoryWhitespace(string(v))
	default:
		if raw, err := json.Marshal(v); err == nil {
			return string(raw)
		}
		return fmt.Sprint(v)
	}
}

func historyTraceFingerprint(toolName string, params, result any, errMsg string) string {
	normTool := strings.ToLower(strings.TrimSpace(toolName))
	normParams := canonicalTraceFieldJSON(params)
	normResult := canonicalTraceFieldJSON(result)
	normErr := normalizeHistoryWhitespace(errMsg)
	return sha256HexString(normTool + "\x00" + normParams + "\x00" + normResult + "\x00" + normErr)
}

func unpackStoredMessageContent(payloadJSON string) map[string]any {
	var top map[string]any
	if json.Unmarshal([]byte(payloadJSON), &top) != nil || top == nil {
		return nil
	}
	switch inner := top["content"].(type) {
	case map[string]any:
		return inner
	case string:
		var nested map[string]any
		if json.Unmarshal([]byte(inner), &nested) == nil && nested != nil {
			return nested
		}
	}
	return top
}

func mapStringField(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

func firstMapValue(m map[string]any, keys ...string) any {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			return v
		}
	}
	return nil
}

// HistoryTurnIdentity returns the deterministic Tier-1 identity strings and
// Tier-2 content hashes for one historical QA turn, shared between read-only
// scan preview and atomic import.
func HistoryTurnIdentity(turn HistoryTurnInput, idx int) (turnIdent, rawMsgID, exactHash, cleanHash string) {
	exactHash, cleanHash = historyQAFingerprints(turn.Question, turn.Answer)
	turnOrder := turn.TurnIndex
	if turnOrder == 0 && idx > 0 {
		turnOrder = idx
	}
	rawMsgID = strings.TrimSpace(turn.MessageID)
	turnIdent = cmp.Or(rawMsgID, strings.TrimSpace(turn.TurnID), fmt.Sprintf("turn:%d:%s", turnOrder, exactHash[:16]))
	return turnIdent, rawMsgID, exactHash, cleanHash
}

// HistoryTier1Row describes one existing message row in (dataset_id, session_id)
// for deterministic Tier-1 identity matching shared by scan and import.
type HistoryTier1Row struct {
	RowID         int64
	AgentID       string
	Kind          string
	ArchiveState  string
	CaptureKey    string
	NativeIdemKey string
	MessageID     string
	ReadPaths     []string
}

// HistoryTier1Matcher resolves an incoming historical QA turn to a unique
// existing available row_id within the exact same (dataset_id, session_id, agent_id)
// via Tier-1 keys only (capture_key, liveHookKey, native_idem_key, meta_json.message_id).
// Ambiguous (>1 row), cross-agent, tombstoned (deleted), and Tier-2 hash matches
// are strictly excluded.
type HistoryTier1Matcher struct {
	datasetID string
	sessionID string
	agentID   string
	byKey     map[string][]int64
	byMsgID   map[string][]int64
	rowsByID  map[int64]HistoryTier1Row
}

// NewHistoryTier1Matcher builds a deterministic Tier-1 matcher scoped strictly
// to available capture_qa rows matching (datasetID, sessionID, agentID).
func NewHistoryTier1Matcher(datasetID, sessionID, agentID string, rows []HistoryTier1Row) *HistoryTier1Matcher {
	m := &HistoryTier1Matcher{
		datasetID: strings.TrimSpace(datasetID),
		sessionID: strings.TrimSpace(sessionID),
		agentID:   strings.TrimSpace(agentID),
		byKey:     make(map[string][]int64),
		byMsgID:   make(map[string][]int64),
		rowsByID:  make(map[int64]HistoryTier1Row),
	}
	appendUnique := func(dst map[string][]int64, key string, rowID int64) {
		key = strings.TrimSpace(key)
		if key == "" || rowID <= 0 {
			return
		}
		if !slices.Contains(dst[key], rowID) {
			dst[key] = append(dst[key], rowID)
		}
	}
	for _, r := range rows {
		if r.RowID <= 0 || r.Kind != "capture_qa" || r.ArchiveState != "available" {
			continue
		}
		if strings.TrimSpace(r.AgentID) != m.agentID {
			continue
		}
		m.rowsByID[r.RowID] = r
		appendUnique(m.byKey, r.CaptureKey, r.RowID)
		appendUnique(m.byKey, r.NativeIdemKey, r.RowID)
		appendUnique(m.byMsgID, r.MessageID, r.RowID)
	}
	return m
}

// MatchUniqueQA returns the single available capture_qa row_id matching the
// Tier-1 keys for (turnIdent, rawMsgID), or unique=false if 0 or >1 rows match.
func (m *HistoryTier1Matcher) MatchUniqueQA(turnIdent, rawMsgID string) (rowID int64, existingReadPaths []string, unique bool) {
	if m == nil || m.datasetID == "" || m.sessionID == "" || m.agentID == "" {
		return 0, nil, false
	}
	turnIdent = strings.TrimSpace(turnIdent)
	rawMsgID = strings.TrimSpace(rawMsgID)
	if turnIdent == "" && rawMsgID == "" {
		return 0, nil, false
	}
	ck := historyTupleDigest("legacy_history", m.datasetID, m.agentID, m.sessionID, "capture_qa", turnIdent)
	liveCK := ""
	if rawMsgID != "" {
		liveCK = historyTupleDigest(m.agentID, m.datasetID, m.sessionID, "capture_qa", rawMsgID)
	}

	var matched int64
	ambiguous := false
	consider := func(ids []int64) {
		for _, id := range ids {
			if id <= 0 {
				continue
			}
			if matched == 0 {
				matched = id
			} else if matched != id {
				ambiguous = true
				return
			}
		}
	}
	consider(m.byKey[ck])
	if !ambiguous && liveCK != "" {
		consider(m.byKey[liveCK])
	}
	if !ambiguous && rawMsgID != "" {
		consider(m.byMsgID[rawMsgID])
	}
	if !ambiguous && turnIdent != "" && turnIdent != rawMsgID {
		consider(m.byMsgID[turnIdent])
	}
	if ambiguous || matched == 0 {
		return 0, nil, false
	}
	row, ok := m.rowsByID[matched]
	if !ok {
		return 0, nil, false
	}
	return matched, row.ReadPaths, true
}

// HasNewReadPaths reports whether incoming contains at least one valid path
// not already present in existing and existing still has capacity below MaxTurnReadPaths.
func HasNewReadPaths(existing, incoming []string) bool {
	if len(incoming) == 0 || len(existing) >= MaxTurnReadPaths {
		return false
	}
	seen := make(map[string]struct{}, len(existing))
	for _, p := range existing {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			seen[trimmed] = struct{}{}
		}
	}
	for _, p := range incoming {
		trimmed := strings.TrimSpace(p)
		if !ValidRepoRelativePath(trimmed) || hooks.IsSensitiveCapturePath(trimmed) {
			continue
		}
		if _, exists := seen[trimmed]; !exists {
			return true
		}
	}
	return false
}

// DecodeJSONStringSlice parses a JSON array of strings (e.g. from json_extract).
func DecodeJSONStringSlice(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "[]" || raw == "null" {
		return nil
	}
	var out []string
	if json.Unmarshal([]byte(raw), &out) != nil {
		return nil
	}
	return out
}

func extractMetaStringSlice(raw any) []string {
	switch v := raw.(type) {
	case []string:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if trimmed := strings.TrimSpace(item); trimmed != "" && !slices.Contains(out, trimmed) {
				out = append(out, trimmed)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				if trimmed := strings.TrimSpace(s); trimmed != "" && !slices.Contains(out, trimmed) {
					out = append(out, trimmed)
				}
			}
		}
		return out
	default:
		return nil
	}
}

func extractMetaInt(raw any) int {
	switch v := raw.(type) {
	case float64:
		if v > 0 {
			return int(v)
		}
	case int:
		if v > 0 {
			return v
		}
	case int64:
		if v > 0 {
			return int(v)
		}
	case json.Number:
		if n, err := v.Int64(); err == nil && n > 0 {
			return int(n)
		}
	}
	return 0
}

func mergeBoundedReadPathList(existing, incoming []string) (merged, newlyAdded []string, overflow int) {
	merged = make([]string, 0, min(MaxTurnReadPaths, len(existing)+len(incoming)))
	seen := make(map[string]struct{}, len(existing)+len(incoming))
	for _, p := range existing {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" {
			continue
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		if len(merged) < MaxTurnReadPaths {
			merged = append(merged, trimmed)
		}
	}
	for _, p := range incoming {
		trimmed := strings.TrimSpace(p)
		if !ValidRepoRelativePath(trimmed) || hooks.IsSensitiveCapturePath(trimmed) {
			continue
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		if len(merged) < MaxTurnReadPaths {
			merged = append(merged, trimmed)
			newlyAdded = append(newlyAdded, trimmed)
		} else {
			overflow++
		}
	}
	return merged, newlyAdded, overflow
}

// MergeMessageReadPathsTx atomically unions read_paths / post_error_read_paths /
// subagent_read_paths / read_paths_truncated into an existing available message's
// meta_json without modifying capture_phase, extract_phase, delivery_purpose, or
// updated_at, and appends newly added paths to search_chunks + search_fts when
// QA chunks exist for rowID.
func MergeMessageReadPathsTx(
	ctx context.Context,
	tx *sql.Tx,
	datasetID string,
	rowID int64,
	readPaths, postErrorPaths []string,
	extraTruncated int,
	subagentPaths []string,
) (addedPaths []string, changed bool, err error) {
	datasetID = strings.TrimSpace(datasetID)
	if tx == nil || datasetID == "" || rowID <= 0 {
		return nil, false, ErrInvalidArgument
	}
	if len(readPaths) == 0 && len(postErrorPaths) == 0 && extraTruncated <= 0 && len(subagentPaths) == 0 {
		return nil, false, nil
	}

	var metaRaw string
	err = tx.QueryRowContext(ctx,
		`SELECT coalesce(meta_json,'{}') FROM messages WHERE row_id=? AND dataset_id=? AND archive_state='available'`,
		rowID, datasetID).Scan(&metaRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}

	var meta map[string]any
	if strings.TrimSpace(metaRaw) != "" {
		_ = json.Unmarshal([]byte(metaRaw), &meta)
	}
	if meta == nil {
		meta = make(map[string]any)
	}

	existingRead := extractMetaStringSlice(meta["read_paths"])
	existingPostErr := extractMetaStringSlice(meta["post_error_read_paths"])
	existingSubagent := extractMetaStringSlice(meta["subagent_read_paths"])
	existingTrunc := extractMetaInt(meta["read_paths_truncated"])

	mergedRead, addedRead, readOverflow := mergeBoundedReadPathList(existingRead, readPaths)
	mergedSubagent, addedSubagent, subOverflow := mergeBoundedReadPathList(existingSubagent, subagentPaths)

	// Only mark a path as post_error_read_paths if it was newly added in this merge
	// (never retroactively re-label a path that was already read before an error).
	addedReadSet := make(map[string]struct{}, len(addedRead))
	for _, p := range addedRead {
		addedReadSet[p] = struct{}{}
	}
	var candidatePostErr []string
	for _, p := range postErrorPaths {
		trimmed := strings.TrimSpace(p)
		if _, isNew := addedReadSet[trimmed]; isNew {
			candidatePostErr = append(candidatePostErr, trimmed)
		}
	}
	mergedPostErr, addedPostErr, _ := mergeBoundedReadPathList(existingPostErr, candidatePostErr)

	totalTrunc := max(existingTrunc, readOverflow+subOverflow+max(0, extraTruncated))
	if len(addedRead) == 0 && len(addedSubagent) == 0 && len(addedPostErr) == 0 && totalTrunc == existingTrunc {
		return nil, false, nil
	}

	if len(mergedRead) > 0 {
		meta["read_paths"] = mergedRead
	}
	if len(mergedPostErr) > 0 {
		meta["post_error_read_paths"] = mergedPostErr
	}
	if len(mergedSubagent) > 0 {
		meta["subagent_read_paths"] = mergedSubagent
	}
	if totalTrunc > 0 {
		meta["read_paths_truncated"] = totalTrunc
	}

	updatedMeta, err := json.Marshal(meta)
	if err != nil {
		return nil, false, err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE messages SET meta_json=? WHERE row_id=? AND dataset_id=? AND archive_state='available'`,
		string(updatedMeta), rowID, datasetID); err != nil {
		return nil, false, err
	}

	addedPaths = make([]string, 0, len(addedRead)+len(addedSubagent))
	addedPaths = append(addedPaths, addedRead...)
	for _, p := range addedSubagent {
		if !slices.Contains(addedPaths, p) {
			addedPaths = append(addedPaths, p)
		}
	}
	if len(addedPaths) > 0 {
		if err := engine.AppendQASearchPhrasesTx(ctx, tx, datasetID, rowID, addedPaths); err != nil {
			return nil, false, err
		}
	}
	return addedPaths, true, nil
}

// ImportHistoricalSessionBatch atomically deduplicates and persists a batch of
// historical conversation Q&A turns and tool traces into Unified Schema v31 as
// archive_only records, indexes top-level/btw Q&A into search_chunks + search_fts,
// recomputes the session summary, and commits the source watermark in one WriteTx.
func (s *UnifiedStore) ImportHistoricalSessionBatch(ctx context.Context, in HistorySessionBatchInput) (HistorySessionBatchResult, error) {
	datasetID := strings.TrimSpace(in.DatasetID)
	sessionID := strings.TrimSpace(in.SessionID)
	agentKind := normalizeHistoryAgentKind(in.AgentKind)
	if err := requireIDs(datasetID, sessionID, agentKind); err != nil {
		return HistorySessionBatchResult{}, err
	}
	res := HistorySessionBatchResult{
		DatasetID: datasetID,
		ProjectID: strings.TrimSpace(in.ProjectID),
		SessionID: sessionID,
	}

	parentID := strings.TrimSpace(in.ParentSessionID)
	subagentRole := strings.TrimSpace(in.SubagentRole)
	if parentID == sessionID {
		parentID, subagentRole = "", ""
	}

	var unboundErr error
	txErr := s.WriteTx(ctx, func(tx *sql.Tx) error {
		now := NowUTCMicro()

		// 1. Validate target project in WriteTx.
		var proj Project
		var kind string
		var protectedFlag int
		err := tx.QueryRowContext(ctx,
			`SELECT id, name, dataset_name, kind, status, is_protected
			 FROM projects WHERE dataset_id=?`, datasetID).
			Scan(&proj.ID, &proj.Name, &proj.DatasetName, &kind, &proj.Status, &protectedFlag)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		proj.DatasetID = datasetID
		if kind != "project" || protectedFlag != 0 || isProtectedProject(proj) {
			return ErrProjectProtected
		}
		if res.ProjectID != "" && res.ProjectID != proj.ID {
			return ErrConflict
		}
		res.ProjectID = proj.ID

		if proj.Status != "active" {
			res.AbortedUnbind = true
			unboundErr = fmt.Errorf("project %q is %s: %w", proj.ID, proj.Status, ErrConflict)
			if in.Watermark != nil {
				wm := *in.Watermark
				wm.DatasetID = datasetID
				wm.ProjectID = proj.ID
				wm.AgentKind = cmp.Or(strings.TrimSpace(wm.AgentKind), agentKind)
				wm.SessionID = cmp.Or(strings.TrimSpace(wm.SessionID), sessionID)
				wm.Status = HistoryStatusAbortedUnbind
				wm.ErrorCode = cmp.Or(strings.TrimSpace(wm.ErrorCode), "project_unbound")
				wm.LastPhase = HistoryStatusAbortedUnbind
				savedWM, wmErr := upsertHistoryWatermarkTx(ctx, tx, wm, now)
				if wmErr != nil {
					return wmErr
				}
				res.Watermark = &savedWM
			}
			// Commit the aborted_unbind watermark receipt cleanly before returning unboundErr.
			return nil
		}

		// 2. Preload existing sessions and messages for (dataset_id, session_id).
		type existingSessionRow struct {
			agentID, userID, status, parentID, role string
		}
		existingSessions, err := queryOptionalList(ctx, tx,
			`SELECT agent_id, user_id, status, parent_session_id, subagent_role
			 FROM sessions WHERE dataset_id=? AND session_id=?
			 ORDER BY (status<>'deleted') DESC, updated_at DESC`,
			func(row scanner) (r existingSessionRow, scanErr error) {
				scanErr = row.Scan(&r.agentID, &r.userID, &r.status, &r.parentID, &r.role)
				return
			}, datasetID, sessionID)
		if err != nil {
			return err
		}

		type existingMsgRow struct {
			rowID         int64
			agentID       string
			userID        string
			kind          string
			archiveState  string
			captureKey    string
			nativeIdemKey string
			messageID     string
			readPathsRaw  string
			payloadJSON   string
			eventAt       string
		}
		existingMsgs, err := queryOptionalList(ctx, tx,
			`SELECT row_id, agent_id, user_id, kind, archive_state, capture_key, native_idem_key,
			        coalesce(json_extract(meta_json,'$.message_id'),''),
			        coalesce(json_extract(meta_json,'$.read_paths'),'[]'),
			        payload_json, event_at
			 FROM messages WHERE dataset_id=? AND session_id=?
			 ORDER BY row_id ASC`,
			func(row scanner) (r existingMsgRow, scanErr error) {
				scanErr = row.Scan(&r.rowID, &r.agentID, &r.userID, &r.kind, &r.archiveState,
					&r.captureKey, &r.nativeIdemKey, &r.messageID, &r.readPathsRaw, &r.payloadJSON, &r.eventAt)
				return
			}, datasetID, sessionID)
		if err != nil {
			return err
		}

		// 3. Tombstone check: if session was erased by user, never resurrect it.
		hasDeleted := false
		hasLiveOrAvailable := false
		for _, m := range existingMsgs {
			if m.archiveState == "deleted" {
				hasDeleted = true
			} else if m.archiveState == "available" {
				hasLiveOrAvailable = true
			}
		}
		if !hasDeleted {
			for _, sess := range existingSessions {
				if sess.status == "deleted" {
					hasDeleted = true
				} else {
					hasLiveOrAvailable = true
				}
			}
		}
		if hasDeleted && !hasLiveOrAvailable {
			res.TombstoneSkipped = true
			res.DedupSkippedCount = len(in.Turns) + len(in.Traces)
			if in.Watermark != nil {
				wm := *in.Watermark
				wm.DatasetID = datasetID
				wm.ProjectID = proj.ID
				wm.AgentKind = cmp.Or(normalizeHistoryAgentKind(wm.AgentKind), agentKind)
				wm.SessionID = cmp.Or(strings.TrimSpace(wm.SessionID), sessionID)
				wm.Tombstoned = true
				wm.Status = cmp.Or(strings.TrimSpace(wm.Status), HistoryStatusCommitted)
				if in.AccumulateWatermarkCounts {
					wm.DedupSkippedCount += res.DedupSkippedCount
				}
				savedWM, wmErr := upsertHistoryWatermarkTx(ctx, tx, wm, now)
				if wmErr != nil {
					return wmErr
				}
				res.Watermark = &savedWM
			}
			return nil
		}

		// 4. Resolve non-empty (agent_id, user_id) and active-session preservation flag.
		var agentID, userID string
		var storedParent, storedRole string
		wasActiveLiveSession := false
		for _, sess := range existingSessions {
			if sess.status == "deleted" {
				continue
			}
			if agentID == "" && strings.TrimSpace(sess.agentID) != "" && strings.TrimSpace(sess.userID) != "" {
				agentID = strings.TrimSpace(sess.agentID)
				userID = strings.TrimSpace(sess.userID)
				wasActiveLiveSession = sess.status == "active"
			}
			if storedParent == "" && strings.TrimSpace(sess.parentID) != "" && strings.TrimSpace(sess.parentID) != sessionID {
				storedParent = strings.TrimSpace(sess.parentID)
			}
			if storedRole == "" && strings.TrimSpace(sess.role) != "" {
				storedRole = strings.TrimSpace(sess.role)
			}
		}
		if agentID == "" || userID == "" {
			for _, m := range existingMsgs {
				if m.archiveState != "deleted" && strings.TrimSpace(m.agentID) != "" && strings.TrimSpace(m.userID) != "" {
					agentID = strings.TrimSpace(m.agentID)
					userID = strings.TrimSpace(m.userID)
					break
				}
			}
		}

		effectiveParent := cmp.Or(parentID, storedParent)
		effectiveRole := cmp.Or(subagentRole, storedRole)
		if effectiveParent == sessionID {
			effectiveParent, effectiveRole = "", ""
		}

		// If this is a new child subagent whose parent session already exists in DB,
		// inherit the parent's (agent_id, user_id) so RecomputeSessionSummaryTx links them.
		if (agentID == "" || userID == "") && effectiveParent != "" {
			var pAgent, pUser string
			pErr := tx.QueryRowContext(ctx,
				`SELECT agent_id, user_id FROM sessions
				 WHERE dataset_id=? AND session_id=? AND status<>'deleted' AND agent_id<>'' AND user_id<>''
				 ORDER BY updated_at DESC LIMIT 1`,
				datasetID, effectiveParent).Scan(&pAgent, &pUser)
			if pErr == nil {
				agentID, userID = strings.TrimSpace(pAgent), strings.TrimSpace(pUser)
			} else if !errors.Is(pErr, sql.ErrNoRows) {
				return pErr
			}
		}

		if agentID == "" || userID == "" {
			explicitAgent := strings.TrimSpace(in.AgentID)
			explicitUser := strings.TrimSpace(in.UserID)
			if explicitAgent != "" && explicitUser != "" {
				agentID, userID = explicitAgent, explicitUser
			} else {
				activeAgents, agErr := queryOptionalList(ctx, tx,
					`SELECT id, principal_id FROM agents
					 WHERE kind=? AND archived=0 AND trim(retired_at)=''
					 ORDER BY id ASC LIMIT 2`,
					readGatewayPair, agentKind)
				if agErr != nil {
					return agErr
				}
				if len(activeAgents) == 1 {
					agentID = cmp.Or(explicitAgent, strings.TrimSpace(activeAgents[0][0]))
					userID = cmp.Or(explicitUser, strings.TrimSpace(activeAgents[0][1]), agentID)
				} else {
					agentID = cmp.Or(explicitAgent, agentKind)
					userID = cmp.Or(explicitUser, HistoryLocalUserID)
				}
			}
		}
		res.AgentID, res.UserID = agentID, userID

		// 5. Build 2-Tier deduplication indexes across existing session messages.
		// Pre-exclude existing rows that already match an incoming item by Tier-1 identity
		// so Tier-2 content counts strictly reflect unmatched live/cross-channel rows.
		incomingCaptureKeys := make(map[string]bool, len(in.Turns)*2+len(in.Traces)*2)
		incomingMsgIDs := make(map[[2]string]bool, len(in.Turns)*2+len(in.Traces)*2)
		for idx, turn := range in.Turns {
			if strings.TrimSpace(turn.Question) == "" && strings.TrimSpace(turn.Answer) == "" {
				continue
			}
			exactH, _ := historyQAFingerprints(turn.Question, turn.Answer)
			turnOrder := turn.TurnIndex
			if turnOrder == 0 && idx > 0 {
				turnOrder = idx
			}
			rawMsgID := strings.TrimSpace(turn.MessageID)
			turnIdent := cmp.Or(rawMsgID, strings.TrimSpace(turn.TurnID), fmt.Sprintf("turn:%d:%s", turnOrder, exactH[:16]))
			ck := historyTupleDigest("legacy_history", datasetID, agentID, sessionID, "capture_qa", turnIdent)
			incomingCaptureKeys[ck] = true
			incomingMsgIDs[[2]string{"capture_qa", turnIdent}] = true
			if rawMsgID != "" {
				incomingCaptureKeys[historyTupleDigest(agentID, datasetID, sessionID, "capture_qa", rawMsgID)] = true
				incomingMsgIDs[[2]string{"capture_qa", rawMsgID}] = true
			}
		}
		for idx, tr := range in.Traces {
			toolName := strings.TrimSpace(tr.ToolName)
			if toolName == "" {
				continue
			}
			callID := strings.TrimSpace(tr.CallID)
			rawMsgID := strings.TrimSpace(tr.MessageID)
			if callID == "" && strings.HasPrefix(rawMsgID, "tool:") {
				callID = strings.TrimSpace(strings.TrimPrefix(rawMsgID, "tool:"))
			}
			traceFP := historyTraceFingerprint(toolName, tr.Params, tr.Result, tr.Error)
			traceIdent := rawMsgID
			if traceIdent == "" {
				if callID != "" {
					traceIdent = "tool:" + callID
				} else {
					traceIdent = fmt.Sprintf("trace:%d:%s", idx, traceFP[:16])
				}
			}
			ck := historyTupleDigest("legacy_history", datasetID, agentID, sessionID, "capture_trace", traceIdent)
			incomingCaptureKeys[ck] = true
			incomingMsgIDs[[2]string{"capture_trace", traceIdent}] = true
			if rawMsgID != "" || callID != "" {
				liveMsgID := cmp.Or(rawMsgID, "tool:"+callID)
				incomingCaptureKeys[historyTupleDigest(agentID, datasetID, sessionID, "capture_trace", liveMsgID)] = true
				incomingMsgIDs[[2]string{"capture_trace", liveMsgID}] = true
			}
		}

		seenCaptureKeys := make(map[string]bool, len(existingMsgs))
		seenNativeIdem := make(map[[2]string]bool, len(existingMsgs))
		seenMessageIDs := make(map[[2]string]bool, len(existingMsgs))
		seenTraceCallIDs := make(map[string]bool)
		existingQACounts := make(map[string]int)
		existingTraceCounts := make(map[string]int)

		for _, m := range existingMsgs {
			tier1Matched := false
			if m.captureKey != "" {
				seenCaptureKeys[m.captureKey] = true
				tier1Matched = tier1Matched || incomingCaptureKeys[m.captureKey]
			}
			if m.nativeIdemKey != "" {
				seenNativeIdem[[2]string{m.kind, m.nativeIdemKey}] = true
				tier1Matched = tier1Matched || incomingCaptureKeys[m.nativeIdemKey]
			}
			if m.messageID != "" {
				seenMessageIDs[[2]string{m.kind, m.messageID}] = true
				tier1Matched = tier1Matched || incomingMsgIDs[[2]string{m.kind, m.messageID}]
				if m.kind == "capture_trace" {
					if callID, ok := strings.CutPrefix(m.messageID, "tool:"); ok && strings.TrimSpace(callID) != "" {
						seenTraceCallIDs[strings.TrimSpace(callID)] = true
					}
				}
			}
			if m.archiveState == "deleted" || tier1Matched {
				continue
			}
			body := unpackStoredMessageContent(m.payloadJSON)
			if body == nil {
				continue
			}
			switch m.kind {
			case "capture_qa":
				q := mapStringField(body, "question")
				a := mapStringField(body, "answer")
				exactH, cleanH := historyQAFingerprints(q, a)
				existingQACounts[exactH]++
				if cleanH != exactH {
					existingQACounts[cleanH]++
				}
			case "capture_trace":
				if cid := strings.TrimSpace(mapStringField(body, "call_id", "tool_call_id", "id")); cid != "" {
					seenTraceCallIDs[cid] = true
				}
				tool := mapStringField(body, "origin_function", "tool_name")
				params := firstMapValue(body, "method_params", "tool_input", "params", "arguments")
				ret := firstMapValue(body, "method_return_value", "result", "output", "tool_output")
				errText := mapStringField(body, "error_message")
				existingTraceCounts[historyTraceFingerprint(tool, params, ret, errText)]++
			}
		}

		captureKeyExistsGlobal := func(key string) (bool, error) {
			if key == "" {
				return false, nil
			}
			if seenCaptureKeys[key] {
				return true, nil
			}
			return queryScalar[bool](ctx, tx, `SELECT EXISTS(SELECT 1 FROM messages WHERE capture_key=?)`, key)
		}

		existingRowIDs := make(map[int64]bool, len(existingMsgs))
		tier1Rows := make([]HistoryTier1Row, 0, len(existingMsgs))
		for _, m := range existingMsgs {
			existingRowIDs[m.rowID] = true
			tier1Rows = append(tier1Rows, HistoryTier1Row{
				RowID:         m.rowID,
				AgentID:       m.agentID,
				Kind:          m.kind,
				ArchiveState:  m.archiveState,
				CaptureKey:    m.captureKey,
				NativeIdemKey: m.nativeIdemKey,
				MessageID:     m.messageID,
				ReadPaths:     DecodeJSONStringSlice(m.readPathsRaw),
			})
		}
		tier1Matcher := NewHistoryTier1Matcher(datasetID, sessionID, agentID, tier1Rows)

		isIndexableSession := (effectiveParent == "" && effectiveRole == "") || strings.EqualFold(effectiveRole, "btw")
		sessionTitle := strings.TrimSpace(in.Title)
		sessionAux := strings.TrimSpace(in.AuxiliaryKind)

		// 6. Insert non-deduplicated historical QA turns and index top-level / btw QAs.
		for idx, turn := range in.Turns {
			if strings.TrimSpace(turn.Question) == "" && strings.TrimSpace(turn.Answer) == "" {
				continue
			}
			turnIdent, rawMsgID, exactH, cleanH := HistoryTurnIdentity(turn, idx)
			captureKey := historyTupleDigest("legacy_history", datasetID, agentID, sessionID, "capture_qa", turnIdent)
			liveHookKey := ""
			if rawMsgID != "" {
				liveHookKey = historyTupleDigest(agentID, datasetID, sessionID, "capture_qa", rawMsgID)
			}

			// Tier 1 check: capture_key (historical or live-hook), native_idem_key, or meta_json.message_id.
			tier1Dup := seenCaptureKeys[captureKey] ||
				(liveHookKey != "" && seenCaptureKeys[liveHookKey]) ||
				seenNativeIdem[[2]string{"capture_qa", captureKey}] ||
				(liveHookKey != "" && seenNativeIdem[[2]string{"capture_qa", liveHookKey}]) ||
				(rawMsgID != "" && seenMessageIDs[[2]string{"capture_qa", rawMsgID}]) ||
				seenMessageIDs[[2]string{"capture_qa", turnIdent}]
			dup := tier1Dup
			if !dup {
				globalCollision, gErr := captureKeyExistsGlobal(captureKey)
				if gErr != nil {
					return gErr
				}
				dup = globalCollision
			}
			// Tier 2 check: canonical QA content hash within the same session.
			if !dup {
				if existingQACounts[exactH] > 0 {
					existingQACounts[exactH]--
					if cleanH != exactH && existingQACounts[cleanH] > 0 {
						existingQACounts[cleanH]--
					}
					dup = true
				} else if existingQACounts[cleanH] > 0 {
					existingQACounts[cleanH]--
					dup = true
				}
			}
			if dup {
				res.DedupSkippedCount++
				// H2 Enrich-on-Dedup: strictly limited to a unique Tier-1 available
				// capture_qa row_id within the exact same (dataset_id, session_id, agent_id).
				// Tier-2 hash hits, cross-dataset collisions, and tombstones are never enriched.
				if tier1Dup && (len(turn.ReadPaths) > 0 || turn.ReadPathsTruncated > 0) {
					if matchedRowID, _, unique := tier1Matcher.MatchUniqueQA(turnIdent, rawMsgID); unique {
						_, changed, enrichErr := MergeMessageReadPathsTx(
							ctx, tx, datasetID, matchedRowID,
							turn.ReadPaths, turn.PostErrorReadPaths, turn.ReadPathsTruncated, nil,
						)
						if enrichErr != nil {
							return enrichErr
						}
						if changed {
							res.EnrichedTurnCount++
						}
					}
				}
				continue
			}

			eventAt := normalizeHistoryStamp(cmp.Or(turn.EventAt, turn.PromptAt), now)
			contextDate := strings.TrimSpace(turn.ContextDate)
			if contextDate == "" {
				contextDate = LocalCalendarDate(cmp.Or(turn.PromptAt, turn.EventAt, eventAt), time.Local)
			}
			if contextDate == "" {
				contextDate = time.Now().Format(time.DateOnly)
			}
			turnAux := cmp.Or(strings.TrimSpace(turn.AuxiliaryKind), sessionAux)
			shouldIndexQA := isIndexableSession && turnAux == ""
			entryID := ""
			if shouldIndexQA {
				entryID = "lh_" + captureKey[:32]
			}

			contentMap := make(map[string]any, len(turn.ExtraContent)+6)
			maps.Copy(contentMap, turn.ExtraContent)
			contentMap["question"] = turn.Question
			contentMap["answer"] = turn.Answer
			contentMap["agent_id"] = agentID
			contentMap["session_id"] = sessionID
			contentMap["time"] = eventAt
			if strings.TrimSpace(turn.PromptAt) != "" {
				contentMap["prompt_time"] = strings.TrimSpace(turn.PromptAt)
			}
			if strings.TrimSpace(turn.TurnID) != "" {
				contentMap["turn_id"] = strings.TrimSpace(turn.TurnID)
			}

			extMeta := make(map[string]any, len(turn.ExtraMeta)+4)
			maps.Copy(extMeta, turn.ExtraMeta)
			extMeta["agent_id"] = agentID
			extMeta["agent_kind"] = agentKind
			if effectiveParent != "" {
				extMeta["parent_session_id"] = effectiveParent
			}
			if effectiveRole != "" {
				extMeta["subagent_role"] = effectiveRole
			}

			payloadEnvelope := map[string]any{
				"content": contentMap,
				"source_meta": map[string]any{
					"session_id":        sessionID,
					"context_date":      contextDate,
					"external_metadata": extMeta,
				},
				"user_id":         userID,
				"extract_mode":    "default",
				"idempotency_key": captureKey,
			}
			rawPayload, mErr := json.Marshal(payloadEnvelope)
			if mErr != nil {
				return mErr
			}
			payloadStr := string(rawPayload)
			payloadSHA := sha256HexString(payloadStr)

			archiveTitle := cmp.Or(sessionTitle, engine.CleanQATitle(turn.Question))
			storedMsgID := cmp.Or(rawMsgID, turnIdent)
			metaObj := map[string]any{
				"capture_origin":        CaptureOriginHistoryImport,
				"message_id":            storedMsgID,
				"qa_hash":               exactH,
				"payload_sha256":        payloadSHA,
				"content_hash":          payloadSHA,
				"context_date":          contextDate,
				"archive_title":         archiveTitle,
				"archive_parent_id":     effectiveParent,
				"archive_subagent_role": effectiveRole,
			}
			if cleanH != exactH {
				metaObj["qa_clean_hash"] = cleanH
			}
			mergedRead, _, readOverflow := mergeBoundedReadPathList(nil, turn.ReadPaths)
			var mergedPostErr []string
			if len(mergedRead) > 0 && len(turn.PostErrorReadPaths) > 0 {
				readSet := make(map[string]struct{}, len(mergedRead))
				for _, p := range mergedRead {
					readSet[p] = struct{}{}
				}
				var filteredPost []string
				for _, p := range turn.PostErrorReadPaths {
					if trimmed := strings.TrimSpace(p); trimmed != "" {
						if _, ok := readSet[trimmed]; ok {
							filteredPost = append(filteredPost, trimmed)
						}
					}
				}
				mergedPostErr, _, _ = mergeBoundedReadPathList(nil, filteredPost)
			}
			totalTrunc := readOverflow + max(0, turn.ReadPathsTruncated)
			if len(mergedRead) > 0 {
				metaObj["read_paths"] = mergedRead
			}
			if len(mergedPostErr) > 0 {
				metaObj["post_error_read_paths"] = mergedPostErr
			}
			if totalTrunc > 0 {
				metaObj["read_paths_truncated"] = totalTrunc
			}
			rawMeta, mErr := json.Marshal(metaObj)
			if mErr != nil {
				return mErr
			}

			rowID, insErr := queryScalar[int64](ctx, tx,
				`INSERT INTO messages(
					task_id,entry_id,capture_key,native_idem_key,dataset_id,project_id,session_id,agent_id,user_id,
					kind,delivery_purpose,archive_state,auxiliary_kind,capture_phase,extract_phase,session_end_phase,
					extract_result_unknown,extract_batch_id,extract_attempt_id,extract_ready_at,
					payload_json,meta_json,event_at,updated_at
				) VALUES(NULL,?,?,?,?,?,?,?,?,'capture_qa','archive_only','available',?,'saved','not_required','',0,'','','',?,?,?,?)
				RETURNING row_id`,
				entryID, captureKey, captureKey, datasetID, proj.ID, sessionID, agentID, userID,
				turnAux, payloadStr, string(rawMeta), eventAt, now)
			if insErr != nil {
				return insertError(insErr)
			}

			if shouldIndexQA {
				if ftsErr := engine.InsertQASearchChunksTx(ctx, tx, datasetID, rowID, turn.Question, turn.Answer, now); ftsErr != nil {
					return ftsErr
				}
				if len(mergedRead) > 0 {
					if ftsErr := engine.AppendQASearchPhrasesTx(ctx, tx, datasetID, rowID, mergedRead); ftsErr != nil {
						return ftsErr
					}
				}
				res.IndexedQACount++
			}

			seenCaptureKeys[captureKey] = true
			seenNativeIdem[[2]string{"capture_qa", captureKey}] = true
			seenMessageIDs[[2]string{"capture_qa", storedMsgID}] = true
			res.ImportedQACount++
		}

		// 7. Insert non-deduplicated historical tool traces (entry_id='', zero FTS chunks).
		for idx, tr := range in.Traces {
			toolName := strings.TrimSpace(tr.ToolName)
			if toolName == "" {
				continue
			}
			callID := strings.TrimSpace(tr.CallID)
			rawMsgID := strings.TrimSpace(tr.MessageID)
			if callID == "" && strings.HasPrefix(rawMsgID, "tool:") {
				callID = strings.TrimSpace(strings.TrimPrefix(rawMsgID, "tool:"))
			}
			traceFP := historyTraceFingerprint(toolName, tr.Params, tr.Result, tr.Error)
			traceIdent := rawMsgID
			if traceIdent == "" {
				if callID != "" {
					traceIdent = "tool:" + callID
				} else {
					traceIdent = fmt.Sprintf("trace:%d:%s", idx, traceFP[:16])
				}
			}
			captureKey := historyTupleDigest("legacy_history", datasetID, agentID, sessionID, "capture_trace", traceIdent)
			liveHookKey := ""
			if rawMsgID != "" || callID != "" {
				liveMsgID := cmp.Or(rawMsgID, "tool:"+callID)
				liveHookKey = historyTupleDigest(agentID, datasetID, sessionID, "capture_trace", liveMsgID)
			}

			dup := seenCaptureKeys[captureKey] ||
				(liveHookKey != "" && seenCaptureKeys[liveHookKey]) ||
				seenNativeIdem[[2]string{"capture_trace", captureKey}] ||
				(liveHookKey != "" && seenNativeIdem[[2]string{"capture_trace", liveHookKey}]) ||
				(rawMsgID != "" && seenMessageIDs[[2]string{"capture_trace", rawMsgID}]) ||
				seenMessageIDs[[2]string{"capture_trace", traceIdent}] ||
				(callID != "" && seenTraceCallIDs[callID])
			if !dup {
				globalCollision, gErr := captureKeyExistsGlobal(captureKey)
				if gErr != nil {
					return gErr
				}
				dup = globalCollision
			}
			if !dup && existingTraceCounts[traceFP] > 0 {
				existingTraceCounts[traceFP]--
				dup = true
			}
			if dup {
				res.DedupSkippedCount++
				continue
			}

			eventAt := normalizeHistoryStamp(tr.EventAt, now)
			contextDate := LocalCalendarDate(cmp.Or(tr.EventAt, eventAt), time.Local)
			if contextDate == "" {
				contextDate = time.Now().Format(time.DateOnly)
			}

			paramsVal := tr.Params
			if paramsVal == nil {
				paramsVal = map[string]any{}
			}
			resultVal := tr.Result
			if resultVal == nil {
				resultVal = ""
			}

			contentMap := make(map[string]any, len(tr.ExtraFields)+8)
			maps.Copy(contentMap, tr.ExtraFields)
			contentMap["origin_function"] = toolName
			contentMap["status"] = cmp.Or(strings.TrimSpace(tr.Status), "ok")
			contentMap["method_params"] = paramsVal
			contentMap["method_return_value"] = resultVal
			contentMap["error_message"] = tr.Error
			contentMap["agent_id"] = agentID
			contentMap["session_id"] = sessionID
			contentMap["time"] = eventAt
			if callID != "" {
				contentMap["call_id"] = callID
			}

			extMeta := map[string]any{
				"agent_id":   agentID,
				"agent_kind": agentKind,
			}
			if effectiveParent != "" {
				extMeta["parent_session_id"] = effectiveParent
			}
			if effectiveRole != "" {
				extMeta["subagent_role"] = effectiveRole
			}

			payloadEnvelope := map[string]any{
				"content": contentMap,
				"source_meta": map[string]any{
					"session_id":        sessionID,
					"context_date":      contextDate,
					"external_metadata": extMeta,
				},
				"user_id":         userID,
				"extract_mode":    "default",
				"idempotency_key": captureKey,
			}
			rawPayload, mErr := json.Marshal(payloadEnvelope)
			if mErr != nil {
				return mErr
			}
			payloadStr := string(rawPayload)
			payloadSHA := sha256HexString(payloadStr)

			metaObj := map[string]any{
				"capture_origin":        CaptureOriginHistoryImport,
				"message_id":            traceIdent,
				"trace_hash":            traceFP,
				"payload_sha256":        payloadSHA,
				"content_hash":          payloadSHA,
				"context_date":          contextDate,
				"archive_parent_id":     effectiveParent,
				"archive_subagent_role": effectiveRole,
			}
			if callID != "" {
				metaObj["call_id"] = callID
			}
			rawMeta, mErr := json.Marshal(metaObj)
			if mErr != nil {
				return mErr
			}

			if _, insErr := queryScalar[int64](ctx, tx,
				`INSERT INTO messages(
					task_id,entry_id,capture_key,native_idem_key,dataset_id,project_id,session_id,agent_id,user_id,
					kind,delivery_purpose,archive_state,auxiliary_kind,capture_phase,extract_phase,session_end_phase,
					extract_result_unknown,extract_batch_id,extract_attempt_id,extract_ready_at,
					payload_json,meta_json,event_at,updated_at
				) VALUES(NULL,'',?,?,?,?,?,?,?,'capture_trace','archive_only','available',?,'saved','not_required','',0,'','','',?,?,?,?)
				RETURNING row_id`,
				captureKey, captureKey, datasetID, proj.ID, sessionID, agentID, userID,
				sessionAux, payloadStr, string(rawMeta), eventAt, now); insErr != nil {
				return insertError(insErr)
			}

			seenCaptureKeys[captureKey] = true
			seenNativeIdem[[2]string{"capture_trace", captureKey}] = true
			seenMessageIDs[[2]string{"capture_trace", traceIdent}] = true
			if callID != "" {
				seenTraceCallIDs[callID] = true
			}
			res.ImportedTraceCount++
		}

		// 7.5. Zero-new-row trailing read attribution: merge into latest available
		// capture_qa of this session; for 0-QA subagents fall back to latest available
		// capture_trace or parent session's latest capture_qa.subagent_read_paths.
		if len(in.TrailingReadPaths) > 0 || in.TrailingReadPathsTruncated > 0 {
			var targetRowID int64
			isParentSubagent := false
			err := tx.QueryRowContext(ctx,
				`SELECT row_id FROM messages
				 WHERE dataset_id=? AND session_id=? AND agent_id=? AND kind='capture_qa' AND archive_state='available'
				 ORDER BY row_id DESC LIMIT 1`,
				datasetID, sessionID, agentID).Scan(&targetRowID)
			if errors.Is(err, sql.ErrNoRows) {
				err = tx.QueryRowContext(ctx,
					`SELECT row_id FROM messages
					 WHERE dataset_id=? AND session_id=? AND agent_id=? AND kind='capture_trace' AND archive_state='available'
					 ORDER BY row_id DESC LIMIT 1`,
					datasetID, sessionID, agentID).Scan(&targetRowID)
				if errors.Is(err, sql.ErrNoRows) && effectiveParent != "" {
					err = tx.QueryRowContext(ctx,
						`SELECT row_id FROM messages
						 WHERE dataset_id=? AND session_id=? AND agent_id=? AND kind='capture_qa' AND archive_state='available'
						 ORDER BY row_id DESC LIMIT 1`,
						datasetID, effectiveParent, agentID).Scan(&targetRowID)
					if err == nil && targetRowID > 0 {
						isParentSubagent = true
					}
				}
			}
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if targetRowID > 0 {
				var changed bool
				if isParentSubagent {
					_, changed, err = MergeMessageReadPathsTx(ctx, tx, datasetID, targetRowID, nil, nil, 0, in.TrailingReadPaths)
				} else {
					_, changed, err = MergeMessageReadPathsTx(ctx, tx, datasetID, targetRowID, in.TrailingReadPaths, in.TrailingPostErrorReadPaths, in.TrailingReadPathsTruncated, nil)
				}
				if err != nil {
					return err
				}
				if changed && (isParentSubagent || existingRowIDs[targetRowID]) {
					res.EnrichedTurnCount++
				}
			}
		}

		// 8. Recompute session summary once for this session batch.
		if res.ImportedQACount > 0 || res.ImportedTraceCount > 0 {
			if err := RecomputeSessionSummaryTx(ctx, tx, datasetID, sessionID); err != nil {
				return err
			}
			if wasActiveLiveSession {
				if err := execSQL(ctx, tx,
					`UPDATE sessions SET status='active'
					 WHERE dataset_id=? AND session_id=? AND agent_id=? AND user_id=? AND status='archived'`,
					datasetID, sessionID, agentID, userID); err != nil {
					return err
				}
			}
			if sessionTitle != "" {
				if err := execSQL(ctx, tx,
					`UPDATE sessions SET title=?
					 WHERE dataset_id=? AND session_id=? AND agent_id=? AND user_id=? AND title=''`,
					sessionTitle, datasetID, sessionID, agentID, userID); err != nil {
					return err
				}
			}
		}

		// 9. Atomically commit source progress watermark in the same WriteTx.
		if in.Watermark != nil {
			wm := *in.Watermark
			wm.DatasetID = datasetID
			wm.ProjectID = proj.ID
			wm.AgentKind = cmp.Or(normalizeHistoryAgentKind(wm.AgentKind), agentKind)
			wm.AgentID = cmp.Or(strings.TrimSpace(wm.AgentID), agentID)
			wm.SessionID = cmp.Or(strings.TrimSpace(wm.SessionID), sessionID)
			wm.Status = cmp.Or(strings.TrimSpace(wm.Status), HistoryStatusCommitted)
			if in.AccumulateWatermarkCounts {
				wm.ImportedQACount += res.ImportedQACount
				wm.ImportedTraceCount += res.ImportedTraceCount
				wm.DedupSkippedCount += res.DedupSkippedCount
			}
			savedWM, wmErr := upsertHistoryWatermarkTx(ctx, tx, wm, now)
			if wmErr != nil {
				return wmErr
			}
			res.Watermark = &savedWM
		}
		return nil
	})
	if txErr != nil {
		return HistorySessionBatchResult{}, txErr
	}
	if unboundErr != nil {
		return res, unboundErr
	}
	return res, nil
}

const historyDedupTaskPrefix = "lh_dedup:"

func extractMessageIDFromMetaJSON(metaJSON string) string {
	if strings.TrimSpace(metaJSON) == "" {
		return ""
	}
	var meta map[string]any
	if json.Unmarshal([]byte(metaJSON), &meta) != nil || meta == nil {
		return ""
	}
	return strings.TrimSpace(mapStringField(meta, "message_id"))
}

// reconcileLiveCaptureWithHistoryTx implements reverse cross-channel deduplication,
// user-erased tombstone protection, and pre-connection 'local_history' session merge
// when a live POST /ingest capture arrives for a session with historical records.
func reconcileLiveCaptureWithHistoryTx(ctx context.Context, tx *sql.Tx, m UnifiedMessage, now string) (dedupTask, dedupPurpose string, matched bool, err error) {
	datasetID := strings.TrimSpace(m.DatasetID)
	sessionID := strings.TrimSpace(m.SessionID)
	if datasetID == "" || sessionID == "" || (m.Kind != "capture_qa" && m.Kind != "capture_trace") {
		return "", "", false, nil
	}

	reqMsgID := extractMessageIDFromMetaJSON(m.MetaJSON)
	inBody := unpackStoredMessageContent(m.PayloadJSON)
	var inExactH, inCleanH, inCallID, inTraceFP string
	switch m.Kind {
	case "capture_qa":
		if inBody != nil {
			q := mapStringField(inBody, "question")
			a := mapStringField(inBody, "answer")
			if strings.TrimSpace(q) != "" || strings.TrimSpace(a) != "" {
				inExactH, inCleanH = historyQAFingerprints(q, a)
			}
		}
	case "capture_trace":
		if inBody != nil {
			inCallID = strings.TrimSpace(mapStringField(inBody, "call_id", "tool_call_id", "id"))
			tool := mapStringField(inBody, "origin_function", "tool_name")
			if strings.TrimSpace(tool) != "" {
				params := firstMapValue(inBody, "method_params", "tool_input", "params", "arguments")
				ret := firstMapValue(inBody, "method_return_value", "result", "output", "tool_output")
				errText := mapStringField(inBody, "error_message")
				inTraceFP = historyTraceFingerprint(tool, params, ret, errText)
			}
		}
		if inCallID == "" && strings.HasPrefix(reqMsgID, "tool:") {
			inCallID = strings.TrimSpace(strings.TrimPrefix(reqMsgID, "tool:"))
		}
	}

	type historyCheckRow struct {
		rowID         int64
		agentID       string
		userID        string
		kind          string
		archiveState  string
		captureOrigin string
		messageID     string
		qaHash        string
		qaCleanHash   string
		traceHash     string
		callID        string
		payloadJSON   string
	}
	rows, err := queryOptionalList(ctx, tx,
		`SELECT row_id, agent_id, user_id, kind, archive_state,
		        coalesce(json_extract(meta_json,'$.capture_origin'),''),
		        coalesce(json_extract(meta_json,'$.message_id'),''),
		        coalesce(json_extract(meta_json,'$.qa_hash'),''),
		        coalesce(json_extract(meta_json,'$.qa_clean_hash'),''),
		        coalesce(json_extract(meta_json,'$.trace_hash'),''),
		        coalesce(json_extract(meta_json,'$.call_id'),''),
		        payload_json
		 FROM messages WHERE dataset_id=? AND session_id=?
		 ORDER BY row_id ASC`,
		func(row scanner) (r historyCheckRow, scanErr error) {
			scanErr = row.Scan(&r.rowID, &r.agentID, &r.userID, &r.kind, &r.archiveState,
				&r.captureOrigin, &r.messageID, &r.qaHash, &r.qaCleanHash, &r.traceHash, &r.callID, &r.payloadJSON)
			return
		}, datasetID, sessionID)
	if err != nil {
		return "", "", false, err
	}

	var idAvailableRowID int64
	idTombstoned := false
	var fpAvailableRowID int64
	fpTombstoned := false

	for _, r := range rows {
		if r.captureOrigin != CaptureOriginHistoryImport || r.kind != m.Kind {
			continue
		}
		idMatch := reqMsgID != "" && r.messageID == reqMsgID
		if !idMatch && m.Kind == "capture_trace" && inCallID != "" {
			rowCID := cmp.Or(strings.TrimSpace(r.callID), strings.TrimSpace(strings.TrimPrefix(r.messageID, "tool:")))
			if rowCID == "" && r.archiveState != "deleted" && r.payloadJSON != "" && r.payloadJSON != "{}" {
				if rBody := unpackStoredMessageContent(r.payloadJSON); rBody != nil {
					rowCID = strings.TrimSpace(mapStringField(rBody, "call_id", "tool_call_id", "id"))
				}
			}
			idMatch = rowCID != "" && rowCID == inCallID
		}

		fpMatch := false
		switch m.Kind {
		case "capture_qa":
			if inExactH != "" {
				rExact, rClean := strings.TrimSpace(r.qaHash), strings.TrimSpace(r.qaCleanHash)
				if rExact == "" && r.payloadJSON != "" && r.payloadJSON != "{}" {
					if rBody := unpackStoredMessageContent(r.payloadJSON); rBody != nil {
						rq := mapStringField(rBody, "question")
						ra := mapStringField(rBody, "answer")
						if strings.TrimSpace(rq) != "" || strings.TrimSpace(ra) != "" {
							rExact, rClean = historyQAFingerprints(rq, ra)
						}
					}
				}
				if rExact != "" {
					fpMatch = inExactH == rExact || inCleanH == rExact ||
						(rClean != "" && (inExactH == rClean || inCleanH == rClean))
				}
			}
		case "capture_trace":
			if inTraceFP != "" {
				rFP := strings.TrimSpace(r.traceHash)
				if rFP == "" && r.payloadJSON != "" && r.payloadJSON != "{}" {
					if rBody := unpackStoredMessageContent(r.payloadJSON); rBody != nil {
						rt := mapStringField(rBody, "origin_function", "tool_name")
						if strings.TrimSpace(rt) != "" {
							rParams := firstMapValue(rBody, "method_params", "tool_input", "params", "arguments")
							rRet := firstMapValue(rBody, "method_return_value", "result", "output", "tool_output")
							rErr := mapStringField(rBody, "error_message")
							rFP = historyTraceFingerprint(rt, rParams, rRet, rErr)
						}
					}
				}
				fpMatch = rFP != "" && inTraceFP == rFP
			}
		}

		if idMatch {
			if r.archiveState == "deleted" {
				idTombstoned = true
			} else if r.archiveState == "available" && idAvailableRowID == 0 {
				idAvailableRowID = r.rowID
			}
		}
		if fpMatch {
			if r.archiveState == "available" && fpAvailableRowID == 0 {
				fpAvailableRowID = r.rowID
			} else if r.archiveState == "deleted" {
				fpTombstoned = true
			}
		}
	}

	if idTombstoned || (idAvailableRowID == 0 && fpAvailableRowID == 0 && fpTombstoned) {
		return "", "", false, ErrConflict
	}
	matchedRowID := cmp.Or(idAvailableRowID, fpAvailableRowID)

	// Migrate pre-connection user_id='local_history' rows of the same host to (m.AgentID, m.UserID)
	// inside the same WriteTx so resuming an imported session merges into one sessions summary row.
	migratedMain := false
	liveAgent := strings.TrimSpace(m.AgentID)
	liveUser := strings.TrimSpace(m.UserID)
	if liveAgent != "" && liveUser != "" && liveUser != HistoryLocalUserID {
		var rawLiveKind string
		_ = tx.QueryRowContext(ctx, `SELECT kind FROM agents WHERE id=?`, liveAgent).Scan(&rawLiveKind)
		liveKind := normalizeHistoryAgentKind(rawLiveKind)

		oldAgents := make(map[string]bool)
		canMigrateAgent := func(oldAg string) bool {
			oldAg = strings.TrimSpace(oldAg)
			if oldAg == "" {
				return false
			}
			if liveKind == "" || oldAg == liveAgent {
				return true
			}
			return normalizeHistoryAgentKind(oldAg) == liveKind
		}
		for _, r := range rows {
			if r.archiveState != "deleted" && r.userID == HistoryLocalUserID && canMigrateAgent(r.agentID) {
				oldAgents[strings.TrimSpace(r.agentID)] = true
			}
		}
		sessOldAgents, sErr := queryStrings(ctx, tx,
			`SELECT DISTINCT agent_id FROM sessions
			 WHERE dataset_id=? AND session_id=? AND user_id=? AND status<>'deleted'`,
			datasetID, sessionID, HistoryLocalUserID)
		if sErr != nil {
			return "", "", false, sErr
		}
		for _, oldAg := range sessOldAgents {
			if canMigrateAgent(oldAg) {
				oldAgents[strings.TrimSpace(oldAg)] = true
			}
		}

		for oldAg := range oldAgents {
			childSIDs, cErr := queryStrings(ctx, tx,
				`SELECT DISTINCT session_id FROM sessions
				 WHERE dataset_id=? AND parent_session_id=? AND agent_id=? AND user_id=? AND status<>'deleted'`,
				datasetID, sessionID, oldAg, HistoryLocalUserID)
			if cErr != nil {
				return "", "", false, cErr
			}
			targetSIDs := append([]string{sessionID}, childSIDs...)
			for _, sid := range targetSIDs {
				if err := execSQL(ctx, tx,
					`UPDATE messages SET agent_id=?, user_id=?, updated_at=?
					 WHERE dataset_id=? AND session_id=? AND agent_id=? AND user_id=? AND archive_state<>'deleted'`,
					liveAgent, liveUser, now, datasetID, sid, oldAg, HistoryLocalUserID); err != nil {
					return "", "", false, err
				}
				if err := execSQL(ctx, tx,
					`DELETE FROM sessions
					 WHERE dataset_id=? AND session_id=? AND agent_id=? AND user_id=? AND status<>'deleted'`,
					datasetID, sid, oldAg, HistoryLocalUserID); err != nil {
					return "", "", false, err
				}
			}
			for _, childSID := range childSIDs {
				if err := RecomputeSessionSummaryTx(ctx, tx, datasetID, childSID); err != nil {
					return "", "", false, err
				}
			}
			migratedMain = true
		}
	}

	if matchedRowID > 0 {
		if migratedMain {
			if err := RecomputeSessionSummaryTx(ctx, tx, datasetID, sessionID); err != nil {
				return "", "", false, err
			}
		}
		return fmt.Sprintf("%s%d", historyDedupTaskPrefix, matchedRowID), "archive_only", true, nil
	}
	return "", "", false, nil
}
