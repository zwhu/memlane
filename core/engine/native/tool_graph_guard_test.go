package native

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/zwhu/memlane/core/engine"
)

func TestSessionDistillationWithoutExpectedIDsOnlyReadsQA(t *testing.T) {
	const marker = "UNAUTHORIZED_PENDING_TRACE"
	var requests []CompletionRequest
	e := openSlice2(t, Config{StorePath: t.TempDir(), Completer: completionFunc(func(_ context.Context, req CompletionRequest) (string, error) {
		requests = append(requests, req)
		return emptyDistillation, nil
	})})
	qa := qaCapture(t, e, "s", "")
	trace := ingestToolGraphTrace(t, e, engine.Scope{DatasetID: "ds"}, "s", marker+".go")
	result, err := e.Extract(t.Context(), extractionRequest("unscoped"))
	must(t, err)
	if !result.OK || !slices.Equal(result.CoveredEntryIDs, []string{qa}) || outcome(t, e, trace) != "pending" {
		t.Errorf("unexpected entry coverage: %+v; trace state=%s", result, outcome(t, e, trace))
	}
	if len(requests) != 1 || !strings.Contains(requests[0].Messages[1].Content, "How does Store use SQLite?") {
		t.Fatalf("expected a QA completion: %+v", requests)
	}
	for _, message := range requests[0].Messages {
		if strings.Contains(message.Content, marker) {
			t.Errorf("pending trace entered the Completer request: %s", message.Content)
		}
	}
}
