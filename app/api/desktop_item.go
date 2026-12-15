package api

import "encoding/json"

type Document struct {
	FirstSourceDate string         `json:"-"`
	ID              string         `json:"id"`
	Dataset         string         `json:"datasetId"`
	Name            string         `json:"name"`
	Label           *string        `json:"label"`
	MIME            string         `json:"mimeType"`
	Metadata        map[string]any `json:"externalMetadata"`
	Updated         string         `json:"updatedAt"`
	Created         string         `json:"createdAt"`
	ContentHash     string         `json:"contentHash"`
}

type Session struct {
	HostNamed       bool   `json:"host_named,omitempty"`
	AuxiliaryKind   string `json:"auxiliary_kind,omitempty"`
	ArchiveBacked   bool   `json:"archive_backed,omitempty"`
	ID              string `json:"session_id"`
	Dataset         string `json:"dataset_id"`
	User            string `json:"user_id"`
	Agent           string `json:"agent_id"`
	AgentKind       string `json:"agent_kind,omitempty"`
	Updated         string `json:"last_activity_at"`
	Started         string `json:"started_at"`
	IsSubagent      bool   `json:"is_subagent,omitempty"`
	ParentSessionID string `json:"parent_session_id,omitempty"`
	SubagentRole    string `json:"subagent_role,omitempty"`
	NestingDepth    int    `json:"nesting_depth,omitempty"`
}
type QA struct {
	AuxiliaryKind      string   `json:"auxiliary_kind,omitempty"`
	ManualExtractState string   `json:"manual_extract_state,omitempty"`
	ArchiveID          string   `json:"archive_id,omitempty"`
	EntryID            string   `json:"entry_id,omitempty"`
	ID                 string   `json:"qa_id"`
	Question           string   `json:"question"`
	Answer             string   `json:"answer"`
	QuestionTruncated  bool     `json:"question_truncated"`
	AnswerTruncated    bool     `json:"answer_truncated"`
	ReadPaths          []string `json:"read_paths,omitempty"`
	PostErrorReadPaths []string `json:"post_error_read_paths,omitempty"`
	SubagentReadPaths  []string `json:"subagent_read_paths,omitempty"`
	ReadPathsTruncated int      `json:"read_paths_truncated,omitempty"`
}
type Trace struct {
	ArchiveID string          `json:"archive_id,omitempty"`
	Truncated bool            `json:"truncated,omitempty"`
	ID        string          `json:"trace_id"`
	Name      string          `json:"origin_function"`
	Status    string          `json:"status"`
	Params    json.RawMessage `json:"method_params"`
	Result    json.RawMessage `json:"method_return_value"`
	Error     string          `json:"error_message"`
}
type SessionRecallHit struct {
	DatasetID      string `json:"dataset_id"`
	DocumentID     string `json:"document_id"`
	HitKind        string `json:"hit_kind"`
	Title          string `json:"title,omitempty"`
	LifecycleState string `json:"lifecycle_state,omitempty"`
	AdoptionStatus string `json:"adoption_status"`
	RecalledAt     string `json:"recalled_at,omitempty"`
	Channel        string `json:"channel,omitempty"`
	SessionID      string `json:"session_id,omitempty"`
	EntryID        string `json:"entry_id,omitempty"`
	MessageID      string `json:"message_id,omitempty"`
	UserID         string `json:"user_id,omitempty"`
	AgentID        string `json:"agent_id,omitempty"`
	ArchiveID      string `json:"archive_id,omitempty"`
}

type SessionDetail struct {
	Session
	Label                  string             `json:"label"`
	QAs                    []QA               `json:"qas"`
	Traces                 []Trace            `json:"traces"`
	SessionRecalls         []SessionRecallHit `json:"session_recalls,omitempty"`
	SessionRecallsRecorded bool               `json:"session_recalls_recorded"`
	Count                  int                `json:"msg_count"`
	ToolCount              int                `json:"tool_calls"`
	HistoryAvailable       *bool              `json:"history_available,omitempty"`
	HistoryMissingReason   string             `json:"history_missing_reason,omitempty"`
}
type Item struct {
	RecallStats                                                                                         *KnowledgeRecallStats
	SearchMatch                                                                                         string
	SessionSummary                                                                                      string
	SourceEntryIDs                                                                                      []string
	CommonCategory                                                                                      string
	ParentTitle                                                                                         string
	SupersededByContent, SupersededByState, SupersededByDate                                            string
	ID, Dataset, Kind, Title, Date, Preview, Body, Source, SourceAgent, SourceAgentKind, SourceUser, SourceDocument string
	Document                                                                                            *Document
	Session                                                                                             *Session
	Detail                                                                                              *SessionDetail
	Subagents                                                                                           []Item
	SubagentTotalCount                                                                                  int
	SubagentsHasMore                                                                                    bool
	SubagentsNextCursor                                                                                 string
	SubagentsLoading                                                                                    bool
	ReadingState, ReadingError                                                                          string
	BodyLoaded                                                                                          bool
	PreviewTruncated                                                                                    bool
	BodyTruncated                                                                                       bool
}

type KnowledgeRecallStats struct {
	Count           int64  `json:"count"`
	AutoCount       int64  `json:"auto_count"`
	ExplicitCount   int64  `json:"explicit_count"`
	LastRecalledAt  string `json:"last_recalled_at"`
	StartedAt       string `json:"started_at"`
	HasFileAnchors  bool   `json:"has_file_anchors"`
	AdoptedSessions int64  `json:"adopted_sessions"`
	AdoptedReads    int64  `json:"adopted_reads"`
	AdoptedEdits    int64  `json:"adopted_edits"`
	LastAdoptedAt   string `json:"last_adopted_at"`
	DetailLoaded    bool   `json:"-"`
}

func (i Item) Key() string {
	if i.Session != nil && i.Session.ArchiveBacked {
		return i.Dataset + "/" + i.Kind + "/" + i.Session.Agent + "/" + i.Session.User + "/" + i.ID
	}
	if i.Session != nil && i.Session.User != "" {
		return i.Dataset + "/" + i.Kind + "/" + i.Session.User + "/" + i.ID
	}
	return i.Dataset + "/" + i.Kind + "/" + i.ID
}
