package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
)

func decodeTestJSON[T any](t *testing.T, data []byte) T {
	t.Helper()
	var out T
	requireOK(t, json.Unmarshal(data, &out))
	return out
}

func enqueueTestArchive(t *testing.T, store *domain.Store, agent domain.Agent, item domain.CaptureInboxItem, hash, at, purpose string) string {
	t.Helper()
	out, err := store.ReserveAndEnqueueCapture(t.Context(), domain.EnqueueCaptureInput{
		Receipt: domain.CaptureReceipt{CaptureKey: item.CaptureKey, UserID: agent.PrincipalID,
			DatasetID: item.DatasetID, SessionID: item.SessionID, MessageID: item.MessageID,
			PayloadSHA256: hash, EntryType: item.Kind, Status: "pending"},
		Inbox:   item,
		Archive: &domain.CaptureArchiveInput{EventAt: at, DeliveryPurpose: purpose},
	})
	if err != nil {
		t.Fatalf("enqueue archive %s: %v", item.CaptureKey, err)
	}
	return out.ArchiveID
}

type testEngine struct {
	engine.MemoryEngine
	ingest func(context.Context, engine.IngestRequest) (engine.IngestResult, error)
	search func(context.Context, engine.SearchRequest) (engine.SearchResult, error)
	delete func(context.Context, engine.Scope, string) error
}

func (e *testEngine) Health(context.Context) (engine.HealthStatus, error) {
	return engine.HealthStatus{OK: true, Engine: "test-engine", Mode: "ready", StorePath: "/private/storage"}, nil
}

func (e *testEngine) Ingest(ctx context.Context, req engine.IngestRequest) (engine.IngestResult, error) {
	return e.ingest(ctx, req)
}

func (e *testEngine) Search(ctx context.Context, req engine.SearchRequest) (engine.SearchResult, error) {
	return e.search(ctx, req)
}

func (e *testEngine) DeleteItem(ctx context.Context, scope engine.Scope, id string) error {
	return e.delete(ctx, scope, id)
}

const activeToken = "agent-secret"

const activePrincipalID = "11111111-1111-4111-8111-111111111111"

func openTestStore(t *testing.T) *domain.Store {
	t.Helper()
	store, err := domain.OpenStore(filepath.Join(t.TempDir(), "mcp.sqlite"))
	requireOK(t, err)
	t.Cleanup(func() { requireOK(t, store.Close()) })
	return store
}

func fixture(t *testing.T) (*domain.Store, *testEngine) {
	t.Helper()
	store := openTestStore(t)
	addAgent(t, store, domain.Agent{ID: "active", Name: "Active", PrincipalID: activePrincipalID, DefaultAccess: domain.AccessNone}, activeToken, 0o600)
	return store, &testEngine{}
}

func requireOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func addAgent(t *testing.T, store *domain.Store, agent domain.Agent, token string, mode os.FileMode) {
	t.Helper()
	agent.KeyFile = filepath.Join(t.TempDir(), "key")
	requireOK(t, os.WriteFile(agent.KeyFile, []byte(token+"\n"), mode))
	requireOK(t, store.UpsertAgent(t.Context(), agent))
}

func newTestServer(t *testing.T, cfg Config) http.Handler {
	t.Helper()
	server, err := NewServer(cfg)
	requireOK(t, err)
	return server.Handler()
}

func request(h http.Handler, method, path, header, token, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if header != "" {
		r.Header.Set(header, token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

func status(t *testing.T, rec *httptest.ResponseRecorder, want int) {
	t.Helper()
	if rec.Code != want {
		t.Fatalf("HTTP %d, want %d: %s", rec.Code, want, rec.Body)
	}
}

type rpcReply struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *rpcError       `json:"error"`
}

func rpc(t *testing.T, h http.Handler, body string) rpcReply {
	t.Helper()
	rec := request(h, http.MethodPost, "/", "X-Api-Key", activeToken, body)
	status(t, rec, 200)
	reply := decodeTestJSON[rpcReply](t, rec.Body.Bytes())
	if reply.JSONRPC != "2.0" || len(reply.ID) == 0 {
		t.Fatalf("invalid envelope: %s", rec.Body)
	}
	return reply
}

func callTool(t *testing.T, h http.Handler, name, args string) (json.RawMessage, string) {
	t.Helper()
	reply := rpc(t, h, fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, name, args))
	if reply.Error != nil {
		t.Fatalf("tools/call %s %s: %+v", name, args, reply.Error)
	}
	result := decodeTestJSON[struct {
		IsError           bool
		StructuredContent json.RawMessage
		Content           []struct{ Type, Text string }
	}](t, reply.Result)
	if len(result.Content) != 1 || result.Content[0].Type != "text" {
		t.Fatalf("invalid MCP tool result: %s", reply.Result)
	}
	if result.IsError {
		return nil, result.Content[0].Text
	}
	if result.StructuredContent == nil {
		t.Fatalf("no structured output: %s", reply.Result)
	}
	return result.StructuredContent, ""
}

func allow(t *testing.T, store *domain.Store, kind, id string, access domain.AccessLevel) {
	t.Helper()
	requireOK(t, store.SetACLOverride(t.Context(), domain.ACLOverride{TargetKind: kind, TargetID: id, AgentID: "active", Access: &access}))
}
