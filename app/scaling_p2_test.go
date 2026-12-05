package app

import (
	"context"
	"encoding/json"
	"github.com/zwhu/memlane/app/api"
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
		case "/api/capabilities":
			_ = json.NewEncoder(w).Encode(ControlCapabilities{
				APIVersions: []string{"v1"}, ReadingContract: readingContract,
				Features: []string{"search_v2", "local_body_fastpath_v2"},
			})
		case "/api/search/recent":
			recentDatasetID.Store("ds-common")
			_ = json.NewEncoder(w).Encode(api.RecentSearchResponse{
				RecentItems: []api.CatalogItem{{DocID: "c-1", DatasetID: "ds-common", Title: "通用最近", Kind: "knowledge"}},
			})
		case "/api/search":
			if r.Method == http.MethodGet {
				metaDatasetID.Store(r.URL.Query().Get("dataset_id"))
				_ = json.NewEncoder(w).Encode(api.SearchResponse{
					OK:    true,
					Query: r.URL.Query().Get("q"),
					Items: []api.SearchItem{{CatalogItem: api.CatalogItem{DocID: "c-2", DatasetID: "ds-common", Title: "通用命中", Kind: "knowledge"}}},
				})
				return
			}
			_ = writeJSON(w, map[string]any{"ok": true, "items": []any{}, "semantic_hits": []any{}})
		case "/api/knowledge/" + canonicalUUID + "/" + canonicalUUID + "/body":
			_ = json.NewEncoder(w).Encode(api.DocumentBody{
				DocumentID: hexUUID, DatasetID: hexUUID, Content: "canonical uuid body",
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
	requiref(t, !(readErr != nil || !readItem.BodyLoaded || readItem.Body != "canonical uuid body"), "canonical UUID matching failed: err=%v loaded=%v body=%q", readErr, readItem.BodyLoaded, readItem.Body)
}
