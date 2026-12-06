package bridge

import "testing"

func TestClassifyPiMessageFailure(t *testing.T) {
	cases := []struct {
		name       string
		stopReason string
		errMsg     string
		wantCode   string
		wantStatus int
		wantClass  FaultClass
		retryable  bool
	}{
		{
			name:       "fetch failed network drop",
			stopReason: "error",
			errMsg:     "TypeError: fetch failed",
			wantCode:   "pi_connection_failed",
			wantStatus: 502,
			wantClass:  FaultUnavailable,
			retryable:  true,
		},
		{
			name:       "dns lookup failure",
			stopReason: "error",
			errMsg:     "getaddrinfo ENOTFOUND api.deepseek.com",
			wantCode:   "pi_connection_failed",
			wantStatus: 502,
			wantClass:  FaultUnavailable,
			retryable:  true,
		},
		{
			name:       "connection refused",
			stopReason: "error",
			errMsg:     "connect ECONNREFUSED 127.0.0.1:443",
			wantCode:   "pi_connection_failed",
			wantStatus: 502,
			wantClass:  FaultUnavailable,
			retryable:  true,
		},
		{
			name:       "connection reset",
			stopReason: "error",
			errMsg:     "read ECONNRESET",
			wantCode:   "pi_connection_failed",
			wantStatus: 502,
			wantClass:  FaultUnavailable,
			retryable:  true,
		},
		{
			name:       "premature stream termination",
			stopReason: "error",
			errMsg:     "terminated: other side closed",
			wantCode:   "pi_stream_disconnected",
			wantStatus: 502,
			wantClass:  FaultUnavailable,
			retryable:  true,
		},
		{
			name:       "responses stream ended early",
			stopReason: "error",
			errMsg:     "Stream ended before a terminal response event",
			wantCode:   "pi_stream_disconnected",
			wantStatus: 502,
			wantClass:  FaultUnavailable,
			retryable:  true,
		},
		{
			name:       "aborted without message",
			stopReason: "aborted",
			errMsg:     "",
			wantCode:   "pi_stream_disconnected",
			wantStatus: 502,
			wantClass:  FaultUnavailable,
			retryable:  true,
		},
		{
			name:       "http 429 rate limited",
			stopReason: "error",
			errMsg:     "429 Too Many Requests: rate limit exceeded",
			wantCode:   "pi_rate_limited",
			wantStatus: 429,
			wantClass:  FaultRateLimited,
			retryable:  true,
		},
		{
			name:       "http 502 bad gateway",
			stopReason: "error",
			errMsg:     "502 Bad Gateway",
			wantCode:   "pi_upstream_error",
			wantStatus: 502,
			wantClass:  FaultUnavailable,
			retryable:  true,
		},
		{
			name:       "upstream overloaded 529",
			stopReason: "error",
			errMsg:     "529 Overloaded",
			wantCode:   "pi_upstream_error",
			wantStatus: 502,
			wantClass:  FaultUnavailable,
			retryable:  true,
		},
		{
			name:       "http 401 unauthorized",
			stopReason: "error",
			errMsg:     "401 Incorrect API key provided",
			wantCode:   "pi_authentication_required",
			wantStatus: 409,
			wantClass:  FaultAuthRequired,
			retryable:  false,
		},
		{
			name:       "context length exceeded",
			stopReason: "error",
			errMsg:     "This model's maximum context length is 128000 tokens",
			wantCode:   "pi_context_exceeded",
			wantStatus: 400,
			wantClass:  FaultContextExceeded,
			retryable:  false,
		},
		{
			name:       "output truncated length",
			stopReason: "length",
			errMsg:     "",
			wantCode:   "pi_output_limit",
			wantStatus: 502,
			wantClass:  FaultModelFailed,
			retryable:  false,
		},
		{
			name:       "quota exhaustion",
			stopReason: "error",
			errMsg:     "429 You exceeded your current quota (insufficient_quota)",
			wantCode:   "pi_quota_exceeded",
			wantStatus: 429,
			wantClass:  FaultRateLimited,
			retryable:  true,
		},
		{
			name:       "numeric id does not false-match 429 or 500",
			stopReason: "error",
			errMsg:     "model error trace_id=150042900",
			wantCode:   "pi_model_failed",
			wantStatus: 502,
			wantClass:  FaultModelFailed,
			retryable:  false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyPiMessageFailure(tc.stopReason, tc.errMsg)
			if got.Code != tc.wantCode || got.Status != tc.wantStatus || got.FaultClass() != tc.wantClass {
				t.Fatalf("got (code=%s status=%d class=%s), want (code=%s status=%d class=%s)",
					got.Code, got.Status, got.FaultClass(), tc.wantCode, tc.wantStatus, tc.wantClass)
			}
			if got.Phase != DispatchPhaseTerminal {
				t.Fatalf("phase = %s, want terminal", got.Phase)
			}
			gotRetryable := IsTransientUnavailable(got.Code) || IsProviderRateLimit(got.Code)
			if gotRetryable != tc.retryable {
				t.Fatalf("retryable(%s) = %t, want %t", got.Code, gotRetryable, tc.retryable)
			}
			if !IsHTTPDiagnosticCode(got.Code) {
				t.Fatalf("code %s must be allowlisted in IsHTTPDiagnosticCode", got.Code)
			}
		})
	}
}
