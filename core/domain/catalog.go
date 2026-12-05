package domain

import (
	"strings"
	"time"
	"unicode/utf8"
)

type CatalogDoc struct {
	DatasetID           string
	DocID               string
	Kind                string
	IsKnowledge         bool
	CommonCategory      string
	LessonType          string
	StateKey            string
	Category            string
	SessionID           string
	DocName             string
	DocLabel            string
	RawDataLocation     string
	ContentHash         string
	CreatedAtRaw        string
	CreatedAtNS         string
	UpdatedAtNS         string
	EffectiveDate       string
	EffectiveDateSource string
	DayDescKey          int64
	SortTSDescKey       int64
	RecallCount         int
	PipelineStatus      string
	SourceUpdatedAt     string
}

type CatalogSession struct {
	DatasetID       string
	UserID          string
	SessionID       string
	AgentID         string
	Status          string
	StartedAt       string
	LastActivityAt  string
	SortTSDescKey   int64
	ParentSessionID string
	RootSessionID   string
	SubagentRole    string
	NestingDepth    int
	IsTopLevel      bool
	ChildCount      int
}

type CatalogSyncState struct {
	DatasetID      string
	DatasetHex     string
	DocCount       int
	MaxRowID       int64
	SumRowID       int64
	MaxUpdatedAt   string
	IDChecksum     int64
	DataHash       string
	KnowledgeCount int
	RawDocCount    int
	CommonCount    int
	SessionCount   int
	SessionSig     string
	CatalogVersion string
	SyncedAt       string
}

type SessionRelation struct {
	DatasetID       string
	SessionID       string
	ParentSessionID string
	RootSessionID   string
	SubagentRole    string
	UpdatedAt       string
}

func parseProvenanceDate(raw string) (time.Time, string) {
	raw = strings.TrimSpace(raw)
	if len(raw) < 10 {
		return time.Time{}, ""
	}
	head := raw[:10]
	day, err := time.Parse(time.DateOnly, head)
	if err != nil || day.Year() == 0 {
		return time.Time{}, ""
	}
	if len(raw) == 10 {
		return day, head
	}
	// Legacy inputs include UTC offsets, a space separator and naive UTC timestamps.
	_, separatorSize := utf8.DecodeRuneInString(raw[10:])
	raw = head + "T" + raw[10+separatorSize:]
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05Z0700", "2006-01-02T15:04:05", "2006-01-02T15:04Z07:00", "2006-01-02T15:04", "2006-01-02T15"} {
		if stamp, err := time.Parse(layout, raw); err == nil {
			return stamp, head
		}
	}
	return time.Time{}, ""
}

func LocalCalendarDate(raw string, loc *time.Location) string {
	stamp, date := parseProvenanceDate(raw)
	if date == "" || len(strings.TrimSpace(raw)) == 10 {
		return date
	}
	if loc == nil {
		loc = time.Local
	}
	return stamp.In(loc).Format(time.DateOnly)
}
