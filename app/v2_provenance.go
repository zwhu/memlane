package app

import (
	"context"
	"errors"
	"net/http"
)

type v2ProvenanceBackfillRequest struct {
	ReadingIdentity string            `json:"reading_identity"`
	Days            map[string]string `json:"days,omitempty"`
}

type v2ProvenanceBackfillResponse struct {
	Status                 string `json:"status"`
	Matched                int    `json:"matched"`
	Imported               int    `json:"imported"`
	Skipped                int    `json:"skipped"`
	Unmapped               int    `json:"unmapped"`
	HasUnconfirmedProjects bool   `json:"has_unconfirmed_projects"`
	BackupPath             string `json:"backup_path"`
}

func (c ProjectControlClient) provenanceBackfillLegacyDatesV2(ctx context.Context, req v2ProvenanceBackfillRequest) (v2ProvenanceBackfillResponse, error) {
	var out v2ProvenanceBackfillResponse
	err := c.requestWithLimit(ctx, "POST", "/v1/provenance/backfill-legacy-dates", req, &out, 512*1024)
	return out, err
}

func isControlNotFound(err error) bool {
	var ce *ControlResponseError
	return errors.As(err, &ce) && ce.Status == http.StatusNotFound
}
