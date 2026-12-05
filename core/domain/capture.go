package domain

import (
	"encoding/json"
	"strings"
	"time"
)

const RememberCaptureOrigin = "mcp_remember"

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

func validateRememberContent(kind string, body json.RawMessage) (CaptureArchiveInput, bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(body, &fields) != nil || fields == nil {
		return CaptureArchiveInput{}, false
	}
	// Validate the fields used by archive readers. Return values and tool
	// parameters are arbitrary JSON, as are caller-defined extensions.
	textFields := []string{"time"}
	switch kind {
	case "capture_qa":
		textFields = append(textFields, "question", "answer", "prompt_time")
	case "capture_trace":
		textFields = append(textFields, "origin_function", "tool_name", "status", "error_message", "call_id")
	}
	values := make(map[string]string, len(textFields))
	for _, key := range textFields {
		if raw, exists := fields[key]; exists {
			var value *string
			if json.Unmarshal(raw, &value) != nil || value == nil {
				return CaptureArchiveInput{}, false
			}
			values[key] = *value
		}
	}
	archive := CaptureArchiveInput{}
	if event, err := time.Parse(time.RFC3339Nano, values["time"]); err == nil {
		archive.EventAt = FormatUTCMicro(event)
	}
	if kind == "capture_qa" {
		runes := []rune(strings.TrimSpace(values["question"]))
		archive.Title = string(runes[:min(len(runes), 160)])
	}
	return archive, true
}

type SessionFlushQuantum struct {
	MaxQAs, MaxEntries, MaxBytes int
}

type UnknownExtraction struct {
	RowID                                                       int64
	BatchID, AttemptID, ProjectID, DatasetID, SessionID, UserID string
	EntryID, Kind, Target, Mode                                 string
}

const captureFilterRetention = 200

type CaptureFilterEvent struct {
	ID         string `json:"id"`
	ProjectID  string `json:"project_id"`
	AgentID    string `json:"agent_id"`
	HostKind   string `json:"host_kind"`
	SessionID  string `json:"session_id"`
	ToolName   string `json:"tool_name"`
	Rule       string `json:"rule"`
	Category   string `json:"category"`
	Source     string `json:"source"`
	Reason     string `json:"reason"`
	NextAction string `json:"next_action"`
	OccurredAt string `json:"occurred_at"`
}
