package api

import (
	"context"
	"net/http"
	"net/url"
)

// ForgottenMemory mirrors core/domain.ForgottenMemory returned by GET /api/projects/{id}/forgotten.
type ForgottenMemory struct {
	SortKey      int64  `json:"sort_key"`
	ID           string `json:"id"`
	Title        string `json:"title"`
	SupersededBy string `json:"superseded_by_id,omitempty"`
}

// ForgottenMemoriesOptions specifies keyset pagination parameters for listing forgotten memories.
type ForgottenMemoriesOptions struct {
	Limit  int
	Cursor string
}

// ForgottenMemoriesPage is the response payload of GET /api/projects/{id}/forgotten.
type ForgottenMemoriesPage struct {
	Items      []ForgottenMemory `json:"items"`
	NextCursor string            `json:"next_cursor"`
}

// RestoreForgottenMemoryResponse is the response payload of POST /api/projects/{id}/forgotten/{memory_id}/restore.
type RestoreForgottenMemoryResponse struct {
	OK       bool   `json:"ok"`
	MemoryID string `json:"memory_id"`
}

// ListForgottenMemories fetches superseded (forgotten) memories for a project.
func (c *Client) ListForgottenMemories(ctx context.Context, projectID string, opts ForgottenMemoriesOptions) (ForgottenMemoriesPage, error) {
	q := url.Values{}
	setPositive(q, "limit", opts.Limit)
	if opts.Cursor != "" {
		q.Set("cursor", opts.Cursor)
	}
	return requestValue[ForgottenMemoriesPage](ctx, c, http.MethodGet, projectPath(projectID)+"/forgotten", q, nil)
}

// RestoreForgottenMemory restores a forgotten memory back to active status.
func (c *Client) RestoreForgottenMemory(ctx context.Context, projectID, memoryID string) (RestoreForgottenMemoryResponse, error) {
	path := projectPath(projectID) + "/forgotten/" + segment(memoryID) + "/restore"
	return requestValue[RestoreForgottenMemoryResponse](ctx, c, http.MethodPost, path, nil, nil)
}
