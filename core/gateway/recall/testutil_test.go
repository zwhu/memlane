package recall

import (
	"slices"
	"testing"

	"github.com/zwhu/memlane/core/engine"
)

func requireTestOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func requireHitIDs(t *testing.T, hits []engine.SearchHit, want []string) {
	t.Helper()
	ids := make([]string, 0, len(hits))
	for _, hit := range hits {
		ids = append(ids, hit.DocumentID)
	}
	if !slices.Equal(ids, want) {
		t.Fatalf("hit document IDs = %v, want %v", ids, want)
	}
}
