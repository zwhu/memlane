package gateway

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
)

type disconnectOnApply struct {
	*fakeEngine
	disconnect context.CancelFunc
	remaining  time.Duration
}

func (m *disconnectOnApply) ApplyModel(ctx context.Context, req engine.ApplyModelRequest) (engine.ApplyModelResult, error) {
	deadline, _ := ctx.Deadline()
	m.remaining = time.Until(deadline)
	m.disconnect()
	if err := ctx.Err(); err != nil {
		return engine.ApplyModelResult{}, err
	}
	return m.fakeEngine.ApplyModel(ctx, req)
}

func TestRegisteredHandoffSurvivesDesktopDisconnect(t *testing.T) {
	cases := []struct{ method, status string }{
		{"POST", "applied"}, {"GET", "applied"}, {"POST", "failed"}, {"GET", "failed"},
	}
	for _, tc := range cases {
		t.Run(tc.method+"/"+tc.status, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			ctl := &disconnectOnApply{disconnect: cancel}
			s, store, _ := testServer(t, func(c *Config) {
				ctl.fakeEngine = c.Engine.(*fakeEngine)
				c.Models = ctl
				if tc.status == "failed" {
					ctl.applyErr = &engine.EngineError{StatusCode: 409, Code: "generation_stop_unconfirmed", Err: engine.ErrConflict}
				}
			})
			p, err := store.PutGenerationProfile(t.Context(), domain.GenerationProfile{ProfileID: "next", Mode: "agent_bridge", BridgeKind: "codex", Model: "next-model"})
			must(t, err)
			path := "/api/generation/handoffs"
			if tc.method == "GET" {
				must(t, store.UpsertGenerationHandoff(t.Context(), domain.GenerationHandoff{OperationID: "once", ProfileID: p.ProfileID, ProfileRevision: p.Revision, Digest: p.Digest, Status: "result_unknown"}))
				path += "/once"
			}
			req := httptest.NewRequestWithContext(ctx, tc.method, path, strings.NewReader(`{"operation_id":"once","profile":{"id":"next","revision":1}}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+testManagement)
			resp := httptest.NewRecorder()
			s.Handler().ServeHTTP(resp, req)
			row, err := store.GetGenerationHandoff(t.Context(), "once")
			must(t, err)
			if row.ActiveCommitted != (tc.status == "applied") || row.Status != tc.status || (tc.status == "failed" && row.Reason != "generation_stop_unconfirmed") || ctl.remaining <= 30*time.Second || ctl.remaining > 2*time.Minute {
				t.Fatalf("accepted %s after client disconnected: status=%s committed=%v engine time remaining=%s", tc.method, row.Status, row.ActiveCommitted, ctl.remaining)
			}
			if tc.method == "POST" && tc.status == "applied" {
				replay := httptest.NewRequest("POST", path, strings.NewReader(`{"operation_id":"once","profile":{"id":"next","revision":1},"expected_revision":0}`))
				replay.Header = req.Header.Clone()
				resp := httptest.NewRecorder()
				s.Handler().ServeHTTP(resp, replay)
				if resp.Code != 200 || !strings.Contains(resp.Body.String(), `"status":"applied"`) || len(ctl.apply) != 1 {
					t.Fatalf("same operation after revision advanced: status %d, calls %d", resp.Code, len(ctl.apply))
				}
			}
		})
	}
}
