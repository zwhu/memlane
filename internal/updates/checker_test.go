package updates

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
    <title>Memlane v0.1.0-beta.10</title>
    <link rel="alternate" type="text/html" href="https://github.com/zwhu/memlane/releases/tag/v0.1.0-beta.10"/>
  </entry>
  <entry>
    <title>Memlane v0.1.0-beta.11</title>
    <link rel="alternate" type="text/html" href="https://github.com/zwhu/memlane/releases/tag/v0.1.0-beta.11"/>
  </entry>
</feed>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	latest, relURL, relName, hasUpdate, err := fetchLatestReleaseWithFallback(
		context.Background(), srv.Client(), srv.URL+"/api", srv.URL+"/atom", "0.1.0-beta.10",
	)
	if err != nil {
		t.Fatalf("expected atom fallback to succeed, got err: %v", err)
	}
	if latest != "v0.1.0-beta.11" || relURL != "https://github.com/zwhu/memlane/releases/tag/v0.1.0-beta.11" || relName != "Memlane v0.1.0-beta.11" || !hasUpdate {
		t.Fatalf("unexpected fallback result: latest=%q url=%q name=%q hasUpdate=%v", latest, relURL, relName, hasUpdate)
	}
}

func TestFetchLatestReleaseCustomAPIDoesNotFallbackToExternalAtom(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()

	_, _, _, _, err := FetchLatestRelease(context.Background(), srv.Client(), srv.URL+"/releases", "0.1.0-beta.10")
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
		context.Background(), srv.Client(), srv.URL+"/api", srv.URL+"/atom", "0.1.0-beta.10",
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

func TestUserInstallErrorMessageSanitizesURLsAndPaths(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		wantSubs []string
		forbid   []string
	}{
		{
			name: "nil",
			err:  nil,
		},
		{
			name:     "canceled",
			err:      context.Canceled,
			wantSubs: []string{"已取消"},
		},
		{
			name:     "deadline",
			err:      fmt.Errorf("download https://objects.githubusercontent.com/secret/archive.tar.gz: %w", context.DeadlineExceeded),
			wantSubs: []string{"超时"},
			forbid:   []string{"https://", "githubusercontent", "archive.tar.gz"},
		},
		{
			name:     "signature mismatch",
			err:      errors.New("ed25519 signature verification failed for /Users/alice/.memlane/update.tar.gz from https://github.com/zwhu/memlane/releases"),
			wantSubs: []string{"签名或完整性校验未通过"},
			forbid:   []string{"/Users/alice", "https://", "update.tar.gz"},
		},
		{
			name:     "permission denied",
			err:      fmt.Errorf("mkdir /Applications/.Memlane.app.update-123: %w", os.ErrPermission),
			wantSubs: []string{"无写入权限"},
			forbid:   []string{"/Applications", ".Memlane.app.update-123"},
		},
		{
			name:     "no space left",
			err:      errors.New("write /var/folders/xx/archive.tar.gz: no space left on device"),
			wantSubs: []string{"磁盘可用空间不足"},
			forbid:   []string{"/var/folders", "archive.tar.gz"},
		},
		{
			name:     "network error",
			err:      errors.New("Get https://github.com/zwhu/memlane/releases/download/v0.1.0-beta.10/memlane.tar.gz: dial tcp 1.2.3.4:443: connection reset by peer"),
			wantSubs: []string{"网络连接异常"},
			forbid:   []string{"https://", "1.2.3.4", "memlane.tar.gz"},
		},
		{
			name:     "generic unknown error",
			err:      errors.New("unexpected internal failure at /private/tmp/secret/path with https://internal.example/token=abc"),
			wantSubs: []string{"应用内更新失败"},
			forbid:   []string{"/private/tmp", "https://", "token=abc"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := UserInstallErrorMessage(tc.err)
			if tc.err == nil {
				if got != "" {
					t.Fatalf("expected empty message for nil error, got %q", got)
				}
				return
			}
			for _, sub := range tc.wantSubs {
				if !strings.Contains(got, sub) {
					t.Fatalf("expected %q to contain %q", got, sub)
				}
			}
			for _, bad := range tc.forbid {
				if strings.Contains(got, bad) {
					t.Fatalf("sanitized message %q leaked sensitive substring %q", got, bad)
				}
			}
		})
	}
}

func TestPendingUpdateReceiptLifecycleAndSymlinkProtection(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, PendingUpdateReceiptFile)

	// Non-existent receipt returns ok=false, err=nil.
	if _, ok, err := ReadPendingUpdateReceipt(path); err != nil || ok {
		t.Fatalf("expected missing receipt to return (zero, false, nil), got ok=%v err=%v", ok, err)
	}

	want := PendingUpdateReceipt{
		FromVersion:       "0.1.0-beta.9",
		TargetVersion:     "0.1.0-beta.10",
		StagedAt:          "2026-12-16T23:00:00Z",
		RelaunchRequested: true,
	}
	if err := WritePendingUpdateReceipt(path, want); err != nil {
		t.Fatalf("WritePendingUpdateReceipt failed: %v", err)
	}
	got, ok, err := ReadPendingUpdateReceipt(path)
	if err != nil || !ok || got != want {
		t.Fatalf("ReadPendingUpdateReceipt got=(%+v, %v, %v), want=(%+v, true, nil)", got, ok, err, want)
	}
	if !IsPendingUpdateFailed("0.1.0-beta.9", got) {
		t.Fatal("expected IsPendingUpdateFailed=true when current < target")
	}
	if IsPendingUpdateFailed("0.1.0-beta.10", got) {
		t.Fatal("expected IsPendingUpdateFailed=false when current == target")
	}
	if IsPendingUpdateFailed("0.1.0-beta.11", got) {
		t.Fatal("expected IsPendingUpdateFailed=false when current > target")
	}

	// Consume reads once and deletes the file.
	consumed, ok, err := ConsumePendingUpdateReceipt(path)
	if err != nil || !ok || consumed != want {
		t.Fatalf("ConsumePendingUpdateReceipt got=(%+v, %v, %v), want=(%+v, true, nil)", consumed, ok, err, want)
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Fatalf("expected receipt file to be deleted after consume, statErr=%v", statErr)
	}
	if _, ok, err := ConsumePendingUpdateReceipt(path); err != nil || ok {
		t.Fatalf("second consume should be no-op, got ok=%v err=%v", ok, err)
	}

	// Symlink protection.
	target := filepath.Join(dir, "real.json")
	if err := os.WriteFile(target, []byte(`{"target_version":"0.1.0-beta.10"}`), 0o600); err != nil {
		t.Fatalf("write target: %v", err)
	}
	linkPath := filepath.Join(dir, "link-pending-update.json")
	if err := os.Symlink(target, linkPath); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if err := WritePendingUpdateReceipt(linkPath, want); err == nil {
		t.Fatal("expected WritePendingUpdateReceipt to reject symlink")
	}
	if _, _, err := ReadPendingUpdateReceipt(linkPath); err == nil {
		t.Fatal("expected ReadPendingUpdateReceipt to reject symlink")
	}
}
