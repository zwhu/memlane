package updates

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestFetchLatestReleaseFallbackFrom403ToAtom(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"API rate limit exceeded"}`))
		case "/atom":
			w.Header().Set("Content-Type", "application/atom+xml")
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <entry>
    <title>Bad host</title>
    <link rel="alternate" type="text/html" href="https://evil.example/zwhu/memlane/releases/tag/v9.9.9"/>
  </entry>
  <entry>
    <title>Non semver tag</title>
    <link rel="alternate" type="text/html" href="https://github.com/zwhu/memlane/releases/tag/nightly-latest"/>
  </entry>
  <entry>
    <title>Memlane v0.1.0-beta.9</title>
    <link rel="alternate" type="text/html" href="https://github.com/zwhu/memlane/releases/tag/v0.1.0-beta.9"/>
  </entry>
  <entry>
    <title>Memlane v0.1.0-beta.10</title>
    <link rel="alternate" type="text/html" href="https://github.com/zwhu/memlane/releases/tag/v0.1.0-beta.10"/>
  </entry>
</feed>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	latest, relURL, relName, hasUpdate, err := fetchLatestReleaseWithFallback(
		context.Background(), srv.Client(), srv.URL+"/api", srv.URL+"/atom", "0.1.0-beta.9",
	)
	if err != nil {
		t.Fatalf("expected atom fallback to succeed, got err: %v", err)
	}
	if latest != "v0.1.0-beta.10" || relURL != "https://github.com/zwhu/memlane/releases/tag/v0.1.0-beta.10" || relName != "Memlane v0.1.0-beta.10" || !hasUpdate {
		t.Fatalf("unexpected fallback result: latest=%q url=%q name=%q hasUpdate=%v", latest, relURL, relName, hasUpdate)
	}
}

func TestFetchLatestReleaseCustomAPIDoesNotFallbackToExternalAtom(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()

	_, _, _, _, err := FetchLatestRelease(context.Background(), srv.Client(), srv.URL+"/releases", "0.1.0-beta.9")
	if !errors.Is(err, ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited for custom apiURL 403, got: %v", err)
	}
	msg := UserErrorMessage(err)
	if !strings.Contains(msg, "受限") || strings.Contains(msg, srv.URL) {
		t.Fatalf("unexpected sanitized error message: %q", msg)
	}
}

func TestFetchLatestReleaseDoubleFailurePreservesRateLimitError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api":
			w.WriteHeader(http.StatusTooManyRequests)
		case "/atom":
			w.WriteHeader(http.StatusBadGateway)
		}
	}))
	defer srv.Close()

	_, _, _, _, err := fetchLatestReleaseWithFallback(
		context.Background(), srv.Client(), srv.URL+"/api", srv.URL+"/atom", "0.1.0-beta.9",
	)
	if !errors.Is(err, ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited when both API 429 and Atom 502 fail, got: %v", err)
	}
	if got := UserErrorMessage(context.DeadlineExceeded); !strings.Contains(got, "超时") {
		t.Fatalf("expected timeout message, got %q", got)
	}
	if got := UserErrorMessage(ErrInvalidFeed); !strings.Contains(got, "解析失败") {
		t.Fatalf("expected invalid feed message, got %q", got)
	}
}

func TestLiveFetchLatestReleaseFallbackProbe(t *testing.T) {
	if os.Getenv("MEMLANE_LIVE_UPDATES_PROBE") == "" {
		t.Skip("set MEMLANE_LIVE_UPDATES_PROBE=1 to run live GitHub release fallback check")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	latest, relURL, relName, hasUpdate, err := FetchLatestRelease(ctx, &http.Client{Timeout: 10 * time.Second}, DefaultReleasesAPIURL, AppVersion)
	if err != nil {
		t.Fatalf("live FetchLatestRelease failed: %v", err)
	}
	t.Logf("LIVE_UPDATES_OK: latest=%s hasUpdate=%v url=%s name=%q", latest, hasUpdate, relURL, relName)
}
