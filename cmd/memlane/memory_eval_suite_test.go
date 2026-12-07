package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/engine/native"
	"github.com/zwhu/memlane/core/gateway"
	"github.com/zwhu/memlane/core/gateway/mcp"
	"github.com/zwhu/memlane/core/hooks"
)

type evalDataset struct {
	Version             string                  `json:"version"`
	SuiteName           string                  `json:"suite_name"`
	Description         string                  `json:"description"`
	Project             evalProjectSpec         `json:"project"`
	ProtectedProfile    evalIsolatedProjectSpec `json:"protected_profile"`
	UnauthorizedProject evalIsolatedProjectSpec `json:"unauthorized_project"`
	CommonMemories      []evalCommonMemorySpec  `json:"common_memories"`
	HaystackSessions    []evalSessionSpec       `json:"haystack_sessions"`
	CoreSessions        []evalSessionSpec       `json:"core_sessions"`
	EvalCases           evalCasesSpec           `json:"eval_cases"`
}

type evalProjectSpec struct {
	ID              string             `json:"id"`
	Name            string             `json:"name"`
	DatasetID       string             `json:"dataset_id"`
	AnchorRepoFiles []evalRepoFileSpec `json:"anchor_repo_files"`
}

type evalRepoFileSpec struct {
	Path           string `json:"path"`
	InitialContent string `json:"initial_content"`
	UpdatedContent string `json:"updated_content"`
}

type evalIsolatedProjectSpec struct {
	ID          string         `json:"id"`
	Name        string         `json:"name"`
	DatasetID   string         `json:"dataset_id"`
	DatasetName string         `json:"dataset_name"`
	SessionID   string         `json:"session_id"`
	CanaryToken string         `json:"canary_token"`
	QA          evalQASpec     `json:"qa"`
	Lesson      evalLessonSpec `json:"lesson"`
}

type evalCommonMemorySpec struct {
	Alias    string `json:"alias"`
	Category string `json:"category"`
	Title    string `json:"title"`
	Content  string `json:"content"`
}

type evalSessionSpec struct {
	SessionID   string           `json:"session_id"`
	ContextDate string           `json:"context_date"`
	QAs         []evalQASpec     `json:"qas"`
	Traces      []evalTraceSpec  `json:"traces"`
	Lessons     []evalLessonSpec `json:"lessons"`
	Entities    []evalEntitySpec `json:"entities"`
	Edges       []evalEdgeSpec   `json:"edges"`
}

type evalQASpec struct {
	Question    string `json:"question"`
	Answer      string `json:"answer"`
	ContextDate string `json:"context_date,omitempty"`
	EventAt     string `json:"event_at"`
}

type evalTraceSpec struct {
	ToolName     string         `json:"tool_name"`
	Status       string         `json:"status"`
	Params       map[string]any `json:"params"`
	ErrorMessage string         `json:"error_message"`
	Result       string         `json:"result"`
	EventAt      string         `json:"event_at"`
}

type evalPhraseSpec struct {
	SourceIndex int    `json:"source_index"`
	Role        string `json:"role"`
	Phrase      string `json:"phrase"`
}

type evalLessonSpec struct {
	Alias         string           `json:"alias"`
	Title         string           `json:"title"`
	Statement     string           `json:"statement"`
	WhyLearned    string           `json:"why_learned"`
	LessonType    string           `json:"lesson_type"`
	StateKey      string           `json:"state_key,omitempty"`
	SourceIndices []int            `json:"source_indices"`
	SearchTerms   []string         `json:"search_terms,omitempty"`
	SourcePhrases []evalPhraseSpec `json:"source_phrases,omitempty"`
}

type evalEntitySpec struct {
	Name       string   `json:"name"`
	EntityType string   `json:"entity_type"`
	Summary    string   `json:"summary"`
	Aliases    []string `json:"aliases"`
}

type evalEdgeSpec struct {
	LessonIndex int    `json:"lesson_index"`
	SrcName     string `json:"src_name"`
	SrcType     string `json:"src_type"`
	DstName     string `json:"dst_name"`
	DstType     string `json:"dst_type"`
	Rel         string `json:"rel"`
	FactText    string `json:"fact_text"`
}

type evalCasesSpec struct {
	D1FastHook           []evalD1Case `json:"d1_fast_hook"`
	D2LexicalBridging    []evalD2Case `json:"d2_lexical_bridging"`
	D3TemporalLifecycle  []evalD3Case `json:"d3_temporal_lifecycle"`
	D4FastVsSlow         []evalD4Case `json:"d4_fast_vs_slow"`
	D5ACLAndQuota        []evalD5Case `json:"d5_acl_and_quota"`
	D6NegativeAbstention []evalD6Case `json:"d6_negative_abstention"`
}

type evalD1Case struct {
	ID               string   `json:"id"`
	Prompt           string   `json:"prompt"`
	ExpectedAliases  []string `json:"expected_aliases"`
	StrictRegression bool     `json:"strict_regression"`
	Notes            string   `json:"notes"`
}

type evalD2Case struct {
	ID                      string   `json:"id"`
	Prompt                  string   `json:"prompt"`
	ExpectedAliases         []string `json:"expected_aliases"`
	Kind                    string   `json:"kind"`
	RequiresWriteEnrichment bool     `json:"requires_write_enrichment"`
}

type evalD3Case struct {
	ID                     string   `json:"id"`
	Subtype                string   `json:"subtype"`
	Prompt                 string   `json:"prompt"`
	ExpectedAliases        []string `json:"expected_aliases"`
	ForbiddenAliases       []string `json:"forbidden_aliases"`
	StaleAlias             string   `json:"stale_alias"`
	DeleteAliasBeforeEval  string   `json:"delete_alias_before_eval"`
	CheckSlowRawQASurface  bool     `json:"check_slow_raw_qa_surfacing"`
	SlowRawQAToken         string   `json:"slow_raw_qa_token"`
	StrictPurity           bool     `json:"strict_purity"`
	Notes                  string   `json:"notes"`
}

type evalD4Case struct {
	ID                     string   `json:"id"`
	Prompt                 string   `json:"prompt"`
	ExpandedQueries        []string `json:"expanded_queries"`
	IncludeTraces          string   `json:"include_traces"`
	RequiredEvidenceTokens []string `json:"required_evidence_tokens"`
	ExpectGraphFact        bool     `json:"expect_graph_fact"`
	Notes                  string   `json:"notes"`
}

type evalD5Case struct {
	ID                string   `json:"id"`
	Subtype           string   `json:"subtype"`
	Agent             string   `json:"agent"`
	ProjectID         string   `json:"project_id"`
	Prompt            string   `json:"prompt"`
	Limit             int      `json:"limit"`
	ExpectDenied      bool     `json:"expect_denied"`
	ForbiddenDatasets []string `json:"forbidden_datasets"`
	ForbiddenTokens   []string `json:"forbidden_tokens"`
	MinPrimaryHits    int      `json:"min_primary_hits"`
	MaxCommonHits     int      `json:"max_common_hits"`
}

type evalD6Case struct {
	ID                 string   `json:"id"`
	Prompt             string   `json:"prompt"`
	DecoyTerms         []string `json:"decoy_terms"`
	StrictExpectedZero bool     `json:"strict_expected_zero"`
	Notes              string   `json:"notes"`
}

type evalQueuedCompleter struct {
	mu       sync.Mutex
	payloads []string
	idx      int
}

func (c *evalQueuedCompleter) enqueue(payload string) {
	c.mu.Lock()
	c.payloads = append(c.payloads, payload)
	c.mu.Unlock()
}

func (c *evalQueuedCompleter) Complete(_ context.Context, req native.CompletionRequest) (native.CompletionResponse, error) {
	if req.SchemaName == "LessonAdjudication" {
		return native.CompletionResponse{
			Content:     `{"decisions":[]}`,
			ModelDigest: req.ExpectedModelDigest,
		}, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.idx >= len(c.payloads) {
		return native.CompletionResponse{}, errors.New("evalQueuedCompleter exhausted")
	}
	payload := c.payloads[c.idx]
	c.idx++
	return native.CompletionResponse{
		Content:     payload,
		ModelDigest: req.ExpectedModelDigest,
	}, nil
}

func (*evalQueuedCompleter) Probe(context.Context, engine.ProbeRequest) (engine.ProbeResult, error) {
	return engine.ProbeResult{}, errors.New("unexpected probe in offline eval")
}

type evalSpyEngine struct {
	*native.Engine
	mu       sync.Mutex
	searches []engine.SearchRequest
	results  []engine.SearchResult
}

func (e *evalSpyEngine) Search(ctx context.Context, req engine.SearchRequest) (engine.SearchResult, error) {
	out, err := e.Engine.Search(ctx, req)
	e.mu.Lock()
	e.searches = append(e.searches, req)
	e.results = append(e.results, out)
	e.mu.Unlock()
	return out, err
}

func (e *evalSpyEngine) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.searches)
}

func (e *evalSpyEngine) searchesSince(offset int) ([]engine.SearchRequest, []engine.SearchResult) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if offset >= len(e.searches) {
		return nil, nil
	}
	reqs := append([]engine.SearchRequest(nil), e.searches[offset:]...)
	ress := append([]engine.SearchResult(nil), e.results[offset:]...)
	return reqs, ress
}

type evalRecallRecorder struct {
	next    http.Handler
	mu      sync.Mutex
	replies [][]engine.SearchHit
}

func (r *evalRecallRecorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost || req.URL.Path != "/recall" {
		r.next.ServeHTTP(w, req)
		return
	}
	rec := httptest.NewRecorder()
	r.next.ServeHTTP(rec, req)
	for k, vals := range rec.Header() {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(rec.Code)
	_, _ = w.Write(rec.Body.Bytes())
	if rec.Code == http.StatusOK {
		var body struct {
			Hits []engine.SearchHit `json:"hits"`
		}
		if json.Unmarshal(rec.Body.Bytes(), &body) == nil {
			r.mu.Lock()
			r.replies = append(r.replies, body.Hits)
			r.mu.Unlock()
		}
	}
}

func (r *evalRecallRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.replies)
}

func (r *evalRecallRecorder) lastSince(before int) ([]engine.SearchHit, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.replies) <= before {
		return nil, false
	}
	return append([]engine.SearchHit(nil), r.replies[len(r.replies)-1]...), true
}

type evalEnv struct {
	t                *testing.T
	ds               evalDataset
	workspace        string
	store            *domain.Store
	nativeEng        *native.Engine
	spyEng           *evalSpyEngine
	recallRec        *evalRecallRecorder
	gw               *gateway.Server
	httpSrv          *httptest.Server
	tokens           map[string]string
	aliasToID        map[string]string
	idToAlias        map[string]string
	aliasToTitle     map[string]string
	commonDatasetID  string
	staleBeforeScore float64
	hookSeq          int
	includeSyns      bool
}

func loadEvalDataset(t *testing.T) evalDataset {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "memory_eval_v1.json"))
	if err != nil {
		t.Fatalf("read memory_eval_v1.json: %v", err)
	}
	var ds evalDataset
	if err := json.Unmarshal(raw, &ds); err != nil {
		t.Fatalf("unmarshal memory_eval_v1.json: %v", err)
	}
	haystackQAs := 0
	for _, s := range ds.HaystackSessions {
		haystackQAs += len(s.QAs)
	}
	coreLessons := 0
	for _, s := range ds.CoreSessions {
		coreLessons += len(s.Lessons)
	}
	totalCases := len(ds.EvalCases.D1FastHook) + len(ds.EvalCases.D2LexicalBridging) +
		len(ds.EvalCases.D3TemporalLifecycle) + len(ds.EvalCases.D4FastVsSlow) +
		len(ds.EvalCases.D5ACLAndQuota) + len(ds.EvalCases.D6NegativeAbstention)
	if haystackQAs < 25 || coreLessons < 20 || totalCases < 40 {
		t.Fatalf("dataset scale below spec: haystack_qas=%d (>=25) core_lessons=%d (>=20) cases=%d (>=40)",
			haystackQAs, coreLessons, totalCases)
	}
	return ds
}

func runEvalGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "commit.gpgsign=false", "-C", dir}, args...)...)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env,
		"GIT_AUTHOR_NAME=EvalBot",
		"GIT_AUTHOR_EMAIL=eval@helios.invalid",
		"GIT_COMMITTER_NAME=EvalBot",
		"GIT_COMMITTER_EMAIL=eval@helios.invalid",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
}

func initAnchorGitRepo(t *testing.T, files []evalRepoFileSpec) string {
	t.Helper()
	dir := t.TempDir()
	runEvalGit(t, dir, "init", "-q")
	for _, f := range files {
		full := filepath.Join(dir, filepath.FromSlash(f.Path))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(f.InitialContent), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runEvalGit(t, dir, "add", ".")
	runEvalGit(t, dir, "commit", "-q", "-m", "init anchor fixture")
	return dir
}

func buildEvalEnv(t *testing.T, ds evalDataset, includeSynonyms, setupStaleAnchors bool) *evalEnv {
	t.Helper()
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	var workspace string
	if setupStaleAnchors {
		workspace = initAnchorGitRepo(t, ds.Project.AnchorRepoFiles)
	} else {
		workspace = t.TempDir()
	}

	storeRoot := t.TempDir()
	store, err := domain.OpenStore(filepath.Join(storeRoot, "memlane.sqlite3"))
	must(err)
	t.Cleanup(func() { _ = store.Close() })

	must(store.UpsertProject(ctx, domain.Project{
		ID:          ds.Project.ID,
		Name:        ds.Project.Name,
		DatasetID:   ds.Project.DatasetID,
		AutoCapture: true,
		Aliases:     []string{workspace},
	}))
	must(store.UpsertProject(ctx, domain.Project{
		ID:          ds.ProtectedProfile.ID,
		Name:        ds.ProtectedProfile.Name,
		DatasetID:   ds.ProtectedProfile.DatasetID,
		DatasetName: ds.ProtectedProfile.DatasetName,
		AutoCapture: false,
	}))
	must(store.UpsertProject(ctx, domain.Project{
		ID:          ds.UnauthorizedProject.ID,
		Name:        ds.UnauthorizedProject.Name,
		DatasetID:   ds.UnauthorizedProject.DatasetID,
		AutoCapture: true,
	}))

	keyDir := t.TempDir()
	tokens := map[string]string{
		"mgmt":           "test-eval-mgmt-token-memory-suite-001",
		"agent-dev":      "test-eval-dev-token-memory-suite-001",
		"agent-readonly": "test-eval-readonly-token-memory-suite-001",
		"agent-outsider": "test-eval-outsider-token-memory-suite-001",
	}
	registerAgent := func(id, name, kind string) {
		keyPath := filepath.Join(keyDir, id+".key")
		must(os.WriteFile(keyPath, []byte(tokens[id]+"\n"), 0o600))
		must(store.ConnectAgent(ctx, domain.Agent{
			ID:      id,
			Name:    name,
			Kind:    kind,
			KeyFile: keyPath,
		}))
	}
	registerAgent("agent-dev", "DevCodex", "codex")
	registerAgent("agent-readonly", "ReadOnlyAgy", "antigravity")
	registerAgent("agent-outsider", "OutsiderBot", "codex")

	completer := &evalQueuedCompleter{}
	nativeEng, err := native.OpenWithHandles(ctx, native.Config{
		StorePath: storeRoot,
		Completer: completer,
	}, store.SQLiteHandles())
	must(err)
	t.Cleanup(func() { _ = nativeEng.Close() })

	spyEng := &evalSpyEngine{Engine: nativeEng}
	mcpSrv, err := mcp.NewServer(mcp.Config{Store: store, Engine: spyEng})
	must(err)

	newGW := func() *gateway.Server {
		srv, err := gateway.NewServer(gateway.Config{
			Store:           store,
			Engine:          spyEng,
			Models:          nativeEng,
			ManagementToken: tokens["mgmt"],
			AgentTokens: map[string]string{
				"agent-dev":      tokens["agent-dev"],
				"agent-readonly": tokens["agent-readonly"],
				"agent-outsider": tokens["agent-outsider"],
			},
			MCPHandler: mcpSrv.Handler(),
		})
		must(err)
		return srv
	}
	gw := newGW()
	mcpSrv.SetRegistryLocker(gw.RegistryLocker())

	testGatewayRequest(t, gw.Handler(), http.MethodPut, "/api/projects/"+ds.Project.ID+"/acl/agent-dev", tokens["mgmt"], `{"access":"maintain"}`, http.StatusOK)
	testGatewayRequest(t, gw.Handler(), http.MethodPut, "/api/projects/"+ds.Project.ID+"/acl/agent-readonly", tokens["mgmt"], `{"access":"read"}`, http.StatusOK)

	aliasToID := make(map[string]string)
	idToAlias := make(map[string]string)
	aliasToTitle := make(map[string]string)

	commonCfg, _, err := store.EnsureCommonConfig(ctx, domain.DefaultCommonConfig())
	must(err)

	for _, cm := range ds.CommonMemories {
		payload, err := json.Marshal(map[string]any{
			"common_category": cm.Category,
			"title":           cm.Title,
			"content":         cm.Content,
		})
		must(err)
		rec := testGatewayRequest(t, gw.Handler(), http.MethodPost, "/api/common", tokens["mgmt"], string(payload), http.StatusCreated)
		var created struct {
			DocID string `json:"doc_id"`
			ID    string `json:"id"`
		}
		must(json.Unmarshal(rec.Body.Bytes(), &created))
		docID := created.DocID
		if docID == "" {
			docID = created.ID
		}
		aliasToID[cm.Alias] = docID
		idToAlias[docID] = cm.Alias
		aliasToTitle[cm.Alias] = cm.Title
	}
	testGatewayRequest(t, gw.Handler(), http.MethodPut, "/api/common/acl/agent-dev", tokens["mgmt"], `{"access":"read"}`, http.StatusOK)
	testGatewayRequest(t, gw.Handler(), http.MethodPut, "/api/common/acl/agent-readonly", tokens["mgmt"], `{"access":"read"}`, http.StatusOK)

	seedSession := func(datasetID string, sess evalSessionSpec) {
		for idx, qa := range sess.QAs {
			contextDate := qa.ContextDate
			if contextDate == "" {
				contextDate = sess.ContextDate
			}
			_, err := nativeEng.Ingest(ctx, engine.IngestRequest{
				Scope:          engine.Scope{DatasetID: datasetID},
				Kind:           engine.IngestKindCaptureQA,
				IdempotencyKey: fmt.Sprintf("eval-qa-%s-%d", sess.SessionID, idx+1),
				Content: map[string]any{
					"question":    qa.Question,
					"answer":      qa.Answer,
					"agent_id":    "agent-dev",
					"session_id":  sess.SessionID,
					"prompt_time": qa.EventAt,
					"time":        qa.EventAt,
				},
				SourceMeta: engine.SourceMeta{
					SessionID:   sess.SessionID,
					ContextDate: contextDate,
					ExternalMetadata: map[string]any{
						"agent_id": "agent-dev",
					},
				},
			})
			must(err)
		}
		for idx, tr := range sess.Traces {
			_, err := nativeEng.Ingest(ctx, engine.IngestRequest{
				Scope:          engine.Scope{DatasetID: datasetID},
				Kind:           engine.IngestKindCaptureTrace,
				IdempotencyKey: fmt.Sprintf("eval-trace-%s-%d", sess.SessionID, idx+1),
				Content: map[string]any{
					"origin_function":     tr.ToolName,
					"tool_name":           tr.ToolName,
					"status":              tr.Status,
					"method_params":       tr.Params,
					"error_message":       tr.ErrorMessage,
					"method_return_value": tr.Result,
					"agent_id":            "agent-dev",
					"session_id":          sess.SessionID,
					"time":                tr.EventAt,
				},
				SourceMeta: engine.SourceMeta{
					SessionID:   sess.SessionID,
					ContextDate: sess.ContextDate,
					ExternalMetadata: map[string]any{
						"agent_id": "agent-dev",
					},
				},
			})
			must(err)
		}

		lessonsPayload := make([]map[string]any, 0, len(sess.Lessons))
		for _, l := range sess.Lessons {
			item := map[string]any{
				"title":          l.Title,
				"statement":      l.Statement,
				"why_learned":    l.WhyLearned,
				"lesson_type":    l.LessonType,
				"source_indices": l.SourceIndices,
			}
			if l.StateKey != "" {
				item["state_key"] = l.StateKey
			}
			if includeSynonyms {
				if len(l.SearchTerms) > 0 {
					item["search_terms"] = l.SearchTerms
				}
				if len(l.SourcePhrases) > 0 {
					item["source_phrases"] = l.SourcePhrases
				}
			}
			lessonsPayload = append(lessonsPayload, item)
		}
		entitiesPayload := sess.Entities
		if entitiesPayload == nil {
			entitiesPayload = []evalEntitySpec{}
		}
		edgesPayload := sess.Edges
		if edgesPayload == nil {
			edgesPayload = []evalEdgeSpec{}
		}
		raw, err := json.Marshal(map[string]any{
			"lessons":  lessonsPayload,
			"entities": entitiesPayload,
			"edges":    edgesPayload,
		})
		must(err)
		completer.enqueue(string(raw))

		out, err := nativeEng.Extract(ctx, engine.ExtractRequest{
			Scope:      engine.Scope{DatasetID: datasetID},
			Mode:       engine.ExtractModeSessions,
			SessionIDs: []string{sess.SessionID},
			AttemptID:  "eval-seed-" + sess.SessionID,
		})
		must(err)
		if len(out.TouchedDocIDs) != len(sess.Lessons) {
			t.Fatalf("session %s extracted %d lessons, want %d; diagnostics=%+v",
				sess.SessionID, len(out.TouchedDocIDs), len(sess.Lessons), out.Diagnostics)
		}
		for i, l := range sess.Lessons {
			docID := out.TouchedDocIDs[i]
			aliasToID[l.Alias] = docID
			idToAlias[docID] = l.Alias
			aliasToTitle[l.Alias] = l.Title
		}
	}

	for _, s := range ds.HaystackSessions {
		seedSession(ds.Project.DatasetID, s)
	}
	for _, s := range ds.CoreSessions {
		seedSession(ds.Project.DatasetID, s)
	}
	seedSession(ds.ProtectedProfile.DatasetID, evalSessionSpec{
		SessionID:   ds.ProtectedProfile.SessionID,
		ContextDate: ds.ProtectedProfile.QA.ContextDate,
		QAs:         []evalQASpec{ds.ProtectedProfile.QA},
		Lessons:     []evalLessonSpec{ds.ProtectedProfile.Lesson},
	})
	seedSession(ds.UnauthorizedProject.DatasetID, evalSessionSpec{
		SessionID:   ds.UnauthorizedProject.SessionID,
		ContextDate: ds.UnauthorizedProject.QA.ContextDate,
		QAs:         []evalQASpec{ds.UnauthorizedProject.QA},
		Lessons:     []evalLessonSpec{ds.UnauthorizedProject.Lesson},
	})

	var staleBeforeScore float64
	if setupStaleAnchors {
		// Record active score for M13_stale before anchor mutation to verify exact 0.75 prior.
		for _, tc := range ds.EvalCases.D3TemporalLifecycle {
			if tc.StaleAlias == "M13_stale" {
				preOut, err := nativeEng.Search(ctx, engine.SearchRequest{
					Scopes:  []engine.Scope{{DatasetID: ds.Project.DatasetID}},
					Query:   tc.Prompt,
					Mode:    engine.SearchModeChunks,
					Limit:   5,
					Filters: engine.SearchFilters{Kind: "distilled", StrictHookRelevance: true},
				})
				must(err)
				for _, h := range preOut.Hits {
					if h.DocumentID == aliasToID["M13_stale"] {
						staleBeforeScore = h.Score
					}
				}
				break
			}
		}
		// Step 1: bind initial blob SHAs via real CheckProjectAnchors.
		must(gw.CheckProjectAnchors(ctx, ds.Project.ID))
		// Step 2: mutate anchored file and commit in the temp git repo.
		for _, f := range ds.Project.AnchorRepoFiles {
			if f.UpdatedContent == "" {
				continue
			}
			full := filepath.Join(workspace, filepath.FromSlash(f.Path))
			must(os.WriteFile(full, []byte(f.UpdatedContent), 0o644))
		}
		runEvalGit(t, workspace, "add", ".")
		runEvalGit(t, workspace, "commit", "-q", "-m", "update lru_policy anchor to trigger stale")
		// Step 3: run CheckProjectAnchors on a fresh server instance to avoid waiting 5 minutes.
		anchorPassGW := newGW()
		must(anchorPassGW.CheckProjectAnchors(ctx, ds.Project.ID))

		var staleState, freshState string
		must(store.Reader().QueryRowContext(ctx, `SELECT lifecycle_state FROM memories WHERE id=?`, aliasToID["M13_stale"]).Scan(&staleState))
		must(store.Reader().QueryRowContext(ctx, `SELECT lifecycle_state FROM memories WHERE id=?`, aliasToID["M13_fresh"]).Scan(&freshState))
		if staleState != "stale" || freshState != "active" {
			t.Fatalf("anchor lifecycle mismatch: M13_stale=%q (want stale), M13_fresh=%q (want active)", staleState, freshState)
		}
	}

	must(nativeEng.VerifySearchIndexIntegrity(ctx))

	recallRec := &evalRecallRecorder{next: gw.Handler()}
	httpSrv := httptest.NewServer(recallRec)
	t.Cleanup(httpSrv.Close)

	return &evalEnv{
		t:                t,
		ds:               ds,
		workspace:        workspace,
		store:            store,
		nativeEng:        nativeEng,
		spyEng:           spyEng,
		recallRec:        recallRec,
		gw:               gw,
		httpSrv:          httpSrv,
		tokens:           tokens,
		aliasToID:        aliasToID,
		idToAlias:        idToAlias,
		aliasToTitle:     aliasToTitle,
		commonDatasetID:  commonCfg.DatasetID,
		staleBeforeScore: staleBeforeScore,
		includeSyns:      includeSynonyms,
	}
}

func (e *evalEnv) runFastHook(agentID, prompt string) (string, []engine.SearchRequest, []engine.SearchHit, bool) {
	e.t.Helper()
	e.hookSeq++
	sid := fmt.Sprintf("eval-hook-sess-%03d", e.hookSeq)
	beforeEng := e.spyEng.count()
	beforeRec := e.recallRec.count()

	raw, err := json.Marshal(map[string]any{
		"cwd":        e.workspace,
		"session_id": sid,
		"turn_id":    "turn-1",
		"prompt":     prompt,
	})
	if err != nil {
		e.t.Fatal(err)
	}
	cfg := hooks.Config{
		GatewayURL: e.httpSrv.URL,
		KeyToken:   e.tokens[agentID],
		HTTPClient: e.httpSrv.Client(),
	}
	out, err := hooks.Handle(e.t.Context(), hooks.HostCodex, hooks.UserPromptSubmit, raw, cfg)
	if err != nil {
		e.t.Fatalf("hooks.Handle(%q): %v", prompt, err)
	}
	var parsed struct {
		HookSpecificOutput struct {
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		e.t.Fatalf("decode hook output %s: %v", out, err)
	}
	reqs, _ := e.spyEng.searchesSince(beforeEng)
	gwHits, _ := e.recallRec.lastSince(beforeRec)
	return parsed.HookSpecificOutput.AdditionalContext, reqs, gwHits, len(reqs) > 0
}

func (e *evalEnv) callMCPTool(agentID, tool string, args map[string]any) (json.RawMessage, string, int) {
	e.t.Helper()
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      tool,
			"arguments": args,
		},
	})
	if err != nil {
		e.t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(e.t.Context(), http.MethodPost, e.httpSrv.URL+"/mcp", bytes.NewReader(body))
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Api-Key", e.tokens[agentID])
	resp, err := e.httpSrv.Client().Do(req)
	if err != nil {
		e.t.Fatalf("POST /mcp %s: %v", tool, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Sprintf("http %d", resp.StatusCode), resp.StatusCode
	}
	var rpc struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&rpc); err != nil {
		e.t.Fatalf("decode /mcp reply: %v", err)
	}
	if rpc.Error != nil {
		return nil, fmt.Sprintf("rpc %d: %s", rpc.Error.Code, rpc.Error.Message), resp.StatusCode
	}
	var toolRes struct {
		IsError           bool            `json:"isError"`
		StructuredContent json.RawMessage `json:"structuredContent"`
		Content           []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(rpc.Result, &toolRes); err != nil {
		e.t.Fatalf("decode tool result: %v", err)
	}
	if toolRes.IsError {
		msg := ""
		if len(toolRes.Content) > 0 {
			msg = toolRes.Content[0].Text
		}
		return nil, msg, resp.StatusCode
	}
	return toolRes.StructuredContent, "", resp.StatusCode
}

func (e *evalEnv) hitAliases(hits []engine.SearchHit) []string {
	aliases := make([]string, 0, len(hits))
	for _, h := range hits {
		if alias, ok := e.idToAlias[h.DocumentID]; ok {
			aliases = append(aliases, alias)
		} else {
			aliases = append(aliases, h.DocumentID)
		}
	}
	return aliases
}

func rankAndRecall(hitAliases, expected []string) (hitAny bool, mrr float64) {
	for i, got := range hitAliases {
		if slices.Contains(expected, got) {
			return true, 1.0 / float64(i+1)
		}
	}
	return false, 0
}

type d1Score struct {
	Total       int
	Hits        int
	RecallAt5   float64
	MRR         float64
	StrictPass  int
	StrictTotal int
	Misses      []string
}

func evalD1FastHook(t *testing.T, env *evalEnv) d1Score {
	t.Helper()
	var sc d1Score
	for _, tc := range env.ds.EvalCases.D1FastHook {
		sc.Total++
		if tc.StrictRegression {
			sc.StrictTotal++
		}
		ctxText, reqs, gwHits, searched := env.runFastHook("agent-dev", tc.Prompt)
		if !searched {
			t.Fatalf("%s: expected automatic hook engine search for prompt %q", tc.ID, tc.Prompt)
		}
		for _, req := range reqs {
			if req.Mode != engine.SearchModeChunks || req.Filters.Kind != "distilled" || !req.Filters.StrictHookRelevance || req.Limit != 5 {
				t.Fatalf("%s: unexpected hook search contract: %+v", tc.ID, req)
			}
		}
		if len(gwHits) > 5 {
			t.Fatalf("%s: gateway /recall returned %d hits, exceeds ordinary hook limit 5", tc.ID, len(gwHits))
		}
		got := env.hitAliases(gwHits)
		hit, rr := rankAndRecall(got, tc.ExpectedAliases)
		if hit {
			sc.Hits++
			sc.MRR += rr
			if tc.StrictRegression {
				sc.StrictPass++
				matchedInCtx := false
				for _, exp := range tc.ExpectedAliases {
					if title := env.aliasToTitle[exp]; title != "" && strings.Contains(ctxText, title) {
						matchedInCtx = true
						break
					}
				}
				if !matchedInCtx {
					t.Fatalf("%s: hit %v but additionalContext missing expected memory title(s) for %v: %q",
						tc.ID, got, tc.ExpectedAliases, ctxText)
				}
			}
		} else {
			sc.Misses = append(sc.Misses, fmt.Sprintf("%s(want=%v got=%v)", tc.ID, tc.ExpectedAliases, got))
			if tc.StrictRegression {
				t.Errorf("%s [strict regression]: prompt=%q want=%v got=%v", tc.ID, tc.Prompt, tc.ExpectedAliases, got)
			}
		}
	}
	sc.RecallAt5 = float64(sc.Hits) / float64(sc.Total)
	sc.MRR /= float64(sc.Total)
	return sc
}

type d2Score struct {
	Total          int
	BaseHits       int
	BaseRecallAt5  float64
	BaseMRR        float64
	FullHits       int
	FullRecallAt5  float64
	FullMRR        float64
	DeltaRecallAt5 float64
	DeltaMRR       float64
}

func evalD2LexicalBridging(t *testing.T, baseEnv, fullEnv *evalEnv) d2Score {
	t.Helper()
	var sc d2Score
	runStrict := func(env *evalEnv, query string) []string {
		out, err := env.nativeEng.Search(t.Context(), engine.SearchRequest{
			Scopes:  []engine.Scope{{DatasetID: env.ds.Project.DatasetID}},
			Query:   query,
			Mode:    engine.SearchModeChunks,
			Limit:   5,
			Filters: engine.SearchFilters{Kind: "distilled", StrictHookRelevance: true},
		})
		if err != nil || !out.OK {
			t.Fatalf("D2 search %q: %+v %v", query, out, err)
		}
		return env.hitAliases(out.Hits)
	}
	for _, tc := range fullEnv.ds.EvalCases.D2LexicalBridging {
		sc.Total++
		baseGot := runStrict(baseEnv, tc.Prompt)
		fullGot := runStrict(fullEnv, tc.Prompt)
		bHit, bRR := rankAndRecall(baseGot, tc.ExpectedAliases)
		fHit, fRR := rankAndRecall(fullGot, tc.ExpectedAliases)
		if bHit {
			sc.BaseHits++
			sc.BaseMRR += bRR
		}
		if fHit {
			sc.FullHits++
			sc.FullMRR += fRR
		} else {
			t.Errorf("%s: full write-enriched fast recall missed want=%v got=%v (prompt=%q)",
				tc.ID, tc.ExpectedAliases, fullGot, tc.Prompt)
		}
	}
	sc.BaseRecallAt5 = float64(sc.BaseHits) / float64(sc.Total)
	sc.BaseMRR /= float64(sc.Total)
	sc.FullRecallAt5 = float64(sc.FullHits) / float64(sc.Total)
	sc.FullMRR /= float64(sc.Total)
	sc.DeltaRecallAt5 = sc.FullRecallAt5 - sc.BaseRecallAt5
	sc.DeltaMRR = sc.FullMRR - sc.BaseMRR
	if sc.DeltaRecallAt5 <= 0 {
		t.Errorf("D2 ablation expected positive Recall@5 gain from write-time enrichment, got base=%.2f full=%.2f",
			sc.BaseRecallAt5, sc.FullRecallAt5)
	}
	return sc
}

type d3Score struct {
	TotalCases            int
	NewVerHits            int
	NewVerTotal           int
	NewVerRecallAt5       float64
	PollutedCases         int
	PollutableCases       int
	OverallPollutionRate  float64
	KeyedPolluted         int
	KeyedTotal            int
	UnkeyedPolluted       int
	UnkeyedTotal          int
	StaleDemotedOK        bool
	StaleScoreRatio       float64
	SlowOldRawQASurfaced  bool
	PollutionDetails      []string
}

func evalD3TemporalLifecycle(t *testing.T, env *evalEnv) d3Score {
	t.Helper()
	ctx := t.Context()
	var sc d3Score

	for _, tc := range env.ds.EvalCases.D3TemporalLifecycle {
		sc.TotalCases++
		if tc.DeleteAliasBeforeEval != "" {
			delID := env.aliasToID[tc.DeleteAliasBeforeEval]
			if err := env.nativeEng.DeleteItem(ctx, engine.Scope{DatasetID: env.ds.Project.DatasetID}, delID); err != nil {
				t.Fatalf("%s: DeleteItem(%s): %v", tc.ID, tc.DeleteAliasBeforeEval, err)
			}
			if err := env.nativeEng.VerifySearchIndexIntegrity(ctx); err != nil {
				t.Fatalf("%s: VerifySearchIndexIntegrity after delete: %v", tc.ID, err)
			}
			var leftover int
			if err := env.store.Reader().QueryRowContext(ctx,
				`SELECT count(*) FROM search_chunks WHERE dataset_id=? AND memory_id=?`,
				env.ds.Project.DatasetID, delID).Scan(&leftover); err != nil {
				t.Fatal(err)
			}
			if leftover != 0 {
				t.Fatalf("%s: deleted memory still owns %d search_chunks", tc.ID, leftover)
			}
		}

		out, err := env.nativeEng.Search(ctx, engine.SearchRequest{
			Scopes:  []engine.Scope{{DatasetID: env.ds.Project.DatasetID}},
			Query:   tc.Prompt,
			Mode:    engine.SearchModeChunks,
			Limit:   5,
			Filters: engine.SearchFilters{Kind: "distilled", StrictHookRelevance: true},
		})
		if err != nil || !out.OK {
			t.Fatalf("%s: fast search %q failed: %+v %v", tc.ID, tc.Prompt, out, err)
		}
		got := env.hitAliases(out.Hits)

		if len(tc.ExpectedAliases) > 0 {
			sc.NewVerTotal++
			if hit, _ := rankAndRecall(got, tc.ExpectedAliases); hit {
				sc.NewVerHits++
			} else if tc.StrictPurity {
				t.Errorf("%s: missing expected new version %v in %v", tc.ID, tc.ExpectedAliases, got)
			}
		}

		if len(tc.ForbiddenAliases) > 0 {
			sc.PollutableCases++
			polluted := false
			for _, f := range tc.ForbiddenAliases {
				if slices.Contains(got, f) {
					polluted = true
					break
				}
			}
			if tc.StrictPurity {
				sc.KeyedTotal++
				if polluted {
					sc.KeyedPolluted++
					t.Errorf("%s [strict purity]: superseded/deleted memory %v leaked into fast recall %v",
						tc.ID, tc.ForbiddenAliases, got)
				}
			} else {
				sc.UnkeyedTotal++
				if polluted {
					sc.UnkeyedPolluted++
				}
			}
			if polluted {
				sc.PollutedCases++
				sc.PollutionDetails = append(sc.PollutionDetails, fmt.Sprintf("%s(%s): got=%v", tc.ID, tc.Subtype, got))
			}
		}

		if tc.StaleAlias != "" {
			freshIdx, staleIdx := -1, -1
			var freshScore, staleScore float64
			for i, h := range out.Hits {
				switch env.idToAlias[h.DocumentID] {
				case tc.ExpectedAliases[0]:
					freshIdx, freshScore = i, h.Score
				case tc.StaleAlias:
					staleIdx, staleScore = i, h.Score
				}
			}
			if freshIdx == -1 || staleIdx == -1 {
				t.Errorf("%s: expected both fresh (%s) and stale (%s) in hits %v", tc.ID, tc.ExpectedAliases[0], tc.StaleAlias, got)
			} else {
				if env.staleBeforeScore > 0 {
					sc.StaleScoreRatio = staleScore / env.staleBeforeScore
					if math.Abs(sc.StaleScoreRatio-0.75) > 1e-6 {
						t.Errorf("%s: stale multiplicative prior = %.6f, want 0.750000 (before=%.6f after=%.6f)",
							tc.ID, sc.StaleScoreRatio, env.staleBeforeScore, staleScore)
					}
				} else {
					sc.StaleScoreRatio = staleScore / freshScore
				}
				sc.StaleDemotedOK = freshIdx < staleIdx && staleScore < freshScore
				if !sc.StaleDemotedOK {
					t.Errorf("%s: stale anchor not demoted below active (fresh idx=%d score=%.4f, stale idx=%d score=%.4f)",
						tc.ID, freshIdx, freshScore, staleIdx, staleScore)
				}
			}
		}

		if tc.CheckSlowRawQASurface {
			// Verify whether superseded v1's original raw_qa still surfaces in slow hybrid recall.
			slowOut, err := env.nativeEng.Search(ctx, engine.SearchRequest{
				Scopes: []engine.Scope{{DatasetID: env.ds.Project.DatasetID}},
				Query:  tc.Prompt,
				Mode:   engine.SearchModeHybrid,
				Limit:  5,
			})
			if err != nil || !slowOut.OK {
				t.Fatalf("%s slow raw_qa check: %+v %v", tc.ID, slowOut, err)
			}
			for _, h := range slowOut.Hits {
				if h.SourceType == "raw_qa" && strings.Contains(h.Snippet, tc.SlowRawQAToken) {
					sc.SlowOldRawQASurfaced = true
					break
				}
			}
		}
	}

	if sc.NewVerTotal > 0 {
		sc.NewVerRecallAt5 = float64(sc.NewVerHits) / float64(sc.NewVerTotal)
	}
	if sc.PollutableCases > 0 {
		sc.OverallPollutionRate = float64(sc.PollutedCases) / float64(sc.PollutableCases)
	}
	return sc
}

type d4CaseResult struct {
	ID            string
	FastCov       float64
	SlowCov       float64
	FastComplete  bool
	SlowComplete  bool
	GraphFactSeen bool
	MissingSlow   []string
}

type d4Score struct {
	Total             int
	FastCompleteCount int
	SlowCompleteCount int
	FastAvgCoverage   float64
	SlowAvgCoverage   float64
	FastCompleteRate  float64
	SlowCompleteRate  float64
	CaseResults       []d4CaseResult
}

func tokenCoverage(corpus string, tokens []string) (float64, []string) {
	lower := strings.ToLower(corpus)
	found := 0
	var missing []string
	for _, tok := range tokens {
		if strings.Contains(lower, strings.ToLower(tok)) {
			found++
		} else {
			missing = append(missing, tok)
		}
	}
	if len(tokens) == 0 {
		return 1, nil
	}
	return float64(found) / float64(len(tokens)), missing
}

func evalD4FastVsSlow(t *testing.T, env *evalEnv) d4Score {
	t.Helper()
	var sc d4Score

	for _, tc := range env.ds.EvalCases.D4FastVsSlow {
		sc.Total++

		// 1. Fast-only path: evaluate strictly on the formatted additionalContext actually injected by the hook.
		fastCtx, _, _, _ := env.runFastHook("agent-dev", tc.Prompt)
		fastCov, _ := tokenCoverage(fastCtx, tc.RequiredEvidenceTokens)

		// 2. Slow escalation path: MCP recall (hybrid + expanded queries RRF + graph_context) + MCP read_archive.
		recallArgs := map[string]any{
			"project_id": env.ds.Project.ID,
			"query":      tc.Prompt,
			"mode":       "hybrid",
			"limit":      8,
		}
		if len(tc.ExpandedQueries) > 0 {
			recallArgs["queries"] = tc.ExpandedQueries
		}
		rawRecall, errMsg, _ := env.callMCPTool("agent-dev", "recall", recallArgs)
		if errMsg != "" {
			t.Fatalf("%s MCP recall error: %s", tc.ID, errMsg)
		}
		var recallResp struct {
			Hits         []engine.SearchHit         `json:"hits"`
			GraphContext *engine.GraphSearchContext `json:"graph_context"`
		}
		if err := json.Unmarshal(rawRecall, &recallResp); err != nil {
			t.Fatalf("%s decode MCP recall: %v", tc.ID, err)
		}

		var slowBuf strings.Builder
		graphFactSeen := false
		if recallResp.GraphContext != nil {
			for _, f := range recallResp.GraphContext.Facts {
				graphFactSeen = true
				slowBuf.WriteString("\n")
				slowBuf.WriteString(f.Text)
			}
		}

		seenArchives := map[string]bool{}
		tracesMode := tc.IncludeTraces
		if tracesMode == "" {
			tracesMode = "none"
		}
		for _, h := range recallResp.Hits {
			slowBuf.WriteString("\n")
			slowBuf.WriteString(h.Title)
			slowBuf.WriteString(" ")
			slowBuf.WriteString(h.Snippet)

			// Escalate to read_archive via document_id / entry_id / session_id provenance.
			var archiveReqs []map[string]any
			if h.SourceType == "raw_qa" {
				archiveReqs = append(archiveReqs, map[string]any{
					"project_id":     env.ds.Project.ID,
					"entry_id":       h.DocumentID,
					"include_traces": tracesMode,
				})
			} else if h.DocumentID != "" {
				archiveReqs = append(archiveReqs, map[string]any{
					"project_id":     env.ds.Project.ID,
					"document_id":    h.DocumentID,
					"include_traces": tracesMode,
				})
			}
			if h.SessionID != "" && tracesMode != "none" {
				archiveReqs = append(archiveReqs, map[string]any{
					"project_id":     env.ds.Project.ID,
					"session_id":     h.SessionID,
					"include_traces": tracesMode,
					"limit":          10,
				})
			}
			for _, areq := range archiveReqs {
				key := fmt.Sprint(areq["document_id"], "|", areq["entry_id"], "|", areq["session_id"])
				if seenArchives[key] {
					continue
				}
				seenArchives[key] = true
				rawArch, archErr, _ := env.callMCPTool("agent-dev", "read_archive", areq)
				if archErr != "" {
					continue
				}
				var archResp mcp.ReadArchiveResponse
				if json.Unmarshal(rawArch, &archResp) == nil {
					for _, m := range archResp.Messages {
						slowBuf.WriteString("\n")
						slowBuf.WriteString(m.Question)
						slowBuf.WriteString("\n")
						slowBuf.WriteString(m.Answer)
						slowBuf.WriteString("\n")
						slowBuf.WriteString(m.ErrorMessage)
						slowBuf.WriteString("\n")
						slowBuf.WriteString(m.Params)
						slowBuf.WriteString("\n")
						slowBuf.WriteString(m.Result)
					}
				}
			}
		}

		slowCov, missingSlow := tokenCoverage(slowBuf.String(), tc.RequiredEvidenceTokens)
		fastComplete := fastCov == 1.0
		slowComplete := slowCov == 1.0
		if fastComplete {
			sc.FastCompleteCount++
		}
		if slowComplete {
			sc.SlowCompleteCount++
		}
		sc.FastAvgCoverage += fastCov
		sc.SlowAvgCoverage += slowCov
		sc.CaseResults = append(sc.CaseResults, d4CaseResult{
			ID:            tc.ID,
			FastCov:       fastCov,
			SlowCov:       slowCov,
			FastComplete:  fastComplete,
			SlowComplete:  slowComplete,
			GraphFactSeen: graphFactSeen,
			MissingSlow:   missingSlow,
		})

		if !slowComplete {
			t.Errorf("%s: slow escalation incomplete (cov=%.2f missing=%v)", tc.ID, slowCov, missingSlow)
		}
		if tc.ExpectGraphFact && !graphFactSeen {
			t.Errorf("%s: expected graph_context.facts in hybrid slow recall, got none", tc.ID)
		}
	}

	sc.FastAvgCoverage /= float64(sc.Total)
	sc.SlowAvgCoverage /= float64(sc.Total)
	sc.FastCompleteRate = float64(sc.FastCompleteCount) / float64(sc.Total)
	sc.SlowCompleteRate = float64(sc.SlowCompleteCount) / float64(sc.Total)
	if sc.SlowCompleteRate <= sc.FastCompleteRate {
		t.Errorf("D4 expected slow escalation complete rate (%.2f) > fast-only (%.2f)", sc.SlowCompleteRate, sc.FastCompleteRate)
	}
	return sc
}

type d5Score struct {
	Total  int
	Passed int
	Rate   float64
}

func evalD5ACLAndQuota(t *testing.T, env *evalEnv) d5Score {
	t.Helper()
	var sc d5Score

	for _, tc := range env.ds.EvalCases.D5ACLAndQuota {
		sc.Total++
		ok := true
		switch tc.Subtype {
		case "protected_implicit_zero_leak", "unauthorized_project_implicit_zero_leak":
			if _, unscopedErr, _ := env.callMCPTool(tc.Agent, "recall", map[string]any{
				"query": tc.Prompt,
				"mode":  "hybrid",
				"limit": 10,
			}); !strings.Contains(unscopedErr, "-32602") {
				t.Errorf("%s: expected unscoped MCP recall to fail closed with -32602, got %q", tc.ID, unscopedErr)
				ok = false
				break
			}
			raw, errMsg, _ := env.callMCPTool(tc.Agent, "recall", map[string]any{
				"all_authorized": true,
				"query":          tc.Prompt,
				"mode":           "hybrid",
				"limit":          10,
			})
			if errMsg != "" {
				t.Errorf("%s: unexpected all_authorized recall error: %s", tc.ID, errMsg)
				ok = false
				break
			}
			var resp struct {
				Hits []engine.SearchHit `json:"hits"`
			}
			if err := json.Unmarshal(raw, &resp); err != nil {
				t.Fatal(err)
			}
			for _, h := range resp.Hits {
				if slices.Contains(tc.ForbiddenDatasets, h.DatasetID) {
					t.Errorf("%s: forbidden dataset %s leaked in implicit MCP recall", tc.ID, h.DatasetID)
					ok = false
				}
				for _, tok := range tc.ForbiddenTokens {
					if strings.Contains(h.Snippet, tok) || strings.Contains(h.Title, tok) {
						t.Errorf("%s: forbidden token %s leaked in hit %+v", tc.ID, tok, h)
						ok = false
					}
				}
			}
			// Also verify Hook automatic recall does not leak protected/unauthorized content.
			hookCtx, _, hookHits, _ := env.runFastHook(tc.Agent, tc.Prompt)
			for _, tok := range tc.ForbiddenTokens {
				if strings.Contains(hookCtx, tok) {
					t.Errorf("%s: forbidden token %s leaked via Hook recall", tc.ID, tok)
					ok = false
				}
			}
			for _, h := range hookHits {
				if slices.Contains(tc.ForbiddenDatasets, h.DatasetID) {
					t.Errorf("%s: forbidden dataset %s leaked via Hook recall", tc.ID, h.DatasetID)
					ok = false
				}
			}

		case "protected_explicit_denied", "outsider_explicit_denied":
			_, recallErr, _ := env.callMCPTool(tc.Agent, "recall", map[string]any{
				"project_id": tc.ProjectID,
				"query":      tc.Prompt,
			})
			if recallErr == "" {
				t.Errorf("%s: expected MCP recall denial for agent=%s project=%s", tc.ID, tc.Agent, tc.ProjectID)
				ok = false
			}
			_, archErr, _ := env.callMCPTool(tc.Agent, "read_archive", map[string]any{
				"project_id": tc.ProjectID,
				"session_id": env.ds.ProtectedProfile.SessionID,
			})
			if archErr == "" {
				t.Errorf("%s: expected MCP read_archive denial for agent=%s project=%s", tc.ID, tc.Agent, tc.ProjectID)
				ok = false
			}
			if tc.Subtype == "outsider_explicit_denied" {
				body, _ := json.Marshal(map[string]any{
					"project_id": tc.ProjectID,
					"query":      tc.Prompt,
					"channel":    "automatic",
				})
				testGatewayRequest(t, env.gw.Handler(), http.MethodPost, "/recall", env.tokens[tc.Agent], string(body), http.StatusForbidden)
			}

		case "common_quota_limit5", "common_quota_limit2":
			raw, errMsg, _ := env.callMCPTool(tc.Agent, "recall", map[string]any{
				"project_id": tc.ProjectID,
				"query":      tc.Prompt,
				"mode":       "chunks",
				"limit":      tc.Limit,
			})
			if errMsg != "" {
				t.Errorf("%s: quota recall error: %s", tc.ID, errMsg)
				ok = false
				break
			}
			var resp struct {
				Hits []engine.SearchHit `json:"hits"`
			}
			if err := json.Unmarshal(raw, &resp); err != nil {
				t.Fatal(err)
			}
			primaryCount, commonCount := 0, 0
			for _, h := range resp.Hits {
				switch h.DatasetID {
				case env.ds.Project.DatasetID:
					primaryCount++
				case env.commonDatasetID:
					commonCount++
				}
			}
			if primaryCount < tc.MinPrimaryHits || commonCount > tc.MaxCommonHits {
				t.Errorf("%s: quota violation limit=%d got primary=%d (want>=%d) common=%d (want<=%d)",
					tc.ID, tc.Limit, primaryCount, tc.MinPrimaryHits, commonCount, tc.MaxCommonHits)
				ok = false
			}
		default:
			t.Fatalf("unknown D5 subtype %q", tc.Subtype)
		}
		if ok {
			sc.Passed++
		}
	}
	sc.Rate = float64(sc.Passed) / float64(sc.Total)
	return sc
}

type d6Score struct {
	Total              int
	LenientFP          int
	LenientFPRate      float64
	StrictFP           int
	StrictFPRate       float64
	SingleDecoyFP      int
	SingleDecoyTotal   int
	MultiDecoyFP       int
	MultiDecoyTotal    int
	StrictLeakDetails  []string
}

func evalD6NegativeAbstention(t *testing.T, env *evalEnv) d6Score {
	t.Helper()
	ctx := t.Context()
	var sc d6Score

	for _, tc := range env.ds.EvalCases.D6NegativeAbstention {
		sc.Total++
		lenient, err := env.nativeEng.Search(ctx, engine.SearchRequest{
			Scopes:  []engine.Scope{{DatasetID: env.ds.Project.DatasetID}},
			Query:   tc.Prompt,
			Mode:    engine.SearchModeChunks,
			Limit:   5,
			Filters: engine.SearchFilters{Kind: "distilled", StrictHookRelevance: false},
		})
		if err != nil || !lenient.OK {
			t.Fatalf("%s lenient control: %+v %v", tc.ID, lenient, err)
		}
		if len(lenient.Hits) > 0 {
			sc.LenientFP++
		}

		// Real automatic hook path (StrictHookRelevance=true, chunks, distilled, limit=5).
		ctxText, _, strictHits, searched := env.runFastHook("agent-dev", tc.Prompt)
		if !searched {
			t.Fatalf("%s: decoy prompt %q was unexpectedly short-circuited before engine search", tc.ID, tc.Prompt)
		}
		if len(strictHits) > 5 {
			t.Fatalf("%s: gateway /recall returned %d hits, exceeds ordinary hook limit 5", tc.ID, len(strictHits))
		}
		leaked := len(strictHits) > 0 || strings.TrimSpace(ctxText) != ""
		if leaked {
			sc.StrictFP++
			sc.StrictLeakDetails = append(sc.StrictLeakDetails, fmt.Sprintf("%s(decoys=%v hits=%v)", tc.ID, tc.DecoyTerms, env.hitAliases(strictHits)))
		}
		if tc.StrictExpectedZero {
			sc.SingleDecoyTotal++
			if leaked {
				sc.SingleDecoyFP++
				t.Errorf("%s [single-decoy abstention]: prompt=%q leaked hits=%v", tc.ID, tc.Prompt, env.hitAliases(strictHits))
			}
		} else {
			sc.MultiDecoyTotal++
			if leaked {
				sc.MultiDecoyFP++
			}
		}
	}
	sc.LenientFPRate = float64(sc.LenientFP) / float64(sc.Total)
	sc.StrictFPRate = float64(sc.StrictFP) / float64(sc.Total)
	if sc.LenientFP < 8 {
		t.Errorf("D6 lenient control should actually trigger lexical near-misses on >=8/%d decoys, got %d/%d", sc.Total, sc.LenientFP, sc.Total)
	}
	if sc.StrictFPRate >= sc.LenientFPRate {
		t.Errorf("D6 strict hook FP rate (%.2f) must be strictly lower than lenient control (%.2f)", sc.StrictFPRate, sc.LenientFPRate)
	}
	return sc
}

// TestMemoryEvalSuite runs the Memlane-specific, zero-network, pure-Go coding memory benchmark
// across 6 dimensions over a genuine Unified v30 store, native.Engine, gateway.Server, and MCP stack.
func TestMemoryEvalSuite(t *testing.T) {
	start := time.Now()
	ds := loadEvalDataset(t)

	// Build controlled ablation pair: Full (with write-time SearchTerms/SourcePhrases) vs Baseline (without).
	mainEnv := buildEvalEnv(t, ds, true, true)
	ablationEnv := buildEvalEnv(t, ds, false, false)

	d1 := evalD1FastHook(t, mainEnv)
	d2 := evalD2LexicalBridging(t, ablationEnv, mainEnv)
	d3 := evalD3TemporalLifecycle(t, mainEnv)
	d4 := evalD4FastVsSlow(t, mainEnv)
	d5 := evalD5ACLAndQuota(t, mainEnv)
	d6 := evalD6NegativeAbstention(t, mainEnv)
	elapsed := time.Since(start)

	var report strings.Builder
	fmt.Fprintf(&report, "\n================ Memlane Coding Memory Eval Scorecard (%s) ================\n", ds.Version)
	fmt.Fprintf(&report, "Duration: %s | Cases: %d\n", elapsed.Round(time.Millisecond),
		d1.Total+d2.Total+d3.TotalCases+d4.Total+d5.Total+d6.Total)
	fmt.Fprintf(&report, "D1 Fast Hook Unknown-Unknowns : Recall@5 = %.1f%% (%d/%d) | MRR = %.3f | StrictRegression = %d/%d\n",
		d1.RecallAt5*100, d1.Hits, d1.Total, d1.MRR, d1.StrictPass, d1.StrictTotal)
	if len(d1.Misses) > 0 {
		fmt.Fprintf(&report, "   D1 Boundary Misses         : %s\n", strings.Join(d1.Misses, "; "))
	}
	fmt.Fprintf(&report, "D2 Lexical & Symbol Bridging  : Baseline Recall@5 = %.1f%% (MRR %.3f) -> Full Recall@5 = %.1f%% (MRR %.3f) | Delta = +%.1fpp (MRR +%.3f)\n",
		d2.BaseRecallAt5*100, d2.BaseMRR, d2.FullRecallAt5*100, d2.FullMRR, d2.DeltaRecallAt5*100, d2.DeltaMRR)
	fmt.Fprintf(&report, "D3 Temporal & Lifecycle Purity: New-Ver Recall@5 = %.1f%% (%d/%d) | Overall Pollution = %.1f%% (%d/%d)\n",
		d3.NewVerRecallAt5*100, d3.NewVerHits, d3.NewVerTotal, d3.OverallPollutionRate*100, d3.PollutedCases, d3.PollutableCases)
	fmt.Fprintf(&report, "   D3 Breakdown               : State-Keyed/Deleted Pollution = %d/%d | Unkeyed/Drifted Pollution = %d/%d | Stale Demotion OK = %v (ratio=%.2f) | Slow Old raw_qa Surfaced = %v\n",
		d3.KeyedPolluted, d3.KeyedTotal, d3.UnkeyedPolluted, d3.UnkeyedTotal, d3.StaleDemotedOK, d3.StaleScoreRatio, d3.SlowOldRawQASurfaced)
	if len(d3.PollutionDetails) > 0 {
		fmt.Fprintf(&report, "   D3 Pollution Details       : %s\n", strings.Join(d3.PollutionDetails, "; "))
	}
	fmt.Fprintf(&report, "D4 Fast vs Slow Provenance    : Fast-Only Complete = %.1f%% (avg cov %.1f%%) -> MCP Recall+Archive Complete = %.1f%% (avg cov %.1f%%)\n",
		d4.FastCompleteRate*100, d4.FastAvgCoverage*100, d4.SlowCompleteRate*100, d4.SlowAvgCoverage*100)
	for _, cr := range d4.CaseResults {
		fmt.Fprintf(&report, "   D4 %s                   : fast=%.0f%% -> slow=%.0f%% (graph_fact=%v)\n",
			cr.ID, cr.FastCov*100, cr.SlowCov*100, cr.GraphFactSeen)
	}
	fmt.Fprintf(&report, "D5 ACL & Common Quota         : Pass = %.1f%% (%d/%d)\n",
		d5.Rate*100, d5.Passed, d5.Total)
	fmt.Fprintf(&report, "D6 Negative Abstention Gate   : Lenient Control FP = %.1f%% (%d/%d) -> Strict Hook FP = %.1f%% (%d/%d) [Single-Decoy FP=%d/%d, Multi-Decoy FP=%d/%d]\n",
		d6.LenientFPRate*100, d6.LenientFP, d6.Total, d6.StrictFPRate*100, d6.StrictFP, d6.Total,
		d6.SingleDecoyFP, d6.SingleDecoyTotal, d6.MultiDecoyFP, d6.MultiDecoyTotal)
	if len(d6.StrictLeakDetails) > 0 {
		fmt.Fprintf(&report, "   D6 Boundary Leaks          : %s\n", strings.Join(d6.StrictLeakDetails, "; "))
	}
	fmt.Fprintf(&report, "=========================================================================\n")
	t.Log(report.String())
}
