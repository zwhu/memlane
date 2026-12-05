package domain

type DocumentRef struct{ DatasetID, DataID string }

type UserProfile struct {
	InstanceID, Kind, OperationID, Method, Status, DatasetID string
	Document, Previous                                       DocumentRef
	ContentHash                                              string
	StartedAt, UpdatedAt                                     float64
	ProgressJSON, ExtraJSON                                  string
}

type UserProfileAttempt struct {
	OperationID, InstanceID, Kind, Method, Status, DatasetID string
	Document, Previous                                       DocumentRef
	ContentHash, ErrorCode                                   string
	ExitCode                                                 *int
	FailureReason                                            string
	StartedAt, UpdatedAt                                     float64
	ProgressJSON, ExtraJSON                                  string
}

func scanUserProfile(row scanner) (UserProfile, error) {
	var p UserProfile
	err := row.Scan(&p.InstanceID, &p.Kind, &p.OperationID, &p.Method, &p.Status, &p.DatasetID, &p.Document.DatasetID,
		&p.Document.DataID, &p.Previous.DatasetID, &p.Previous.DataID, &p.ContentHash, &p.StartedAt, &p.UpdatedAt, &p.ProgressJSON,
		&p.ExtraJSON)
	return p, rowError(err)
}

type ToolGraphJob struct {
	Scope       string
	OperationID string
	DatasetID   string
	UserID      string
	Status      string
	Signature   string
	ErrorCode   string
	CreatedAt   string
	StartedAt   string
	EndedAt     string
	PayloadJSON string
}
