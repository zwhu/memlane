package domain

type CatalogDocKey struct {
	DatasetID string
	DocID     string
}

type CatalogTitleHint struct {
	DocLabel        string
	ContentHash     string
	RawDataLocation string
}

type CatalogPublishDoc struct {
	CatalogDoc
	Provenance *DocumentProvenance
}

type CatalogPublishInput struct {
	DatasetID  string
	Exists     bool
	SnapshotAt string
	Attempt    CatalogPublishAttempt
	Docs       []CatalogPublishDoc
	Sessions   []CatalogSession
}

type CatalogPublishStats struct {
	Datasets             int
	DocsProjected        int
	KnowledgeCount       int
	CommonCount          int
	RawDocCount          int
	PendingRawCount      int
	SessionsProjected    int
	DistinctSessionUsers int
	ProvenanceLocked     int
}

type CatalogPublishState struct {
	DatasetID   string
	ProjectID   string
	Status      string
	LastError   string
	LastErrorAt string
	Attempts    int
	UpdatedAt   string
}

type CatalogPublishAttempt struct {
	revision     string
	sessionsOnly bool
}
