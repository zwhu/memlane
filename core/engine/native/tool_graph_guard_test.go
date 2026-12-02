package native

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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

func TestNativeToolGraphBatchChecksRevocationAfterDatasetLock(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var calls atomic.Int32
	e, digest := openToolGraphTest(t, func(_ context.Context, _ CompletionRequest) (string, error) {
		calls.Add(1)
		return emptyToolGraph, nil
	})
	scope := engine.Scope{DatasetID: "ds"}
	id := ingestToolGraphTrace(t, e, scope, "s", "revoked.go")
	preview := toolGraphPreview(t, e, engine.ToolGraphPreviewRequest{Scope: scope, SessionIDs: []string{"s"}})
	req, _ := prepareToolGraphTestBatch(t, e, engine.ToolGraphBatchRequest{
		Scope: scope, Review: preview.Sessions[0], Token: "revoked-batch", OperationID: "automatic", ExpectedModelDigest: digest,
	})
	unlock, err := e.datasetLocks.acquire(ctx, scope.DatasetID)
	must(t, err)
	var released bool
	defer func() {
		if !released {
			unlock()
		}
	}()
	// The native package accepts a caller's error without depending on domain.
	revoked := errors.New("tool graph disabled before engine start")
	var disabled atomic.Bool
	req.BeforeStart = func(context.Context) error {
		if disabled.Load() {
			return revoked
		}
		return errors.New("guard ran before the dataset lock was released")
	}
	done := make(chan error, 1)
	go func() {
		_, err := e.ToolGraphBatch(ctx, req)
		done <- err
	}()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		e.datasetLocks.mu.Lock()
		waiting := e.datasetLocks.slots[scope.DatasetID].refs == 2
		e.datasetLocks.mu.Unlock()
		if waiting {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("batch exited before waiting for the dataset lock: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-ticker.C:
		}
	}
	disabled.Store(true)
	unlock()
	released = true
	select {
	case err := <-done:
		if !errors.Is(err, revoked) {
			t.Errorf("run returned %v, want revocation", err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	var state string
	var attempts int
	must(t, e.store.Writer().QueryRowContext(ctx, `SELECT tool_graph_state FROM raw_entries WHERE id=?`, id).Scan(&state))
	must(t, e.store.Writer().QueryRowContext(ctx, `SELECT count(*) FROM extract_attempts WHERE mode='tool_graph'`).Scan(&attempts))
	if calls.Load() != 0 || state != ToolGraphStatePending || attempts != 0 {
		t.Fatalf("revoked batch reached engine work: calls=%d trace=%s staged attempts=%d", calls.Load(), state, attempts)
	}
}
