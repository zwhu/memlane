package app

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestScalingP2ProvenanceBackfillSameMachineAndStopLocalWrite(t *testing.T) {
	t.Parallel()
	token := p1TestTokenFile(t)
	var backfillCalls atomic.Int32
	var receivedRaw map[string]any
	var mu sync.Mutex

	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/capabilities":
			_ = json.NewEncoder(w).Encode(ControlCapabilities{
				APIVersions: []string{"v1"}, ReadingContract: readingContract,
				Features: []string{v2FeatureProvenanceBackfill},
			})
		case "/v1/provenance/backfill-legacy-dates":
			backfillCalls.Add(1)
			var raw map[string]any
			_ = json.NewDecoder(r.Body).Decode(&raw)
			mu.Lock()
			receivedRaw = raw
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(v2ProvenanceBackfillResponse{
				Status:     "migrated",
				Matched:    5,
				Imported:   5,
				Skipped:    0,
				BackupPath: "/tmp/knowledge-source-dates-x.json.migrated.bak",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer control.Close()

	stateDir := t.TempDir()
	client := Client{
		Config: Config{
			ServiceURL:      control.URL,
			ClientStateFile: filepath.Join(stateDir, "client-state.json"),
			ProjectControl:  &ProjectControlConfig{URL: control.URL, ManagementTokenFile: token},
		},
	}

	serverAuth, err := client.backfillLegacyKnowledgeDatesV2(context.Background())
	if err != nil || !serverAuth {
		t.Fatalf("expected serverAuth=true err=nil, got auth=%v err=%v", serverAuth, err)
	}
	if backfillCalls.Load() != 1 {
		t.Fatalf("expected 1 backfill call, got %d", backfillCalls.Load())
	}
	mu.Lock()
	_, hasDays := receivedRaw["days"]
	gotIdentity, _ := receivedRaw["reading_identity"].(string)
	mu.Unlock()
	if hasDays || gotIdentity == "" {
		t.Fatalf("same-machine request must send ONLY reading_identity (no days), got %v", receivedRaw)
	}

	// Subsequent rememberKnowledgeDays must NOT write any local knowledge-source-dates-*.json
	// and must NOT send duplicate backfill calls.
	docs := []Document{{
		ID:       "k-new-1",
		Dataset:  "ds-1",
		Created:  "2026-11-21T10:00:00Z",
		Metadata: map[string]any{"node_set": []any{"session_learnings"}},
	}}
	if err := client.rememberKnowledgeDays(docs); err != nil {
		t.Fatalf("rememberKnowledgeDays failed: %v", err)
	}
	if backfillCalls.Load() != 1 {
		t.Fatalf("expected idempotent single backfill call, got %d", backfillCalls.Load())
	}
	entries, _ := os.ReadDir(stateDir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "knowledge-source-dates-") {
			t.Fatalf("client must stop writing %s once provenance_backfill_v2 is active", e.Name())
		}
	}
}

func TestScalingP2ProvenanceBackfillCustomDirDaysAndBackup(t *testing.T) {
	t.Parallel()
	token := p1TestTokenFile(t)
	var calls atomic.Int32
	var secondDays map[string]string
	var mu sync.Mutex

	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/capabilities":
			_ = json.NewEncoder(w).Encode(ControlCapabilities{
				APIVersions: []string{"v1"}, ReadingContract: readingContract,
				Features: []string{v2FeatureProvenanceBackfill},
			})
		case "/v1/provenance/backfill-legacy-dates":
			n := calls.Add(1)
			var req v2ProvenanceBackfillRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if n == 1 {
				// Simulate control server state_dir != client custom ClientStateFile dir.
				_ = json.NewEncoder(w).Encode(v2ProvenanceBackfillResponse{Status: "absent"})
				return
			}
			mu.Lock()
			secondDays = req.Days
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(v2ProvenanceBackfillResponse{
				Status:   "migrated",
				Matched:  len(req.Days),
				Imported: len(req.Days),
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer control.Close()

	stateDir := t.TempDir()
	client := Client{
		Config: Config{
			ServiceURL:      control.URL,
			ClientStateFile: filepath.Join(stateDir, "client-state.json"),
			ProjectControl:  &ProjectControlConfig{URL: control.URL, ManagementTokenFile: token},
		},
	}
	identity, err := readingIdentity(client)
	if err != nil {
		t.Fatal(err)
	}
	ownPath, ok := knowledgeSourceDatesPath(client.Config, identity)
	if !ok {
		t.Fatal("missing own knowledge source dates path")
	}
	key1 := fmt.Sprintf("%x", sha256.Sum256([]byte("ds-1/convention/k-1")))
	ownPayload, _ := json.Marshal(map[string]any{
		"schema_version": 1,
		"days":           map[string]string{key1: "2026-10-15"},
	})
	if err := os.WriteFile(ownPath, ownPayload, 0600); err != nil {
		t.Fatal(err)
	}
	// Plant an unrelated identity file in the same directory to verify strict single-identity isolation.
	otherPath := filepath.Join(stateDir, fmt.Sprintf("knowledge-source-dates-%x.json", sha256.Sum256([]byte("other-identity/"))))
	if err := os.WriteFile(otherPath, []byte(`{"schema_version":1,"days":{"`+strings.Repeat("a", 64)+`":"2026-01-01"}}`), 0600); err != nil {
		t.Fatal(err)
	}

	serverAuth, err := client.backfillLegacyKnowledgeDatesV2(context.Background())
	if err != nil || !serverAuth {
		t.Fatalf("custom dir backfill failed: auth=%v err=%v", serverAuth, err)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 calls (absent probe + explicit days), got %d", calls.Load())
	}
	mu.Lock()
	gotDays := secondDays
	mu.Unlock()
	if len(gotDays) != 1 || gotDays[key1] != "2026-10-15" {
		t.Fatalf("unexpected explicit days payload: %v", gotDays)
	}
	// Own file must be atomically renamed to .migrated.bak (never deleted).
	if _, err := os.Lstat(ownPath); !os.IsNotExist(err) {
		t.Fatalf("expected original file renamed away, stat err=%v", err)
	}
	if _, err := os.Lstat(ownPath + ".migrated.bak"); err != nil {
		t.Fatalf("expected .migrated.bak backup preserved, err=%v", err)
	}
	// Unrelated identity file must remain completely untouched.
	if _, err := os.Lstat(otherPath); err != nil {
		t.Fatalf("unrelated identity file was touched: %v", err)
	}
}

func TestScalingP2ProvenanceBackfillLegacyFallback(t *testing.T) {
	t.Parallel()
	token := p1TestTokenFile(t)
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer control.Close()

	stateDir := t.TempDir()
	client := Client{
		Config: Config{
			ServiceURL:      control.URL,
			ClientStateFile: filepath.Join(stateDir, "client-state.json"),
			ProjectControl:  &ProjectControlConfig{URL: control.URL, ManagementTokenFile: token},
		},
	}
	docs := []Document{{
		ID:       "k-legacy-1",
		Dataset:  "ds-legacy",
		Created:  "2026-11-21T08:00:00Z",
		Metadata: map[string]any{"node_set": []any{"session_learnings"}, "session_date": "2026-11-18"},
	}}
	if err := client.rememberKnowledgeDays(docs); err != nil {
		t.Fatalf("legacy fallback rememberKnowledgeDays failed: %v", err)
	}
	if docs[0].FirstSourceDate != "2026-11-18" {
		t.Fatalf("expected legacy fallback FirstSourceDate=2026-11-18, got %q", docs[0].FirstSourceDate)
	}
	identity, _ := readingIdentity(client)
	path, _ := knowledgeSourceDatesPath(client.Config, identity)
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("expected legacy knowledge-source-dates file created when capability absent, err=%v", err)
	}
}

// TestReviewFixChunkedProvenanceBackfillAndUnconfirmedRetention verifies GO-P1-07 / CC-P1-04.
func TestReviewFixChunkedProvenanceBackfillAndUnconfirmedRetention(t *testing.T) {
	provenanceBackfillTracker.mu.Lock()
	clear(provenanceBackfillTracker.completed)
	provenanceBackfillTracker.mu.Unlock()

	var mu sync.Mutex
	var chunkCounts []int
	var maxBodyBytes int
	mode := atomic.Int32{}
	mode.Store(0) // 0: same-machine partial; 1: custom-dir chunked with chunk 1 returning partial; 2: settled migrated

	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/capabilities":
			_ = json.NewEncoder(w).Encode(ControlCapabilities{
				APIVersions: []string{"v1"}, ReadingContract: readingContract,
				Features: []string{v2FeatureProvenanceBackfill},
			})
		case "/v1/provenance/backfill-legacy-dates":
			raw, _ := io.ReadAll(r.Body)
			var req v2ProvenanceBackfillRequest
			_ = json.Unmarshal(raw, &req)
			if len(req.Days) == 0 {
				if mode.Load() == 0 {
					_ = json.NewEncoder(w).Encode(v2ProvenanceBackfillResponse{
						Status: "partial", Imported: 10, Unmapped: 2, HasUnconfirmedProjects: true,
					})
					return
				}
				_ = json.NewEncoder(w).Encode(v2ProvenanceBackfillResponse{Status: "absent"})
				return
			}
			mu.Lock()
			chunkCounts = append(chunkCounts, len(req.Days))
			chunkIndex := len(chunkCounts)
			if len(raw) > maxBodyBytes {
				maxBodyBytes = len(raw)
			}
			mu.Unlock()
			if mode.Load() == 1 {
				// Return Python's exact "partial" on chunk 1 while subsequent chunks return "migrated":
				// client MUST NOT abort on chunk 1, MUST upload all remaining chunks, and MUST NOT archive.
				status := "migrated"
				unmapped := 0
				unconfirmed := false
				if chunkIndex == 1 {
					status = "partial"
					unmapped = 1
					unconfirmed = true
				}
				_ = json.NewEncoder(w).Encode(v2ProvenanceBackfillResponse{
					Status: status, Imported: len(req.Days) - unmapped, Unmapped: unmapped, HasUnconfirmedProjects: unconfirmed,
				})
				return
			}
			_ = json.NewEncoder(w).Encode(v2ProvenanceBackfillResponse{
				Status: "migrated", Imported: len(req.Days), Unmapped: 0, HasUnconfirmedProjects: false,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer control.Close()

	dir := t.TempDir()
	token := p1TempToken(t)
	cfg := Config{
		ServiceURL:      control.URL,
		TokenFile:       token,
		ClientStateFile: filepath.Join(dir, "client-state.json"),
		ProjectControl:  &ProjectControlConfig{URL: control.URL, ManagementTokenFile: token},
	}
	client := Client{Config: cfg}
	identity, err := readingIdentity(client)
	if err != nil {
		t.Fatal(err)
	}
	legacyPath, ok := knowledgeSourceDatesPath(cfg, identity)
	if !ok {
		t.Fatal("missing legacy path")
	}
	days := make(map[string]string, 1250)
	for i := 0; i < 1250; i++ {
		h := fmt.Sprintf("%x", sha256.Sum256([]byte("ds-1/key-"+strconv.Itoa(i))))
		days[h] = "2026-11-10"
	}
	payload, _ := json.Marshal(map[string]any{"schema_version": 1, "days": days})
	if err := os.WriteFile(legacyPath, payload, 0600); err != nil {
		t.Fatal(err)
	}

	// Pass 0: same-machine response returns status="partial" -> no error, not settled, file untouched.
	settled, err := client.backfillLegacyKnowledgeDatesV2(context.Background())
	if err != nil || settled {
		t.Fatalf("same-machine partial pass expected settled=false err=nil, got settled=%v err=%v", settled, err)
	}

	// Pass 1: chunk 1 returns status="partial" -> MUST continue uploading ALL remaining chunks,
	// return settled=false err=nil, and MUST keep legacy file intact without renaming to .migrated.bak.
	mode.Store(1)
	settled, err = client.backfillLegacyKnowledgeDatesV2(context.Background())
	if err != nil || settled {
		t.Fatalf("chunked partial pass expected settled=false err=nil, got settled=%v err=%v", settled, err)
	}
	if _, err := os.Stat(legacyPath); err != nil {
		t.Fatalf("legacy file must NOT be renamed while any chunk returned partial: %v", err)
	}
	mu.Lock()
	totalUploaded := 0
	for _, cnt := range chunkCounts {
		totalUploaded += cnt
		if cnt > 500 {
			t.Fatalf("chunk exceeded 500 entries: %d", cnt)
		}
	}
	if len(chunkCounts) < 3 || totalUploaded != 1250 || maxBodyBytes >= 64*1024 {
		t.Fatalf("expected all 1250 entries across >=3 chunks (<64 KiB each) despite chunk 1 partial, got chunks=%v total=%d maxBytes=%d", chunkCounts, totalUploaded, maxBodyBytes)
	}
	mu.Unlock()

	// Pass 2: projects confirmed & unmapped=0 -> MUST rename to .migrated.bak and mark settled.
	mode.Store(2)
	settled, err = client.backfillLegacyKnowledgeDatesV2(context.Background())
	if err != nil || !settled {
		t.Fatalf("confirmed pass expected settled=true err=nil, got settled=%v err=%v", settled, err)
	}
	if _, err := os.Stat(legacyPath + ".migrated.bak"); err != nil {
		t.Fatalf("expected legacy file renamed to .migrated.bak: %v", err)
	}
}

// TestReviewFixR2ProvenanceReadErrorMidModifyAndCommonSearch verifies R2-GO-P1-07, R2-GO-P1-10, R2-GO-P1-01.
func TestReviewFixR2ProvenanceReadErrorMidModifyAndCommonSearch(t *testing.T) {
	provenanceBackfillTracker.mu.Lock()
	clear(provenanceBackfillTracker.completed)
	provenanceBackfillTracker.mu.Unlock()

	var recentDatasetID, metaDatasetID atomic.Value
	var modifyFileDuringBackfill atomic.Bool
	var legacyPath string
	var absentUnconfirmed atomic.Bool

	canonicalUUID := "01234567-89ab-cdef-0123-456789abcdef"
	hexUUID := "0123456789abcdef0123456789abcdef"

	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/capabilities":
			_ = json.NewEncoder(w).Encode(ControlCapabilities{
				APIVersions: []string{"v1"}, ReadingContract: readingContract,
				Features: []string{
					v2FeatureProvenanceBackfill, v2FeatureSearch, v2FeatureLocalBodyFastpath,
				},
			})
		case "/v1/provenance/backfill-legacy-dates":
			var req v2ProvenanceBackfillRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if len(req.Days) == 0 {
				_ = json.NewEncoder(w).Encode(v2ProvenanceBackfillResponse{
					Status:                 "absent",
					HasUnconfirmedProjects: absentUnconfirmed.Load(),
				})
				return
			}
			if modifyFileDuringBackfill.Swap(false) && legacyPath != "" {
				// Mutate local file mid-upload -> client must detect stat change and skip rename!
				_ = os.WriteFile(legacyPath, []byte(`{"schema_version":1,"days":{"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa":"2026-11-22","bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb":"2026-11-22"}}`), 0600)
			}
			_ = json.NewEncoder(w).Encode(v2ProvenanceBackfillResponse{Status: "migrated", Imported: len(req.Days)})
		case "/v1/search/recent":
			recentDatasetID.Store(r.URL.Query().Get("dataset_id"))
			_ = json.NewEncoder(w).Encode(v2SearchRecentResponse{
				KnowledgeItems: []v2KnowledgeItem{{DocID: "c-1", DatasetID: "ds-common", Title: "通用最近", Kind: "knowledge"}},
			})
		case "/v1/search/metadata":
			metaDatasetID.Store(r.URL.Query().Get("dataset_id"))
			_ = json.NewEncoder(w).Encode(v2SearchMetadataResponse{
				Query: r.URL.Query().Get("q"),
				Items: []v2KnowledgeItem{{DocID: "c-2", DatasetID: "ds-common", Title: "通用命中", Kind: "knowledge"}},
			})
		case "/api/search":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "items": []any{}, "semantic_hits": []any{}})
		case "/v1/datasets/" + canonicalUUID + "/documents/" + canonicalUUID + "/body":
			_ = json.NewEncoder(w).Encode(v2DocumentBodyResponse{
				ID: hexUUID, DatasetID: hexUUID, Body: strPtr("canonical uuid body"), Source: "local_fastpath",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer control.Close()

	token := p1TempToken(t)
	a, updates := p1TestApp(t, control.URL, control.URL, token)

	// 1. R2-GO-P1-07: corrupt local dates file must return error and NOT settle.
	identity, err := readingIdentity(a.Client)
	if err != nil {
		t.Fatal(err)
	}
	var ok bool
	legacyPath, ok = knowledgeSourceDatesPath(a.Config, identity)
	if !ok {
		t.Fatal("expected legacy knowledge source dates path")
	}
	if err := os.WriteFile(legacyPath, []byte("{bad-json"), 0600); err != nil {
		t.Fatal(err)
	}
	if settled, bErr := a.Client.backfillLegacyKnowledgeDatesV2(context.Background()); bErr == nil || settled {
		t.Fatalf("corrupt local dates file must error and not settle: settled=%v err=%v", settled, bErr)
	}

	// 2. R2-GO-P1-07: absent + has_unconfirmed_projects=true must NOT settle even without local file.
	_ = os.Remove(legacyPath)
	absentUnconfirmed.Store(true)
	if settled, bErr := a.Client.backfillLegacyKnowledgeDatesV2(context.Background()); bErr != nil || settled {
		t.Fatalf("absent with has_unconfirmed_projects=true must not settle: settled=%v err=%v", settled, bErr)
	}
	absentUnconfirmed.Store(false)

	// 3. R2-GO-P1-07: file modified mid-upload must NOT rename to .migrated.bak and must NOT settle!
	if err := os.WriteFile(legacyPath, []byte(`{"schema_version":1,"days":{"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa":"2026-11-21"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	modifyFileDuringBackfill.Store(true)
	if settled, bErr := a.Client.backfillLegacyKnowledgeDatesV2(context.Background()); bErr != nil || settled {
		t.Fatalf("mid-upload file modification must defer rename and return settled=false, got settled=%v err=%v", settled, bErr)
	}
	if _, statErr := os.Stat(legacyPath); statErr != nil {
		t.Fatalf("modified local dates file was unexpectedly renamed/removed: %v", statErr)
	}
	if _, statErr := os.Stat(legacyPath + ".migrated.bak"); !os.IsNotExist(statErr) {
		t.Fatalf("expected no .migrated.bak when file changed mid-upload")
	}

	// 4. R2-GO-P1-10: @common search scope sends dataset_id=ds-common to BOTH recent and metadata endpoints.
	a.searchUI.Scope = "@common"
	a.searchUI.Query = ""
	a.runUnifiedSearch(false)
	drainReading(t, updates, func() bool { return !a.searchUI.Loading && a.searchUI.Loaded })
	if got, _ := recentDatasetID.Load().(string); got != "ds-common" {
		t.Fatalf("@common recent search expected dataset_id=ds-common, got %q", got)
	}
	a.searchUI.Query = "通用"
	a.runUnifiedSearch(false)
	drainReading(t, updates, func() bool { return !a.searchUI.Loading && a.searchUI.Loaded })
	if got, _ := metaDatasetID.Load().(string); got != "ds-common" {
		t.Fatalf("@common metadata search expected dataset_id=ds-common, got %q", got)
	}

	// 5. R2-GO-P1-01: canonical UUID matches hyphenless hex UUID in /v1/.../body response.
	docUUID := Document{ID: canonicalUUID, Dataset: canonicalUUID}
	readItem, readErr := a.Client.read(context.Background(), Item{ID: canonicalUUID, Dataset: canonicalUUID, Kind: "知识", Document: &docUUID})
	if readErr != nil || !readItem.BodyLoaded || readItem.Body != "canonical uuid body" {
		t.Fatalf("canonical UUID matching failed: err=%v loaded=%v body=%q", readErr, readItem.BodyLoaded, readItem.Body)
	}
}
