package app

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestDescribeFailureClassNeutralCLIBridgeCodes(t *testing.T) {
	codes := []string{
		"codex_model_failed",
		"codex_upstream_error",
		"codex_rate_limited",
		"codex_context_exceeded",
		"codex_auth_unavailable",
		"codex_process_unavailable",
		"codex_schema_failed",
		"codex_unexpected_tool_execution",
	}
	for _, code := range codes {
		exp := DescribeFailureClass(code)
		if exp.Label == code || strings.Contains(exp.Summary, code) {
			t.Fatalf("%s leaked raw error code into user-facing explanation: %+v", code, exp)
		}
		if strings.Contains(strings.ToLower(exp.Label+exp.Summary+exp.Hint), "codex") {
			t.Fatalf("%s must use neutral CLI wording (not Codex-specific): %+v", code, exp)
		}
	}
}

func TestCheckForUpdatesSanitizesRateLimitError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()

	a := New(Config{}, nil)
	a.updateCheck.apiURL = srv.URL + "/releases"
	done := make(chan struct{}, 1)
	a.Update = func(fn func()) {
		fn()
		select {
		case done <- struct{}{}:
		default:
		}
	}
	a.CheckForUpdates()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for update check")
	}
	if !strings.Contains(a.updateCheck.Error, "受限") || strings.Contains(a.updateCheck.Error, srv.URL) {
		t.Fatalf("unexpected updateCheck.Error: %q", a.updateCheck.Error)
	}
}
