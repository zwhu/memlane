package domain

import (
	"time"
)

type SessionFlushQuantum struct {
	MaxQAs                     int
	MaxEntries                 int
	MaxBytes                   int
	AgingThreshold             time.Duration
	ContinuationAgingThreshold time.Duration
}

type UnknownExtraction struct {
	RowID                                                       int64
	BatchID, AttemptID, ProjectID, DatasetID, SessionID, UserID string
	EntryID, Kind, Target, Mode                                 string
}

const SessionFlushAgingThreshold = 15 * time.Minute
const SessionFlushContinuationAgingThreshold = 5 * time.Minute

func DefaultSessionFlushQuantum() SessionFlushQuantum {
	return SessionFlushQuantum{
		MaxQAs:                     16,
		MaxEntries:                 48,
		MaxBytes:                   48 * 1024,
		AgingThreshold:             SessionFlushAgingThreshold,
		ContinuationAgingThreshold: SessionFlushContinuationAgingThreshold,
	}
}
