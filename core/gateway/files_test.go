package gateway

import (
	"fmt"

	"slices"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/engine"
)

func TestSearchRawSemanticIncludesAuthorizedQAInScoreOrder(t *testing.T) {
	s, store, fake := testServer(t, nil)
	now := time.Now()
	seedDoc(t, store, "ds", "raw", "raw_doc", "", now, -1)
	seedDoc(t, store, "ds", "rawqa:catalog-knowledge", "knowledge", "tips", now, -2)
	seedDoc(t, store, "common", "common", "common", "preference", now, -3)
	fake.hits = []engine.SearchHit{
		{DatasetID: "ds", DocumentID: "rawqa:answer", Score: 20, Metadata: map[string]any{"kind": "qa"}},
		{DatasetID: "private", DocumentID: "rawqa:private", Score: 19},
		{DatasetID: "ds", DocumentID: "rawqa:catalog-knowledge", Score: 18},
		{DatasetID: "common", DocumentID: "common", Score: 17},
		{DatasetID: "ds", DocumentID: "raw", Score: 16},
		{DatasetID: "ds", DocumentID: "rawqa:metadata-knowledge", Score: 15, Metadata: map[string]any{"kind": "knowledge"}},
		{DatasetID: "ds", DocumentID: "rawqa:", Score: 14},
	}
	for i := range 5 {
		fake.hits = append(fake.hits, engine.SearchHit{DatasetID: "ds", DocumentID: fmt.Sprintf("missing-%d", i), Score: float64(13 - i)})
	}
	seedDoc(t, store, "ds", "last", "raw_doc", "", now, -4)
	fake.hits = append(fake.hits, engine.SearchHit{DatasetID: "ds", DocumentID: "last", Score: 1})
	result := decodeResponse[struct {
		Hits []engine.SearchHit `json:"semantic_hits"`
	}](t,
		manage(t, s, "GET", "/api/search?q=answer&filter=raw&semantic=true", "", 200))
	var ids []string
	for _, hit := range result.Hits {
		ids = append(ids, hit.DocumentID)
	}
	if !slices.Equal(ids, []string{"rawqa:answer", "raw", "last"}) {
		t.Fatal(ids)
	}
}
