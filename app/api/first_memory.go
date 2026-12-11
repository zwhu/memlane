package api

import (
	"context"
	"net/http"
	"strings"
	"time"
)

// FirstMemoryProgress identifies the captured session and, when published, its first readable memory
// along with optional recall telemetry for the onboarding "try it" live monitor.
type FirstMemoryProgress struct {
	State              string `json:"state"`
	ProjectID          string `json:"project_id,omitempty"`
	DatasetID          string `json:"dataset_id,omitempty"`
	SessionID          string `json:"session_id,omitempty"`
	UserID             string `json:"user_id,omitempty"`
	AgentID            string `json:"agent_id,omitempty"`
	AgentKind          string `json:"agent_kind,omitempty"`
	DocID              string `json:"doc_id,omitempty"`
	DocTitle           string `json:"doc_title,omitempty"`
	DocPreview         string `json:"doc_preview,omitempty"`
	DocCategory        string `json:"doc_category,omitempty"`
	Recalled           bool   `json:"recalled,omitempty"`
	CrossAgentRecalled bool   `json:"cross_agent_recalled,omitempty"`
	RecallCount        int    `json:"recall_count,omitempty"`
	RecallAgentID      string `json:"recall_agent_id,omitempty"`
	RecallAgentKind    string `json:"recall_agent_kind,omitempty"`
	RecallQuery        string `json:"recall_query,omitempty"`
}

func (c *Client) FirstMemoryProgress(ctx context.Context, since time.Time) (FirstMemoryProgress, error) {
	return requestValue[FirstMemoryProgress](ctx, c, http.MethodGet, "/api/overview/first-memory",
		queryStrings("since", since.UTC().Format(time.RFC3339Nano)), nil)
}

// SameDataset matches the gateway's dataset identity rules while preserving the
// catalog spelling for subsequent document and archive reads.
func SameDataset(a, b string) bool {
	return a == b || catalogIdentityKey(a) == catalogIdentityKey(b)
}

func catalogIdentityKey(raw string) string {
	if canonical, ok := canonicalUUID(raw); ok {
		return canonical
	}
	return raw
}

func canonicalUUID(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	switch len(s) {
	case 32:
	case 36:
		if s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
			return "", false
		}
		s = s[:8] + s[9:13] + s[14:18] + s[19:23] + s[24:]
	case 38:
		if s[0] != '{' || s[37] != '}' || s[9] != '-' || s[14] != '-' || s[19] != '-' || s[24] != '-' {
			return "", false
		}
		s = s[1:9] + s[10:14] + s[15:19] + s[20:24] + s[25:37]
	case 45:
		if !strings.EqualFold(s[:9], "urn:uuid:") || s[17] != '-' || s[22] != '-' || s[27] != '-' || s[32] != '-' {
			return "", false
		}
		s = s[9:17] + s[18:22] + s[23:27] + s[28:32] + s[33:]
	default:
		return "", false
	}
	var out [36]byte
	j := 0
	for i := range 32 {
		if i == 8 || i == 12 || i == 16 || i == 20 {
			out[j] = '-'
			j++
		}
		c := s[i]
		switch {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'f':
			out[j] = c
		case c >= 'A' && c <= 'F':
			out[j] = c + ('a' - 'A')
		default:
			return "", false
		}
		j++
	}
	return string(out[:]), true
}
