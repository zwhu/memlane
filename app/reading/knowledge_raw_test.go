package reading

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"syscall"
	"testing"
	"time"

	"github.com/zwhu/memlane/app/api"
)

func TestKnowledgeAPIFiltersSortWindowAndRefreshPolicy(t *testing.T) {
	client := readingTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/api/knowledge" || q.Get("project_id") != "p" || q.Get("sort") != "recall" ||
			q.Get("category") != "state" ||
			q.Get("recall_agent_id") != "agent" || q.Get("recall_event_id") != "event" || q.Get("limit") != "30" {
			t.Errorf("unexpected knowledge request %s", r.URL)
		}
		_ = json.NewEncoder(w).Encode(api.KnowledgePage{CatalogVersion: "v2", Items: []api.CatalogItem{
			{DocID: "older", Category: "state", RecallCount: 5, EffectiveDate: "2026-11-24"},
			{DocID: "newer", Category: "state", RecallCount: 3, EffectiveDate: "2026-11-25"},
			{DocID: "unrelated", Category: "state", RecallCount: 10},
			{DocID: "other", Category: "pitfall"},
		}})
	})
	c := KnowledgeController{KnowledgeDeps: KnowledgeDeps{Client: client}}
	page, err := c.List(t.Context(), api.KnowledgePageOptions{ProjectID: "p", Sort: "recall", Category: "state",
		RecallAgentID: "agent", RecallEventID: "event"})
	if err != nil || page.CatalogVersion != "v2" {
		t.Fatalf("page: %+v, %v", page, err)
	}
	key := func(i api.CatalogItem) string { return i.DocID }
	keep := FilterKnowledge(page.Items, KnowledgeFilter{"state", map[string]bool{"older": true, "newer": true, "other": true}}, key,
		func(i api.CatalogItem) string { return i.Category })
	SortByRecalls(keep, true, key, func(i api.CatalogItem) string { return i.EffectiveDate }, func(i api.CatalogItem) int64 { return int64(i.RecallCount) })
	if len(keep) != 2 || keep[0].DocID != "older" {
		t.Fatalf("filter/sort: %+v", keep)
	}
	if day, ok := KnowledgeDay(time.FixedZone("UTC+8", 8*3600), "2026-11-25T19:00:00Z", "2026-11-20", "2026-11-21"); !ok || day != "2026-11-20" {
		t.Fatalf("locked reading date = %s", day)
	}
	rows := make([]int, 314)
	for i := range rows {
		rows[i] = i
	}
	head, headDropped := EnforceSlidingWindowDir(rows, false)
	tail, tailDropped := EnforceSlidingWindowDir(rows, true)
	if len(head) != 300 || head[299] != 299 || headDropped[0] != 300 ||
		len(tail) != 300 || tail[0] != 14 || tailDropped[13] != 13 {
		t.Fatal("sliding window displaced the wrong edge")
	}
	if !ShouldSilentRefreshOnCatalogChange(0, false, false) || ShouldSilentRefreshOnCatalogChange(1, false, false) ||
		ShouldSilentRefreshOnCatalogChange(0, true, false) || ShouldSilentRefreshOnCatalogChange(0, false, true) {
		t.Fatal("refresh would disrupt reading")
	}
}

type recorderTransport struct{ http.Handler }

func (rt recorderTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		defer r.Body.Close()
	}
	w := httptest.NewRecorder()
	rt.ServeHTTP(w, r)
	return w.Result(), nil
}

func readingTestClient(t *testing.T, h http.HandlerFunc) *api.Client {
	t.Helper()
	cfg := api.Config{}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	switch {
	case err == nil:
		server := &httptest.Server{Listener: listener, Config: &http.Server{Handler: h}}
		server.Start()
		t.Cleanup(server.Close)
		cfg.BaseURL, cfg.HTTPClient = server.URL, server.Client()
	case errors.Is(err, syscall.EPERM), errors.Is(err, syscall.EACCES):
		cfg.BaseURL = "http://127.0.0.1"
		cfg.HTTPClient = &http.Client{Transport: recorderTransport{h}}
	default:
		t.Fatal(err)
	}
	client, err := api.NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return client
}
