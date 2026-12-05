package domain

type SessionFlushQuantum struct {
	MaxQAs     int
	MaxEntries int
	MaxBytes   int
}

type UnknownExtraction struct {
	RowID                                                       int64
	BatchID, AttemptID, ProjectID, DatasetID, SessionID, UserID string
	EntryID, Kind, Target, Mode                                 string
}
