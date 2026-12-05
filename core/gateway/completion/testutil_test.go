package completion

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func requireTestOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func exitProfile(t *testing.T, status int) *ActiveProfile {
	t.Helper()
	return setupProfile(t, fmt.Sprintf("#!/bin/sh\nexit %d\n", status))
}

func completeRequest(s *Server, ctx context.Context) *httptest.ResponseRecorder {
	return request(s, ctx, http.MethodPost, "/v1/chat/completions", testToken, testRequest)
}

func awaitCompletion[T any](t *testing.T, ctx context.Context, ch <-chan T) T {
	t.Helper()
	select {
	case result := <-ch:
		return result
	case <-ctx.Done():
		t.Fatalf("completion event did not arrive: %v", ctx.Err())
		var zero T
		return zero
	}
}

func recordTestPeak(peak *atomic.Int32, current int32) {
	for {
		previous := peak.Load()
		if current <= previous || peak.CompareAndSwap(previous, current) {
			return
		}
	}
}
