package domain

import "github.com/zwhu/memlane/core/wire"

const RememberCaptureOrigin = "mcp_remember"

// MaxTurnReadPaths bounds the number of unique repo-relative read paths
// persisted per QA turn in messages.meta_json.
const MaxTurnReadPaths = 64

// ReadPathDelta carries deduplicated repo-relative read paths to merge into a
// message's meta_json on insert, deduplicated update, or trailing flush.
type ReadPathDelta struct {
	ReadPaths          []string
	PostErrorReadPaths []string
	SubagentReadPaths  []string
	ReadPathsTruncated int
}

// Empty reports whether d contains no read-path telemetry to record.
func (d ReadPathDelta) Empty() bool {
	return len(d.ReadPaths) == 0 && len(d.PostErrorReadPaths) == 0 && len(d.SubagentReadPaths) == 0 && d.ReadPathsTruncated <= 0
}

type CaptureReceipt struct {
	CaptureKey, UserID, DatasetID, SessionID, MessageID, PayloadSHA256, EntryType, EntryID string
	BaselineCount                                                                          *int
	Status, UpdatedAt                                                                      string
}

type CaptureInboxItem struct {
	ID, ProjectID, DatasetID, AgentID, SessionID, MessageID, CaptureKey, Kind, PayloadJSON string
	Status, LastError, LastErrorAt                                                         string
	Attempts                                                                               int
	CreatedAt, UpdatedAt                                                                   string
}

type CaptureTaskDetail struct {
	Item                                                              CaptureInboxItem
	Receipt                                                           CaptureReceipt
	HasReceipt                                                        bool
	DocumentID, ArchiveState, ExtractWorkPhase, ExtractEngineResultAt string
	ExtractResultUnknown                                              bool
}

type SessionFlushJob struct {
	ID, ProjectID, DatasetID, SessionID         string
	AttemptID, PreviousAttemptID                string
	EntryIDs, ToolEvidenceIDs                   []string
	Status, LastError, LastErrorAt              string
	Attempts                                    int
	ReadyAt, QueuedAt, TriggerReason, UpdatedAt string
}

type CaptureLimits struct {
	MaxPendingItems int
	MaxPendingBytes int64
}

type CaptureArchiveInput struct {
	EventAt, Title, DeliveryPurpose, PolicyVersion      string
	ParentSessionID, SubagentRole, AuxiliaryKind        string
	AuxiliaryTurnID, StopHash, AnswerHash, QuestionHash string
	ExplicitManual                                      bool
}

type EnqueueCaptureInput struct {
	PreviousTraceDigests []string
	Receipt              CaptureReceipt
	Inbox                CaptureInboxItem
	SessionBinding       *SessionBinding
	Archive              *CaptureArchiveInput
	Limits               CaptureLimits
}

type EnqueueCaptureResult struct {
	Receipt         CaptureReceipt
	InboxItem       CaptureInboxItem
	HasInboxItem    bool
	DeliveryPurpose string
	ArchiveID       string
	Deleted         bool
	Deduplicated    bool
	ClaimedInline   bool
	NeedsInboxWake  bool
}

type UnknownExtraction struct {
	RowID                                                       int64
	BatchID, AttemptID, ProjectID, DatasetID, SessionID, UserID string
	EntryID, Kind, Target, Mode                                 string
}

const captureFilterRetention = 200

type CaptureFilterEvent = wire.CaptureFilterEvent
