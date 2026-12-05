package domain

import (
	"strings"
	"time"
	"unicode/utf8"
)

type DocumentProvenance struct {
	DatasetID, DocumentID, LessonType, StateKey, FirstSourceDate, SourceDateStatus string
	SourceQAIDs                                                                    []string
	UpdatedAt                                                                      string
	SyncSeq                                                                        int64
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

func CalendarDate(raw string) string {
	_, date := parseProvenanceDate(raw)
	return date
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
