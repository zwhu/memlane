package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestReviewFixR2CommonSearchAndCanonicalUUIDBody(t *testing.T) {
	var recentDatasetID, metaDatasetID atomic.Value

	canonicalUUID := "01234567-89ab-cdef-0123-456789abcdef"
	hexUUID := "0123456789abcdef0123456789abcdef"

	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/capabilities":
			_ = json.NewEncoder(w).Encode(ControlCapabilities{
				APIVersions: []string{"v1"}, ReadingContract: readingContract,
				Features: []string{v2FeatureSearch, v2FeatureLocalBodyFastpath},
			})
		case "/v1/search/recent":
			recentDatasetID.Store(r.URL.Query().Get("dataset_id"))
			_ = json.NewEncoder(w).Encode(v2SearchRecentResponse{
				KnowledgeItems: []v2KnowledgeItem{{DocID: "c-1", DatasetID: "ds-common", Title: "通用最近", Kind: "knowledge"}},
			})
		case "/v1/search/metadata":
			metaDatasetID.Store(r.URL.Query().Get("dataset_id"))
			_ = json.NewEncoder(w).Encode(v2SearchMetadataResponse{
				Query: r.URL.Query().Get("q"),
				Items: []v2KnowledgeItem{{DocID: "c-2", DatasetID: "ds-common", Title: "通用命中", Kind: "knowledge"}},
			})
		case "/api/search":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "items": []any{}, "semantic_hits": []any{}})
		case "/v1/datasets/" + canonicalUUID + "/documents/" + canonicalUUID + "/body":
			_ = json.NewEncoder(w).Encode(v2DocumentBodyResponse{
				ID: hexUUID, DatasetID: hexUUID, Body: strPtr("canonical uuid body"), Source: "local_fastpath",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer control.Close()

	token := p1TempToken(t)
	a, updates := p1TestApp(t, control.URL, control.URL, token)

	a.searchUI.Scope = "@common"
	a.searchUI.Query = ""
	a.runUnifiedSearch(false)
	drainReading(t, updates, func() bool { return !a.searchUI.Loading && a.searchUI.Loaded })
	if got, _ := recentDatasetID.Load().(string); got != "ds-common" {
		t.Fatalf("@common recent search expected dataset_id=ds-common, got %q", got)
	}
	a.searchUI.Query = "通用"
	a.runUnifiedSearch(false)
	drainReading(t, updates, func() bool { return !a.searchUI.Loading && a.searchUI.Loaded })
	if got, _ := metaDatasetID.Load().(string); got != "ds-common" {
		t.Fatalf("@common metadata search expected dataset_id=ds-common, got %q", got)
	}

	docUUID := Document{ID: canonicalUUID, Dataset: canonicalUUID}
	readItem, readErr := a.Client.read(context.Background(), Item{ID: canonicalUUID, Dataset: canonicalUUID, Kind: "知识", Document: &docUUID})
	if readErr != nil || !readItem.BodyLoaded || readItem.Body != "canonical uuid body" {
		t.Fatalf("canonical UUID matching failed: err=%v loaded=%v body=%q", readErr, readItem.BodyLoaded, readItem.Body)
	}
}
