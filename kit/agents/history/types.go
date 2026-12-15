package history

import (
	"errors"
	"slices"
	"strings"

	"github.com/zwhu/memlane/kit/agents"
)

// AgentKind identifies a local Coding Agent supported by historical import.
type AgentKind = string

const (
	// DefaultMaxLineBytes bounds memory used for any single JSONL record before
	// the line reader drains the remainder to the next newline and moves on.
	DefaultMaxLineBytes int64 = 16 << 20

	headFingerprintBytes     int64 = 4096
	boundaryFingerprintBytes int64 = 256
	maxHeaderPeekBytes       int64 = 64 << 10

	PromptRoleUser   = "user"
	PromptRoleSystem = "system"

	ToolStatusSuccess = "success"
	ToolStatusError   = "error"
	ToolStatusUnknown = "unknown"
)

var (
	ErrUnsupportedAgent = errors.New("unsupported historical agent kind")
	ErrInvalidSource    = errors.New("invalid historical transcript source")
)

// SupportedKinds returns the deterministic local agent kinds supported by
// historical import in canonical discovery order.
func SupportedKinds() []AgentKind {
	return []AgentKind{
		agents.HostCodex,
		agents.HostTraeX,
		agents.HostClaudeCode,
		agents.HostPi,
		agents.HostAntigravity,
	}
}

// IsSupportedKind reports whether kind is supported by historical import.
func IsSupportedKind(kind AgentKind) bool {
	return slices.Contains(SupportedKinds(), NormalizeAgentKind(kind))
}

// NormalizeAgentKind canonicalizes common host spelling variants.
func NormalizeAgentKind(raw string) AgentKind {
	cleaned := strings.ToLower(strings.TrimSpace(raw))
	switch cleaned {
	case "trae-cli", "traecli":
		return agents.HostTraeX
	case "claude-code":
		return agents.HostClaudeCode
	case "agy":
		return agents.HostAntigravity
	default:
		return cleaned
	}
}

// ScanOptions configures read-only discovery of local agent session files.
type ScanOptions struct {
	Discovery       agents.DiscoveryOptions
	Kinds           []AgentKind
	ExtraProfiles   map[string][]string
	IncludeSubagent bool
}

// SourceFile describes a verified regular transcript file and lightweight
// header hints discovered before full streaming parse.
type SourceFile struct {
	AgentKind           AgentKind `json:"agent_kind"`
	ProfileDir          string    `json:"profile_dir,omitempty"`
	SourcePath          string    `json:"source_path"`
	AuxFullPath         string    `json:"aux_full_path,omitempty"`
	Device              uint64    `json:"device,omitempty"`
	Inode               uint64    `json:"inode,omitempty"`
	FileSize            int64     `json:"file_size"`
	MtimeNS             int64     `json:"mtime_ns"`
	HeadFingerprint     string    `json:"head_fingerprint"`
	SessionIDHint       string    `json:"session_id_hint,omitempty"`
	ParentSessionIDHint string    `json:"parent_session_id_hint,omitempty"`
	SubagentRoleHint    string    `json:"subagent_role_hint,omitempty"`
	TitleHint           string    `json:"title_hint,omitempty"`
	WorkspacePath       string    `json:"workspace_path,omitempty"`
	StartedAtHint       string    `json:"started_at_hint,omitempty"`
}

// ImportCursor records incremental progress for an append-only transcript file.
type ImportCursor struct {
	AgentKind           AgentKind `json:"agent_kind"`
	SourcePath          string    `json:"source_path"`
	Device              uint64    `json:"device,omitempty"`
	Inode               uint64    `json:"inode,omitempty"`
	FileSize            int64     `json:"file_size"`
	MtimeNS             int64     `json:"mtime_ns"`
	HeadFingerprint     string    `json:"head_fingerprint"`
	ResumeByteOffset    int64     `json:"resume_byte_offset"`
	BoundaryFingerprint string    `json:"boundary_fingerprint,omitempty"`
	NextTurnIndex       int       `json:"next_turn_index"`
	LastMessageID       string    `json:"last_message_id,omitempty"`
	LastEventAt         string    `json:"last_event_at,omitempty"`
	CurrentCWD          string    `json:"current_cwd,omitempty"`
	HasOpenTurn         bool      `json:"has_open_turn,omitempty"`
}

// CursorMatchesUnchanged reports whether src is byte-size, mtime, and 4 KiB
// head-fingerprint identical to cur, allowing O(1) skip without opening the file.
func CursorMatchesUnchanged(src SourceFile, cur ImportCursor) bool {
	if src.SourcePath != "" && cur.SourcePath != "" && src.SourcePath != cur.SourcePath {
		return false
	}
	if src.AgentKind != "" && cur.AgentKind != "" && NormalizeAgentKind(src.AgentKind) != NormalizeAgentKind(cur.AgentKind) {
		return false
	}
	return src.FileSize == cur.FileSize &&
		src.MtimeNS == cur.MtimeNS &&
		src.HeadFingerprint != "" &&
		src.HeadFingerprint == cur.HeadFingerprint
}

// ParseOptions configures incremental streaming parse of one SourceFile.
type ParseOptions struct {
	Cursor            *ImportCursor
	IncludeToolTraces bool
	MaxLineBytes      int64
}

// RawReadCandidate captures raw file-read or shell-command arguments from a
// completed, non-error tool call inside a transcript turn, before project-level
// workspace alias projection in core/.
type RawReadCandidate struct {
	ToolName   string   `json:"tool_name"`
	Command    string   `json:"command,omitempty"`
	PathArgs   []string `json:"path_args,omitempty"`
	CWD        string   `json:"cwd,omitempty"`
	AfterError bool     `json:"after_error,omitempty"`
}

// ParsedSessionMeta captures normalized session-level identity and lineage.
type ParsedSessionMeta struct {
	AgentKind              AgentKind          `json:"agent_kind"`
	SessionID              string             `json:"session_id"`
	ParentSessionID        string             `json:"parent_session_id,omitempty"`
	SubagentRole           string             `json:"subagent_role,omitempty"`
	WorkspacePath          string             `json:"workspace_path,omitempty"`
	HostTitle              string             `json:"host_title,omitempty"`
	StartedAt       string `json:"started_at,omitempty"`
	LastEventAt     string `json:"last_event_at,omitempty"`
	// TrailingReadCandidates holds completed non-error read candidates from
	// explicitly interrupted/aborted turns or orphan tool calls outside closed
	// turns. Because cb.OnMeta may fire before EOF, callers should read this
	// slice from ParseResult.Meta returned by ParseFileStream.
	TrailingReadCandidates []RawReadCandidate `json:"trailing_read_candidates,omitempty"`
}

// ToolCallSummary summarizes one tool invocation inside a QA turn.
type ToolCallSummary struct {
	CallID   string `json:"call_id,omitempty"`
	ToolName string `json:"tool_name"`
	Status   string `json:"status"`
}

// ParsedTurn represents one completed, non-interrupted Q&A pair.
type ParsedTurn struct {
	TurnIndex         int                `json:"turn_index"`
	TurnID            string             `json:"turn_id,omitempty"`
	MessageID         string             `json:"message_id"`
	PromptRole        string             `json:"prompt_role"`
	Question          string             `json:"question"`
	Answer            string             `json:"answer"`
	PromptAt          string             `json:"prompt_at,omitempty"`
	AnswerAt          string             `json:"answer_at,omitempty"`
	ToolCount         int                `json:"tool_count,omitempty"`
	ToolSummary       []ToolCallSummary  `json:"tool_summary,omitempty"`
	RawReadCandidates []RawReadCandidate `json:"raw_read_candidates,omitempty"`
	EndByteOffset     int64              `json:"end_byte_offset"`
}

// ParsedToolTrace represents an optional standalone tool trace record.
type ParsedToolTrace struct {
	TraceIndex    int            `json:"trace_index"`
	CallID        string         `json:"call_id,omitempty"`
	MessageID     string         `json:"message_id"`
	ToolName      string         `json:"tool_name"`
	Params        map[string]any `json:"params,omitempty"`
	Result        any            `json:"result,omitempty"`
	Status        string         `json:"status"`
	ErrorMessage  string         `json:"error_message,omitempty"`
	EventAt       string         `json:"event_at,omitempty"`
	EndByteOffset int64          `json:"end_byte_offset"`
}

// ParseDiagnostics summarizes streaming parser line accounting and cursor resets.
type ParseDiagnostics struct {
	LinesRead             int  `json:"lines_read"`
	MalformedLinesSkipped int  `json:"malformed_lines_skipped,omitempty"`
	OversizedLinesSkipped int  `json:"oversized_lines_skipped,omitempty"`
	ResetFromZero         bool `json:"reset_from_zero,omitempty"`
}

// ParseCallbacks receives normalized metadata, completed QA turns, and optional tool traces.
type ParseCallbacks struct {
	OnMeta  func(ParsedSessionMeta) error
	OnTurn  func(ParsedTurn) error
	OnTrace func(ParsedToolTrace) error
}

// ParseResult holds final session metadata, updated incremental cursor, and diagnostics.
type ParseResult struct {
	Meta        ParsedSessionMeta
	NextCursor  ImportCursor
	Diagnostics ParseDiagnostics
}
