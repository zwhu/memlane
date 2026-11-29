package settings

import (
	"context"
	"errors"
	"net/http"
	"net/url"
)

type ProjectMessageSummary struct {
	ProjectID               string            `json:"project_id"`
	DatasetID               string            `json:"dataset_id"`
	AutoCapture             *bool             `json:"auto_capture,omitempty"`
	AutoCaptureVersion      int64             `json:"auto_capture_version,omitempty"`
	AutomaticSave           bool              `json:"automatic_save"`
	Backlog                 *BacklogJob       `json:"backlog"`
	KnowledgeCatalogVersion string            `json:"knowledge_catalog_version"`
	PendingDocumentsCount   int               `json:"pending_documents_count"`
	Activity                []activityRow     `json:"activity"`
	Errors                  map[string]string `json:"errors"`
}

func isControlNotFound(err error) bool {
	var ce *ControlResponseError
	return errors.As(err, &ce) && ce.Status == http.StatusNotFound
}

func (c ProjectControlClient) projectMessageSummaryV2(ctx context.Context, projectID string) (ProjectMessageSummary, error) {
	var out ProjectMessageSummary
	path := "/v1/projects/" + url.PathEscape(projectID) + "/message-summary"
	err := c.RequestWithHeaders(ctx, "GET", path, nil, nil, &out, 512*1024)
	return out, err
}
