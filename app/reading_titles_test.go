package app

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/settings"
)

func readingBodyJSON(w http.ResponseWriter, req *http.Request, content string) {
	parts := strings.Split(strings.TrimPrefix(req.URL.Path, "/api/knowledge/"), "/")
	ds, docID := "dataset", ""
	if len(parts) >= 2 {
		ds, docID = parts[0], parts[1]
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"dataset_id":  ds,
		"document_id": docID,
		"content":     content,
		"mime_type":   "text/markdown",
	})
}

func readingTestItem(id, version string) Item {
	d := lessonDocument()
	d.ID = id
	d.ContentHash = version
	return Item{ID: id, Dataset: d.Dataset, Kind: "知识", Document: &d}
}

func TestReadingSchedulerConcurrencyDedupAndCache(t *testing.T) {
	var active, peak, calls atomic.Int32
	gate := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		n := active.Add(1)
		defer active.Add(-1)
		for {
			old := peak.Load()
			if n <= old || peak.CompareAndSwap(old, n) {
				break
			}
		}
		<-gate
		readingBodyJSON(w, req, "# Session learning (session s)\n\nReadable content.")
	}))
	defer server.Close()
	r := newReadingTitles()
	c := Client{Config: Config{ProjectControl: readingControlConfig(t, server.URL)}}
	var wg sync.WaitGroup
	for n := 0; n < 30; n++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			if _, err := r.read(context.Background(), c, readingTestItem(fmt.Sprint(n), "v1"), "1", false, true); err != nil {
				t.Error(err)
			}
		}(n)
	}
	deadline := time.After(3 * time.Second)
	for calls.Load() < 4 {
		select {
		case <-deadline:
			t.Fatal("workers not started")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	if calls.Load() != 4 {
		t.Fatalf("unbounded concurrency %d", calls.Load())
	}
	close(gate)
	wg.Wait()
	if peak.Load() > 4 || calls.Load() != 30 {
		t.Fatalf("peak %d calls %d", peak.Load(), calls.Load())
	}
	for n := 0; n < 2; n++ {
		if _, e := r.read(context.Background(), c, readingTestItem("0", "v1"), "next-page", false, true); e != nil {
			t.Fatal(e)
		}
	}
	if calls.Load() != 30 {
		t.Fatal("valid version cache not reused")
	}
	if _, e := r.read(context.Background(), c, readingTestItem("0", "v2"), "next-page", false, true); e != nil {
		t.Fatal(e)
	}
	if calls.Load() != 31 {
		t.Fatal("version reused stale raw")
	}
}

func TestReadingMergeCancelTimeoutAndDenied(t *testing.T) {
	var calls atomic.Int32
	entered := make(chan struct{}, 10)
	release := make(chan struct{})
	var status atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		entered <- struct{}{}
		select {
		case <-release:
		case <-req.Context().Done():
			return
		}
		if s := status.Load(); s != 0 {
			w.WriteHeader(int(s))
			return
		}
		readingBodyJSON(w, req, "raw")
	}))
	defer server.Close()
	r := newReadingTitles()
	c := Client{Config: Config{ProjectControl: readingControlConfig(t, server.URL)}}
	i := readingTestItem("same", "v")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 2)
	go func() { _, e := r.read(ctx, c, i, "1", false, true); done <- e }()
	<-entered
	go func() { _, e := r.read(context.Background(), c, i, "1", true, false); done <- e }()
	// Wait for the second subscriber, rather than relying on a scheduling delay.
	deadline := time.Now().Add(time.Second)
	for {
		r.mu.Lock()
		waiters := 0
		for _, f := range r.flights {
			waiters = f.waiters
		}
		r.mu.Unlock()
		if waiters == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("merge not registered")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	if e := <-done; e == nil {
		t.Fatal("cancel not observed")
	}
	close(release)
	if e := <-done; e != nil {
		t.Fatal(e)
	}
	if calls.Load() != 1 {
		t.Fatal("selected item duplicated preheat")
	}
	status.Store(403)
	if _, e := r.read(context.Background(), c, i, "1", true, false); !readingUnavailable(e) {
		t.Fatal(e)
	}
	r.mu.Lock()
	cached := len(r.cache)
	r.mu.Unlock()
	if cached != 0 {
		t.Fatal("denied body cached")
	}
	status.Store(404)
	if _, e := r.read(context.Background(), c, i, "1", true, false); !readingUnavailable(e) {
		t.Fatal(e)
	}
	r.timeout = time.Nanosecond
	if _, e := r.read(context.Background(), c, readingTestItem("timeout", "v"), "1", true, false); e == nil {
		t.Fatal("timeout accepted")
	}
}

func TestReadingCredentialAndInvalidationBounds(t *testing.T) {
	token := filepath.Join(t.TempDir(), "token")
	os.WriteFile(token, []byte("first-management-token-0123456789abcdef"), 0600)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		readingBodyJSON(w, req, "raw")
	}))
	defer server.Close()
	c := Client{Config: Config{ProjectControl: &ProjectControlConfig{URL: server.URL, ManagementTokenFile: token}}}
	r := newReadingTitles()
	i := readingTestItem("d", "v")
	r.read(context.Background(), c, i, "1", false, true)
	os.WriteFile(token, []byte("second-management-token-9876543210fedcba"), 0600)
	r.read(context.Background(), c, i, "1", false, true)
	if calls.Load() != 2 {
		t.Fatal("credentials reused cache")
	}
	r.Invalidate("dataset")
	r.mu.Lock()
	if len(r.cache) != 0 {
		t.Fatal("revocation kept raw")
	}
	r.mu.Unlock()
	r.mu.Lock()
	for n := 0; n < 200; n++ {
		item := i
		item.Body = strings.Repeat("a", 100000)
		r.putLocked(readingKey{ID: fmt.Sprint(n)}, item)
	}
	if len(r.cache) > 128 || r.bytes > 8*1024*1024 {
		t.Fatal("unbounded cache")
	}
	r.mu.Unlock()
}

func TestReadingCredentialRotationRejectsInflightRaw(t *testing.T) {
	token := filepath.Join(t.TempDir(), "token")
	os.WriteFile(token, []byte("first-management-token-0123456789abcdef"), 0600)
	entered, release := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		close(entered)
		<-release
		readingBodyJSON(w, req, "old identity raw")
	}))
	defer server.Close()
	r := newReadingTitles()
	c := Client{Config: Config{ProjectControl: &ProjectControlConfig{URL: server.URL, ManagementTokenFile: token}}}
	done := make(chan error, 1)
	go func() {
		_, err := r.read(context.Background(), c, readingTestItem("d", "v"), "1", false, false)
		done <- err
	}()
	<-entered
	os.WriteFile(token, []byte("second-management-token-9876543210fedcba"), 0600)
	close(release)
	if err := <-done; err == nil || !readingUnavailable(err) {
		t.Fatal("old identity response accepted", err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.cache) != 0 {
		t.Fatal("old credential raw retained")
	}
}

func TestBaseReadingIdentityCachedAndSyncedOnTokenChange(t *testing.T) {
	root := t.TempDir()
	tokenPath := filepath.Join(root, "official.token")
	if err := os.WriteFile(tokenPath, []byte("initial-token\n"), 0600); err != nil {
		t.Fatal(err)
	}
	project := Project{ID: "p1", Name: "memlane", Dataset: "ds1"}
	a := New(Config{
		ServiceURL: "http://127.0.0.1:61255",
		TokenFile:  tokenPath,
		Projects:   []Project{project},
	}, nil)
	a.Client.PolicyRevision = "rev-1"

	baseIdentity, err := readingIdentity(Client{Config: a.Client.Config})
	if err != nil {
		t.Fatal(err)
	}
	a.access.Queues = map[string]*ProjectQueueState{
		baseIdentity + "/" + project.ID + "/" + project.Dataset: {
			Loaded: true,
			UnreadState: UnreadState{
				ServerUnreadKnown: true, ServerUnreadCount: 1, ReadIDs: map[string]bool{"doc-2": true},
			},
		},
	}

	if err := os.Remove(tokenPath); err != nil {
		t.Fatal(err)
	}
	if count := a.projectUnread(project); count != 1 {
		t.Fatalf("expected cached unread count 1 after token file removal, got %d", count)
	}
	if !a.itemIsUnread(Item{ID: "doc-1", Dataset: project.Dataset, Kind: "知识", ServerUnreadKnown: true, ServerUnread: true}) {
		t.Fatal("expected cached unread status for doc-1")
	}

	if err := os.WriteFile(tokenPath, []byte("rotated-token\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if a.syncReadingIdentity() {
		t.Fatal("expected syncReadingIdentity to report identity change after token rotation")
	}
	if !a.syncReadingIdentity() {
		t.Fatal("expected subsequent syncReadingIdentity to confirm valid stable token")
	}
	rotatedBase, err := readingIdentity(Client{Config: a.Client.Config})
	if err != nil {
		t.Fatal(err)
	}
	rotatedFull, err := readingIdentity(a.Client)
	if err != nil {
		t.Fatal(err)
	}
	if rotatedBase == baseIdentity {
		t.Fatal("rotated token did not change base reading identity")
	}
	if got := a.cachedBaseReadingIdentity(); got != rotatedBase {
		t.Fatalf("cached base identity %q != expected %q", got, rotatedBase)
	}
	if a.readingIdentity != rotatedFull {
		t.Fatalf("full readingIdentity %q != expected %q", a.readingIdentity, rotatedFull)
	}
}

func TestRenderPathQueueHelpersAvoidSyncTokenAndLocalJSONReads(t *testing.T) {
	root := t.TempDir()
	tokenPath := filepath.Join(root, "official.token")
	if err := os.WriteFile(tokenPath, []byte("cached-token-value\n"), 0600); err != nil {
		t.Fatal(err)
	}
	stateFile := filepath.Join(root, "client-state.json")
	project := Project{ID: "p1", Name: "memlane", Dataset: "ds1"}
	accessProject := AccessProject{ID: "p1", Name: "memlane", Dataset: "ds1"}
	a := New(Config{
		ServiceURL:      "http://127.0.0.1:61255",
		TokenFile:       tokenPath,
		ClientStateFile: stateFile,
		Projects:        []Project{project},
	}, nil)
	a.access.Loaded = true
	a.access.Directory.Projects = []AccessProject{accessProject}

	// Remove token file after initial cache population: render-path helpers must use cachedBaseReadingIdentity
	// and never synchronously read local JSON state files on missing queue entries.
	if err := os.Remove(tokenPath); err != nil {
		t.Fatal(err)
	}
	if alerts := a.settingsController.TrayQueueSummary().Alerts; len(alerts) != 0 {
		t.Fatalf("expected 0 tray alerts for unloaded queue without sync disk reads, got %+v", alerts)
	}
	if progress := a.settingsController.TrayQueueSummary().Progress; len(progress) != 0 {
		t.Fatalf("expected 0 tray progress for unloaded queue, got %+v", progress)
	}
	if a.existingProjectQueueState(accessProject) != nil {
		t.Fatal("tray read paths unexpectedly allocated queue state on cache miss")
	}

	// projectQueueStateForAsync allocates without reading local JSON synchronously.
	q := a.projectQueueStateForAsync(accessProject)
	if q == nil || q.ServerUnreadKnown || len(q.ReadIDs) != 0 {
		t.Fatalf("projectQueueStateForAsync unexpectedly read disk synchronously: %+v", q)
	}
	q.Next = time.Now().Add(time.Hour)
	a.refreshSidebarQueueIfDue(time.Now())
	if q.ServerUnreadKnown || len(q.ReadIDs) != 0 {
		t.Fatal("refreshSidebarQueueIfDue performed synchronous local JSON read")
	}

	// Meanwhile syncReadingIdentity must immediately detect the removed token file via readCachedToken.
	if a.syncReadingIdentity() {
		t.Fatal("expected syncReadingIdentity to detect removed token file")
	}
	if a.readingIdentity != "unavailable" {
		t.Fatalf("expected readingIdentity=unavailable after token removal, got %q", a.readingIdentity)
	}
}

// Opt-in read-only evidence against the already running official service.
// It never invokes search, a model, ingestion or indexing, and logs no raw text.
func TestReadingOfficialReadonly(t *testing.T) {
	path := os.Getenv("MEMLANE_READING_CONFIG")
	if path == "" {
		t.Skip("requires explicit existing official config")
	}
	config, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	desktop := New(config, nil)
	control, ok := desktop.accessClient()
	if !ok {
		t.Fatal("official reading check requires the project directory")
	}
	directory, err := control.directory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	desktop.applyAccessDirectory(directory)
	loader := newReadingTitles()
	type receipt struct {
		Document     string `json:"document_id"`
		Hash         string `json:"raw_sha256"`
		Versioned    bool   `json:"versioned"`
		Recognized   bool   `json:"recognized"`
		TitleDerived bool   `json:"title_derived"`
		CopiesDiffer bool   `json:"copies_differ"`
	}
	receipts := []receipt{}
	for _, project := range desktop.Config.Projects {
		items, _, err := desktop.Client.documents(ctx, project, 0, false)
		if err != nil {
			t.Fatalf("list knowledge for project %s: %v", project.ID, err)
		}
		for _, item := range items {
			read, err := loader.read(ctx, desktop.Client, item, "official-readonly", false, false)
			if err != nil {
				t.Fatal(err)
			}
			p := itemPresentation(read)
			if read.Body == "" || !read.BodyLoaded || p.DisplayTitle == "" {
				t.Fatal("missing official readable data")
			}
			receipts = append(receipts, receipt{read.ID, fmt.Sprintf("%x", sha256.Sum256([]byte(read.Body))), read.Document.ContentHash != "" || read.Document.Updated != "", p.WrapperRecognized, read.Title == p.DisplayTitle, p.VisibleBody != read.Body})
		}
	}
	encoded, _ := json.Marshal(receipts)
	t.Logf("read %d documents across %d registered projects", len(receipts), len(desktop.Config.Projects))
	t.Log("READING_OFFICIAL_METADATA " + string(encoded))
}

func TestStartTitlesCapsAt30EvenWithRawCatalogAndInvalidateReadingClearsPreviewAndMetadata(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"session_id":"s","dataset_id":"ds","user_id":"u","history_paging":true,"page_limit":20,"qas":[{"qa_id":"q1","question":"Q","answer":"A"}],"msg_count":1}`)
	}))
	defer server.Close()

	a := New(Config{ServiceURL: server.URL, Projects: []Project{{ID: "p", Dataset: "ds"}}}, nil)
	updates := make(chan func(), 256)
	a.Update = func(fn func()) { updates <- fn }
	a.page = "知识"
	a.kind = "原始记录"
	s := a.state()

	const total = 120
	items := make([]Item, 0, total)
	for i := 0; i < total; i++ {
		id := fmt.Sprintf("sess-%03d", i)
		sess := Session{ID: id, Dataset: "ds", User: "u", Updated: "2026-11-21T08:00:00Z"}
		items = append(items, Item{ID: id, Dataset: "ds", Kind: "会话", Title: id, Session: &sess})
	}
	s.Items = items
	s.RawCatalog = append([]Item(nil), items...)

	a.startTitles(s)
	// Wait until the bounded <=30 goroutines complete.
	drainReading(t, updates, func() bool {
		done := 0
		for _, it := range s.Items {
			if it.ReadingState == "ready" || it.ReadingState == "failed" || it.ReadingState == "unavailable" {
				done++
			}
		}
		return done >= maxTitlePreheatWindow
	})
	// Brief settle to catch any rogue extra requests beyond 30.
	time.Sleep(30 * time.Millisecond)
	if got := hits.Load(); got > maxTitlePreheatWindow {
		t.Fatalf("startTitles exceeded 30-item preheat cap with RawCatalog != nil: got %d requests", got)
	}

	// Verify InvalidateReading clears Item.Preview, overviewState.Snapshot.Knowledge[n].Preview, and Document.Metadata.
	d1 := Document{ID: "doc-1", Dataset: "ds", Name: "doc1.md", Metadata: map[string]any{"why_learned": "secret", "node_set": []any{"session_learnings"}}}
	d2 := Document{ID: "doc-2", Dataset: "other", Name: "doc2.md", Metadata: map[string]any{"why_learned": "keep"}}
	s.Items = []Item{
		{ID: "doc-1", Dataset: "ds", Kind: "知识", Preview: "sensitive preview", Body: "full body", BodyLoaded: true, Document: &d1},
		{ID: "doc-2", Dataset: "other", Kind: "知识", Preview: "keep preview", Body: "keep body", BodyLoaded: true, Document: &d2},
	}
	s.Knowledge.Catalog = []Item{
		{ID: "doc-1", Dataset: "ds", Kind: "知识", Preview: "catalog preview", Body: "catalog body", BodyLoaded: true, Document: &Document{ID: "doc-1", Dataset: "ds", Name: "doc1.md", Metadata: map[string]any{"secret": "x"}}},
	}
	a.overviewState.Snapshot.Knowledge = []Item{
		{ID: "doc-1", Dataset: "ds", Kind: "知识", Preview: "overview preview", Body: "overview body", BodyLoaded: true, Document: &Document{ID: "doc-1", Dataset: "ds", Name: "doc1.md", Metadata: map[string]any{"secret": "y"}}},
		{ID: "doc-2", Dataset: "other", Kind: "知识", Preview: "other preview", Body: "other body", BodyLoaded: true, Document: &Document{ID: "doc-2", Dataset: "other", Name: "doc2.md", Metadata: map[string]any{"secret": "z"}}},
	}

	a.InvalidateReading("ds")
	if s.Items[0].Preview != "" || s.Items[0].Body != "" || s.Items[0].BodyLoaded || s.Items[0].Document.Metadata != nil {
		t.Fatalf("InvalidateReading leaked s.Items fields: %+v doc=%+v", s.Items[0], s.Items[0].Document)
	}
	if len(s.Knowledge.Catalog) != 0 {
		t.Fatalf("InvalidateReading retained revoked rows in s.Knowledge.Catalog: %+v", s.Knowledge.Catalog)
	}
	if a.overviewState.Snapshot.Knowledge[0].Preview != "" || a.overviewState.Snapshot.Knowledge[0].Body != "" || a.overviewState.Snapshot.Knowledge[0].Document.Metadata != nil {
		t.Fatalf("InvalidateReading leaked overview knowledge fields: %+v doc=%+v", a.overviewState.Snapshot.Knowledge[0], a.overviewState.Snapshot.Knowledge[0].Document)
	}
	if s.Items[1].Preview != "keep preview" || s.Items[1].Document.Metadata == nil || a.overviewState.Snapshot.Knowledge[1].Preview != "other preview" {
		t.Fatalf("InvalidateReading(ds) unexpectedly cleared unrelated dataset")
	}
}

func TestScalingP1BodyFastpathAndPreviewDecoupling(t *testing.T) {
	token := p1TestTokenFile(t)
	var bodyFastCalls, officialRawCalls, markReadCalls atomic.Int32
	var markedDocIDs []string
	var markMu sync.Mutex

	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/capabilities":
			_ = json.NewEncoder(w).Encode(ControlCapabilities{
				APIVersions: []string{"v1"}, ReadingContract: readingContract,
				Features: []string{v2FeatureLocalBodyFastpath, v2FeatureKnowledgeCursor, v2FeatureReadingState},
			})
		case "/v1/projects/p1/knowledge":
			if r.Header.Get(v2HeaderReadingIdentity) == "" {
				t.Errorf("missing %s header on knowledge v2", v2HeaderReadingIdentity)
			}
			_ = json.NewEncoder(w).Encode(v2ProjectKnowledgeResponse{
				ProjectID:      "p1",
				DatasetID:      "ds-1",
				CatalogVersion: "v1",
				TotalFiltered:  3,
				UnreadCount:    2,
				CategoryCounts: map[string]int{"项目约定": 3},
				Items: []v2KnowledgeItem{
					{
						DocID:            "doc-1",
						DatasetID:        "ds-1",
						ProjectID:        "p1",
						Title:            "预览标题一",
						DocName:          "k1.md",
						EffectiveDate:    "2026-11-21",
						CreatedAt:        "2026-11-21T10:00:00Z",
						UpdatedAt:        "2026-11-21T10:00:00Z",
						ContentHash:      "hash-1",
						Kind:             "knowledge",
						Category:         "项目约定",
						LessonType:       "convention",
						SessionID:        "codex_s1",
						RecallCount:      3,
						IsUnread:         true,
						PreviewText:      "服务端截断预览文本，绝对不能当作完整正文或触发已读。",
						PreviewTruncated: true,
					},
					{
						DocID:            "doc-denied",
						DatasetID:        "ds-1",
						ProjectID:        "p1",
						Title:            "受限文档",
						EffectiveDate:    "2026-11-20",
						CreatedAt:        "2026-11-20T10:00:00Z",
						ContentHash:      "hash-denied",
						Kind:             "knowledge",
						Category:         "项目约定",
						LessonType:       "convention",
						PreviewText:      "受限预览",
						PreviewTruncated: true,
					},
					{
						DocID:            "doc-trunc",
						DatasetID:        "ds-1",
						ProjectID:        "p1",
						Title:            "超大截断文档",
						DocName:          "k-trunc.md",
						EffectiveDate:    "2026-11-19",
						CreatedAt:        "2026-11-19T10:00:00Z",
						ContentHash:      "hash-trunc",
						Kind:             "knowledge",
						Category:         "项目约定",
						LessonType:       "convention",
						IsUnread:         true,
						PreviewText:      "超大文档预览",
						PreviewTruncated: true,
					},
				},
			})
		case "/v1/datasets/ds-1/documents/doc-1/body":
			bodyFastCalls.Add(1)
			bodyText := "# Session learning (session codex_s1)\n\n这是完整的正文内容。"
			_ = json.NewEncoder(w).Encode(v2DocumentBodyResponse{
				ID:          "doc-1",
				DatasetID:   "ds-1",
				Body:        &bodyText,
				MIMEType:    "text/markdown",
				ContentHash: "hash-1",
				Truncated:   false,
				BytesTotal:  int64(len(bodyText)),
				Source:      "local_fastpath",
			})
		case "/v1/datasets/ds-1/documents/doc-trunc/body":
			bodyFastCalls.Add(1)
			bodyText := "# Session learning (session codex_s1)\n\n这是完整的 8MiB 截断标记测试正文内容。"
			_ = json.NewEncoder(w).Encode(v2DocumentBodyResponse{
				ID:          "doc-trunc",
				DatasetID:   "ds-1",
				Body:        &bodyText,
				MIMEType:    "text/markdown",
				ContentHash: "hash-trunc",
				Truncated:   true,
				BytesTotal:  9 * 1024 * 1024,
				Source:      "local_fastpath",
			})
		case "/v1/datasets/ds-1/documents/doc-denied/body":
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "document_path_denied"})
		case "/v1/reading-state/mark-read":
			markReadCalls.Add(1)
			var req v2ReadingStateMarkReadRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			markMu.Lock()
			markedDocIDs = append(markedDocIDs, req.DocIDs...)
			markMu.Unlock()
			_ = json.NewEncoder(w).Encode(v2ReadingStateMarkReadResponse{
				ScopeHash:   "h1",
				Marked:      len(req.DocIDs),
				UnreadCount: 0,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer control.Close()

	cognee := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/raw") {
			officialRawCalls.Add(1)
		}
		http.Error(w, "unexpected official call: "+r.URL.Path, http.StatusInternalServerError)
	}))
	defer cognee.Close()

	a, updates := p1TestApp(t, cognee.URL, control.URL, token)
	a.navigate("知识", 0)
	s := a.state()
	drainReading(t, updates, func() bool { return s.Loaded && !s.Loading && !s.Reading })

	if !s.Knowledge.V2Mode {
		t.Fatalf("expected V2Mode enabled on project knowledge pane")
	}
	if len(s.Items) != 3 {
		t.Fatalf("expected 3 items, got %d", len(s.Items))
	}
	// Item 1 (unselected) must strictly keep Preview decoupled from Body / BodyLoaded!
	unselected := s.Items[1]
	if unselected.Preview == "" || unselected.Body != "" || unselected.BodyLoaded {
		t.Fatalf("preview/body decoupling violated on unselected item: preview=%q body=%q loaded=%v", unselected.Preview, unselected.Body, unselected.BodyLoaded)
	}
	// Auto-selection and preheating must never clear unread.
	a.waitKnowledgeReadFlush()
	beforeMarks := markReadCalls.Load()
	if beforeMarks != 0 {
		t.Fatal("background selected content was marked read")
	}
	a.markKnowledgeRead(unselected)
	a.waitKnowledgeReadFlush()
	if markReadCalls.Load() != beforeMarks {
		t.Fatalf("markKnowledgeRead fired for BodyLoaded==false item!")
	}
	// Selected item 0 loaded via /v1/.../body fastpath (0 official /raw calls) and triggered mark-read.
	if bodyFastCalls.Load() != 1 || officialRawCalls.Load() != 0 {
		t.Fatalf("expected 1 fastpath body call and 0 official /raw calls, got fast=%d official=%d", bodyFastCalls.Load(), officialRawCalls.Load())
	}
	if s.Selected == nil || !s.Selected.BodyLoaded || s.Selected.BodyTruncated {
		t.Fatalf("expected selected item loaded & non-truncated via fastpath, got %+v", s.Selected)
	}
	a.selectItem(s, s.Items[0])
	drainReading(t, updates, func() bool { return !s.Reading })
	a.waitKnowledgeReadFlush()
	drainReading(t, updates, func() bool { return true })
	markMu.Lock()
	gotMarked := append([]string(nil), markedDocIDs...)
	markMu.Unlock()
	if len(gotMarked) != 1 || gotMarked[0] != "doc-1" {
		t.Fatalf("expected mark-read for doc-1 after BodyLoaded=true && !BodyTruncated, got %v", gotMarked)
	}

	// Selecting a truncated (>8 MiB) item loads via fastpath, renders the truncation notice
	// in both Light and Dark modes, and MUST NOT trigger markKnowledgeRead!
	a.selectItem(s, s.Items[2])
	drainReading(t, updates, func() bool { return !s.Reading && s.Selected != nil && s.Selected.ID == "doc-trunc" })
	if s.Selected == nil || !s.Selected.BodyLoaded || !s.Selected.BodyTruncated {
		t.Fatalf("expected truncated item loaded with BodyTruncated=true, got %+v", s.Selected)
	}
	a.waitKnowledgeReadFlush()
	markMu.Lock()
	gotMarkedAfterTrunc := append([]string(nil), markedDocIDs...)
	markMu.Unlock()
	if len(gotMarkedAfterTrunc) != 1 || gotMarkedAfterTrunc[0] != "doc-1" {
		t.Fatalf("truncated body MUST NOT mark read, got marked=%v", gotMarkedAfterTrunc)
	}

	// Render both Light and Dark modes to verify preview card & truncation notice UI build cleanly.
	for _, pref := range []string{appearanceLight, appearanceDark} {
		a.setAppearancePreference(pref)
		tt := ui.NewTester(a.View, 1200, 820)
		tt.Frame()
		if !tt.HasText("正文超过 8 MiB，已截断显示") {
			t.Fatalf("[%s] missing 8MiB truncation notice in reader", pref)
		}
	}

	// Fail-Closed check: 403 document_path_denied must NEVER fall back to Cognee /raw.
	_, err := a.Client.read(context.Background(), unselected)
	if !settings.IsControlErrorCode(err, http.StatusForbidden, "document_path_denied") {
		t.Fatalf("expected 403 document_path_denied Fail-Closed error, got %v", err)
	}
	if officialRawCalls.Load() != 0 {
		t.Fatalf("403 document_path_denied leaked fallback to official /raw (%d calls)", officialRawCalls.Load())
	}
}
