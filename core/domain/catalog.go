package domain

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
	RecallDescKey       int64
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
