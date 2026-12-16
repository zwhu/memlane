package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

type mcpRoundTripFunc func(*http.Request) (*http.Response, error)

func (f mcpRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestForwardMCPFrameRetriesLoopbackConnRefusedOnly(t *testing.T) {
	frame := []byte(`{"jsonrpc":"2.0","id":7,"method":"ping"}`)

	t.Run("retries ECONNREFUSED and preserves frame body", func(t *testing.T) {
		var attempts atomic.Int32
		var seenBody []byte
		client := &http.Client{Transport: mcpRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			if attempts.Add(1) < 3 {
				return nil, syscall.ECONNREFUSED
			}
			defer r.Body.Close()
			var err error
			seenBody, err = io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read retry body: %v", err)
			}
			w := httptest.NewRecorder()
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":7,"result":{}}`)
			return w.Result(), nil
		})}

		got := forwardMCPFrame(context.Background(), client, "http://127.0.0.1:18790/mcp", "tok", 5*time.Second, frame)
		if attempts.Load() != 3 {
			t.Fatalf("attempts = %d, want 3", attempts.Load())
		}
		if !bytes.Equal(seenBody, frame) {
			t.Fatalf("seen body = %q, want %q", seenBody, frame)
		}
		if want := `{"jsonrpc":"2.0","id":7,"result":{}}`; string(got) != want {
			t.Fatalf("response = %q, want %q", got, want)
		}
	})

	t.Run("does not retry non-ECONNREFUSED errors", func(t *testing.T) {
		var attempts atomic.Int32
		client := &http.Client{Transport: mcpRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			attempts.Add(1)
			return nil, syscall.ECONNRESET
		})}

		got := forwardMCPFrame(context.Background(), client, "http://127.0.0.1:18790/mcp", "tok", 5*time.Second, frame)
		if attempts.Load() != 1 {
			t.Fatalf("attempts = %d, want 1", attempts.Load())
		}
		if !bytes.Contains(got, []byte(`-32603`)) {
			t.Fatalf("expected JSON-RPC -32603 error, got %q", got)
		}
	})

	t.Run("honors parent ctx cancellation during retry backoff", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var attempts atomic.Int32
		client := &http.Client{Transport: mcpRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			if attempts.Add(1) == 1 {
				cancel()
			}
			return nil, syscall.ECONNREFUSED
		})}

		start := time.Now()
		got := forwardMCPFrame(ctx, client, "http://127.0.0.1:18790/mcp", "tok", 5*time.Second, frame)
		if got != nil {
			t.Fatalf("expected nil reply on canceled parent ctx, got %q", got)
		}
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("canceled forwardMCPFrame took %v, expected prompt return", elapsed)
		}
		if attempts.Load() != 1 {
			t.Fatalf("attempts = %d, want 1", attempts.Load())
		}
	})

	t.Run("honors request timeout during retry backoff", func(t *testing.T) {
		var attempts atomic.Int32
		client := &http.Client{Transport: mcpRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			attempts.Add(1)
			return nil, syscall.ECONNREFUSED
		})}

		start := time.Now()
		got := forwardMCPFrame(context.Background(), client, "http://127.0.0.1:18790/mcp", "tok", 150*time.Millisecond, frame)
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("timed-out forwardMCPFrame took %v, expected prompt return", elapsed)
		}
		if !bytes.Contains(got, []byte(`-32603`)) {
			t.Fatalf("expected JSON-RPC -32603 error on timeout, got %q", got)
		}
		if attempts.Load() < 1 || attempts.Load() > 3 {
			t.Fatalf("unexpected attempt count %d for 150ms timeout", attempts.Load())
		}
	})
}
