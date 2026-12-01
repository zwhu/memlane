package api

import (
	"context"
	"net/http"
	"time"

	"github.com/zwhu/memlane/core/domain"
)

// FirstMemoryProgress identifies the captured session and, when published, its first readable memory.
type FirstMemoryProgress struct {
	State     string `json:"state"`
	ProjectID string `json:"project_id,omitempty"`
	DatasetID string `json:"dataset_id,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	UserID    string `json:"user_id,omitempty"`
	AgentID   string `json:"agent_id,omitempty"`
	DocID     string `json:"doc_id,omitempty"`
}

func (c *Client) FirstMemoryProgress(ctx context.Context, since time.Time) (FirstMemoryProgress, error) {
	return requestValue[FirstMemoryProgress](ctx, c, http.MethodGet, "/api/overview/first-memory",
		queryStrings("since", since.UTC().Format(time.RFC3339Nano)), nil)
}

// SameDataset matches the gateway's dataset identity rules while preserving the
// catalog spelling for subsequent document and archive reads.
func SameDataset(a, b string) bool {
	return a == b || domain.CatalogIdentityKey(a) == domain.CatalogIdentityKey(b)
}
