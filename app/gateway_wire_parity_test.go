package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
	"github.com/zwhu/memlane/app/settings"
	"github.com/zwhu/memlane/app/shell"
	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/gateway"
	"github.com/zwhu/memlane/core/gateway/completion"
	"github.com/zwhu/memlane/core/gateway/mcp"
	"github.com/zwhu/memlane/core/hooks"
	"github.com/zwhu/memlane/core/profiles"
	"github.com/zwhu/memlane/core/wire"
	"github.com/zwhu/memlane/kit/agents"
)

type wireEngine struct {
	engine.MemoryEngine
	engine.ModelController
}

func (wireEngine) GetItem(_ context.Context, scope engine.Scope, id string) (engine.Item, error) {
	return engine.Item{ID: id, DatasetID: scope.DatasetID, Content: "Document text", MimeType: "text/markdown"}, nil
}

func (wireEngine) Health(context.Context) (engine.HealthStatus, error) {
	return engine.HealthStatus{OK: true, Engine: "cognee", Mode: "ready", ModelDigest: "live-digest"}, nil
}

func (wireEngine) ModelStatus(context.Context) (engine.ModelStatusResult, error) {
	return engine.ModelStatusResult{OK: true, Mode: "ready", ModelDigest: "live-digest", OutputLanguage: "zh-CN"}, nil
}

func TestGatewayWireParityOverviewRawQARecallHits(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	store, err := domain.OpenStore(filepath.Join(t.TempDir(), "memlane.sqlite3"))
	check(err)
	t.Cleanup(func() { check(store.Close()) })
	const dataset = "12345678-9abc-4def-8123-123456789abc"
	const compact = "123456789abc4def8123123456789abc"
	const docID = "87654321-cba9-4fed-8123-987654321abc"
	const compactDoc = "87654321cba94fed8123987654321abc"
	check(store.UpsertProject(ctx, domain.Project{ID: "project", Name: "Project", DatasetID: dataset}))
	for _, doc := range []string{docID, "rawqa:literal"} {
		check(store.UpsertCatalogDoc(ctx, domain.CatalogDoc{DatasetID: dataset, DocID: doc, Kind: "knowledge", IsKnowledge: true}))
	}
	archiveID, err := domain.SeedArchivedMessagesForTest(ctx, store, dataset)
	check(err)
	_, err = store.RecordRecallEvent(ctx, domain.RecallEventInput{
		AgentID: "search-agent", EventID: "mixed", Channel: "explicit",
		Hits: []domain.RecallHit{{DatasetID: compact, DocumentID: compactDoc}, {DatasetID: compact, DocumentID: "rawqa:entry"}},
	})
	check(err)
	const token = "wire-parity-raw-qa-recall-token-32"
	tokenFile := filepath.Join(t.TempDir(), "manager.token")
	check(os.WriteFile(tokenFile, []byte(token), 0o600))
	server, err := gateway.NewServer(gateway.Config{Store: store, Engine: wireEngine{}, ManagementToken: token})
	check(err)
	t.Cleanup(func() { check(server.Shutdown(context.Background())) })
	const base = "http://127.0.0.1:61255"
	httpClient := &http.Client{Transport: queueTestTransport(server.Handler().ServeHTTP)}
	control := ProjectControlClient{Config: ProjectControlConfig{URL: base, ManagementTokenFile: tokenFile}, HTTP: httpClient}
	client, err := api.NewClient(api.Config{BaseURL: base, ManagementToken: token, HTTPClient: httpClient})
	check(err)
	apiSnapshot, err := client.OverviewBootstrap(ctx, api.OverviewOptions{})
	check(err)
	controlSnapshot, err := control.overviewBootstrap(ctx, 7, 10, 10, 10)
	check(err)
	receipts, more, err := control.recallEvents(ctx, 10)
	check(err)
	hydrated := FromBootstrap(apiSnapshot, []shell.ProjectRef{{ID: "project", DatasetID: dataset, Name: "Project"}})
	if more || len(apiSnapshot.RecallEvents) != 1 || len(controlSnapshot.RecallEvents) != 1 || len(receipts) != 1 ||
		len(apiSnapshot.PipelineRuns) != 2 || apiSnapshot.PipelineRuns[0].Operation != "add" || apiSnapshot.PipelineRuns[1].Operation != "add" ||
		len(hydrated.Events) != 3 || hydrated.Events[0].Recall == nil || hydrated.Events[1].Record.Operation != "add" || hydrated.Events[2].Record.Operation != "add" {
		t.Fatalf("recall or capture activity event mismatch across consumers: API=%+v runs=%+v control=%+v receipts=%+v hydrated=%+v",
			apiSnapshot.RecallEvents, apiSnapshot.PipelineRuns, controlSnapshot.RecallEvents, receipts, hydrated.Events)
	}
	want := []RecallHit{
		{Dataset: compact, Document: compactDoc, Kind: "knowledge"},
		{Dataset: compact, Document: "rawqa:entry", Kind: "qa", SessionID: "session", MessageID: "message", UserID: "user", AgentID: "archive-agent", ArchiveID: archiveID},
	}
	apiHits := apiSnapshot.RecallEvents[0].Hits
	if len(apiHits) != 2 {
		t.Fatalf("typed bootstrap hits: %+v", apiHits)
	}
	for _, hit := range apiHits {
		if hit.IsQA() != (hit.DocumentID == "rawqa:entry") ||
			(hit.IsQA() && (hit.AgentID != "archive-agent" || hit.ArchiveID != archiveID)) {
			t.Errorf("unexpected typed recall hit: %+v", hit)
		}
	}
	for name, got := range map[string][]RecallHit{
		"control bootstrap": controlSnapshot.RecallEvents[0].Hits,
		"recall events":     receipts[0].Hits,
		"typed hydration":   hydrated.Events[0].Recall.Hits,
	} {
		slices.SortFunc(got, func(a, b RecallHit) int { return strings.Compare(a.Document, b.Document) })
		if !slices.Equal(got, want) {
			t.Errorf("%s hits = %+v, want %+v", name, got, want)
		}
	}
	options := api.KnowledgePageOptions{RecallAgentID: "search-agent", RecallEventID: "mixed"}
	knowledge, err := client.ListKnowledge(ctx, options)
	check(err)
	assertKnowledge := func(page api.KnowledgePage) {
		t.Helper()
		if page.TotalFiltered != 1 || len(page.Items) != 1 || page.Items[0].DocID != docID {
			t.Fatalf("UUID recall filter returned %+v", page)
		}
	}
	assertKnowledge(knowledge)
	var projectKnowledge api.KnowledgePage
	check(control.request(ctx, "GET", "/api/projects/project/knowledge?recall_agent_id=search-agent&recall_event_id=mixed", nil, &projectKnowledge))
	assertKnowledge(projectKnowledge)
	body, err := client.GetKnowledgeDocumentBody(ctx, dataset, "rawqa:literal")
	check(err)
	if body.DocumentID != "rawqa:literal" || body.Content != "Document text" {
		t.Fatalf("literal rawqa document failed wire reading: %+v", body)
	}

	var ambiguous SessionHistoryPage
	err = control.request(ctx, "GET", "/api/raw-records/session-history?dataset_id="+compact+"&session_id=session&user_id=user", nil, &ambiguous)
	if status, ok := httpStatusCode(err); !ok || status != http.StatusConflict {
		t.Fatalf("ambiguous history without agent_id = %v, want 409", err)
	}
	a, updates := p1TestApp(t, base, base, tokenFile)
	a.Client.HTTP = httpClient
	a.Config.Projects[0].ID, a.Config.Projects[0].Dataset = "project", compact
	a.openRecalledQA(*hydrated.Events[0].Recall, dataset)
	pane := a.state()
	drainReading(t, updates, func() bool { return !pane.Loading && !pane.Reading })
	if pane.Selected == nil || pane.Selected.Session.Agent != "archive-agent" || !pane.Selected.Session.ArchiveBacked ||
		pane.Selected.Detail == nil || len(pane.Selected.Detail.QAs) != 2 {
		t.Fatalf("recall did not open the correct agent's history: selected=%+v error=%q", pane.Selected, pane.Error)
	}
	for _, qa := range pane.Selected.Detail.QAs {
		if qa.ID != "message" || qaMatchesRawRecall(pane.RawRecall, qa) != (qa.ArchiveID == archiveID) ||
			(qa.ArchiveID == archiveID && qa.Answer != "target answer") {
			t.Fatalf("archive ID did not resolve the exact QA: %+v", qa)
		}
	}
}

func TestGatewayWireParity(t *testing.T) {
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	store, err := domain.OpenStore(filepath.Join(dir, "memlane.sqlite3"))
	check(err)
	t.Cleanup(func() { check(store.Close()) })
	const token = "wire-parity-management-token-private"
	const key = "wire-parity-provider-key-private"
	const bridge = "wire-parity-bridge-token-private"
	tokenFile := filepath.Join(dir, "management.token")
	bridgeFile := filepath.Join(dir, "bridge.token")
	check(os.WriteFile(tokenFile, []byte(token), 0o600))
	check(os.WriteFile(bridgeFile, []byte(bridge), 0o600))
	check(store.UpsertProject(ctx, domain.Project{ID: "project", Name: "Project", DatasetID: "project-ds", Aliases: []string{dir}, DesiredRevision: 3}))
	_, err = store.SetProjectAutoCaptureWithMeta(ctx, "project", true, "system", "policy_resume")
	check(err)
	filter, err := store.RecordCaptureFilterEvent(ctx, domain.CaptureFilterEvent{
		ProjectID: "project", AgentID: "agent", HostKind: "traex", Rule: "*.key", Category: "sensitive_path", Reason: "TRAE CLI 补丁路径命中",
	})
	check(err)
	check(store.UpsertProject(ctx, domain.Project{ID: "second", Name: "Other", DatasetID: "other-ds"}))
	check(store.UpsertCommonConfig(ctx, domain.CommonConfig{ID: "common", Name: "Common", DatasetID: "common-ds"}))
	check(store.UpsertAgent(ctx, domain.Agent{ID: "agent", Kind: "codex", Name: "Codex"}))
	check(store.UpsertAgent(ctx, domain.Agent{ID: "retired", Kind: "pi", Name: "Retired", RetiredAt: domain.NowUTCNS()}))
	read := domain.AccessRead
	check(store.SetACLOverride(ctx, domain.ACLOverride{TargetKind: "project", TargetID: "project", AgentID: "agent", Access: &read}))
	check(store.SetACLOverride(ctx, domain.ACLOverride{TargetKind: "common", TargetID: "common", AgentID: "agent", Access: &read}))
	now := time.Now()
	day := now.Format(time.DateOnly)
	for _, d := range []domain.CatalogDoc{
		{DatasetID: "project-ds", DocID: "lesson", Kind: "knowledge", DocName: "Needle lesson", DocLabel: "Needle lesson", IsKnowledge: true, EffectiveDate: day},
		{DatasetID: "common-ds", DocID: "shared", Kind: "common", DocName: "Shared lesson", IsKnowledge: true, EffectiveDate: day, CommonCategory: "experience"},
		{DatasetID: "project-ds", DocID: "material", Kind: "raw_doc", DocName: "Material", EffectiveDate: day},
	} {
		d.CreatedAtNS, d.CreatedAtRaw, d.ContentHash = domain.FormatUTCNS(now), domain.FormatUTCNS(now), "body-hash"
		check(store.UpsertCatalogDoc(ctx, d))
	}
	check(store.UpsertCatalogSyncState(ctx, domain.CatalogSyncState{DatasetID: "project-ds", CatalogVersion: "catalog-1"}))
	check(store.UpsertCatalogSession(ctx, domain.CatalogSession{DatasetID: "project-ds", UserID: "user", AgentID: "agent", SessionID: "root", IsTopLevel: true, ChildCount: 1, LastActivityAt: domain.FormatUTCNS(now)}))
	check(store.UpsertCatalogSession(ctx, domain.CatalogSession{DatasetID: "project-ds", UserID: "user", AgentID: "agent", SessionID: "child", ParentSessionID: "root", LastActivityAt: domain.FormatUTCNS(now)}))
	_, err = store.RecordRecallEvent(ctx, domain.RecallEventInput{AgentID: "agent", EventID: "event", Channel: "explicit", Hits: []domain.RecallHit{{DatasetID: "project-ds", DocumentID: "lesson"}}})
	check(err)

	model := wireEngine{}
	profileService, err := profiles.NewService(profiles.Config{Store: store, Engine: model})
	check(err)
	t.Cleanup(func() { check(profileService.Close(ctx)) })
	server, err := gateway.NewServer(gateway.Config{Store: store, ManagementToken: token, BridgeTokenFile: bridgeFile,
		Engine: model, ProfilesHandler: profileService.Handler()})
	check(err)
	const gatewayURL = "http://127.0.0.1:61255"
	httpClient := &http.Client{Transport: queueTestTransport(server.Handler().ServeHTTP)}
	control := settings.ProjectControlClient{Config: settings.ProjectControlConfig{URL: gatewayURL, ManagementTokenFile: tokenFile}, HTTP: httpClient}
	desktop := ProjectControlClient(control)
	apiClient, err := api.NewClient(api.Config{BaseURL: gatewayURL, ManagementToken: token, HTTPClient: httpClient})
	check(err)
	directory, err := desktop.directory(ctx)
	check(err)
	if len(directory.Projects) != 2 || len(directory.Agents) != 1 || directory.Common == nil ||
		directory.Common.Overrides["agent"].Access == nil || directory.Defaults.Access != "maintain" ||
		!directory.Defaults.Capture || !directory.Defaults.AutoProcess || directory.Agents[0].DefaultAccess != "none" ||
		directory.Projects[0].Overrides["agent"].Access == nil || !directory.Projects[0].PermissionsReady(directory.Agents...) ||
		len(directory.Projects[0].Aliases) != 1 || directory.Projects[1].Overrides == nil {
		t.Fatalf("desktop directory: %+v", directory)
	}
	var updated settings.AccessDirectory
	check(control.RequestWithHeaders(ctx, "PUT", "/api/projects/project/overrides", nil, map[string]any{
		"expected_revision": directory.Revision, "agent_id": "agent", "fields": map[string]bool{"capture": false},
	}, &updated, 0))
	override := updated.Projects[0].Overrides["agent"]
	if updated.Revision <= directory.Revision || override.Capture == nil || *override.Capture || override.Access == nil || *override.Access != "read" {
		t.Fatalf("ACL receipt: %+v", override)
	}
	projects, err := apiClient.ListProjects(ctx)
	check(err)
	if len(projects.Projects) != 2 || projects.Common.DatasetID != "common-ds" || projects.Projects[0].Applied["agent"].Revision != 3 {
		t.Fatalf("API directory: %+v", projects)
	}
	typedProject := projects.Projects[0]
	desktopProject := directory.Projects[0]
	if typedProject.AutoCaptureUpdatedAt == "" || typedProject.AutoCaptureUpdatedAt != desktopProject.AutoCaptureUpdatedAt ||
		typedProject.AutoCaptureActor != "system" || desktopProject.AutoCaptureReason != "policy_resume" ||
		typedProject.FilteredCount != 1 || desktopProject.FilteredCount != 1 ||
		len(typedProject.RecentFiltered) != 1 || len(desktopProject.RecentFiltered) != 1 ||
		typedProject.RecentFiltered[0].OccurredAt != filter.OccurredAt || desktopProject.RecentFiltered[0].ID != filter.ID {
		t.Fatalf("capture metadata differs: %+v / %+v", typedProject, desktopProject)
	}
	var connections settings.ConnectionsDirectory
	check(control.RequestWithHeaders(ctx, "GET", "/api/connections", nil, nil, &connections, 0))
	if len(connections.Connections) == 0 || connections.Connections[0].ID != "agent" || !connections.Connections[0].AgentRegistered {
		t.Fatalf("connections: %+v", connections)
	}

	zero, slots := 0.0, 1
	var save struct{ Result settings.GenerationRef }
	check(control.RequestWithHeaders(ctx, "PUT", "/api/generation/profiles/provider", nil, map[string]any{
		"profile": settings.GenerationProfile{Mode: "provider", Provider: "openai", Model: "test", Endpoint: "https://provider.invalid/v1", Temperature: &zero, MaxConcurrentRequests: &slots},
		"api_key": key, "expected_revision": 0, "operation_id": "save-provider",
	}, &save, 0))
	if save.Result.ID != "provider" || save.Result.Revision != 1 {
		t.Fatal(save)
	}
	profile, err := store.GetGenerationProfile(ctx, "provider", 1)
	check(err)
	_, err = store.PutGenerationProfile(ctx, domain.GenerationProfile{ProfileID: "another", Mode: "provider", Provider: "ollama", Model: "local", Endpoint: "http://localhost:11434"})
	check(err)
	check(store.SetActiveGeneration(ctx, "provider", 1))
	check(store.RecordGenerationValidation(ctx, domain.GenerationValidation{OperationID: "passed", ProfileID: "provider", ProfileRevision: 1,
		Digest: profile.Digest, RegisteredRevision: 1, Status: "passed", PlainPassed: true, SchemaPassed: true, QualityPassed: true,
		ErrorCode: key, PayloadJSON: `{"extra":"wire-parity-bridge-token-private"}`}))
	var generation settings.GenerationDirectory
	check(control.RequestWithHeaders(ctx, "GET", "/api/generation", nil, nil, &generation, 0))
	p := generation.Profiles["provider"][0].Profile
	if generation.Active == nil || *generation.Active != save.Result || len(generation.Profiles) != 2 || generation.OutputLanguage != "zh-CN" ||
		generation.ModelStatus == nil || generation.ModelStatus.ModelDigest != "live-digest" ||
		p.Temperature == nil || *p.Temperature != 0 || p.MaxConcurrentRequests == nil || *p.MaxConcurrentRequests != slots || p.MaxOutputTokens != nil ||
		!p.CredentialConfigured || generation.Validations["passed"].Digest != profile.Digest {
		t.Fatal("desktop generation receipt differs")
	}
	typed, err := apiClient.GetGeneration(ctx)
	check(err)
	if len(typed.Profiles) != 2 || typed.Validations["passed"].ErrorCode != "" || typed.OutputLanguage != "zh-CN" {
		t.Fatal("API generation receipt differs")
	}
	req, err := http.NewRequestWithContext(ctx, "GET", gatewayURL+"/api/generation", nil)
	check(err)
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := httpClient.Do(req)
	check(err)
	raw, err := io.ReadAll(res.Body)
	check(err)
	check(res.Body.Close())
	if res.StatusCode != 200 || !json.Valid(raw) || strings.Contains(string(raw), key) || strings.Contains(string(raw), bridge) {
		t.Fatal("invalid or unsafe generation response")
	}

	snapshot, err := desktop.overviewBootstrap(ctx, 7, 10, 10, 10)
	check(err)
	if snapshot.Generation == 0 || snapshot.TotalKnowledgeCount != 2 || len(snapshot.DayBuckets) != 1 ||
		len(snapshot.RecentItems) != 2 || len(snapshot.RecallEvents) != 1 || len(snapshot.RecallEvents[0].Hits) != 1 {
		t.Fatalf("desktop overview: %+v", snapshot)
	}
	events, _, err := desktop.recallEvents(ctx, 10)
	check(err)
	recalls, err := desktop.knowledgeRecall(ctx, Item{ID: "lesson", Dataset: "project-ds"})
	check(err)
	if len(events) != 1 || events[0].Hits[0].Document != "lesson" || recalls.Count != 1 {
		t.Fatalf("recall receipts: %+v, %+v", events, recalls)
	}
	typedOverview, err := apiClient.OverviewBootstrap(ctx, api.OverviewOptions{})
	check(err)
	hydrated := FromBootstrap(typedOverview, []shell.ProjectRef{{ID: "project", DatasetID: "project-ds"}})
	if typedOverview.Generation == 0 || hydrated.TotalKnowledge != 2 || hydrated.Buckets[day] != 2 || len(hydrated.Events) != 1 {
		t.Fatalf("API overview: %+v", hydrated)
	}
	knowledge, err := desktop.listKnowledgePage(ctx, "project", "date", "", "", "", 10, api.KnowledgePageOptions{})
	check(err)
	if knowledge.TotalFiltered != 1 || catalogItemDocID(knowledge.Items[0]) != "lesson" || knowledge.Items[0].RecallCount != 1 {
		t.Fatalf("knowledge: %+v", knowledge)
	}
	common, err := desktop.commonPage(ctx, "common-ds", "experience", 10, api.KnowledgePageOptions{})
	check(err)
	if common.DatasetID != "common-ds" || common.TotalFiltered != 1 || catalogItemDocID(common.Items[0]) != "shared" {
		t.Fatal(common)
	}
	body, err := desktop.readingBody(ctx, "project-ds", "lesson")
	check(err)
	if body.DocumentID != "lesson" || body.Content != "Document text" {
		t.Fatal(body)
	}
	typedBody, err := apiClient.GetKnowledgeDocumentBody(ctx, "project-ds", "lesson")
	check(err)
	if typedBody.DocumentID != "lesson" || typedBody.Content != "Document text" {
		t.Fatal(typedBody)
	}
	rawPageDesktop, err := desktop.rawPage(ctx, "project", "", "")
	check(err)
	items, err := rawRecordsToItems("project-ds", rawPageDesktop)
	check(err)
	if len(items) != 2 {
		t.Fatal(rawPageDesktop)
	}
	children, err := desktop.rawChildren(ctx, "project", "project-ds", "root", "user", "", "")
	check(err)
	if len(children.Items) != 1 || children.Items[0].SessionID != "child" {
		t.Fatal(children)
	}
	rawController := RawRecordsController{Client: apiClient}
	rawPage, err := rawController.Page(ctx, "", api.RawRecordsOptions{ProjectID: "project"})
	check(err)
	if len(rawPage.Items) != 2 {
		t.Fatal(rawPage)
	}
	recent, err := apiClient.RecentSearch(ctx, 10)
	check(err)
	var metadata api.SearchResponse
	check(desktop.request(ctx, "GET", queryPath("/api/search", "q", "needle", "filter", "knowledge", "limit", "10", "project_id", "project"), nil, &metadata))
	results, err := apiClient.Search(ctx, api.SearchRequest{Query: "needle", Filter: "knowledge"})
	check(err)
	if len(recent.RecentItems) == 0 || len(metadata.Items) != 1 || len(MapSearchResponse(results, "needle", map[string]bool{"project-ds": true})) != 1 {
		t.Fatal(recent, metadata, results)
	}
	profileController := ProfilesController{Client: apiClient}
	profileDirectory, err := profileController.List(ctx)
	check(err)
	if len(profileDirectory.Profiles) == 0 || profileDirectory.Prompt == "" {
		t.Fatal("profiles not decoded")
	}
	var monitor settings.ServiceMonitorSnapshot
	check(control.RequestWithHeaders(ctx, "GET", "/api/runtime/monitor", nil, nil, &monitor, 0))
	typedMonitor, err := apiClient.RuntimeMonitor(ctx)
	check(err)
	if typedMonitor.CheckedAtISO == "" || typedMonitor.LastOKAtISO != typedMonitor.CheckedAtISO || typedMonitor.StatusSummary == "" ||
		typedMonitor.Summary.FilteredCount != 1 || len(typedMonitor.Summary.RecentFiltered) != 1 || typedMonitor.Summary.RecentFiltered[0].ID != filter.ID {
		t.Fatalf("monitor metadata: %+v", typedMonitor)
	}
	if monitor.State != "ready" || monitor.OwnerPID <= 0 || monitor.Summary == nil || monitor.Summary.ProjectsCount != 2 || !typedMonitor.Engine.OK ||
		monitor.CheckedAtISO == "" || monitor.StatusSummary != typedMonitor.StatusSummary ||
		monitor.Summary.FilteredCount != 1 || len(monitor.Summary.RecentFiltered) != 1 ||
		monitor.Summary.RecentFiltered[0].ID != filter.ID {
		t.Fatal(monitor, typedMonitor)
	}
}

// wireSessionEngine is a pure engine-agnostic wire stub supplying pre-cleaned
// session labels and history fixtures so this test focuses strictly on
func TestGatewayWireParityRawRecordsSubagentsAndLabelCleanup(t *testing.T) {
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	dir := t.TempDir()
	store, err := domain.OpenStore(filepath.Join(dir, "memlane.sqlite3"))
	check(err)
	t.Cleanup(func() { check(store.Close()) })

	const (
		token     = "wire-parity-subagent-management-token"
		projectID = "memlane"
		datasetID = "memlane-ds"
		userID    = "owner-user-1"
		parentSID = "antigravity-parent-1"
		verifSID  = "antigravity-verifier-1"
		monSID    = "antigravity-monitor-1"
		orphanSID = "antigravity-orphan-1"
	)
	tokenFile := filepath.Join(dir, "management.token")
	check(os.WriteFile(tokenFile, []byte(token), 0o600))

	check(store.UpsertProject(ctx, domain.Project{
		ID: projectID, Name: "memlane", DatasetID: datasetID, DatasetName: "memlane",
		Aliases: []string{filepath.Join(dir, "memlane")}, Status: "verified", DesiredRevision: 1, AutoCapture: true,
	}))
	check(store.UpsertAgent(ctx, domain.Agent{
		ID: "antigravity-1", Kind: "antigravity", Name: "Antigravity", DefaultAccess: domain.AccessMaintain,
	}))

	baseTime := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	seedArchive := func(key, sid, kind, payload, title, parent, role string, at time.Time) {
		t.Helper()
		_, err := store.ReserveAndEnqueueCapture(ctx, domain.EnqueueCaptureInput{
			Receipt: domain.CaptureReceipt{
				CaptureKey: key, UserID: userID, DatasetID: datasetID, SessionID: sid,
				MessageID: key, PayloadSHA256: key, EntryType: kind, Status: "pending",
			},
			Inbox: domain.CaptureInboxItem{
				ID: key, ProjectID: projectID, DatasetID: datasetID, AgentID: "antigravity-1",
				SessionID: sid, MessageID: key, CaptureKey: key, Kind: kind, PayloadJSON: payload,
			},
			Archive: &domain.CaptureArchiveInput{
				EventAt: domain.FormatUTCNS(at), Title: title, DeliveryPurpose: "qa",
				ParentSessionID: parent, SubagentRole: role,
			},
		})
		check(err)
	}
	seedArchive("qa-parent-1", parentSID, "capture_qa",
		`{"question":"/swarm 修复问题","answer":"已完成修复并验证通过"}`, "/swarm 修复问题", "", "", baseTime.Add(4*time.Minute))
	for i, tool := range []string{"Read", "Grep", "Bash", "Edit", "Bash"} {
		seedArchive(fmt.Sprintf("%s-t%d", verifSID, i+1), verifSID, "capture_trace",
			fmt.Sprintf(`{"origin_function":%q,"status":"success","method_params":{"step":%d},"method_return_value":"ok"}`, tool, i+1),
			"", parentSID, "verifier", baseTime.Add(3*time.Minute+time.Duration(i)*time.Second))
	}
	for i, tool := range []string{"Read", "Bash", "Bash"} {
		seedArchive(fmt.Sprintf("%s-t%d", monSID, i+1), monSID, "capture_trace",
			fmt.Sprintf(`{"origin_function":%q,"status":"success","method_params":{"step":%d},"method_return_value":"ok"}`, tool, i+1),
			"", parentSID, "monitor", baseTime.Add(2*time.Minute+time.Duration(i)*time.Second))
	}
	seedArchive("orphan-t1", orphanSID, "capture_trace",
		`{"origin_function":"Glob","status":"success","method_params":{"step":1},"method_return_value":"ok"}`,
		"", "missing-parent-999", "explorer", baseTime.Add(time.Minute))
	check(store.UpsertCatalogSyncState(ctx, domain.CatalogSyncState{DatasetID: datasetID, CatalogVersion: "wire-sync-1"}))

	server, err := gateway.NewServer(gateway.Config{
		Store: store, Engine: wireEngine{}, ManagementToken: token,
	})
	check(err)

	const gatewayURL = "http://127.0.0.1:61256"
	httpClient := &http.Client{Transport: queueTestTransport(server.Handler().ServeHTTP)}
	control := ProjectControlClient{
		Config: settings.ProjectControlConfig{URL: gatewayURL, ManagementTokenFile: tokenFile},
		HTTP:   httpClient,
	}

	// 1. Fetch through real app client control.rawPage -> GET /api/raw-records.
	rawResp, err := control.rawPage(ctx, projectID, "all", "")
	check(err)
	items, err := rawRecordsToItems(datasetID, rawResp)
	check(err)
	if len(items) != 2 {
		t.Fatalf("expected 2 top-level sessions (parent + orphan, hiding 2 swarm workers), got %d: %+v", len(items), items)
	}

	var parentRaw *api.RawItem
	for i := range rawResp.Items {
		if rawResp.Items[i].Kind == "session" && rawResp.Items[i].SessionID == parentSID {
			parentRaw = &rawResp.Items[i]
		}
	}
	if parentRaw == nil {
		t.Fatalf("parent session %s missing from /api/raw-records response: %+v", parentSID, rawResp.Items)
	}
	if parentRaw.Label != "/swarm 修复问题" || strings.Contains(parentRaw.Label, "<USER_REQUEST>") {
		t.Fatalf("parent raw label = %q, want clean \"/swarm 修复问题\"", parentRaw.Label)
	}
	if parentRaw.MsgCount < 1 {
		t.Fatalf("parent MsgCount = %d, want >= 1", parentRaw.MsgCount)
	}

	var parentItem, orphanItem *Item
	for i := range items {
		switch items[i].ID {
		case parentSID:
			parentItem = &items[i]
		case orphanSID:
			orphanItem = &items[i]
		default:
			t.Fatalf("unexpected top-level session %q (Swarm workers should be hidden under parent)", items[i].ID)
		}
	}
	if parentItem == nil || orphanItem == nil {
		t.Fatalf("missing parent or orphan item: %+v", items)
	}
	if parentItem.Title != "/swarm 修复问题" || strings.Contains(parentItem.Title, "<USER_REQUEST>") {
		t.Fatalf("parent Item.Title = %q, want \"/swarm 修复问题\"", parentItem.Title)
	}
	if parentItem.SubagentTotalCount != 2 || len(parentItem.Subagents) != 2 {
		t.Fatalf("parent subagents = total %d len %d, want 2/2 (populated from children_preview): %+v",
			parentItem.SubagentTotalCount, len(parentItem.Subagents), parentItem.Subagents)
	}
	roles := map[string]bool{}
	for _, sub := range parentItem.Subagents {
		if sub.Session == nil || !sub.Session.IsSubagent {
			t.Fatalf("preview child missing IsSubagent: %+v", sub)
		}
		roles[sub.Session.SubagentRole] = true
	}
	if !roles["verifier"] || !roles["monitor"] {
		t.Fatalf("expected child roles verifier & monitor, got %+v", roles)
	}
	if orphanItem.Session == nil || !orphanItem.Session.IsSubagent || orphanItem.Session.SubagentRole != "explorer" {
		t.Fatalf("orphan subagent lost IsSubagent/role: %+v", orphanItem.Session)
	}

	// 2. Fetch via control.rawSessionHistory (/api/raw-records/session-history) AND direct /api/raw-records/session-history.
	histPage, err := control.rawSessionHistory(ctx, *parentItem, 0, 0)
	check(err)
	if histPage.Label != "/swarm 修复问题" || strings.Contains(histPage.Label, "<USER_REQUEST>") || histPage.Count != 1 {
		t.Fatalf("rawSessionHistory label/count = %q/%d", histPage.Label, histPage.Count)
	}
	if len(histPage.Subagents) != 2 {
		t.Fatalf("rawSessionHistory Subagents = %+v, want 2", histPage.Subagents)
	}
	histRoles := map[string]int{}
	for _, sub := range histPage.Subagents {
		histRoles[sub.SubagentRole] = sub.ToolCalls
	}
	if histRoles["verifier"] != 5 || histRoles["monitor"] != 3 {
		t.Fatalf("rawSessionHistory subagent roles/tool_calls = %+v, want verifier=5 monitor=3", histRoles)
	}

	var apiHist SessionHistoryPage
	check(control.request(ctx, "GET",
		fmt.Sprintf("/api/raw-records/session-history?dataset_id=%s&session_id=%s&user_id=%s&limit=20", datasetID, parentSID, userID),
		nil, &apiHist))
	if apiHist.Label != "/swarm 修复问题" || len(apiHist.Subagents) != 2 {
		t.Fatalf("/api/raw-records/session-history = %+v", apiHist)
	}

	// 3. Fetch via /api/projects/{id}/raw-records/sessions/{sid}/children.
	children, err := control.rawChildren(ctx, projectID, datasetID, parentSID, userID, "", "")
	check(err)
	if len(children.Items) != 2 {
		t.Fatalf("rawChildren = %+v, want 2", children)
	}
	childTools := map[string]int{}
	for _, ch := range children.Items {
		childTools[ch.SubagentRole] = ch.ToolCalls
	}
	if childTools["verifier"] != 5 || childTools["monitor"] != 3 {
		t.Fatalf("rawChildren roles/tools = %+v, want verifier=5 monitor=3", childTools)
	}

	// 4. Render parent session in real MyGo App via ui.NewTester -> verify "子会话 (2)" tab.
	a := New(Config{
		ServiceURL:     gatewayURL,
		ProjectControl: &ProjectControlConfig{URL: gatewayURL, ManagementTokenFile: tokenFile},
		Projects:       []Project{{ID: projectID, Name: "memlane", Path: filepath.Join(dir, "memlane"), Dataset: datasetID}},
	}, nil)
	a.Client.HTTP = httpClient
	a.syncSettingsTransport()
	a.access.Loaded = true
	a.access.Next = time.Now().Add(time.Hour)
	a.monitor.EngineStatus = "已连接"
	updates := make(chan func(), 64)
	a.Update = func(fn func()) { updates <- fn }
	t.Cleanup(func() { a.cancelAndResetPanes() })

	a.navigateKind("知识", 0, "原始记录")
	s := a.state()
	drainReading(t, updates, func() bool {
		return s.Loaded && !s.Loading && !s.Reading && s.Selected != nil && s.SourcePage != nil
	})
	tt := ui.NewTester(a.View, 1200, 820)
	tt.Frame()

	if len(s.Items) != 2 {
		t.Fatalf("UI raw list len = %d, want 2", len(s.Items))
	}
	if s.Selected == nil || s.Selected.ID != parentSID || s.Selected.Title != "/swarm 修复问题" || strings.Contains(s.Selected.Title, "<USER_REQUEST>") {
		t.Fatalf("UI selected parent session unexpected: %+v", s.Selected)
	}
	if !tt.HasText("/swarm 修复问题") || !tt.HasText("含 2 子会话") || !tt.HasText("子会话 · explorer") {
		t.Fatalf("UI missing clean parent label or subagent badges: %v", tt.Texts())
	}
	if !tt.HasText("子会话 (2)") {
		t.Fatalf("UI missing 子会话 (2) tab on parent session: %v", tt.Texts())
	}
	clickProjectUI(t, tt, "子会话 (2)")
	if !s.SessionSubagents || !tt.HasText("已保存 0 轮问答 · 5 条工具轨迹") || !tt.HasText("已保存 0 轮问答 · 3 条工具轨迹") {
		t.Fatalf("UI subagents tab missing verifier(5) / monitor(3) cards: %v", tt.Texts())
	}
}

func TestGatewayWireParityProjectAndCommonACLMatrix(t *testing.T) {
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	dir := t.TempDir()
	store, err := domain.OpenStore(filepath.Join(dir, "memlane.sqlite3"))
	check(err)
	t.Cleanup(func() { check(store.Close()) })

	const token = "wire-parity-acl-matrix-management-token"
	tokenFile := filepath.Join(dir, "management.token")
	check(os.WriteFile(tokenFile, []byte(token), 0o600))

	defaults, err := store.GetRegistryDefaults(ctx)
	check(err)
	defaults.Access = domain.AccessMaintain
	defaults.Capture = true
	defaults.AutoProcess = true
	check(store.UpsertRegistryDefaults(ctx, defaults))

	// Seed projects BEFORE agents so UpsertProject does not auto-insert synthetic 'none' overrides,
	// exercising genuine defaults + agent.default_access + protected-project evaluation.
	check(store.UpsertProject(ctx, domain.Project{
		ID: "memlane", Name: "memlane", DatasetID: "memlane-ds", DatasetName: "memlane",
		Aliases: []string{filepath.Join(dir, "memlane")}, Status: "verified", DesiredRevision: 1, AutoCapture: true,
	}))
	check(store.UpsertProject(ctx, domain.Project{
		ID: "ml-user-profiles", Name: "ml-user-profiles", DatasetID: "profiles-ds", DatasetName: "ml-user-profiles",
		Status: "verified", DesiredRevision: 1, AutoCapture: false,
	}))
	check(store.UpsertCommonConfig(ctx, domain.CommonConfig{
		ID: "common", Name: "Common", DatasetID: "common-ds", Status: "verified", DesiredRevision: 1,
	}))

	check(store.UpsertAgent(ctx, domain.Agent{ID: "antigravity-1", Kind: "antigravity", Name: "Antigravity", DefaultAccess: domain.AccessMaintain}))
	check(store.UpsertAgent(ctx, domain.Agent{ID: "trae-cn-1", Kind: "trae_ide", Name: "TRAE CN", DefaultAccess: domain.AccessNone}))
	check(store.UpsertAgent(ctx, domain.Agent{ID: "codex-1", Kind: "codex", Name: "Codex", DefaultAccess: domain.AccessMaintain}))
	check(store.UpsertAgent(ctx, domain.Agent{ID: "trae-cli-1", Kind: "traex", Name: "TRAE CLI", DefaultAccess: domain.AccessNone}))

	read := domain.AccessRead
	none := domain.AccessNone
	maintain := domain.AccessMaintain
	check(store.SetACLOverride(ctx, domain.ACLOverride{TargetKind: "project", TargetID: "memlane", AgentID: "codex-1", Access: &read}))
	check(store.SetACLOverride(ctx, domain.ACLOverride{TargetKind: "common", TargetID: "common", AgentID: "codex-1", Access: &none}))
	check(store.SetACLOverride(ctx, domain.ACLOverride{TargetKind: "project", TargetID: "memlane", AgentID: "trae-cli-1", Access: &maintain}))

	server, err := gateway.NewServer(gateway.Config{
		Store: store, Engine: wireEngine{}, ManagementToken: token,
	})
	check(err)

	const gatewayURL = "http://127.0.0.1:61257"
	httpClient := &http.Client{Transport: queueTestTransport(server.Handler().ServeHTTP)}
	settingsClient := settings.ProjectControlClient{
		Config: settings.ProjectControlConfig{URL: gatewayURL, ManagementTokenFile: tokenFile},
		HTTP:   httpClient,
	}

	// Load directory through real app/settings client hitting GET /api/projects.
	var directory settings.AccessDirectory
	check(settingsClient.RequestWithHeaders(ctx, "GET", "/api/projects", nil, nil, &directory, 0))

	if directory.Defaults.Access != "maintain" || !directory.Defaults.Capture || !directory.Defaults.AutoProcess {
		t.Fatalf("unexpected defaults from /api/projects: %+v", directory.Defaults)
	}
	if len(directory.Agents) != 4 || len(directory.Projects) != 2 || directory.Common == nil {
		t.Fatalf("unexpected directory cardinality: agents=%d projects=%d common=%v",
			len(directory.Agents), len(directory.Projects), directory.Common != nil)
	}

	// Verify 1:1 exact parity across every project x every active agent.
	wantProjectAccess := map[string]map[string]string{
		"memlane": {
			"antigravity-1": "maintain",
			"trae-cn-1":     "none",
			"codex-1":       "read",
			"trae-cli-1":    "maintain",
		},
		"ml-user-profiles": {
			"antigravity-1": "none",
			"trae-cn-1":     "none",
			"codex-1":       "none",
			"trae-cli-1":    "none",
		},
	}
	for _, project := range directory.Projects {
		if project.ID == "memlane" {
			if _, hasOverride := project.Overrides["antigravity-1"]; hasOverride {
				t.Fatalf("expected antigravity-1 to have NO memlane override, got %+v", project.Overrides["antigravity-1"])
			}
			if _, hasOverride := project.Overrides["trae-cn-1"]; hasOverride {
				t.Fatalf("expected trae-cn-1 to have NO memlane override, got %+v", project.Overrides["trae-cn-1"])
			}
		}
		for _, agent := range directory.Agents {
			uiPolicy := project.EffectivePolicy(directory.Defaults, agent)
			backendACL, err := store.EvaluateProjectACL(ctx, project.ID, agent.ID)
			check(err)
			if uiPolicy.Access != string(backendACL.Access) ||
				uiPolicy.Capture != backendACL.Capture ||
				uiPolicy.AutoProcess != backendACL.AutoProcess {
				t.Fatalf("project=%s agent=%s ACL mismatch: UI=%+v backend=(access=%s capture=%v auto_process=%v)",
					project.ID, agent.ID, uiPolicy, backendACL.Access, backendACL.Capture, backendACL.AutoProcess)
			}
			if want := wantProjectAccess[project.ID][agent.ID]; uiPolicy.Access != want {
				t.Fatalf("project=%s agent=%s access=%q, want %q", project.ID, agent.ID, uiPolicy.Access, want)
			}
		}
	}

	// Verify 1:1 exact parity across common x every active agent.
	wantCommonAccess := map[string]string{
		"antigravity-1": "read",
		"trae-cn-1":     "none",
		"codex-1":       "none",
		"trae-cli-1":    "none",
	}
	for _, agent := range directory.Agents {
		uiCommon := settings.CommonAgentAccessForAgent(*directory.Common, directory.Defaults, agent)
		backendCommon, err := store.EvaluateCommonACL(ctx, agent.ID)
		check(err)
		if uiCommon != string(backendCommon.Access) {
			t.Fatalf("common agent=%s ACL mismatch: UI=%q backend=%q", agent.ID, uiCommon, backendCommon.Access)
		}
		if want := wantCommonAccess[agent.ID]; uiCommon != want {
			t.Fatalf("common agent=%s access=%q, want %q", agent.ID, uiCommon, want)
		}
	}

	// Render memlane management page in real MyGo App via ui.NewTester and assert expected labels.
	a := New(Config{
		ServiceURL:     gatewayURL,
		ProjectControl: &ProjectControlConfig{URL: gatewayURL, ManagementTokenFile: tokenFile},
	}, nil)
	a.Client.HTTP = httpClient
	a.syncSettingsTransport()
	a.applyAccessDirectory(directory)
	a.access.Next = time.Now().Add(time.Hour)
	a.monitor.EngineStatus = "已连接"
	updates := make(chan func(), 64)
	a.Update = func(fn func()) { updates <- fn }
	t.Cleanup(func() { a.cancelAndResetPanes() })

	if len(a.Config.Projects) != 1 || a.Config.Projects[0].ID != "memlane" {
		t.Fatalf("expected protected ml-user-profiles filtered out leaving only memlane, got %+v", a.Config.Projects)
	}
	a.openProjectSettings(0)
	// Use tall viewport so all 4 agent permission cards in the management page render without scroll clipping.
	tt := ui.NewTester(a.View, 1200, 1400)
	tt.Frame()

	for _, wantText := range []string{
		"Gemini App", "TRAE CN", "Codex", "TRAE CLI",
		"读写", "只读", "不可访问",
		"读取、写入并维护该项目记忆",
		"仅允许检索与读取已有记忆，不可写入",
		"禁止访问此项目的记忆与原始记录",
	} {
		if !tt.HasText(wantText) {
			t.Fatalf("memlane management page missing expected text %q; texts=%v", wantText, tt.Texts())
		}
	}
	// Verify each rendered agent permission card matches its backend ACL tier in order.
	texts := tt.Texts()
	wantCardLabels := []struct {
		name, desc, tier string
	}{
		{"Gemini App", "读取、写入并维护该项目记忆", "读写"},
		{"TRAE CN", "禁止访问此项目的记忆与原始记录", "不可访问"},
		{"Codex", "仅允许检索与读取已有记忆，不可写入", "只读"},
		{"TRAE CLI", "读取、写入并维护该项目记忆", "读写"},
	}
	for _, card := range wantCardLabels {
		idx := -1
		for i, txt := range texts {
			if txt == card.name {
				idx = i
				break
			}
		}
		if idx < 0 || idx+2 >= len(texts) {
			t.Fatalf("agent card %q not found cleanly in rendered texts: %v", card.name, texts)
		}
		window := texts[idx:min(len(texts), idx+5)]
		foundDesc, foundTier := false, false
		for _, txt := range window {
			if txt == card.desc {
				foundDesc = true
			}
			if txt == card.tier {
				foundTier = true
			}
		}
		if !foundDesc || !foundTier {
			t.Fatalf("agent card %q window %v missing expected desc=%q tier=%q", card.name, window, card.desc, card.tier)
		}
	}
}

type timeoutRetryEngine struct {
	wireEngine
	ingestCalls   atomic.Int32
	extractCalls  atomic.Int32
	coverageCalls atomic.Int32
}

func (e *timeoutRetryEngine) Ingest(_ context.Context, _ engine.IngestRequest) (engine.IngestResult, error) {
	n := e.ingestCalls.Add(1)
	if n > 1 {
		return engine.IngestResult{}, fmt.Errorf("duplicate ingest call %d: %w", n, engine.ErrConflict)
	}
	id := fmt.Sprintf("minted-entry-%d", n)
	return engine.IngestResult{OK: true, EntryID: id}, nil
}

func (e *timeoutRetryEngine) Extract(_ context.Context, req engine.ExtractRequest) (engine.ExtractResult, error) {
	if e.extractCalls.Add(1) == 1 {
		return engine.ExtractResult{}, &engine.EngineError{
			StatusCode: http.StatusGatewayTimeout,
			Code:       "extract_timeout",
			Message:    "engine request timed out",
			Err:        errors.Join(engine.ErrUnavailable, context.DeadlineExceeded),
		}
	}
	return engine.ExtractResult{OK: true, TouchedDocIDs: req.DocIDs}, nil
}

func (e *timeoutRetryEngine) ConfirmSessionEntryCoverage(_ context.Context, req engine.ExtractRequest) ([]string, error) {
	if call := e.coverageCalls.Add(1); call == 1 || call == 3 {
		return nil, &engine.EngineError{Code: "engine_timeout", Err: context.DeadlineExceeded}
	}
	return req.ExpectedEntryIDs, nil
}

func TestGatewayWireParityInboxTimeoutAndRetryRecovery(t *testing.T) {
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	dir := t.TempDir()
	store, err := domain.OpenStore(filepath.Join(dir, "memlane.sqlite3"))
	check(err)
	t.Cleanup(func() { check(store.Close()) })

	const (
		token     = "wire-parity-inbox-retry-management-token"
		agentKey  = "wire-parity-inbox-retry-agent-secret-key"
		projectID = "memlane"
	)
	check(store.UpsertProject(ctx, domain.Project{
		ID: projectID, Name: "memlane", DatasetID: "memlane-ds", DatasetName: "memlane",
		Aliases: []string{filepath.Join(dir, "memlane")}, Status: "verified", DesiredRevision: 1, AutoCapture: true,
	}))
	check(store.UpsertAgent(ctx, domain.Agent{
		ID: "antigravity-1", Kind: "antigravity", Name: "Antigravity", DefaultAccess: domain.AccessMaintain,
	}))

	eng := &timeoutRetryEngine{}
	server, err := gateway.NewServer(gateway.Config{
		Store:           store,
		Engine:          eng,
		ManagementToken: token,
		AgentTokens:     map[string]string{"antigravity-1": agentKey},
	})
	check(err)

	activeGen, err := store.PutGenerationProfile(ctx, domain.GenerationProfile{
		ProfileID: "wire-retry-bridge", Mode: "agent_bridge", BridgeKind: "codex", Model: "gpt-5.4",
	})
	check(err)
	check(store.SetActiveGeneration(ctx, activeGen.ProfileID, activeGen.Revision))

	const gatewayURL = "http://127.0.0.1:61258"
	httpClient := &http.Client{Transport: queueTestTransport(server.Handler().ServeHTTP)}
	apiClient, err := api.NewClient(api.Config{
		BaseURL: gatewayURL, ManagementToken: token, HTTPClient: httpClient,
	})
	check(err)

	// 1. Enqueue capture_qa via real POST /ingest authenticated with authorized agent key.
	ingestBody := `{"project_id":"memlane","session_id":"antigravity-retry-1","message_id":"msg-1","kind":"capture_qa","content":{"question":"修复重试冲突","answer":"跳过重复 ingest"}}`
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, gatewayURL+"/ingest", bytes.NewBufferString(ingestBody))
	check(err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Api-Key", agentKey)
	res, err := httpClient.Do(req)
	check(err)
	rawIngest, err := io.ReadAll(res.Body)
	check(err)
	check(res.Body.Close())
	if res.StatusCode != http.StatusAccepted {
		t.Fatalf("POST /ingest status = %d, want 202; body=%s", res.StatusCode, string(rawIngest))
	}

	// 2. Process attempt 1: Ingest succeeds (receipt saved), Extract fails with extract_timeout.
	worked, err := server.Inbox().ProcessOnce(ctx)
	check(err)
	if !worked {
		t.Fatal("attempt 1 did not claim queued inbox item")
	}
	if got := eng.ingestCalls.Load(); got != 1 {
		t.Fatalf("attempt 1 ingestCalls = %d, want 1", got)
	}
	if got := eng.extractCalls.Load(); got != 1 {
		t.Fatalf("attempt 1 extractCalls = %d, want 1", got)
	}

	// An interrupted extraction appears only in the unconfirmed section.
	projFailed, err := apiClient.GetProject(ctx, projectID)
	check(err)
	if projFailed.Inbox.Failed != 0 || projFailed.Inbox.ExtractionUnconfirmed != 1 || len(projFailed.Inbox.RecentFailures) != 0 {
		t.Fatalf("expected one unconfirmed extraction, got %+v", projFailed.Inbox)
	}

	knownRetry, err := apiClient.RetryProjectFailures(ctx, projectID)
	check(err)
	if knownRetry.RetriedCount != 0 || eng.coverageCalls.Load() != 0 {
		t.Fatalf("known failures retry ran a reconciliation: %+v", knownRetry)
	}
	_, err = apiClient.ReconcileProjectExtractions(ctx, projectID)
	var rejected *api.APIError
	if !errors.As(err, &rejected) || rejected.Status != http.StatusGatewayTimeout || rejected.Code != "engine_timeout" {
		t.Fatalf("reconciliation timeout = %v, want gateway timeout", err)
	}
	stillUnknown, err := apiClient.GetProject(ctx, projectID)
	check(err)
	if stillUnknown.Inbox.ExtractionUnconfirmed != 1 || eng.extractCalls.Load() != 1 {
		t.Fatalf("timeout changed the unconfirmed extraction or sent another request: %+v", stillUnknown.Inbox)
	}
	check(domain.SeedUnconfirmedAttemptForTest(ctx, store, projectID))
	retryResp, err := apiClient.ReconcileProjectExtractions(ctx, projectID)
	check(err)
	if retryResp.RetriedCount != 1 || !retryResp.Partial {
		t.Fatalf("partial reconciliation response = %+v", retryResp)
	}
	partialState, err := apiClient.GetProject(ctx, projectID)
	check(err)
	if partialState.Inbox.Succeeded != 1 || partialState.Inbox.ExtractionUnconfirmed != 1 {
		t.Fatalf("partial reconciliation state = %+v", partialState.Inbox)
	}
	retryResp, err = apiClient.ReconcileProjectExtractions(ctx, projectID)
	check(err)
	if retryResp.RetriedCount != 1 || retryResp.Partial {
		t.Fatalf("final reconciliation response = %+v", retryResp)
	}

	worked, err = server.Inbox().ProcessOnce(ctx)
	check(err)
	if worked {
		t.Fatal("reconciliation submitted another extraction")
	}

	// Verify GET /api/projects/{id} reports failed==0, succeeded==1, zero conflict, and ingestCalls==1.
	projRecovered, err := apiClient.GetProject(ctx, projectID)
	check(err)
	if projRecovered.Inbox.Failed != 0 || projRecovered.Inbox.Succeeded != 1 ||
		projRecovered.Inbox.ExtractionUnconfirmed != 0 || len(projRecovered.Inbox.RecentFailures) != 0 {
		t.Fatalf("unexpected inbox state after retry recovery: %+v", projRecovered.Inbox)
	}
	if strings.Contains(strings.ToLower(projRecovered.LastError), "conflict") || projRecovered.LastError != "" {
		t.Fatalf("unexpected LastError after retry recovery: %q", projRecovered.LastError)
	}
	if got := eng.ingestCalls.Load(); got != 1 {
		t.Fatalf("retry re-ingested item: ingestCalls = %d, want 1", got)
	}
	if got := eng.extractCalls.Load(); got != 1 {
		t.Fatalf("extractCalls = %d, want 1", got)
	}
}

type wireGateFunc func(context.Context) (*completion.ActiveProfile, error)

func (f wireGateFunc) ResolveActive(ctx context.Context) (*completion.ActiveProfile, error) {
	return f(ctx)
}

func TestGatewayWireParityCompletionHealthMonitorAndUI(t *testing.T) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	dir := t.TempDir()
	store, err := domain.OpenStore(filepath.Join(dir, "memlane.sqlite3"))
	check(err)
	t.Cleanup(func() { check(store.Close()) })

	const (
		token       = "wire-parity-completion-health-mgmt-token"
		officialURL = "http://127.0.0.1:61258"
		gatewayURL  = "http://127.0.0.1:61259"
		staleURL    = "http://127.0.0.1:18173"
	)
	tokenFile := filepath.Join(dir, "management.token")
	check(os.WriteFile(tokenFile, []byte(token), 0o600))

	authHome := filepath.Join(dir, "codex-home")
	check(os.MkdirAll(authHome, 0o700))
	cliPath := filepath.Join(authHome, "codex-cli")
	check(os.WriteFile(cliPath, []byte("#!/bin/sh\nexit 0\n"), 0o700))
	check(os.WriteFile(filepath.Join(authHome, "auth.json"), []byte("{}"), 0o600))
	check(os.WriteFile(filepath.Join(authHome, "config.toml"), []byte(`model = "gpt-wire"`), 0o600))

	readyProfile := &completion.ActiveProfile{
		Mode:       "agent_bridge",
		BridgeKind: "codex",
		Model:      "gpt-wire",
		Executable: cliPath,
		AuthHome:   authHome,
		Defaults:   &agents.ModelDefaults{Model: "gpt-wire", Provider: "openai", Source: "agent_config"},
	}
	var active atomic.Pointer[completion.ActiveProfile]
	active.Store(readyProfile)

	compSrv, err := completion.NewServer(completion.Config{
		Token: "wire-parity-completion-bearer-token-2026",
		Gate:  wireGateFunc(func(context.Context) (*completion.ActiveProfile, error) { return active.Load(), nil }),
	})
	check(err)

	gwSrv, err := gateway.NewServer(gateway.Config{
		Store:             store,
		Engine:            wireEngine{},
		CompletionHandler: compSrv.Handler(),
		ManagementToken:   token,
	})
	check(err)

	var activeGateway atomic.Pointer[http.Handler]
	gwHandler := gwSrv.Handler()
	activeGateway.Store(&gwHandler)

	var deadPortHits atomic.Int32
	httpClient := &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Host {
		case "127.0.0.1:61258":
			if r.URL.Path == "/health" {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"ok":true}`))
				return
			}
			http.NotFound(w, r)
		case "127.0.0.1:61259":
			(*activeGateway.Load()).ServeHTTP(w, r)
		case "127.0.0.1:18173":
			deadPortHits.Add(1)
			http.Error(w, "connection refused", http.StatusBadGateway)
		default:
			http.NotFound(w, r)
		}
	})}

	a := New(Config{
		ServiceURL:     officialURL,
		CompletionURL:  staleURL,
		ProjectControl: &ProjectControlConfig{URL: gatewayURL, ManagementTokenFile: tokenFile},
	}, nil)
	a.Client.HTTP = httpClient
	a.syncSettingsTransport()
	updates := make(chan func(), 32)
	a.Update = func(fn func()) { updates <- fn }
	t.Cleanup(func() { a.cancelAndResetPanes() })

	poll := func() {
		t.Helper()
		a.pollServiceMonitor(true)
		drainReading(t, updates, func() bool { return !a.monitor.Polling })
	}
	renderOverview := func() *ui.Tester {
		return ui.NewTester(func(c *ui.Context) {
			ui.Column(c).FillWidth().Padding(24).Children(func() { a.settingsController.ViewServiceOverview(c) })
		}, 1000, 700)
	}

	// 1. Active agent_bridge -> ok / 已连接, displays gatewayURL (never stale :18173).
	poll()
	if deadPortHits.Load() != 0 {
		t.Fatalf("probed stale port :18173 (%d times) instead of gateway /api/completion/health", deadPortHits.Load())
	}
	if dot, metric, col := a.trayChannelStatus(); dot != "ok" || !strings.HasPrefix(metric, "已连接") || col != tok.Text2 {
		t.Fatalf("active agent_bridge trayChannelStatus = (%q, %q, %v), want ok/已连接", dot, metric, col)
	}
	ttReady := renderOverview()
	if !ttReady.HasText("Agent 模型代理") || !ttReady.HasText("已连接") || !ttReady.HasText(gatewayURL) {
		t.Fatalf("active agent_bridge overview missing expected gateway endpoint/status: %v", ttReady.Texts())
	}
	if ttReady.HasText("18173") || ttReady.HasText("待检查") {
		t.Fatalf("active agent_bridge overview leaked stale :18173 or 待检查: %v", ttReady.Texts())
	}
	a.servicePopover.PopoverOpen = true
	ttPop := ui.NewTester(a.View, 1200, 820)
	if !ttPop.HasText("Agent 模型代理") || !ttPop.HasText("Codex") || ttPop.HasText("18173") || ttPop.HasText(gatewayURL) {
		t.Fatalf("service popover should show unified Agent proxy metrics without raw URLs: %v", ttPop.Texts())
	}
	a.servicePopover.PopoverOpen = false

	// 2. Direct provider (503 bridge_inactive) -> neutral / 未启用 (NOT warn / 待检查).
	inactiveProfile := *readyProfile
	inactiveProfile.Mode = "provider"
	active.Store(&inactiveProfile)
	poll()
	if a.monitor.CompletionStatus != settings.CompletionInactiveStatus {
		t.Fatalf("direct provider CompletionStatus = %q, want %q", a.monitor.CompletionStatus, settings.CompletionInactiveStatus)
	}
	if dot, metric, col := a.trayChannelStatus(); dot != "neutral" || metric != "未启用" || col != tok.Text3 {
		t.Fatalf("direct provider trayChannelStatus = (%q, %q, %v), want neutral/未启用/Text3", dot, metric, col)
	}
	ttInactive := renderOverview()
	if !ttInactive.HasText("未启用") || !ttInactive.HasText(gatewayURL) || ttInactive.HasText("18173") || ttInactive.HasText("待检查") {
		t.Fatalf("direct provider overview unexpected texts: %v", ttInactive.Texts())
	}

	// 3. Profile mismatch (409 bridge_profile_mismatch) -> warn / 待检查.
	mismatchProfile := *readyProfile
	mismatchProfile.Model = "wrong-model"
	active.Store(&mismatchProfile)
	poll()
	if dot, metric, col := a.trayChannelStatus(); dot != "warn" || metric != "待检查" || col != tok.Warning {
		t.Fatalf("mismatch trayChannelStatus = (%q, %q, %v), want warn/待检查/Warning", dot, metric, col)
	}
	ttMismatch := renderOverview()
	if !ttMismatch.HasText("待检查") || !ttMismatch.HasText(gatewayURL) || ttMismatch.HasText("18173") {
		t.Fatalf("mismatch overview unexpected texts: %v", ttMismatch.Texts())
	}

	// 4. CompletionHandler == nil (404 not_configured) -> neutral / 未配置 across all surfaces, zero probe to :18173.
	unconfiguredSrv, err := gateway.NewServer(gateway.Config{
		Store:           store,
		Engine:          wireEngine{},
		ManagementToken: token,
	})
	check(err)
	unconfiguredHandler := unconfiguredSrv.Handler()
	activeGateway.Store(&unconfiguredHandler)
	poll()
	if a.monitor.CompletionStatus != "未配置" || a.monitor.CompletionEndpoint != "" {
		t.Fatalf("not_configured state = (%q, %q), want (未配置, \"\")", a.monitor.CompletionStatus, a.monitor.CompletionEndpoint)
	}
	if dot, metric, col := a.trayChannelStatus(); dot != "neutral" || metric != "未配置" || col != tok.Text3 {
		t.Fatalf("not_configured trayChannelStatus = (%q, %q, %v), want neutral/未配置/Text3", dot, metric, col)
	}
	ttUnconfigured := renderOverview()
	if !ttUnconfigured.HasText("未配置") || ttUnconfigured.HasText("待检查") {
		t.Fatalf("not_configured overview unexpected texts: %v", ttUnconfigured.Texts())
	}
	a.servicePopover.PopoverOpen = true
	ttUnconfiguredPop := ui.NewTester(a.View, 1200, 820)
	if !ttUnconfiguredPop.HasText("未配置") || ttUnconfiguredPop.HasText("待检查") {
		t.Fatalf("not_configured popover unexpected texts: %v", ttUnconfiguredPop.Texts())
	}
	a.servicePopover.PopoverOpen = false

	// 5. Generic 503 (non-bridge_inactive) -> warn / 待检查 (must NOT be misclassified as 未启用).
	generic503Srv, err := gateway.NewServer(gateway.Config{
		Store:  store,
		Engine: wireEngine{},
		CompletionHandler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"code":"service_unavailable","message":"overloaded"}}`))
		}),
		ManagementToken: token,
	})
	check(err)
	generic503Handler := generic503Srv.Handler()
	activeGateway.Store(&generic503Handler)
	poll()
	if a.monitor.CompletionStatus == settings.CompletionInactiveStatus {
		t.Fatalf("generic 503 misclassified as CompletionInactiveStatus: %q", a.monitor.CompletionStatus)
	}
	if dot, metric, col := a.trayChannelStatus(); dot != "warn" || metric != "待检查" || col != tok.Warning {
		t.Fatalf("generic 503 trayChannelStatus = (%q, %q, %v), want warn/待检查/Warning", dot, metric, col)
	}
	ttGeneric503 := renderOverview()
	if !ttGeneric503.HasText("待检查") || !ttGeneric503.HasText(gatewayURL) || ttGeneric503.HasText("未启用") || ttGeneric503.HasText("18173") {
		t.Fatalf("generic 503 overview unexpected texts: %v", ttGeneric503.Texts())
	}

	if deadPortHits.Load() != 0 {
		t.Fatalf("expected zero hits to stale :18173, got %d", deadPortHits.Load())
	}
}

type wireBridgeProbeEngine struct {
	wireEngine
}

func (wireBridgeProbeEngine) ProbeModel(context.Context, engine.ProbeRequest) (engine.ProbeResult, error) {
	return engine.ProbeResult{
		Status:         "passed",
		PlainPassed:    true,
		SchemaPassed:   true,
		QualityPassed:  true,
		StructuredMode: "json_schema",
	}, nil
}

func (wireBridgeProbeEngine) Ingest(context.Context, engine.IngestRequest) (engine.IngestResult, error) {
	return engine.IngestResult{OK: true, EntryID: "wire-entry-1"}, nil
}

func (wireBridgeProbeEngine) Extract(context.Context, engine.ExtractRequest) (engine.ExtractResult, error) {
	return engine.ExtractResult{OK: true, ModelDigest: "live-digest"}, nil
}

func TestGatewayWireParityGenerationBridgesAndConnections(t *testing.T) {
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	home := t.TempDir()
	binDir := filepath.Join(home, "bin")
	appsDir := filepath.Join(home, "Applications")
	writeExe := func(path string) string {
		check(os.MkdirAll(filepath.Dir(path), 0o700))
		check(os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o700))
		return path
	}
	codexBin := writeExe(filepath.Join(binDir, "codex"))
	piBin := writeExe(filepath.Join(binDir, "pi"))
	traexBin := writeExe(filepath.Join(binDir, "traecli"))
	agyBin := writeExe(filepath.Join(binDir, "agy"))
	claudeBin := writeExe(filepath.Join(binDir, "claude"))

	traeApp := filepath.Join(appsDir, "Trae CN.app")
	writeExe(filepath.Join(traeApp, "Contents", "MacOS", "Electron"))
	plist := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>CFBundleShortVersionString</key><string>1.9.8</string>
</dict></plist>`
	check(os.WriteFile(filepath.Join(traeApp, "Contents", "Info.plist"), []byte(plist), 0o600))

	files := map[string]string{
		filepath.Join(home, ".codex", "auth.json"):                         `{"token":"wire-codex-secret-never-leak"}`,
		filepath.Join(home, ".codex", "config.toml"):                       "model = \"gpt-5.4\"\nmodel_reasoning_effort = \"high\"\nservice_tier = \"fast\"\n",
		filepath.Join(home, ".codex", "hooks.json"):                        `{"hooks":{"Stop":[{"_memlane_managed":"memlane-hook","hooks":[{"type":"command","command":"/bin/memlane hook codex Stop --gateway-url http://127.0.0.1:18174 --key-file /tmp/k","_memlane_managed":"memlane-hook"}]}]}}`,
		filepath.Join(home, ".pi", "agent", "auth.json"):                   `{"token":"wire-pi-secret-never-leak"}`,
		filepath.Join(home, ".pi", "agent", "settings.json"):               `{"defaultProvider":"deepseek","defaultModel":"deepseek-reasoner","defaultThinkingLevel":"medium"}`,
		filepath.Join(home, ".trae", "cli", "auth.json"):                   `{"token":"wire-traex-secret-never-leak"}`,
		filepath.Join(home, ".trae", "traecli.toml"):                       "model = \"doubao-seed-code\"\n",
		filepath.Join(home, ".trae-cn", "hooks.json"):                      `{"version":1,"hooks":{"PreCompact":[{"_memlane_managed":"memlane-hook","hooks":[{"type":"command","command":"/bin/memlane hook trae_ide PreCompact --gateway-url http://127.0.0.1:18174 --key-file /tmp/k","_memlane_managed":"memlane-hook"}]}]}}`,
		filepath.Join(home, ".gemini", "antigravity-cli", "settings.json"): `{"model":"gemini-2.5-pro"}`,
	}
	check(os.MkdirAll(filepath.Join(home, ".gemini", "config"), 0o700))
	check(os.MkdirAll(filepath.Join(home, ".claude"), 0o700))
	for path, body := range files {
		check(os.MkdirAll(filepath.Dir(path), 0o700))
		check(os.WriteFile(path, []byte(body), 0o600))
	}

	_, err := hooks.InstallHostConfig(hooks.InstallOptions{
		Host: agents.HostPi, ProfileDir: filepath.Join(home, ".pi", "agent"), BinaryPath: "/bin/memlane",
		GatewayURL: "http://127.0.0.1:18174", KeyFile: "/tmp/k", Apply: true,
	})
	check(err)

	storeDir := t.TempDir()
	store, err := domain.OpenStore(filepath.Join(storeDir, "memlane.sqlite3"))
	check(err)
	t.Cleanup(func() { check(store.Close()) })

	const mgmtToken = "wire-parity-generation-connections-token"
	const codexTok = "wire-parity-codex-agent-token"
	tokenFile := filepath.Join(storeDir, "management.token")
	check(os.WriteFile(tokenFile, []byte(mgmtToken), 0o600))

	check(store.UpsertRegistryDefaults(ctx, domain.RegistryDefaults{
		Access: domain.AccessMaintain, Capture: true, AutoProcess: true, Revision: 4,
	}))
	check(store.UpsertProject(ctx, domain.Project{
		ID: "proj-wire", Name: "wire-app", DatasetID: "ds-wire", DatasetName: "wire-app", AutoCapture: true,
	}))
	for _, ag := range []domain.Agent{
		{ID: "agent-codex", Kind: agents.HostCodex, Name: "Codex", PrincipalID: "u-codex", DefaultAccess: domain.AccessMaintain},
		{ID: "agent-pi", Kind: agents.HostPi, Name: "pi", PrincipalID: "u-pi", DefaultAccess: domain.AccessMaintain},
		{ID: "agent-traex", Kind: agents.HostTraeX, Name: "TRAE CLI", PrincipalID: "u-traex", DefaultAccess: domain.AccessMaintain},
		{ID: "agent-trae", Kind: agents.HostTraeIDE, Name: "TRAE CN", PrincipalID: "u-trae", DefaultAccess: domain.AccessMaintain},
		{ID: "agent-claude", Kind: agents.HostClaudeCode, Name: "Claude Code", PrincipalID: "u-claude", DefaultAccess: domain.AccessMaintain},
	} {
		check(store.UpsertAgent(ctx, ag))
	}

	discovery := agents.DiscoveryOptions{
		Home:    home,
		AppDirs: []string{appsDir},
		Kinds:   []string{agents.HostCodex, agents.HostPi, agents.HostTraeX, agents.HostAntigravity, agents.HostTraeIDE, agents.HostClaudeCode},
		LookPath: func(name string) (string, error) {
			candidate := filepath.Join(binDir, name)
			if _, err := os.Stat(candidate); err == nil {
				return candidate, nil
			}
			return "", errors.New("not found")
		},
		Environ: func(string) string { return "" },
		RuntimeOverrides: map[string]agents.HostOverride{
			agents.HostCodex:       {Executable: codexBin, ProfileDir: filepath.Join(home, ".codex")},
			agents.HostPi:          {Executable: piBin, ProfileDir: filepath.Join(home, ".pi", "agent")},
			agents.HostTraeX:       {Executable: traexBin, ProfileDir: filepath.Join(home, ".trae")},
			agents.HostAntigravity: {Executable: agyBin, ProfileDir: filepath.Join(home, ".gemini", "config")},
			agents.HostClaudeCode:  {Executable: claudeBin, ProfileDir: filepath.Join(home, ".claude")},
		},
	}

	activeGen, err := store.PutGenerationProfile(ctx, domain.GenerationProfile{
		ProfileID: "wire-conn-bridge", Mode: "agent_bridge", BridgeKind: "codex", Model: "gpt-5.4",
	})
	check(err)
	check(store.SetActiveGeneration(ctx, activeGen.ProfileID, activeGen.Revision))

	eng := wireBridgeProbeEngine{}
	server, err := gateway.NewServer(gateway.Config{
		Store:            store,
		Engine:           eng,
		Models:           eng,
		ManagementToken:  mgmtToken,
		AgentTokens:      map[string]string{"agent-codex": codexTok},
		DiscoveryOptions: discovery,
	})
	check(err)
	t.Cleanup(func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = server.Shutdown(shutCtx)
	})

	// Seed a real succeeded capture for agent-codex through POST /ingest + InboxWorker.
	ingestReq, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1:61259/ingest", strings.NewReader(`{
		"project_id":"proj-wire","session_id":"wire-sess-1","message_id":"wire-msg-1",
		"kind":"capture_qa","content":{"question":"wire check","answer":"saved"}
	}`))
	check(err)
	ingestReq.Header.Set("Content-Type", "application/json")
	ingestReq.Header.Set("X-Api-Key", codexTok)
	httpClient := &http.Client{Transport: queueTestTransport(server.Handler().ServeHTTP)}
	ingestRes, err := httpClient.Do(ingestReq)
	check(err)
	check(ingestRes.Body.Close())
	if ingestRes.StatusCode != http.StatusAccepted {
		t.Fatalf("POST /ingest = %d, want 202", ingestRes.StatusCode)
	}
	worked, err := server.Inbox().ProcessOnce(ctx)
	check(err)
	if !worked {
		t.Fatal("expected InboxWorker.ProcessOnce to process queued item")
	}

	// Seed a saved capture_receipt for agent-trae to pair with its legacy hooks.json.
	_, _, err = store.ReserveCaptureReceipt(ctx, domain.CaptureReceipt{
		CaptureKey: "wire-trae-key", UserID: "u-trae", DatasetID: "ds-wire", SessionID: "wire-trae-sess",
		MessageID: "wire-trae-msg", PayloadSHA256: "wire-trae-sha", EntryType: "capture_qa",
	})
	check(err)
	check(store.MarkCaptureReceiptSaved(ctx, "wire-trae-key", "wire-trae-entry"))

	const gatewayURL = "http://127.0.0.1:61259"
	control := settings.ProjectControlClient{
		Config: settings.ProjectControlConfig{URL: gatewayURL, ManagementTokenFile: tokenFile},
		HTTP:   httpClient,
	}

	// 1. GET /api/generation -> real settings.GenerationDirectory decoding + agent_bridge save/validate parity.
	var genBefore settings.GenerationDirectory
	check(control.RequestWithHeaders(ctx, http.MethodGet, "/api/generation", nil, nil, &genBefore, 0))
	if len(genBefore.DetectedProcessingCLIs) != 4 || len(genBefore.AgentDefaults) != 4 || len(genBefore.AgentBridges) != 4 {
		t.Fatalf("GET /api/generation missing detected CLIs/defaults/bridges: detected=%v defaults=%+v bridges=%+v",
			genBefore.DetectedProcessingCLIs, genBefore.AgentDefaults, genBefore.AgentBridges)
	}
	wantCodexDef := settings.AgentModelDefaults{
		Model: "gpt-5.4", Provider: "openai", Source: "agent_config", ReasoningEffort: "high", ServiceTier: "fast",
	}
	if genBefore.AgentDefaults["codex"] != wantCodexDef {
		t.Fatalf("codex AgentDefaults = %+v, want %+v", genBefore.AgentDefaults["codex"], wantCodexDef)
	}
	if genBefore.AgentBridges["pi"].BridgeProvider != "deepseek" || genBefore.AgentBridges["codex"].BridgeProvider != "" {
		t.Fatalf("unexpected AgentBridges providers: %+v", genBefore.AgentBridges)
	}

	// Save the exact AgentBridges["codex"] profile via PUT /api/generation/profiles/agent-codex and validate it.
	var saved struct{ Result settings.GenerationRef }
	check(control.RequestWithHeaders(ctx, http.MethodPut, "/api/generation/profiles/agent-codex", nil, map[string]any{
		"profile": genBefore.AgentBridges["codex"], "expected_revision": genBefore.Revision, "operation_id": "wire-save-codex",
	}, &saved, 0))
	var polledVal settings.GenerationValidation
	check(control.RequestWithHeaders(ctx, http.MethodPost, "/api/generation/validate", nil, map[string]any{
		"profile": saved.Result, "expected_revision": genBefore.Revision, "operation_id": "wire-val-codex",
	}, &polledVal, 0))
	if polledVal.Status != "passed" || polledVal.AgentDefaults == nil || *polledVal.AgentDefaults != wantCodexDef {
		t.Fatalf("POST /api/generation/validate receipt mismatch: %+v", polledVal)
	}

	var genAfter settings.GenerationDirectory
	check(control.RequestWithHeaders(ctx, http.MethodGet, "/api/generation", nil, nil, &genAfter, 0))
	rows := genAfter.Profiles["agent-codex"]
	if len(rows) != 1 {
		t.Fatalf("expected 1 saved agent-codex profile row, got %+v", rows)
	}
	gotVal, ok := genAfter.Validations["wire-val-codex"]
	if !ok || gotVal.Status != "passed" || !gotVal.Plain || !gotVal.Schema || !gotVal.Quality ||
		gotVal.Digest != rows[0].Digest || gotVal.AgentDefaults == nil || *gotVal.AgentDefaults != genAfter.AgentDefaults["codex"] {
		t.Fatalf("GET /api/generation validation does not satisfy frontend validated(ref) contract: val=%+v defaults=%+v",
			gotVal, genAfter.AgentDefaults["codex"])
	}

	// 2. GET /api/connections -> real settings.ConnectionsDirectory decoding across all hook & capture states.
	var conns settings.ConnectionsDirectory
	check(control.RequestWithHeaders(ctx, http.MethodGet, "/api/connections", nil, nil, &conns, 0))
	if conns.Revision != 4 {
		t.Fatalf("connections revision = %d, want 4", conns.Revision)
	}
	connByID := map[string]settings.AgentConnection{}
	for _, row := range conns.Connections {
		connByID[row.ID] = row
	}

	codexConn := connByID["agent-codex"]
	if codexConn.Status != "configured_pending_new_session" || !codexConn.Detected || !codexConn.AgentRegistered ||
		codexConn.Profile != filepath.Join(home, ".codex") || codexConn.NewSessions != 1 || codexConn.NeedsHookRepair ||
		!codexConn.EnvironmentVerified || codexConn.LastReceiptAt <= 0 ||
		codexConn.Capture == nil || codexConn.Capture.State != "healthy" || codexConn.Capture.LastSavedAt <= 0 {
		t.Fatalf("wire agent-codex connection mismatch: %+v", codexConn)
	}

	piConn := connByID["agent-pi"]
	if piConn.Status != "configured_pending_new_session" || !piConn.Detected || !piConn.AgentRegistered ||
		piConn.Profile != filepath.Join(home, ".pi", "agent") || piConn.NewSessions != 0 || piConn.EnvironmentVerified ||
		piConn.Capture == nil || piConn.Capture.State != "waiting_session" {
		t.Fatalf("wire agent-pi connection mismatch: %+v", piConn)
	}

	traexConn := connByID["agent-traex"]
	if traexConn.Status != "staging_not_complete" || !traexConn.Detected || !traexConn.AgentRegistered ||
		traexConn.Profile != filepath.Join(home, ".trae") || traexConn.NewSessions != 0 ||
		traexConn.EnvironmentVerified || traexConn.Capture != nil {
		t.Fatalf("wire agent-traex (unhooked) connection mismatch: %+v", traexConn)
	}

	traeConn := connByID["agent-trae"]
	if traeConn.Status != "configured_pending_new_session" || !traeConn.Detected || traeConn.HostVersion != "1.9.8" ||
		traeConn.Profile != filepath.Join(home, ".trae-cn") || traeConn.NewSessions != 1 ||
		!traeConn.NeedsHookRepair || !traeConn.EnvironmentVerified ||
		traeConn.Capture == nil || traeConn.Capture.State != "healthy" || traeConn.Capture.LastSavedAt <= 0 {
		t.Fatalf("wire agent-trae (legacy hook) connection mismatch: %+v", traeConn)
	}

	claudeConn := connByID["agent-claude"]
	if claudeConn.Status != "registered" || !claudeConn.Detected ||
		claudeConn.Profile != filepath.Join(home, ".claude") || claudeConn.Capture != nil {
		t.Fatalf("wire agent-claude connection mismatch: %+v", claudeConn)
	}
}

type wireHandoffTimeoutEngine struct {
	wireEngine
}

func (wireHandoffTimeoutEngine) ApplyModel(context.Context, engine.ApplyModelRequest) (engine.ApplyModelResult, error) {
	return engine.ApplyModelResult{}, &engine.EngineError{
		Code:    "engine_timeout",
		Message: "connection reset",
		Err:     errors.Join(engine.ErrUnavailable, context.DeadlineExceeded),
	}
}

func (wireHandoffTimeoutEngine) ModelStatus(context.Context) (engine.ModelStatusResult, error) {
	return engine.ModelStatusResult{}, &engine.EngineError{
		Code:    "unavailable",
		Message: "engine unreachable",
		Err:     engine.ErrUnavailable,
	}
}

func TestGatewayWireParityGenerationActiveHandoffAndStartupError(t *testing.T) {
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	dir := t.TempDir()
	store, err := domain.OpenStore(filepath.Join(dir, "memlane.sqlite3"))
	check(err)
	t.Cleanup(func() { check(store.Close()) })

	const token = "wire-parity-handoff-management-token"
	tokenFile := filepath.Join(dir, "management.token")
	check(os.WriteFile(tokenFile, []byte(token), 0o600))

	p1, err := store.PutGenerationProfile(ctx, domain.GenerationProfile{
		ProfileID: "agent-codex", Mode: "agent_bridge", BridgeKind: "codex", Model: "gpt-5.4",
	})
	check(err)
	p2, err := store.PutGenerationProfile(ctx, domain.GenerationProfile{
		ProfileID: "agent-traex", Mode: "agent_bridge", BridgeKind: "traex", Model: "gpt-6.2",
	})
	check(err)
	check(store.SetActiveGeneration(ctx, p1.ProfileID, p1.Revision))
	check(store.SetGenerationStartupError(ctx, "startup_model_apply_failed"))

	eng := wireHandoffTimeoutEngine{}
	server, err := gateway.NewServer(gateway.Config{
		Store: store, Engine: eng, Models: eng, ManagementToken: token,
	})
	check(err)

	const gatewayURL = "http://127.0.0.1:61260"
	httpClient := &http.Client{Transport: queueTestTransport(server.Handler().ServeHTTP)}
	control := settings.ProjectControlClient{
		Config: settings.ProjectControlConfig{URL: gatewayURL, ManagementTokenFile: tokenFile},
		HTTP:   httpClient,
	}
	apiClient, err := api.NewClient(api.Config{BaseURL: gatewayURL, ManagementToken: token, HTTPClient: httpClient})
	check(err)

	// Trigger real POST /api/generation/activate against transport-timeout engine -> error without mutating active profile.
	var activateResp map[string]any
	if err := control.RequestWithHeaders(ctx, http.MethodPost, "/api/generation/activate", nil, map[string]any{
		"profile":      map[string]any{"id": p2.ProfileID, "revision": p2.Revision},
		"operation_id": "wire-activate-timeout",
	}, &activateResp, 0); err == nil {
		t.Fatalf("expected POST /api/generation/activate timeout error, got %+v", activateResp)
	}

	// Verify real GET /api/generation -> app/api decoding parity (startup_error + unchanged active profile).
	typedGen, err := apiClient.GetGeneration(ctx)
	check(err)
	if typedGen.State.StartupError != "startup_model_apply_failed" || typedGen.State.ActiveProfileID != p1.ProfileID {
		t.Fatalf("api.GetGeneration state mismatch: %+v", typedGen.State)
	}

	// Verify real GET /api/generation -> app/settings GenerationDirectory decoding parity.
	var settingsGen settings.GenerationDirectory
	check(control.RequestWithHeaders(ctx, http.MethodGet, "/api/generation", nil, nil, &settingsGen, 0))
	if settingsGen.StartupError != "startup_model_apply_failed" || settingsGen.Active == nil || settingsGen.Active.ID != p1.ProfileID {
		t.Fatalf("settings.GenerationDirectory state mismatch: startup=%q active=%+v", settingsGen.StartupError, settingsGen.Active)
	}
}

func TestGatewayWireParityMissingSessionHistoryDegradation(t *testing.T) {
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	dir := t.TempDir()
	store, err := domain.OpenStore(filepath.Join(dir, "memlane.sqlite3"))
	check(err)
	t.Cleanup(func() { check(store.Close()) })

	const (
		token      = "wire-parity-missing-history-mgmt-token"
		projectID  = "memlane"
		datasetID  = "memlane-ds"
		missingSID = "codex_expired-session-20261101"
		prunedSID  = "antigravity-pruned-session-20261015"
		brokenSID  = "codex_broken-cache-session"
	)
	tokenFile := filepath.Join(dir, "management.token")
	check(os.WriteFile(tokenFile, []byte(token), 0o600))

	check(store.UpsertProject(ctx, domain.Project{
		ID: projectID, Name: "memlane", DatasetID: datasetID, DatasetName: "memlane",
		Aliases: []string{filepath.Join(dir, "memlane")}, Status: "verified", DesiredRevision: 1, AutoCapture: true,
	}))
	now := time.Now()
	check(store.UpsertCatalogDoc(ctx, domain.CatalogDoc{
		DatasetID: datasetID, DocID: "mem-1", Kind: "knowledge", DocName: "mem-1.md", DocLabel: "保留来源会话的记忆",
		IsKnowledge: true, EffectiveDate: now.Format(time.DateOnly),
		CreatedAtNS: domain.FormatUTCNS(now), CreatedAtRaw: domain.FormatUTCNS(now), ContentHash: "mem-1-hash",
	}))
	check(store.UpsertCatalogSession(ctx, domain.CatalogSession{
		DatasetID: datasetID, UserID: "owner-1", AgentID: "codex-agent", SessionID: missingSID,
		Status: "active", IsTopLevel: true, SortTSDescKey: -100,
	}))
	check(store.UpsertCatalogSession(ctx, domain.CatalogSession{
		DatasetID: datasetID, UserID: "owner-1", AgentID: "codex-agent", SessionID: brokenSID,
		Status: "active", IsTopLevel: true, SortTSDescKey: -90,
	}))
	_, err = store.EnqueueInboxItem(ctx, domain.CaptureInboxItem{
		ID: "pruned-source-task", ProjectID: projectID, DatasetID: datasetID, AgentID: "antigravity-agent",
		SessionID: prunedSID, MessageID: "m-pruned", Kind: "capture_qa", PayloadJSON: `{"content":"x"}`,
	})
	check(err)

	server, err := gateway.NewServer(gateway.Config{
		Store: store, Engine: wireEngine{}, ManagementToken: token,
	})
	check(err)

	const gatewayURL = "http://127.0.0.1:61261"
	httpClient := &http.Client{Transport: queueTestTransport(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/raw-records/session-history" && r.URL.Query().Get("session_id") == brokenSID {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"error":"engine_error","message":"sqlite read error"}`))
			return
		}
		server.Handler().ServeHTTP(w, r)
	})}
	apiClient, err := api.NewClient(api.Config{BaseURL: gatewayURL, ManagementToken: token, HTTPClient: httpClient})
	check(err)
	control := ProjectControlClient{
		Config: settings.ProjectControlConfig{URL: gatewayURL, ManagementTokenFile: tokenFile},
		HTTP:   httpClient,
	}

	// 1. Direct app/api client decodes history_available=false, history_missing_reason, session_id, agent_id.
	apiMissing, err := apiClient.RawSessionHistory(ctx, api.SessionHistoryOptions{
		DatasetID: datasetID, SessionID: missingSID, UserID: "owner-1", Limit: 20,
	})
	check(err)
	if apiMissing.HistoryAvailable == nil || *apiMissing.HistoryAvailable ||
		apiMissing.HistoryMissingReason != "expired_or_missing" ||
		apiMissing.ID != missingSID || apiMissing.Agent != "codex-agent" {
		t.Fatalf("api.RawSessionHistory missing session mismatch: %+v", apiMissing)
	}

	apiPruned, err := apiClient.RawSessionHistory(ctx, api.SessionHistoryOptions{
		DatasetID: datasetID, SessionID: prunedSID, Limit: 20,
	})
	check(err)
	if apiPruned.HistoryAvailable == nil || *apiPruned.HistoryAvailable ||
		apiPruned.HistoryMissingReason != "expired_or_missing" ||
		apiPruned.ID != prunedSID || apiPruned.Agent != "antigravity-agent" {
		t.Fatalf("api.RawSessionHistory pruned session mismatch: %+v", apiPruned)
	}

	// 2. Desktop UI: jumping from a memory to a missing/pruned source session shows degraded card + session_id + Agent + return button.
	a := New(Config{
		ServiceURL:     gatewayURL,
		ProjectControl: &ProjectControlConfig{URL: gatewayURL, ManagementTokenFile: tokenFile},
		Projects:       []Project{{ID: projectID, Name: "memlane", Path: filepath.Join(dir, "memlane"), Dataset: datasetID}},
	}, nil)
	a.Client.HTTP = httpClient
	a.syncSettingsTransport()
	a.access.Loaded = true
	a.access.Next = time.Now().Add(time.Hour)
	a.readingIdentity, _ = readingIdentity(a.Client)
	a.page, a.kind = "知识", "知识"
	updates := make(chan func(), 64)
	a.Update = func(fn func()) { updates <- fn }
	t.Cleanup(func() { a.cancelAndResetPanes() })

	s := a.state()
	mem := Item{
		ID: "mem-1", Dataset: datasetID, Kind: "知识", Title: "保留来源会话的记忆",
		Body: "记忆正文内容", BodyLoaded: true, Source: prunedSID,
	}
	s.Items = []Item{mem}
	s.Loaded = true
	s.Selected = &mem
	s.Knowledge.Detail = true

	a.source(s)
	drainReading(t, updates, func() bool { return !s.Reading })
	if s.Error != "" || s.Selected == nil || s.Selected.ID != prunedSID {
		t.Fatalf("opening pruned source session failed: err=%q selected=%+v", s.Error, s.Selected)
	}
	tt := ui.NewTester(a.View, 1200, 820)
	tt.Frame()

	for _, want := range []string{
		"未找到对应原始会话原文（可能已过期或未留存）",
		"历史会话 ID",
		prunedSID,
		"来源 Agent",
		"Gemini App",
		"返回来源记忆",
	} {
		if !tt.HasText(want) {
			t.Fatalf("missing degraded session text %q; texts=%v", want, tt.Texts())
		}
	}
	if tt.HasText("此会话尚无已保存的问答") || tt.HasText("问答 · 已加载 0 / 0") {
		t.Fatalf("degraded session must not pretend to be an empty 0-record session: %v", tt.Texts())
	}

	// Returning to memory works cleanly.
	clickProjectUI(t, tt, "返回来源记忆")
	drainReading(t, updates, func() bool { return !s.Reading })
	if s.Selected == nil || s.Selected.ID != "mem-1" || len(s.History) != 0 {
		t.Fatalf("returnFromSource failed: selected=%+v history=%d", s.Selected, len(s.History))
	}

	// 4. Real 502 read failure on source session shows explicit "原文暂时无法读取" and preserves memory + source.
	memBroken := mem
	memBroken.Source = brokenSID
	s.Selected = &memBroken
	a.source(s)
	drainReading(t, updates, func() bool { return !s.Reading })
	if !strings.Contains(s.Error, "原文暂时无法读取") || s.Selected == nil || s.Selected.ID != "mem-1" {
		t.Fatalf("expected explicit read failure keeping memory selected, got err=%q selected=%+v", s.Error, s.Selected)
	}
	_ = control
}

func TestGatewayWireParityRuntimeMonitorQueueWork(t *testing.T) {
	ctx := context.Background()
	store, err := domain.OpenStore(filepath.Join(t.TempDir(), "memlane.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.UpsertProject(ctx, domain.Project{ID: "p", Name: "Project", DatasetID: "ds"}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertProject(ctx, domain.Project{ID: "p2", Name: "Second Project", DatasetID: "ds2"}); err != nil {
		t.Fatal(err)
	}
	err = domain.SeedQueueWorkMatrixForTest(ctx, store)
	if err != nil {
		t.Fatal(err)
	}

	const token = "runtime-monitor-queue-work-token"
	server, err := gateway.NewServer(gateway.Config{Store: store, Engine: wireEngine{}, ManagementToken: token})
	if err != nil {
		t.Fatal(err)
	}
	httpClient := &http.Client{Transport: queueTestTransport(server.Handler().ServeHTTP)}
	client, err := api.NewClient(api.Config{
		BaseURL: "http://127.0.0.1:61262", ManagementToken: token, HTTPClient: httpClient,
	})
	if err != nil {
		t.Fatal(err)
	}
	monitor, err := client.RuntimeMonitor(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := api.InboxWorkCounts{
		CapturePending: 1, CaptureProcessing: 1, ExtractionPending: 2,
		ExtractionBatches: 3, ExtractionRecords: 466, ExtractionUnbatched: 1, ExtractionUnknown: 1,
	}
	if got := monitor.Inbox.Work; got == nil || *got != want {
		t.Fatalf("queue work = %+v, want %+v", got, want)
	}
	if monitor.Inbox.Pending != 3 || monitor.Inbox.Processing != 468 || monitor.Inbox.ExtractionUnconfirmed != 1 {
		t.Fatalf("legacy inbox totals = %+v", monitor.Inbox)
	}
}

func TestGatewayWireParityInboxProcessingAndProjectRemoval(t *testing.T) {
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	store, err := domain.OpenStore(filepath.Join(dir, "memlane.sqlite3"))
	check(err)
	t.Cleanup(func() { check(store.Close()) })

	const token = "wire-parity-wave3b-management-token"
	tokenFile := filepath.Join(dir, "management.token")
	check(os.WriteFile(tokenFile, []byte(token), 0o600))

	check(store.UpsertProject(ctx, domain.Project{ID: "p-live", Name: "Live", DatasetID: "ds-live"}))
	check(store.UpsertProject(ctx, domain.Project{ID: "ml-user-profiles", Name: "ml-user-profiles", DatasetID: "ds-prof", DatasetName: "ml-user-profiles"}))
	check(store.UpsertAgent(ctx, domain.Agent{ID: "agent", Kind: "codex", Name: "Codex"}))

	for _, id := range []string{"in-1", "in-2"} {
		_, err := store.ReserveAndEnqueueCapture(ctx, domain.EnqueueCaptureInput{
			Receipt: domain.CaptureReceipt{CaptureKey: "ck-" + id, UserID: "agent", DatasetID: "ds-live", SessionID: "s-" + id, MessageID: id, PayloadSHA256: "sha-" + id, EntryType: "capture_qa"},
			Inbox:   domain.CaptureInboxItem{ID: id, ProjectID: "p-live", DatasetID: "ds-live", AgentID: "agent", SessionID: "s-" + id, MessageID: id, CaptureKey: "ck-" + id, Kind: "capture_qa", PayloadJSON: `{}`},
		})
		check(err)
	}
	claimedInbox, err := store.ClaimNextInboxItem(ctx) // processing
	check(err)
	_, _, err = store.ReserveCaptureReceipt(ctx, domain.CaptureReceipt{CaptureKey: "ck-sf-1", UserID: "agent", DatasetID: "ds-live", SessionID: "sf-1", MessageID: "trace", PayloadSHA256: "sha-trace", EntryType: "capture_trace"})
	check(err)
	check(store.MarkCaptureReceiptSaved(ctx, "ck-sf-1", "saved-trace"))
	_, _, err = store.EnqueueSessionFlushJob(ctx, "p-live", "ds-live", "sf-1")
	check(err)
	_, err = store.ClaimNextSessionFlushInDatasets(ctx, []string{"ds-live"}) // processing
	check(err)

	server, err := gateway.NewServer(gateway.Config{Store: store, Engine: wireEngine{}, ManagementToken: token})
	check(err)
	const gatewayURL = "http://127.0.0.1:61262"
	httpClient := &http.Client{Transport: queueTestTransport(server.Handler().ServeHTTP)}
	apiClient, err := api.NewClient(api.Config{BaseURL: gatewayURL, ManagementToken: token, HTTPClient: httpClient})
	check(err)

	gotProj, err := apiClient.GetProject(ctx, "p-live")
	check(err)
	if gotProj.InboxPending != 1 || gotProj.InboxProcessing != 2 || gotProj.Inbox.Processing != 2 {
		t.Fatalf("GetProject inbox_processing parity mismatch: %+v", gotProj)
	}
	gotOverview, err := apiClient.OverviewBootstrap(ctx, api.OverviewOptions{})
	check(err)
	var liveSummary *api.ProjectSummary
	for i := range gotOverview.Projects {
		if gotOverview.Projects[i].ProjectID == "p-live" {
			liveSummary = &gotOverview.Projects[i]
			break
		}
	}
	if liveSummary == nil || liveSummary.InboxPending != 1 || liveSummary.InboxProcessing != 2 {
		t.Fatalf("OverviewBootstrap inbox_processing parity mismatch: %+v", gotOverview.Projects)
	}

	// Protected project deletion must be rejected with HTTP 403.
	err = apiClient.DeleteProject(ctx, "ml-user-profiles")
	var apiErr *api.APIError
	if !errors.As(err, &apiErr) || !apiErr.IsForbidden() || apiErr.Status != http.StatusForbidden {
		t.Fatalf("expected HTTP 403 deleting protected project ml-user-profiles, got %v", err)
	}

	// Normal project deletion succeeds (204), cancels pending inbox, keeps processing inbox intact.
	check(apiClient.DeleteProject(ctx, "p-live"))
	listAfter, err := apiClient.ListProjects(ctx)
	check(err)
	for _, p := range listAfter.Projects {
		if p.ID == "p-live" {
			t.Fatalf("p-live still present after DELETE: %+v", p)
		}
	}
	procItem, err := store.GetInboxItem(ctx, claimedInbox.ID)
	check(err)
	if procItem.Status != "processing" {
		t.Fatalf("in-flight processing inbox item changed status to %q", procItem.Status)
	}
	cancelledItems, err := store.ListInboxItems(ctx, "p-live", "cancelled_project_removed", 10)
	check(err)
	if len(cancelledItems) != 1 {
		t.Fatalf("expected 1 cancelled_project_removed inbox item, got %d", len(cancelledItems))
	}
}

type internalErrorEngine struct {
	wireEngine
}

func (internalErrorEngine) Ingest(_ context.Context, _ engine.IngestRequest) (engine.IngestResult, error) {
	return engine.IngestResult{OK: true, EntryID: "wire-500-entry"}, nil
}

func (internalErrorEngine) Extract(_ context.Context, _ engine.ExtractRequest) (engine.ExtractResult, error) {
	return engine.ExtractResult{}, &engine.EngineError{
		StatusCode: http.StatusInternalServerError,
		Code:       "engine_internal_error",
		Message:    "engine runner internal error (fd_limit_exceeded)",
		Err:        engine.ErrInternal,
	}
}

func TestGatewayWireParityInboxEngineInternalError(t *testing.T) {
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	dir := t.TempDir()
	store, err := domain.OpenStore(filepath.Join(dir, "memlane.sqlite3"))
	check(err)
	t.Cleanup(func() { check(store.Close()) })

	const (
		token     = "wire-parity-500-management-token"
		agentKey  = "wire-parity-500-agent-secret-key"
		projectID = "memlane"
	)
	check(store.UpsertProject(ctx, domain.Project{
		ID: projectID, Name: "memlane", DatasetID: "memlane-ds", DatasetName: "memlane",
		Aliases: []string{filepath.Join(dir, "memlane")}, Status: "verified", DesiredRevision: 1, AutoCapture: true,
	}))
	check(store.UpsertAgent(ctx, domain.Agent{
		ID: "antigravity-1", Kind: "antigravity", Name: "Antigravity", DefaultAccess: domain.AccessMaintain,
	}))
	activeGen, err := store.PutGenerationProfile(ctx, domain.GenerationProfile{
		ProfileID: "wire-500-bridge", Mode: "agent_bridge", BridgeKind: "codex", Model: "gpt-5.4",
	})
	check(err)
	check(store.SetActiveGeneration(ctx, activeGen.ProfileID, activeGen.Revision))

	server, err := gateway.NewServer(gateway.Config{
		Store:           store,
		Engine:          internalErrorEngine{},
		ManagementToken: token,
		AgentTokens:     map[string]string{"antigravity-1": agentKey},
	})
	check(err)

	const gatewayURL = "http://127.0.0.1:61263"
	httpClient := &http.Client{Transport: queueTestTransport(server.Handler().ServeHTTP)}
	apiClient, err := api.NewClient(api.Config{
		BaseURL: gatewayURL, ManagementToken: token, HTTPClient: httpClient,
	})
	check(err)

	ingestBody := `{"project_id":"memlane","session_id":"wire-500-sess","message_id":"msg-500","kind":"capture_qa","content":{"question":"触发引擎内部错误","answer":"应准确回报内部错误"}}`
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, gatewayURL+"/ingest", bytes.NewBufferString(ingestBody))
	check(err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Api-Key", agentKey)
	res, err := httpClient.Do(req)
	check(err)
	check(res.Body.Close())
	if res.StatusCode != http.StatusAccepted {
		t.Fatalf("POST /ingest status = %d, want 202", res.StatusCode)
	}

	worked, err := server.Inbox().ProcessOnce(ctx)
	check(err)
	if !worked {
		t.Fatal("expected HTTP 500 internal error to fail fast on attempt 1")
	}

	proj, err := apiClient.GetProject(ctx, projectID)
	check(err)
	if proj.Inbox.Failed != 1 || proj.Inbox.Pending != 0 || len(proj.Inbox.RecentFailures) != 1 {
		t.Fatalf("unexpected inbox state after HTTP 500: %+v", proj.Inbox)
	}
	failure := proj.Inbox.RecentFailures[0]
	if failure.ErrorCode != "engine_internal_error" || failure.Attempts != 1 {
		t.Fatalf("failure code/attempts = (%q, %d), want (engine_internal_error, 1)", failure.ErrorCode, failure.Attempts)
	}
	if !strings.Contains(failure.Summary, "记忆提炼内部出错") || !strings.Contains(failure.Summary, "文件句柄不足") ||
		strings.Contains(failure.Summary, "提炼服务暂时无法连接") {
		t.Fatalf("failure.Summary = %q, want internal FD error copy without unavailable wording", failure.Summary)
	}
	if exp := DescribeFailureClass(failure.ErrorCode); exp.Label != "记忆提炼内部出错" {
		t.Fatalf("overview.DescribeFailureClass(%q) = %+v, want 记忆提炼内部出错", failure.ErrorCode, exp)
	}
}

type wireSlowProbeEngine struct {
	wireEngine
	mode        atomic.Value // "slow" or "pass"
	started     chan struct{}
	probeExited atomic.Bool
}

func (e *wireSlowProbeEngine) ProbeModel(ctx context.Context, _ engine.ProbeRequest) (engine.ProbeResult, error) {
	if e.mode.Load().(string) == "pass" {
		return engine.ProbeResult{
			Status:         "passed",
			PlainPassed:    true,
			SchemaPassed:   true,
			QualityPassed:  true,
			StructuredMode: "json_schema",
		}, nil
	}
	e.probeExited.Store(false)
	select {
	case e.started <- struct{}{}:
	default:
	}
	<-ctx.Done()
	time.Sleep(40 * time.Millisecond)
	e.probeExited.Store(true)
	return engine.ProbeResult{}, ctx.Err()
}

func (*wireSlowProbeEngine) ApplyModel(_ context.Context, req engine.ApplyModelRequest) (engine.ApplyModelResult, error) {
	return engine.ApplyModelResult{OK: true, Applied: true, OperationID: req.OperationID}, nil
}

func TestGatewayWireParitySlowValidationSettingsAndOnboardingCancelAndRetry(t *testing.T) {
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	dir := t.TempDir()
	store, err := domain.OpenStore(filepath.Join(dir, "memlane.sqlite3"))
	check(err)
	t.Cleanup(func() { check(store.Close()) })

	const token = "wire-parity-slow-validation-mgmt-token"
	tokenFile := filepath.Join(dir, "management.token")
	check(os.WriteFile(tokenFile, []byte(token), 0o600))

	eng := &wireSlowProbeEngine{started: make(chan struct{}, 8)}
	eng.mode.Store("slow")

	server, err := gateway.NewServer(gateway.Config{
		Store:           store,
		Engine:          eng,
		Models:          eng,
		ManagementToken: token,
	})
	check(err)
	t.Cleanup(func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		check(server.Shutdown(shutCtx))
	})

	const gatewayURL = "http://127.0.0.1:61263"
	httpClient := &http.Client{Transport: queueTestTransport(server.Handler().ServeHTTP)}
	control := settings.ProjectControlClient{
		Config: settings.ProjectControlConfig{URL: gatewayURL, ManagementTokenFile: tokenFile},
		HTTP:   httpClient,
	}

	// Seed a provider profile via real PUT /api/generation/profiles/slow-prov.
	var saved struct {
		Result settings.GenerationRef `json:"result"`
	}
	check(control.RequestWithHeaders(ctx, http.MethodPut, "/api/generation/profiles/slow-prov", nil, map[string]any{
		"profile": settings.GenerationProfile{
			Mode:     "provider",
			Provider: "ollama",
			Model:    "qwen3-slow",
			Endpoint: "http://127.0.0.1:11434",
		},
		"expected_revision": 0,
		"operation_id":      "wire-save-slow-prov",
	}, &saved, 0))
	profile, err := store.GetGenerationProfile(ctx, saved.Result.ID, int(saved.Result.Revision))
	check(err)

	// 1. Settings UI against real Go gateway: async 202 unlocks "停止验证" while probe runs,
	//    clicking "停止验证" cancels slow probe via DELETE, clears .ui-operations, and unlocks "重新验证".
	a := New(Config{
		GenerationSetupOnly: true,
		GenerationFile:      filepath.Join(dir, "generation.json"),
		ServiceURL:          gatewayURL,
		ProjectControl:      &ProjectControlConfig{URL: gatewayURL, ManagementTokenFile: tokenFile},
	}, nil)
	a.Client.HTTP = httpClient
	a.syncSettingsTransport()
	updates := make(chan func(), 128)
	a.Update = func(fn func()) { updates <- fn }
	t.Cleanup(func() {
		if a.settingsController.IntegrationState().ValidationCancel != nil {
			a.settingsController.IntegrationState().ValidationCancel()
		}
		a.cancelAndResetPanes()
	})

	a.settingsController.RefreshIntegrations()
	s := a.settingsController.IntegrationState()
	drainReading(t, updates, func() bool { return s.GenerationLoaded && !s.Loading })

	tt := ui.NewTester(a.View, 1200, 820)
	tt.Frame()
	if !tt.HasText("验证（调用模型）") {
		t.Fatalf("settings setup view missing validate button: %v", tt.Texts())
	}

	// Start slow validation via real button click -> synchronous POST /api/generation/validate starts ProbeModel.
	clickProjectUI(t, tt, "验证（调用模型）")
	select {
	case <-eng.started:
	case <-time.After(3 * time.Second):
		t.Fatal("real gateway ProbeModel did not start")
	}
	tt.Frame()
	if !tt.HasText("停止验证") {
		t.Fatalf("settings view missing 停止验证 while validation running: %v", tt.Texts())
	}

	// Click "停止验证" -> client cancels HTTP request context -> real gateway ProbeModel observes ctx.Done() and exits.
	eng.probeExited.Store(false)
	clickProjectUI(t, tt, "停止验证")
	deadline := time.Now().Add(3 * time.Second)
	for !eng.probeExited.Load() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !eng.probeExited.Load() {
		t.Fatal("cancelling validation did not exit slow ProbeModel")
	}
	drainReading(t, updates, func() bool {
		return !s.Busy && !s.Loading && s.Validation.Status == "failed" && s.Validation.ErrorCode == "validation_interrupted"
	})
	tt.Frame()
	if !tt.HasText("验证已停止。") || !tt.HasText("重新验证") {
		t.Fatalf("cancelled settings UI missing interrupted copy or retry button: %v", tt.Texts())
	}

	// Switch probe to pass -> click "重新验证" -> synchronous POST /api/generation/validate passes!
	eng.mode.Store("pass")
	clickProjectUI(t, tt, "重新验证")
	drainReading(t, updates, func() bool {
		return !s.Busy && !s.Loading && s.Validation.Status == "passed"
	})
	valid, err := store.IsGenerationDigestValidated(ctx, profile.Digest)
	check(err)
	if !valid {
		t.Fatal("passed profile not marked validated in store")
	}

	// Re-validate the already-passed profile with slow probe, click "停止验证" -> must NOT revoke existing passed!
	eng.mode.Store("slow")
	eng.probeExited.Store(false)
	tt.Frame()
	clickProjectUI(t, tt, "验证（调用模型）")
	select {
	case <-eng.started:
	case <-time.After(3 * time.Second):
		t.Fatal("re-validation ProbeModel did not start")
	}
	tt.Frame()
	clickProjectUI(t, tt, "停止验证")
	deadline = time.Now().Add(3 * time.Second)
	for !eng.probeExited.Load() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	drainReading(t, updates, func() bool {
		return !s.Busy && !s.Loading && s.Validation.Status == "failed" && s.Validation.ErrorCode == "validation_interrupted"
	})
	validAfterCancel, err := store.IsGenerationDigestValidated(ctx, profile.Digest)
	check(err)
	if !validAfterCancel {
		t.Fatal("cancelling re-validation revoked existing passed state in store")
	}

	// 2. Onboarding request sequence parity against real Go gateway:
	//    PUT profile -> cancellable POST /api/generation/validate -> retry POST /api/generation/validate -> POST /api/generation/activate.
	var onboardSaved struct {
		Result settings.GenerationRef `json:"result"`
	}
	check(control.RequestWithHeaders(ctx, http.MethodPut, "/api/generation/profiles/onboard-prov", nil, map[string]any{
		"profile": settings.GenerationProfile{
			Mode: "provider", Provider: "ollama", Model: "qwen3-onboard", Endpoint: "http://127.0.0.1:11434",
		},
		"expected_revision": 0,
		"operation_id":      "wire-save-onboard-prov",
	}, &onboardSaved, 0))

	eng.probeExited.Store(false)
	cancelCtx, cancelReq := context.WithCancel(ctx)
	cancelDone := make(chan error, 1)
	go func() {
		var ignored settings.GenerationValidation
		cancelDone <- control.RequestWithHeaders(cancelCtx, http.MethodPost, "/api/generation/validate", nil, map[string]any{
			"profile": onboardSaved.Result, "expected_revision": 0, "operation_id": "wire-onboard-cancel",
		}, &ignored, 0)
	}()
	select {
	case <-eng.started:
	case <-time.After(3 * time.Second):
		t.Fatal("onboarding slow probe did not start")
	}
	cancelReq()
	<-cancelDone
	deadline = time.Now().Add(3 * time.Second)
	for !eng.probeExited.Load() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !eng.probeExited.Load() {
		t.Fatal("onboarding cancelled validation did not exit probe")
	}

	// Retry onboarding validation with passing probe -> POST /api/generation/activate succeeds.
	eng.mode.Store("pass")
	var passedVal settings.GenerationValidation
	check(control.RequestWithHeaders(ctx, http.MethodPost, "/api/generation/validate", nil, map[string]any{
		"profile": onboardSaved.Result, "expected_revision": 0, "operation_id": "wire-onboard-pass",
	}, &passedVal, 0))
	if passedVal.Status != "passed" || !passedVal.Plain || !passedVal.Schema || !passedVal.Quality {
		t.Fatalf("onboarding retry did not pass: %+v", passedVal)
	}
	var activateResp struct {
		ActiveCommitted bool   `json:"active_committed"`
		ProfileID       string `json:"profile_id"`
		Revision        int    `json:"revision"`
	}
	check(control.RequestWithHeaders(ctx, http.MethodPost, "/api/generation/activate", nil, map[string]any{
		"profile": onboardSaved.Result, "expected_revision": 0, "operation_id": "wire-onboard-activate",
	}, &activateResp, 0))
	if !activateResp.ActiveCommitted || activateResp.ProfileID != onboardSaved.Result.ID || activateResp.Revision != int(onboardSaved.Result.Revision) {
		t.Fatalf("onboarding POST /api/generation/activate failed: %+v", activateResp)
	}
}

func TestGatewayWireParityNeedsHookTrustCodexAndTraeX(t *testing.T) {
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	home := t.TempDir()
	binDir := filepath.Join(home, "bin")
	codexProfile := filepath.Join(home, ".codex")
	codexHooks := filepath.Join(codexProfile, "hooks.json")
	codexTOML := filepath.Join(codexProfile, "config.toml")
	traexProfile := filepath.Join(home, ".trae")
	traexHooks := filepath.Join(traexProfile, "cli", "hooks.json")
	check(os.MkdirAll(codexProfile, 0o700))
	check(os.MkdirAll(filepath.Dir(traexHooks), 0o700))

	check(os.WriteFile(codexTOML, []byte("model = \"gpt-5.4\"\n"), 0o600))

	type hookSpec struct {
		event, keyEvent, trust string
	}
	writeRPCResp := func(outPath string, items []map[string]any) {
		raw, err := json.Marshal(map[string]any{
			"id":     2,
			"result": map[string]any{"data": []any{map[string]any{"hooks": items}}},
		})
		check(err)
		check(os.WriteFile(outPath, raw, 0o600))
	}
	writeHookFixture := func(outPath, hooksPath, hostKind string, specs []hookSpec) []map[string]any {
		groups := make(map[string][]map[string]any, len(specs))
		items := make([]map[string]any, 0, len(specs))
		for _, sp := range specs {
			command := fmt.Sprintf("'/bin/memlane' hook %s %s --gateway-url 'http://127.0.0.1:61264' --key-file '/tmp/k'", hostKind, sp.event)
			groups[sp.event] = []map[string]any{{
				"_memlane_managed": "memlane-hook",
				"hooks": []map[string]any{{
					"type":             "command",
					"command":          command,
					"_memlane_managed": "memlane-hook",
				}},
			}}
			items = append(items, map[string]any{
				"key":         fmt.Sprintf("%s:%s:0:0", hooksPath, sp.keyEvent),
				"eventName":   sp.event,
				"command":     command,
				"sourcePath":  hooksPath,
				"enabled":     true,
				"trustStatus": sp.trust,
			})
		}
		hookJSON, err := json.Marshal(map[string]any{"hooks": groups})
		check(err)
		check(os.WriteFile(hooksPath, hookJSON, 0o600))
		writeRPCResp(outPath, items)
		return items
	}
	writeFakeCLI := func(binPath, respPath string) string {
		check(os.MkdirAll(filepath.Dir(binPath), 0o700))
		script := fmt.Sprintf(`#!/bin/sh
if [ "$1" != "app-server" ]; then exit 0; fi
while IFS= read -r line; do
  case "$line" in
    *'"method":"initialize"'*) printf '%%s\n' '{"id":1,"result":{}}' ;;
    *'"method":"hooks/list"'*) IFS= read -r resp < %q; printf '%%s\n' "$resp" ;;
  esac
done
`, respPath)
		check(os.WriteFile(binPath, []byte(script), 0o700))
		return binPath
	}

	codexRespPath := filepath.Join(home, "codex_rpc.json")
	codexRPCItems := writeHookFixture(codexRespPath, codexHooks, agents.HostCodex, []hookSpec{
		{"SessionStart", "session_start", "untrusted"},
		{"UserPromptSubmit", "user_prompt_submit", "untrusted"},
		{"PostToolUse", "post_tool_use", "untrusted"},
		{"PostToolUseFailure", "post_tool_use_failure", "modified"},
		{"Stop", "stop", "modified"},
		{"PreCompact", "pre_compact", "modified"},
	})
	codexBin := writeFakeCLI(filepath.Join(binDir, "codex"), codexRespPath)

	traexRespPath := filepath.Join(home, "traex_rpc.json")
	writeHookFixture(traexRespPath, traexHooks, agents.HostTraeX, []hookSpec{
		{"SessionStart", "session_start", "untrusted"},
		{"UserPromptSubmit", "user_prompt_submit", "untrusted"},
		{"PostToolUse", "post_tool_use", "untrusted"},
		{"PostToolUseFailure", "post_tool_use_failure", "untrusted"},
		{"Stop", "stop", "untrusted"},
		{"PreCompact", "pre_compact", "untrusted"},
		{"SessionEnd", "session_end", "untrusted"},
	})
	traexBin := writeFakeCLI(filepath.Join(binDir, "traecli"), traexRespPath)

	storeDir := t.TempDir()
	store, err := domain.OpenStore(filepath.Join(storeDir, "memlane.sqlite3"))
	check(err)
	t.Cleanup(func() { check(store.Close()) })

	const mgmtToken = "wire-parity-hook-trust-management-token"
	tokenFile := filepath.Join(storeDir, "management.token")
	check(os.WriteFile(tokenFile, []byte(mgmtToken), 0o600))

	check(store.UpsertAgent(ctx, domain.Agent{ID: "agent-codex", Kind: agents.HostCodex, Name: "Codex", PrincipalID: "u-codex", DefaultAccess: domain.AccessMaintain}))
	check(store.UpsertAgent(ctx, domain.Agent{ID: "agent-traex", Kind: agents.HostTraeX, Name: "TRAE CLI", PrincipalID: "u-traex", DefaultAccess: domain.AccessMaintain}))
	// Seed a historical receipt for codex so we verify needs_hook_trust strictly overrides historical healthy evidence.
	_, _, err = store.ReserveCaptureReceipt(ctx, domain.CaptureReceipt{
		CaptureKey: "wire-trust-codex", UserID: "u-codex", DatasetID: "ds-wire", SessionID: "sess-old",
		MessageID: "msg-old", PayloadSHA256: "sha-old", EntryType: "capture_qa",
	})
	check(err)
	check(store.MarkCaptureReceiptSaved(ctx, "wire-trust-codex", "entry-old"))

	server, err := gateway.NewServer(gateway.Config{
		Store:           store,
		Engine:          wireEngine{},
		ManagementToken: mgmtToken,
		DiscoveryOptions: agents.DiscoveryOptions{
			Home:  home,
			Kinds: []string{agents.HostCodex, agents.HostTraeX},
			LookPath: func(name string) (string, error) {
				candidate := filepath.Join(binDir, name)
				if _, err := os.Stat(candidate); err == nil {
					return candidate, nil
				}
				return "", errors.New("not found")
			},
			Environ: func(string) string { return "" },
			RuntimeOverrides: map[string]agents.HostOverride{
				agents.HostCodex: {Executable: codexBin, ProfileDir: codexProfile},
				agents.HostTraeX: {Executable: traexBin, ProfileDir: traexProfile},
			},
		},
	})
	check(err)

	const gatewayURL = "http://127.0.0.1:61264"
	httpClient := &http.Client{Transport: queueTestTransport(server.Handler().ServeHTTP)}
	control := settings.ProjectControlClient{
		Config: settings.ProjectControlConfig{URL: gatewayURL, ManagementTokenFile: tokenFile},
		HTTP:   httpClient,
	}

	// 1. Direct real gateway GET /api/connections -> settings.ConnectionsDirectory parity.
	var settingsConns settings.ConnectionsDirectory
	check(control.RequestWithHeaders(ctx, http.MethodGet, "/api/connections", nil, nil, &settingsConns, 0))
	byID := map[string]settings.AgentConnection{}
	for _, row := range settingsConns.Connections {
		byID[row.ID] = row
	}
	codexRow := byID["agent-codex"]
	if !codexRow.NeedsHookTrust || codexRow.UntrustedHookCount != 3 || codexRow.ModifiedHookCount != 3 ||
		codexRow.EnvironmentVerified || codexRow.Capture == nil || codexRow.Capture.State != "needs_hook_trust" {
		t.Fatalf("wire settings agent-codex needs_hook_trust mismatch: %+v", codexRow)
	}
	traexRow := byID["agent-traex"]
	if !traexRow.NeedsHookTrust || traexRow.UntrustedHookCount != 7 ||
		traexRow.EnvironmentVerified || traexRow.Capture == nil || traexRow.Capture.State != "needs_hook_trust" {
		t.Fatalf("wire settings agent-traex needs_hook_trust mismatch: %+v", traexRow)
	}

	// 2. Direct real gateway GET /api/connections -> api.ListConnectionsResponse decoding parity.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, gatewayURL+"/api/connections", nil)
	check(err)
	req.Header.Set("Authorization", "Bearer "+mgmtToken)
	res, err := httpClient.Do(req)
	check(err)
	rawBody, err := io.ReadAll(res.Body)
	check(err)
	check(res.Body.Close())
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/connections status = %d: %s", res.StatusCode, rawBody)
	}
	var apiConns api.ListConnectionsResponse
	check(json.Unmarshal(rawBody, &apiConns))
	apiByID := map[string]api.AgentConnection{}
	for _, row := range apiConns.Connections {
		apiByID[row.ID] = row
	}
	if !apiByID["agent-codex"].NeedsHookTrust || apiByID["agent-codex"].UntrustedHookCount != 3 || apiByID["agent-codex"].ModifiedHookCount != 3 ||
		apiByID["agent-codex"].Capture == nil || apiByID["agent-codex"].Capture.State != "needs_hook_trust" {
		t.Fatalf("wire api.ListConnectionsResponse agent-codex mismatch: %+v", apiByID["agent-codex"])
	}
	if !apiByID["agent-traex"].NeedsHookTrust || apiByID["agent-traex"].UntrustedHookCount != 7 ||
		apiByID["agent-traex"].Capture == nil || apiByID["agent-traex"].Capture.State != "needs_hook_trust" {
		t.Fatalf("wire api.ListConnectionsResponse agent-traex mismatch: %+v", apiByID["agent-traex"])
	}

	// 3. Render real MyGo desktop App settings -> Agent 连接 against live gateway and verify /hooks copy + force refresh recovery.
	a := New(Config{
		ServiceURL:     gatewayURL,
		ProjectControl: &ProjectControlConfig{URL: gatewayURL, ManagementTokenFile: tokenFile},
	}, nil)
	a.Client.HTTP = httpClient
	a.syncSettingsTransport()
	a.page = "设置"
	a.settingsController.SetSection("Agent 连接")
	a.access.Loaded = true
	a.access.Next = time.Now().Add(time.Hour)
	a.monitor.EngineStatus = "已连接"
	updates := make(chan func(), 64)
	a.Update = func(fn func()) { updates <- fn }
	t.Cleanup(func() { a.cancelAndResetPanes() })

	a.settingsController.RefreshConnections()
	s := a.settingsController.IntegrationState()
	drainReading(t, updates, func() bool { return s.ConnectionsLoaded && !s.Loading })

	tt := ui.NewTester(a.View, 1200, 1000)
	tt.Frame()
	for _, want := range []string{
		"待信任 Hooks",
		"Codex 中有 6 条 Memlane Hook 待信任（3 条新增、3 条已变更），当前不会触发采集",
		"TRAE CLI 中有 7 条 Memlane Hook 待信任（7 条新增），当前不会触发采集",
		"Hooks need review",
		"Trust all and continue",
		"复制 /hooks",
		"重新检测",
	} {
		if !tt.HasText(want) {
			t.Fatalf("desktop settings view missing %q; texts=%v", want, tt.Texts())
		}
	}
	if tt.HasText("连接正常") {
		t.Fatalf("desktop settings view must not show green 连接正常 while hooks untrusted: %v", tt.Texts())
	}
	clickProjectUI(t, tt, "复制 /hooks：Codex")
	if got := tt.Clipboard(); got != "/hooks" || !tt.HasText("已复制") {
		t.Fatalf("clicking 复制 /hooks failed: clip=%q texts=%v", got, tt.Texts())
	}

	// Simulate user trusting Codex hooks in CLI -> clicking 重新检测 calls real GET /api/connections?force=1 -> Codex becomes healthy.
	for _, item := range codexRPCItems {
		item["trustStatus"] = "trusted"
	}
	writeRPCResp(codexRespPath, codexRPCItems)
	clickProjectUI(t, tt, "重新检测自动采集：Codex")
	drainReading(t, updates, func() bool { return !s.Loading })
	tt.Frame()
	if !tt.HasText("连接正常") {
		t.Fatalf("expected Codex to flip to 连接正常 after trusting hooks and clicking 重新检测: %v", tt.Texts())
	}
}

func TestGatewayWireParityArchivedHistoryAndManagement(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	store, err := domain.OpenStore(filepath.Join(dir, "memlane.sqlite3"))
	check(err)
	t.Cleanup(func() { check(store.Close()) })
	check(store.UpsertRegistryDefaults(ctx, domain.RegistryDefaults{Access: domain.AccessMaintain, Capture: true}))
	check(store.UpsertProject(ctx, domain.Project{ID: "p", Name: "Project", DatasetID: "ds", AutoCapture: true}))
	check(store.ConnectAgent(ctx, domain.Agent{ID: "agent", Name: "Codex", Kind: "codex"}))
	maintain := domain.AccessMaintain
	check(store.SetACLOverride(ctx, domain.ACLOverride{TargetKind: "project", TargetID: "p", AgentID: "agent", Access: &maintain}))
	const management, agentToken = "wire-parity-archive-management-token", "wire-parity-archive-agent"
	tokenFile := filepath.Join(dir, "management.token")
	check(os.WriteFile(tokenFile, []byte(management), 0o600))
	server, err := gateway.NewServer(gateway.Config{
		Store: store, Engine: wireEngine{}, ManagementToken: management, AgentTokens: map[string]string{"agent": agentToken},
	})
	check(err)
	t.Cleanup(func() { check(server.Shutdown(context.Background())) })
	const base = "http://127.0.0.1:61261"
	httpClient := &http.Client{Transport: queueTestTransport(server.Handler().ServeHTTP)}
	apiClient, err := api.NewClient(api.Config{BaseURL: base, ManagementToken: management, HTTPClient: httpClient})
	check(err)
	control := ProjectControlClient{Config: ProjectControlConfig{URL: base, ManagementTokenFile: tokenFile}, HTTP: httpClient}
	capture := func(id, question, when string) string {
		t.Helper()
		body := fmt.Sprintf(`{"project_id":"p","session_id":"s","message_id":%q,"kind":"capture_qa",
			"content":{"question":%q,"answer":"A","time":%q}}`, id, question, when)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/ingest", strings.NewReader(body))
		check(err)
		req.Header.Set("X-Api-Key", agentToken)
		req.Header.Set("Content-Type", "application/json")
		resp, err := httpClient.Do(req)
		check(err)
		defer resp.Body.Close()
		var out struct {
			ArchiveID string `json:"archive_id"`
			Status    string `json:"status"`
		}
		check(json.NewDecoder(resp.Body).Decode(&out))
		if resp.StatusCode != http.StatusAccepted || out.Status != "archived_only" || out.ArchiveID == "" {
			t.Fatalf("capture status=%d receipt=%+v", resp.StatusCode, out)
		}
		return out.ArchiveID
	}
	onboarded := time.Now().UTC()
	firstID := capture("1", "first", "2026-11-29T01:00:00Z")
	secondID := capture("2", "second", "2026-11-29T02:00:00Z")
	items, err := control.rawPage(ctx, "p", "session", "")
	check(err)
	if len(items.Items) != 1 || items.Items[0].Kind != "session" || !items.Items[0].ArchiveBacked {
		t.Fatalf("Native raw page lost archive_backed: %+v", items.Items)
	}
	session := rawSessionFromAPI(items.Items[0]).Session
	progress, err := apiClient.FirstMemoryProgress(ctx, onboarded)
	check(err)
	if progress.State != "captured" || progress.SessionID != session.ID || progress.UserID != session.User ||
		progress.AgentID != session.Agent || progress.DatasetID != session.Dataset || progress.ProjectID != "p" || progress.DocID != "" {
		t.Fatalf("onboarding must resolve the exact readable archive identity: %+v", progress)
	}
	item := Item{ID: session.ID, Dataset: session.Dataset, Session: &session}
	first, err := control.rawSessionHistory(ctx, item, 0, 0)
	check(err)
	if !first.ArchiveBacked || first.HistoryCursor == "" || first.Count != 2 || first.QAs[0].ArchiveID != firstID {
		t.Fatalf("Native archive history lost identity or cursor: %+v", first)
	}
	capture("late", "arrived late", "2026-11-29T00:30:00Z")
	page, err := apiClient.RawSessionHistory(ctx, api.SessionHistoryOptions{
		DatasetID: "ds", SessionID: "s", UserID: session.User, AgentID: session.Agent,
		HistoryCursor: first.HistoryCursor, QAOffset: 1, Limit: 1,
	})
	check(err)
	if !page.ArchiveBacked || page.Count != 2 || len(page.QAs) != 1 || page.QAs[0].ArchiveID != secondID {
		t.Fatalf("client follow-up lost the original snapshot: %+v", page)
	}
	body, err := control.fullSessionMessage(ctx, item, secondID, "capture_qa")
	check(err)
	if !bytes.Contains(body, []byte("second")) {
		t.Fatalf("full message did not resolve the selected archive id: %s", body)
	}
	check(control.extractRawSessionQA(ctx, "p", item, secondID))
	queued, err := control.rawSessionHistory(ctx, item, 0, 0)
	check(err)
	if queued.QAs[1].ManualExtractState != "available" || queued.QAs[2].ManualExtractState != "queued" {
		t.Fatalf("manual extraction touched an unselected QA: %+v", queued.QAs)
	}
	if _, err := control.rawSessionCleanupStatus(ctx, "p", item); !settings.IsControlErrorCode(err, http.StatusNotFound, "not_found") {
		t.Fatalf("status before deletion = %v", err)
	}
	state, err := control.deleteRawSession(ctx, "p", item)
	check(err)
	if state != "complete" {
		t.Fatalf("local-only cleanup=%q", state)
	}
	state, err = control.rawSessionCleanupStatus(ctx, "p", item)
	check(err)
	if state != "complete" {
		t.Fatalf("local-only cleanup status=%q", state)
	}
	items, err = control.rawPage(ctx, "p", "session", "")
	check(err)
	if len(items.Items) != 0 {
		t.Fatalf("cleared archive remains discoverable: %+v", items.Items)
	}
	project, err := store.GetProject(ctx, "p")
	check(err)
	project.DatasetID = "new-dataset"
	check(store.UpsertProject(ctx, project))
	newID := capture("new-message", "keep the rebound project's record", "2026-11-29T03:00:00Z")
	if _, err := control.deleteRawSession(ctx, "p", item); !settings.IsControlErrorCode(err, http.StatusConflict, "conflict") {
		t.Fatalf("stale Native delete=%v", err)
	}
	if _, err := control.rawSessionCleanupStatus(ctx, "p", item); !settings.IsControlErrorCode(err, http.StatusConflict, "conflict") {
		t.Fatalf("stale Native status=%v", err)
	}
	currentItem := item
	currentItem.Dataset = project.DatasetID
	body, err = control.fullSessionMessage(ctx, currentItem, newID, "capture_qa")
	check(err)
	if !bytes.Contains(body, []byte("keep the rebound project's record")) {
		t.Fatalf("stale request changed current archive: %s", body)
	}
}

func TestGatewayWireParityRawRecordsShowsCodexTypeBeforeOpeningSession(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	store, err := domain.OpenStore(filepath.Join(dir, "memlane.sqlite3"))
	check(err)
	t.Cleanup(func() { check(store.Close()) })
	check(store.UpsertProject(ctx, domain.Project{ID: "project", Name: "Project", DatasetID: "dataset", Aliases: []string{dir}}))
	check(store.UpsertAgent(ctx, domain.Agent{ID: "agent", Name: "test Codex", Kind: "codex", HostProfile: dir}))
	names, err := sql.Open("sqlite", filepath.Join(dir, "state_5.sqlite"))
	check(err)
	_, err = names.Exec("CREATE TABLE threads(id TEXT PRIMARY KEY, name TEXT, cwd TEXT)")
	check(err)
	fullName := "问题？" + strings.Repeat("保留完整标题", 15)
	_, err = names.Exec("INSERT INTO threads VALUES ('ordinary',?,?)", fullName, dir)
	check(err)
	check(names.Close())
	wantLabel := map[string]string{"summary": "Codex 摘要", "ordinary": ""}
	kindBySession := map[string]string{"title": "codex_title", "summary": "codex_summary", "ordinary": ""}
	check(domain.SeedCodexAuxiliarySessionsForTest(ctx, store, kindBySession))
	const token = "wire-parity-auxiliary-management-token"
	tokenFile := filepath.Join(dir, "management.token")
	check(os.WriteFile(tokenFile, []byte(token), 0o600))
	server, err := gateway.NewServer(gateway.Config{Store: store, Engine: wireEngine{}, ManagementToken: token})
	check(err)
	control := ProjectControlClient{
		Config: settings.ProjectControlConfig{URL: "http://127.0.0.1:61256", ManagementTokenFile: tokenFile},
		HTTP:   &http.Client{Transport: queueTestTransport(server.Handler().ServeHTTP)},
	}
	for _, filter := range []struct{ desktop, wire string }{{"原始记录", "all"}, {"会话", "session"}} {
		t.Run(filter.wire, func(t *testing.T) {
			var wire struct {
				Items []struct {
					ID   string `json:"session_id"`
					Kind string `json:"auxiliary_kind"`
				} `json:"items"`
			}
			if err := control.request(ctx, "GET", "/api/raw-records?project_id=project&kind="+filter.wire, nil, &wire); err != nil {
				t.Fatal(err)
			}
			if len(wire.Items) != len(wantLabel) {
				t.Fatalf("normal list response: %+v", wire)
			}
			for _, row := range wire.Items {
				if kind, ok := kindBySession[row.ID]; !ok || kind != row.Kind {
					t.Fatalf("normal list response lost kind: %+v", row)
				}
			}
			page, err := control.rawPage(ctx, "project", filter.desktop, "")
			if err != nil {
				t.Fatal(err)
			}
			items, err := rawRecordsToItems("dataset", page)
			if err != nil {
				t.Fatal(err)
			}
			if len(items) != len(wantLabel) {
				t.Fatalf("desktop first page: %+v", items)
			}
			for _, entry := range page.Items {
				if entry.Kind == "session" && entry.SessionID == "ordinary" {
					legacyItem := rawSessionEntryToItem("dataset", rawSessionFromAPI(entry), false)
					if legacyItem.Title != fullName {
						t.Errorf("unavailable cache discarded native name: %q", legacyItem.Title)
					}
				}
			}
			for _, item := range items {
				if item.ID == "ordinary" && (item.Title != fullName || !item.Session.HostNamed) {
					t.Fatalf("desktop truncated native title: %q", item.Title)
				}
				if label, ok := wantLabel[item.ID]; !ok || item.Session == nil ||
					codexAuxiliaryLabel(item.Session.AuxiliaryKind) != label || item.Detail != nil {
					t.Errorf("first page item %q missing its initial label, session: %+v", item.ID, item.Session)
				}
			}
		})
	}
}

type wireNativeCapabilityEngine struct {
	wireEngine
}

func (wireNativeCapabilityEngine) Health(context.Context) (engine.HealthStatus, error) {
	return engine.HealthStatus{
		OK:         true,
		Engine:     "native",
		Mode:       "setup_ready",
		VectorMode: "fts_fallback",
		Capabilities: engine.Capabilities{
			LanguageEgress: false,
			ModelHandoff:   true,
			SessionContext: true,
			CodeSearch:     false,
			FileSync:       true,
			SearchModes:    []string{"chunks"},
		},
	}, nil
}

func TestGatewayWireParityNativeCapabilities(t *testing.T) {
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	store, err := domain.OpenStore(filepath.Join(dir, "memlane.sqlite3"))
	check(err)
	t.Cleanup(func() { check(store.Close()) })
	const token = "wire-parity-native-cap-token-private"
	tokenFile := filepath.Join(dir, "management.token")
	check(os.WriteFile(tokenFile, []byte(token), 0o600))
	check(store.UpsertProject(ctx, domain.Project{ID: "p-native", Name: "Native", DatasetID: "ds-native", Aliases: []string{dir}}))

	server, err := gateway.NewServer(gateway.Config{
		Store:           store,
		ManagementToken: token,
		Engine:          wireNativeCapabilityEngine{},
	})
	check(err)
	const gatewayURL = "http://127.0.0.1:61259"
	httpClient := &http.Client{Transport: queueTestTransport(server.Handler().ServeHTTP)}
	control := settings.ProjectControlClient{
		Config: settings.ProjectControlConfig{URL: gatewayURL, ManagementTokenFile: tokenFile},
		HTTP:   httpClient,
	}
	apiClient, err := api.NewClient(api.Config{BaseURL: gatewayURL, ManagementToken: token, HTTPClient: httpClient})
	check(err)

	// 1. /api/capabilities decoded by app/api and app/settings (no retired graph fields).
	apiCaps, err := apiClient.Capabilities(ctx)
	check(err)
	if apiCaps.Capabilities.CodeSearch || !apiCaps.Capabilities.FileSync ||
		!apiCaps.Capabilities.SessionContext || !slices.Equal(apiCaps.Capabilities.SearchModes, []string{"chunks"}) {
		t.Fatalf("api capabilities mismatch: %+v", apiCaps.Capabilities)
	}
	var rawCaps map[string]any
	check(control.RequestWithHeaders(ctx, "GET", "/api/capabilities", nil, nil, &rawCaps, 0))
	if capMap, ok := rawCaps["capabilities"].(map[string]any); !ok {
		t.Fatalf("raw capabilities payload missing capabilities object: %+v", rawCaps)
	} else {
		for _, retired := range []string{"tool_graph", "hybrid_recall"} {
			if _, exists := capMap[retired]; exists {
				t.Fatalf("capabilities must not expose retired field %q: %+v", retired, capMap)
			}
		}
	}
	var ctrlCaps settings.ControlCapabilities
	check(control.RequestWithHeaders(ctx, "GET", "/api/capabilities", nil, nil, &ctrlCaps, 0))
	if !ctrlCaps.EngineReady || ctrlCaps.CodeSearchSupported() {
		t.Fatalf("settings capabilities mismatch: ready=%v codeSearch=%v",
			ctrlCaps.EngineReady, ctrlCaps.CodeSearchSupported())
	}

	// 2. Tool evidence settings wire parity: GET /api/projects + PUT /api/tool-evidence/settings
	//    + PUT /api/projects/{id}/tool-evidence/settings via api.Client.ControlSetToolEvidenceSetting.
	var initialDir settings.AccessDirectory
	check(control.RequestWithHeaders(ctx, "GET", "/api/projects", nil, nil, &initialDir, 0))
	if !initialDir.ToolEvidence.GlobalEnabled || !initialDir.ToolEvidence.Effective || initialDir.ToolEvidence.Source != "global" ||
		len(initialDir.Projects) != 1 || !initialDir.Projects[0].ToolEvidence.Effective || initialDir.Projects[0].ToolEvidence.Override != nil {
		t.Fatalf("unexpected initial tool_evidence settings: %+v", initialDir)
	}
	enableTrue, enableFalse := true, false
	var globalOffDir settings.AccessDirectory
	check(apiClient.ControlSetToolEvidenceSetting(ctx, initialDir.Revision, "", &enableFalse, &globalOffDir))
	if globalOffDir.ToolEvidence.GlobalEnabled || globalOffDir.ToolEvidence.Effective || globalOffDir.ToolEvidence.ChangedAt == "" ||
		len(globalOffDir.Projects) != 1 || globalOffDir.Projects[0].ToolEvidence.Effective || globalOffDir.Projects[0].ToolEvidence.Source != "global" {
		t.Fatalf("unexpected global-disabled tool_evidence settings: %+v", globalOffDir)
	}
	var projOnDir settings.AccessDirectory
	check(apiClient.ControlSetToolEvidenceSetting(ctx, globalOffDir.Revision, "p-native", &enableTrue, &projOnDir))
	if len(projOnDir.Projects) != 1 || projOnDir.Projects[0].ToolEvidence.Override == nil ||
		!*projOnDir.Projects[0].ToolEvidence.Override || !projOnDir.Projects[0].ToolEvidence.Effective ||
		projOnDir.Projects[0].ToolEvidence.Source != "project" || projOnDir.Projects[0].ToolEvidence.ChangedAt == "" {
		t.Fatalf("unexpected project-override tool_evidence settings: %+v", projOnDir)
	}
	var projResetDir settings.AccessDirectory
	check(apiClient.ControlSetToolEvidenceSetting(ctx, projOnDir.Revision, "p-native", nil, &projResetDir))
	if len(projResetDir.Projects) != 1 || projResetDir.Projects[0].ToolEvidence.Override != nil ||
		projResetDir.Projects[0].ToolEvidence.Effective || projResetDir.Projects[0].ToolEvidence.Source != "global" {
		t.Fatalf("unexpected reset tool_evidence settings: %+v", projResetDir)
	}

	// 3. Retired graph and tool-graph endpoints return 404.
	var dummy map[string]any
	for _, tc := range []struct {
		method string
		path   string
		body   any
	}{
		{"GET", "/api/graph?project_id=p-native", nil},
		{"GET", "/api/projects/p-native/graph", nil},
		{"GET", "/api/projects/p-native/tool-graph/preview", nil},
		{"POST", "/api/projects/p-native/tool-graph", map[string]any{"operation_id": "op-1", "review_token": "tok"}},
		{"PUT", "/api/tool-graph/settings", map[string]any{"expected_revision": projResetDir.Revision, "enabled": true}},
	} {
		err = control.RequestWithHeaders(ctx, tc.method, tc.path, nil, tc.body, &dummy, 0)
		if status, ok := httpStatusCode(err); !ok || status != http.StatusNotFound {
			t.Fatalf("expected 404 on retired %s %s, got %v", tc.method, tc.path, err)
		}
	}

	// 4. /api/health (setup_required) & /api/runtime/monitor (vector_mode).
	health, err := apiClient.Health(ctx)
	check(err)
	if !health.EngineOK || !health.SetupRequired {
		t.Fatalf("expected engine_ok=true setup_required=true, got %+v", health)
	}
	monitor, err := apiClient.RuntimeMonitor(ctx)
	check(err)
	if monitor.Engine.VectorMode != "fts_fallback" || monitor.Engine.Mode != "setup_ready" {
		t.Fatalf("expected vector_mode=fts_fallback mode=setup_ready, got %+v", monitor.Engine)
	}
}

func TestGatewayWireParityAgentKindAndDiscoveredWorkspaces(t *testing.T) {
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	store, err := domain.OpenStore(filepath.Join(dir, "memlane.sqlite3"))
	check(err)
	t.Cleanup(func() { check(store.Close()) })

	const mgmtToken = "wire-parity-agent-kind-mgmt-token-123456"
	const agentToken = "wire-parity-agent-kind-agent-token-12345"
	tokenFile := filepath.Join(dir, "management.token")
	check(os.WriteFile(tokenFile, []byte(mgmtToken), 0o600))

	registeredWS := filepath.Join(dir, "registered-proj")
	check(os.MkdirAll(registeredWS, 0o755))
	unregisteredRepo := filepath.Join(dir, "fresh-repo")
	unregisteredSubdir := filepath.Join(unregisteredRepo, "pkg", "worker")
	check(os.MkdirAll(filepath.Join(unregisteredRepo, ".git"), 0o755))
	check(os.MkdirAll(unregisteredSubdir, 0o755))

	// Use an opaque non-prefix agent ID and session ID to verify icons & labels
	// flow from authoritative agents.kind rather than ID prefixes.
	const opaqueAgentID = "e2e-opaque-agent"
	const rootSessionID = "opaque-sess-root"
	const childSessionID = "opaque-sess-child"
	now := time.Now().UTC()
	day := now.Format(time.DateOnly)

	check(store.UpsertProject(ctx, domain.Project{ID: "proj-1", Name: "Registered", DatasetID: "proj-1-ds", Aliases: []string{registeredWS}}))
	check(store.UpsertAgent(ctx, domain.Agent{ID: opaqueAgentID, Kind: "codex", Name: "Custom Codex"}))
	check(store.UpsertCatalogDoc(ctx, domain.CatalogDoc{
		DatasetID: "proj-1-ds", DocID: "doc-opaque-1", Kind: "knowledge",
		DocName: "WAL checkpoint rule", DocLabel: "WAL checkpoint rule",
		IsKnowledge: true, EffectiveDate: day,
		SessionID:   rootSessionID,
		CreatedAtNS: domain.FormatUTCNS(now), CreatedAtRaw: domain.FormatUTCNS(now), ContentHash: "h-opaque",
	}))
	_, err = store.ReserveAndEnqueueCapture(ctx, domain.EnqueueCaptureInput{
		Receipt: domain.CaptureReceipt{
			CaptureKey: "opaque-root-qa", UserID: "user-1", DatasetID: "proj-1-ds", SessionID: rootSessionID,
			MessageID: "qa-1", PayloadSHA256: "opaque-root-qa", EntryType: "capture_qa", Status: "pending",
		},
		Inbox: domain.CaptureInboxItem{
			ID: "opaque-root-qa", ProjectID: "proj-1", DatasetID: "proj-1-ds", AgentID: opaqueAgentID,
			SessionID: rootSessionID, MessageID: "qa-1", CaptureKey: "opaque-root-qa",
			Kind: "capture_qa", PayloadJSON: `{"question":"WAL?","answer":"TRUNCATE"}`,
		},
		Archive: &domain.CaptureArchiveInput{EventAt: domain.FormatUTCNS(now), Title: "Opaque root session", DeliveryPurpose: "qa"},
	})
	check(err)
	_, err = store.ReserveAndEnqueueCapture(ctx, domain.EnqueueCaptureInput{
		Receipt: domain.CaptureReceipt{
			CaptureKey: "opaque-child-qa", UserID: "user-1", DatasetID: "proj-1-ds", SessionID: childSessionID,
			MessageID: "qa-c1", PayloadSHA256: "opaque-child-qa", EntryType: "capture_qa", Status: "pending",
		},
		Inbox: domain.CaptureInboxItem{
			ID: "opaque-child-qa", ProjectID: "proj-1", DatasetID: "proj-1-ds", AgentID: opaqueAgentID,
			SessionID: childSessionID, MessageID: "qa-c1", CaptureKey: "opaque-child-qa",
			Kind: "capture_qa", PayloadJSON: `{"question":"child","answer":"ok"}`,
		},
		Archive: &domain.CaptureArchiveInput{EventAt: domain.FormatUTCNS(now.Add(-time.Second)), Title: "Opaque child session", ParentSessionID: rootSessionID, DeliveryPurpose: "qa"},
	})
	check(err)

	server, err := gateway.NewServer(gateway.Config{
		Store:            store,
		ManagementToken:  mgmtToken,
		AgentTokens:      map[string]string{opaqueAgentID: agentToken},
		Engine:           wireEngine{},
		DiscoveryOptions: agents.DiscoveryOptions{Home: dir},
	})
	check(err)

	const gatewayURL = "http://127.0.0.1:61260"
	httpClient := &http.Client{Transport: queueTestTransport(server.Handler().ServeHTTP)}
	control := settings.ProjectControlClient{Config: settings.ProjectControlConfig{URL: gatewayURL, ManagementTokenFile: tokenFile}, HTTP: httpClient}
	desktop := ProjectControlClient(control)
	apiClient, err := api.NewClient(api.Config{BaseURL: gatewayURL, ManagementToken: mgmtToken, HTTPClient: httpClient})
	check(err)

	// 1. Overview bootstrap wire parity for agent_kind.
	ovDesktop, err := desktop.overviewBootstrap(ctx, 7, 10, 10, 10)
	check(err)
	if len(ovDesktop.RecentItems) != 1 || ovDesktop.RecentItems[0].AgentID != opaqueAgentID || ovDesktop.RecentItems[0].AgentKind != "codex" {
		t.Fatalf("desktop overviewBootstrap recent_items mismatch: %+v", ovDesktop.RecentItems)
	}
	ovAPI, err := apiClient.OverviewBootstrap(ctx, api.OverviewOptions{})
	check(err)
	if len(ovAPI.RecentItems) != 1 || ovAPI.RecentItems[0].AgentID != opaqueAgentID || ovAPI.RecentItems[0].AgentKind != "codex" {
		t.Fatalf("api OverviewBootstrap recent_items mismatch: %+v", ovAPI.RecentItems)
	}

	// 2. Project knowledge list & document lookup wire parity for agent_kind.
	kpDesktop, err := desktop.listKnowledgePage(ctx, "proj-1", "date", "", "", "", 10, api.KnowledgePageOptions{})
	check(err)
	if len(kpDesktop.Items) != 1 || kpDesktop.Items[0].AgentKind != "codex" {
		t.Fatalf("desktop listKnowledgePage mismatch: %+v", kpDesktop.Items)
	}
	codexIcon := agentBrandIcon("codex")
	kItem := catalogItemToItem(kpDesktop.Items[0], "")
	if recentAgentIcon(kItem) != codexIcon || sourceAgentName(kItem) != "Codex" {
		t.Fatalf("desktop presentation from knowledge item: iconMatch=%v name=%q", recentAgentIcon(kItem) == codexIcon, sourceAgentName(kItem))
	}
	kpAPI, err := apiClient.ListKnowledge(ctx, api.KnowledgePageOptions{ProjectID: "proj-1"})
	check(err)
	if len(kpAPI.Items) != 1 || kpAPI.Items[0].AgentKind != "codex" {
		t.Fatalf("api ListKnowledge mismatch: %+v", kpAPI.Items)
	}
	docAPI, err := apiClient.GetKnowledgeDocument(ctx, "proj-1-ds", "doc-opaque-1")
	check(err)
	if docAPI.AgentID != opaqueAgentID || docAPI.AgentKind != "codex" {
		t.Fatalf("api GetKnowledgeDocument mismatch: %+v", docAPI)
	}

	// 3. Raw records, children, and session history wire parity for agent_kind.
	rawDesktop, err := desktop.rawPage(ctx, "proj-1", "", "")
	check(err)
	rawItems, err := rawRecordsToItems("proj-1-ds", rawDesktop)
	check(err)
	if len(rawItems) != 1 || rawItems[0].Session == nil || rawItems[0].Session.AgentKind != "codex" ||
		itemSourceAgentKind(rawItems[0]) != "codex" || recentAgentIcon(rawItems[0]) != codexIcon ||
		len(rawItems[0].Subagents) != 1 || rawItems[0].Subagents[0].Session == nil || rawItems[0].Subagents[0].Session.AgentKind != "codex" {
		t.Fatalf("desktop rawPage mismatch: %+v", rawItems)
	}
	rawAPI, err := apiClient.ListRawRecords(ctx, api.RawRecordsOptions{ProjectID: "proj-1"})
	check(err)
	if len(rawAPI.Items) != 1 || rawAPI.Items[0].AgentKind != "codex" {
		t.Fatalf("api ListRawRecords mismatch: %+v", rawAPI.Items)
	}
	childrenDesktop, err := desktop.rawChildren(ctx, "proj-1", "proj-1-ds", rootSessionID, "user-1", "", "")
	check(err)
	if len(childrenDesktop.Items) != 1 || childrenDesktop.Items[0].AgentKind != "codex" {
		t.Fatalf("desktop rawChildren mismatch: %+v", childrenDesktop.Items)
	}
	histAPI, err := apiClient.RawSessionHistory(ctx, api.SessionHistoryOptions{
		DatasetID: "proj-1-ds", SessionID: rootSessionID, UserID: "user-1", AgentID: opaqueAgentID,
	})
	check(err)
	if histAPI.AgentKind != "codex" || len(histAPI.Subagents) != 1 || histAPI.Subagents[0].AgentKind != "codex" {
		t.Fatalf("api RawSessionHistory mismatch: agent_kind=%q subagents=%+v", histAPI.AgentKind, histAPI.Subagents)
	}

	// 4. Search recent & search query wire parity for agent_kind.
	recentAPI, err := apiClient.RecentSearch(ctx, 10)
	check(err)
	if len(recentAPI.RecentItems) == 0 || recentAPI.RecentItems[0].AgentKind != "codex" {
		t.Fatalf("api RecentSearch mismatch: %+v", recentAPI.RecentItems)
	}
	var metaDesktop api.SearchResponse
	check(desktop.request(ctx, "GET", queryPath("/api/search", "q", "checkpoint", "filter", "knowledge", "limit", "10", "project_id", "proj-1"), nil, &metaDesktop))
	if len(metaDesktop.Items) != 1 || metaDesktop.Items[0].AgentKind != "codex" {
		t.Fatalf("desktop GET /api/search mismatch: %+v", metaDesktop.Items)
	}
	searchAPI, err := apiClient.Search(ctx, api.SearchRequest{Query: "checkpoint", Filter: "knowledge"})
	check(err)
	mappedHits := MapSearchResponse(searchAPI, "checkpoint", map[string]bool{"proj-1-ds": true})
	if len(mappedHits) != 1 || mappedHits[0].SourceAgentKind != "codex" {
		t.Fatalf("api Search mapped hit mismatch: %+v", mappedHits)
	}

	// 5. Real hook 403 -> /api/discovered-workspaces & /api/discovered-workspaces -> create project clears pending.
	recallBody := bytes.NewBufferString(fmt.Sprintf(`{"workspace":%q,"query":"hello","top_k":3}`, unregisteredSubdir))
	recallReq, err := http.NewRequestWithContext(ctx, http.MethodPost, gatewayURL+"/recall", recallBody)
	check(err)
	recallReq.Header.Set("Authorization", "Bearer "+agentToken)
	recallReq.Header.Set("Content-Type", "application/json")
	recallRes, err := httpClient.Do(recallReq)
	check(err)
	recallRaw, err := io.ReadAll(recallRes.Body)
	check(err)
	check(recallRes.Body.Close())
	if recallRes.StatusCode != http.StatusForbidden || !strings.Contains(string(recallRaw), `"dataset_read_denied"`) {
		t.Fatalf("expected 403 dataset_read_denied on unregistered workspace recall, got %d: %s", recallRes.StatusCode, string(recallRaw))
	}

	discovered, err := desktop.discoveredWorkspaces(ctx)
	check(err)
	if len(discovered) != 1 || discovered[0].Path != unregisteredRepo || discovered[0].Name != "fresh-repo" ||
		discovered[0].AgentID != opaqueAgentID || discovered[0].AgentKind != "codex" ||
		discovered[0].LastSource != "hook_recall" || discovered[0].SeenCount != 1 {
		t.Fatalf("desktop discoveredWorkspaces mismatch: %+v", discovered)
	}
	var apiDiscovered []DiscoveredWorkspace
	check(control.RequestWithHeaders(ctx, http.MethodGet, "/api/discovered-workspaces", nil, nil, &apiDiscovered, 0))
	if len(apiDiscovered) != 1 || apiDiscovered[0] != discovered[0] {
		t.Fatalf("/api/discovered-workspaces mismatch: api=%+v v1=%+v", apiDiscovered, discovered)
	}

	directory, err := desktop.directory(ctx)
	check(err)
	_, err = desktop.create(ctx, directory.Revision, discovered[0].Name, discovered[0].Path, "", nil)
	check(err)
	remaining, err := desktop.discoveredWorkspaces(ctx)
	check(err)
	if len(remaining) != 0 {
		t.Fatalf("expected discovered workspaces cleared after project creation, got %+v", remaining)
	}
}

func TestGatewayWireParityProjectCreationACLAndHookDenial(t *testing.T) {
	ctx := t.Context()
	check := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const (
		gatewayURL = "http://127.0.0.1:61266"
		mgmtToken  = "wire-project-acl-management-token"
		piToken    = "wire-project-acl-pi-token"
		piID       = "wire-pi"
		codexID    = "wire-codex"
	)
	home := t.TempDir()
	profile := filepath.Join(home, "pi-profile")
	piBin := filepath.Join(home, "pi")
	keyFile := filepath.Join(home, "agent.key")
	tokenFile := filepath.Join(home, "management.token")
	check(t, os.WriteFile(piBin, []byte("#!/bin/sh\nexit 0\n"), 0o700))
	check(t, os.WriteFile(keyFile, []byte(piToken), 0o600))
	check(t, os.WriteFile(tokenFile, []byte(mgmtToken), 0o600))
	_, err := hooks.InstallHostConfig(hooks.InstallOptions{
		Host: agents.HostPi, ProfileDir: profile, GatewayURL: gatewayURL, KeyFile: keyFile, Apply: true,
	})
	check(t, err)

	store, err := domain.OpenStore(filepath.Join(home, "memlane.sqlite3"))
	check(t, err)
	t.Cleanup(func() { check(t, store.Close()) })
	check(t, store.ConnectAgent(ctx, domain.Agent{
		ID: piID, Name: "Pi", Kind: agents.HostPi, HostProfile: profile, KeyFile: keyFile,
	}))
	check(t, store.ConnectAgent(ctx, domain.Agent{ID: codexID, Name: "Codex", Kind: agents.HostCodex}))
	server, err := gateway.NewServer(gateway.Config{
		Store: store, Engine: wireEngine{}, ManagementToken: mgmtToken, GatewayURL: gatewayURL,
		DiscoveryOptions: agents.DiscoveryOptions{
			Home: home, Kinds: []string{agents.HostPi}, AppDirs: []string{home},
			LookPath: func(string) (string, error) { return "", os.ErrNotExist },
			Environ:  func(string) string { return "" },
			RuntimeOverrides: map[string]agents.HostOverride{
				agents.HostPi: {Executable: piBin, ProfileDir: profile},
			},
		},
	})
	check(t, err)
	t.Cleanup(func() { check(t, server.Shutdown(context.Background())) })
	httpClient := &http.Client{Transport: queueTestTransport(server.Handler().ServeHTTP)}
	desktop := ProjectControlClient{
		Config: ProjectControlConfig{URL: gatewayURL, ManagementTokenFile: tokenFile},
		HTTP:   httpClient,
	}
	apiClient, err := api.NewClient(api.Config{BaseURL: gatewayURL, ManagementToken: mgmtToken, HTTPClient: httpClient})
	check(t, err)
	directory, err := desktop.directory(ctx)
	check(t, err)

	assertACL := func(t *testing.T, project AccessProject, typed api.ProjectView, want map[string]string) {
		t.Helper()
		if project.ID == "" || typed.ID != project.ID {
			t.Fatalf("project IDs differ: desktop=%q API=%q", project.ID, typed.ID)
		}
		for agentID, access := range want {
			desktopAccess := project.Overrides[agentID].Access
			apiAccess := typed.Overrides[agentID].Access
			if desktopAccess == nil || *desktopAccess != access || apiAccess == nil || string(*apiAccess) != access {
				t.Fatalf("initial access for agent %s in project %s: desktop=%+v API=%+v, want %s",
					agentID, project.Name, project.Overrides[agentID], typed.Overrides[agentID], access)
			}
		}
	}
	var deniedProjectID, deniedWorkspace string
	for _, tc := range []struct {
		name   string
		grants map[string]string
		want   map[string]string
	}{
		{"default", nil, map[string]string{piID: "maintain", codexID: "maintain"}},
		{"subset", map[string]string{codexID: "read"}, map[string]string{piID: "none", codexID: "read"}},
		{"empty", map[string]string{}, map[string]string{piID: "none", codexID: "none"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project, err := desktop.create(ctx, directory.Revision, "desktop-"+tc.name, "", "", tc.grants)
			check(t, err)
			typed, err := apiClient.GetProject(ctx, project.ID)
			check(t, err)
			assertACL(t, project, typed, tc.want)
			var apiGrants map[string]api.AccessLevel
			if tc.grants != nil {
				apiGrants = make(map[string]api.AccessLevel, len(tc.grants))
				for id, access := range tc.grants {
					apiGrants[id] = api.AccessLevel(access)
				}
			}
			workspace, err := filepath.EvalSymlinks(t.TempDir())
			check(t, err)
			created, err := apiClient.CreateProject(ctx, api.CreateProjectRequest{
				Name: "api-" + tc.name, Workspace: workspace, AgentAccess: apiGrants,
			})
			check(t, err)
			var view AccessProject
			check(t, desktop.request(ctx, http.MethodGet, "/api/projects/"+created.ID, nil, &view))
			assertACL(t, view, created, tc.want)
			if !slices.Equal(created.Aliases, []string{workspace}) || !slices.Equal(view.Aliases, []string{workspace}) {
				t.Fatal("created workspace alias is missing from the typed client or desktop project view")
			}
			if tc.name == "subset" {
				deniedProjectID, deniedWorkspace = created.ID, workspace
			}
		})
	}
	if deniedProjectID == "" {
		t.Fatal("missing project with explicit Pi denial")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, gatewayURL+"/ingest",
		strings.NewReader(fmt.Sprintf(`{"workspace":%q,"content":{"question":"Synthetic question","answer":"Synthetic answer"}}`, deniedWorkspace)))
	check(t, err)
	request.Header.Set("Authorization", "Bearer "+piToken)
	request.Header.Set("Content-Type", "application/json")
	response, err := httpClient.Do(request)
	check(t, err)
	check(t, response.Body.Close())
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("opted-out Pi ingest status = %d, want 403", response.StatusCode)
	}

	var desktopRows settings.ConnectionsDirectory
	for _, path := range []string{"/api/connections"} {
		check(t, desktop.request(ctx, http.MethodGet, path, nil, &desktopRows))
		var apiRows api.ListConnectionsResponse
		check(t, desktop.request(ctx, http.MethodGet, path, nil, &apiRows))
		desktopIndex := slices.IndexFunc(desktopRows.Connections, func(row settings.AgentConnection) bool { return row.ID == piID })
		apiIndex := slices.IndexFunc(apiRows.Connections, func(row api.AgentConnection) bool { return row.ID == piID })
		if desktopIndex < 0 || apiIndex < 0 {
			t.Fatalf("%s missing Pi connection", path)
		}
		desktopPi, apiPi := desktopRows.Connections[desktopIndex], apiRows.Connections[apiIndex]
		if desktopPi.Capture == nil || desktopPi.Capture.State != "project_write_denied" || desktopPi.Capture.ProjectID != deniedProjectID ||
			apiPi.Capture == nil || apiPi.Capture.State != desktopPi.Capture.State || apiPi.Capture.ProjectID != deniedProjectID {
			t.Fatalf("%s capture parity: desktop=%+v API=%+v", path, desktopPi.Capture, apiPi.Capture)
		}
		desktopError, apiError := desktopPi.LastHookError, apiPi.LastHookError
		if desktopError == nil || desktopError.At <= 0 || desktopError.Script != "ingest" ||
			desktopError.ErrorType != "project_write_denied" || desktopError.Reason != "dataset_write_denied" ||
			apiError == nil || apiError.At != desktopError.At || apiError.Script != desktopError.Script ||
			apiError.ErrorType != desktopError.ErrorType || apiError.Reason != desktopError.Reason {
			t.Fatalf("%s Hook error parity: desktop=%+v API=%+v", path, desktopError, apiError)
		}
	}
	a := settingsFixture()
	currentDirectory, err := desktop.directory(ctx)
	check(t, err)
	a.applyAccessDirectory(currentDirectory)
	a.page = "设置"
	a.settingsController.SetSection("Agent 连接")
	integrations := a.settingsController.IntegrationState()
	integrations.Loaded, integrations.ConnectionsLoaded = true, true
	integrations.Connections = desktopRows
	tt := ui.NewTester(a.View, 1200, 820)
	tt.Frame()
	if !tt.HasText("当前 Agent 没有该项目的读写权限") || !tt.HasText("项目设置") {
		t.Fatalf("settings did not explain the Hook denial: %v", tt.Texts())
	}
	captureProjectAuthorizationView(t, "connection-hook-write-denied", a.View)
}

func TestGatewayWireParityHookBindingMismatchWithHistory(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const (
		gatewayURL = "http://127.0.0.1:61266"
		oldURL     = "http://127.0.0.1:61267"
		mgmtToken  = "wire-parity-hook-binding-management-token"
		agentID    = "agent-codex"
		principal  = "u-wire-binding"
		captureKey = "previous-binding-capture"
	)
	home := t.TempDir()
	profile := filepath.Join(home, ".codex")
	codexBin := filepath.Join(home, "codex")
	keyFile := filepath.Join(home, "agent.key")
	tokenFile := filepath.Join(home, "management.token")
	check(os.MkdirAll(profile, 0o700))
	check(os.WriteFile(codexBin, []byte("#!/bin/sh\nexit 0\n"), 0o700))
	check(os.WriteFile(keyFile, []byte("wire-parity-codex-agent-key"), 0o600))
	check(os.WriteFile(tokenFile, []byte(mgmtToken), 0o600))
	command := fmt.Sprintf("/bin/memlane hook codex Stop --gateway-url '%s' --key-file '%s'", oldURL, keyFile)
	hookConfig := fmt.Sprintf(`{"hooks":{"Stop":[{"hooks":[{"type":"command","command":%q}]}]}}`, command)
	check(os.WriteFile(filepath.Join(profile, "hooks.json"), []byte(hookConfig), 0o600))

	store, err := domain.OpenStore(filepath.Join(home, "memlane.sqlite3"))
	check(err)
	t.Cleanup(func() { check(store.Close()) })
	check(store.UpsertAgent(ctx, domain.Agent{
		ID: agentID, Name: "Codex", Kind: agents.HostCodex, PrincipalID: principal,
		HostProfile: profile, KeyFile: keyFile, DefaultAccess: domain.AccessMaintain,
	}))
	_, _, err = store.ReserveCaptureReceipt(ctx, domain.CaptureReceipt{
		CaptureKey: captureKey, UserID: principal, DatasetID: "ds-wire", SessionID: "previous-session",
		MessageID: "previous-message", PayloadSHA256: "previous-sha", EntryType: "capture_qa",
	})
	check(err)
	check(store.MarkCaptureReceiptSaved(ctx, captureKey, "previous-entry"))

	server, err := gateway.NewServer(gateway.Config{
		Store: store, Engine: wireEngine{}, ManagementToken: mgmtToken, GatewayURL: gatewayURL,
		DiscoveryOptions: agents.DiscoveryOptions{
			Home: home, Kinds: []string{agents.HostCodex}, AppDirs: []string{home},
			LookPath: func(string) (string, error) { return "", os.ErrNotExist },
			Environ:  func(string) string { return "" },
			RuntimeOverrides: map[string]agents.HostOverride{
				agents.HostCodex: {Executable: codexBin, ProfileDir: profile},
			},
		},
	})
	check(err)
	control := settings.ProjectControlClient{
		Config: settings.ProjectControlConfig{URL: gatewayURL, ManagementTokenFile: tokenFile},
		HTTP:   &http.Client{Transport: queueTestTransport(server.Handler().ServeHTTP)},
	}
	var desktopRows settings.ConnectionsDirectory
	check(control.RequestWithHeaders(ctx, http.MethodGet, "/api/connections", nil, nil, &desktopRows, 0))
	if len(desktopRows.Connections) != 1 {
		t.Fatalf("expected one desktop connection, got %+v", desktopRows.Connections)
	}
	desktop := desktopRows.Connections[0]
	if desktop.ID != agentID || !desktop.NeedsHookRepair || desktop.EnvironmentVerified || desktop.NewSessions != 1 || desktop.LastReceiptAt <= 0 ||
		desktop.Status != "configured_pending_new_session" || desktop.PluginVersion != "memlane-hook" ||
		desktop.Capture == nil || desktop.Capture.State != "needs_hook_repair" || desktop.Capture.Reason != "hook_binding_mismatch" ||
		desktop.Capture.Permission != "observed" || desktop.Capture.CheckedAt <= 0 ||
		desktop.Capture.LastSavedAt != desktop.LastReceiptAt {
		t.Fatalf("desktop connection should require hook repair with capture history: %+v, capture=%+v", desktop, desktop.Capture)
	}

	var apiRows api.ListConnectionsResponse
	check(control.RequestWithHeaders(ctx, http.MethodGet, "/api/connections", nil, nil, &apiRows, 0))
	if len(apiRows.Connections) != 1 {
		t.Fatalf("expected one API connection, got %+v", apiRows.Connections)
	}
	row := apiRows.Connections[0]
	if row.ID != agentID || !row.NeedsHookRepair || row.EnvironmentVerified || row.NewSessions != 1 || row.LastReceiptAt <= 0 ||
		row.Status != "configured_pending_new_session" || row.PluginVersion != "memlane-hook" ||
		row.Capture == nil || row.Capture.State != "needs_hook_repair" || row.Capture.Reason != "hook_binding_mismatch" ||
		row.Capture.Permission != "observed" || row.Capture.CheckedAt <= 0 ||
		row.Capture.SavedCount != 1 || row.Capture.LastSavedAt != row.LastReceiptAt {
		t.Fatalf("API connection should require hook repair with capture history: %+v, capture=%+v", row, row.Capture)
	}
}

func TestGatewayWireParityMCPAndHostHistoryDiscoveredWorkspaces(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const (
		gatewayURL = "http://127.0.0.1:61268"
		mgmtToken  = "wire-parity-mcp-discovery-management-token"
		agentToken = "wire-parity-mcp-discovery-agent-token"
		agentID    = "wire-mcp-workspace-agent"
		hostSeenAt = "2025-12-03T02:00:00Z"
	)
	home, err := filepath.EvalSymlinks(t.TempDir())
	check(err)
	mcpWorkspace := filepath.Join(home, "mcp-workspace")
	hostWorkspace := filepath.Join(home, "host-workspace")
	check(os.Mkdir(mcpWorkspace, 0o700))
	check(os.Mkdir(hostWorkspace, 0o700))
	dayDir := filepath.Join(home, ".codex", "sessions", "2025", "12", "03")
	check(os.MkdirAll(dayDir, 0o700))
	hostRecord := fmt.Sprintf(`{"type":"session_meta","timestamp":%q,"payload":{"cwd":%q}}`, hostSeenAt, hostWorkspace)
	check(os.WriteFile(filepath.Join(dayDir, "session.jsonl"), []byte(hostRecord+"\n"), 0o600))
	tokenFile := filepath.Join(home, "management.token")
	check(os.WriteFile(tokenFile, []byte(mgmtToken), 0o600))

	store, err := domain.OpenStore(filepath.Join(home, "memlane.sqlite3"))
	check(err)
	t.Cleanup(func() { check(store.Close()) })
	check(store.UpsertAgent(ctx, domain.Agent{ID: agentID, Name: "Workspace Codex", Kind: agents.HostCodex}))
	eng := wireEngine{}
	mcpServer, err := mcp.NewServer(mcp.Config{Store: store, Engine: eng})
	check(err)
	server, err := gateway.NewServer(gateway.Config{
		Store: store, Engine: eng, ManagementToken: mgmtToken,
		AgentTokens: map[string]string{agentID: agentToken}, MCPHandler: mcpServer.Handler(),
		DiscoverHostWorkspaces: true,
		DiscoveryOptions:       agents.DiscoveryOptions{Home: home, Environ: func(string) string { return "" }},
	})
	check(err)
	mcpServer.SetRegistryLocker(server.RegistryLocker())
	mcpServer.SetUnassociatedWorkspaceObserver(server.ObserveUnassociatedWorkspace)

	httpClient := &http.Client{Transport: queueTestTransport(server.Handler().ServeHTTP)}
	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"recall","arguments":{"project_path":%q,"query":"architecture"}}}`, mcpWorkspace)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, gatewayURL+"/mcp", strings.NewReader(body))
	check(err)
	req.Header.Set("X-Api-Key", agentToken)
	req.Header.Set("Content-Type", "application/json")
	res, err := httpClient.Do(req)
	check(err)
	raw, err := io.ReadAll(res.Body)
	check(err)
	check(res.Body.Close())
	var reply struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	check(json.Unmarshal(raw, &reply))
	if res.StatusCode != http.StatusOK || !reply.Result.IsError || len(reply.Result.Content) != 1 || reply.Result.Content[0].Text != "Access denied" {
		t.Fatalf("MCP recall should return Access denied, got HTTP %d: %s", res.StatusCode, raw)
	}

	pending, err := store.ListPendingDiscoveredWorkspaces(ctx, 2)
	check(err)
	if len(pending) != 1 || pending[0].LastSeenAt == "" {
		t.Fatalf("expected a timestamped MCP observation in the store, got %+v", pending)
	}
	want := []DiscoveredWorkspace{
		{Path: mcpWorkspace, Name: "mcp-workspace", AgentID: agentID, AgentKind: agents.HostCodex, LastSource: "mcp_recall", LastSeenAt: pending[0].LastSeenAt, SeenCount: 1},
		{Path: hostWorkspace, Name: "host-workspace", AgentKind: agents.HostCodex, LastSource: "host_history", LastSeenAt: hostSeenAt, SeenCount: 0},
	}
	control := settings.ProjectControlClient{
		Config: settings.ProjectControlConfig{URL: gatewayURL, ManagementTokenFile: tokenFile}, HTTP: httpClient,
	}
	desktop := ProjectControlClient(control)
	rows, err := desktop.discoveredWorkspaces(ctx)
	check(err)
	if !slices.Equal(rows, want) {
		t.Fatalf("desktop /api/discovered-workspaces = %+v, want %+v", rows, want)
	}
	var apiRows []DiscoveredWorkspace
	check(control.RequestWithHeaders(ctx, http.MethodGet, "/api/discovered-workspaces", nil, nil, &apiRows, 0))
	if !slices.Equal(apiRows, want) {
		t.Fatalf("desktop /api/discovered-workspaces = %+v, want %+v", apiRows, want)
	}
}

func TestGatewayWireParityDynamicHookBindingMatchAndMismatch(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const (
		gatewayA  = "http://127.0.0.1:61271"
		gatewayB  = "http://127.0.0.1:61272"
		mgmtToken = "wire-parity-dynamic-binding-mgmt-token"
		agentID   = "codex-wire-dynamic-1"
	)
	base, err := filepath.EvalSymlinks(t.TempDir())
	check(err)
	home := filepath.Join(base, "home")
	stateDir := filepath.Join(base, "state")
	storeA := filepath.Join(base, "store-a")
	storeB := filepath.Join(base, "store-b")
	profileDir := filepath.Join(home, ".codex")
	binDir := filepath.Join(base, "bin")
	for _, dir := range []string{
		profileDir, stateDir,
		filepath.Join(storeA, "agent-keys"),
		filepath.Join(storeB, "agent-keys"),
		binDir,
	} {
		check(os.MkdirAll(dir, 0o700))
	}
	codexBin := filepath.Join(binDir, "codex")
	check(os.WriteFile(codexBin, []byte("#!/bin/sh\necho codex 0.173.0\n"), 0o700))
	stableBin := filepath.Join(binDir, "Memlane")
	check(os.WriteFile(stableBin, []byte("#!/bin/sh\nexit 0\n"), 0o700))

	keyA := filepath.Join(storeA, "agent-keys", agentID+".token")
	keyB := filepath.Join(storeB, "agent-keys", agentID+".token")
	check(os.WriteFile(keyA, []byte("wire-dynamic-key-a"), 0o600))
	check(os.WriteFile(keyB, []byte("wire-dynamic-key-b"), 0o600))
	tokenFile := filepath.Join(storeA, "management.token")
	check(os.WriteFile(tokenFile, []byte(mgmtToken), 0o600))

	store, err := domain.OpenStore(filepath.Join(storeA, "memlane.sqlite3"))
	check(err)
	t.Cleanup(func() { check(store.Close()) })
	check(store.UpsertAgent(ctx, domain.Agent{
		ID:          agentID,
		Name:        "Codex Dynamic",
		Kind:        agents.HostCodex,
		KeyFile:     keyA,
		HostProfile: profileDir,
	}))

	envMap := map[string]string{
		"PATH":              binDir,
		"MEMLANE_STATE_DIR": stateDir,
	}
	envFn := func(k string) string { return envMap[k] }
	server, err := gateway.NewServer(gateway.Config{
		Store:           store,
		Engine:          wireEngine{},
		ManagementToken: mgmtToken,
		GatewayURL:      gatewayA,
		HookBinaryPath:  stableBin,
		DiscoveryOptions: agents.DiscoveryOptions{
			Home:     home,
			LookPath: func(string) (string, error) { return "", os.ErrNotExist },
			Environ:  envFn,
			RuntimeOverrides: map[string]agents.HostOverride{
				agents.HostCodex: {Executable: codexBin, ProfileDir: profileDir},
			},
		},
	})
	check(err)

	_, err = hooks.InstallHostConfig(hooks.InstallOptions{
		Host:       agents.HostCodex,
		ProfileDir: profileDir,
		HomeDir:    home,
		BinaryPath: stableBin,
		GatewayURL: gatewayA,
		KeyFile:    keyA,
		Apply:      true,
	})
	check(err)

	bindingPath, err := hooks.ResolveBindingFilePath(home, envFn)
	check(err)
	_, err = hooks.UpsertHookBinding(bindingPath, storeA, gatewayA, hooks.HookBindingUpdate{
		Host:       agents.HostCodex,
		ProfileDir: profileDir,
		AgentID:    agentID,
		KeyFile:    keyA,
		GatewayURL: gatewayA,
		BinaryPath: stableBin,
	})
	check(err)

	httpClient := &http.Client{Transport: queueTestTransport(server.Handler().ServeHTTP)}
	control := settings.ProjectControlClient{
		Config: settings.ProjectControlConfig{URL: gatewayA, ManagementTokenFile: tokenFile},
		HTTP:   httpClient,
	}

	findDesktop := func(rows []settings.AgentConnection) settings.AgentConnection {
		t.Helper()
		for _, r := range rows {
			if r.ID == agentID {
				return r
			}
		}
		t.Fatalf("desktop connection %q not found in %+v", agentID, rows)
		return settings.AgentConnection{}
	}
	findAPI := func(rows []api.AgentConnection) api.AgentConnection {
		t.Helper()
		for _, r := range rows {
			if r.ID == agentID {
				return r
			}
		}
		t.Fatalf("API connection %q not found in %+v", agentID, rows)
		return api.AgentConnection{}
	}

	// 1. Matching V2 dynamic binding => no hook repair, no mismatch.
	var desktopRows settings.ConnectionsDirectory
	check(control.RequestWithHeaders(ctx, http.MethodGet, "/api/connections", nil, nil, &desktopRows, 0))
	gotDesktop := findDesktop(desktopRows.Connections)
	if gotDesktop.NeedsHookRepair || (gotDesktop.Capture != nil && gotDesktop.Capture.Reason == "hook_binding_mismatch") {
		t.Fatalf("matching dynamic binding should not require repair, got %+v", gotDesktop)
	}

	// 2. Switch hook-binding.json to Store B => Store A reports needs_hook_repair + hook_binding_mismatch.
	_, err = hooks.UpsertHookBinding(bindingPath, storeB, gatewayB, hooks.HookBindingUpdate{
		Host:       agents.HostCodex,
		ProfileDir: profileDir,
		AgentID:    agentID,
		KeyFile:    keyB,
		GatewayURL: gatewayB,
		BinaryPath: stableBin,
	})
	check(err)

	desktopRows = settings.ConnectionsDirectory{}
	check(control.RequestWithHeaders(ctx, http.MethodGet, "/api/connections", nil, nil, &desktopRows, 0))
	gotDesktop = findDesktop(desktopRows.Connections)
	if !gotDesktop.NeedsHookRepair || gotDesktop.Capture == nil ||
		gotDesktop.Capture.State != "needs_hook_repair" || gotDesktop.Capture.Reason != "hook_binding_mismatch" {
		t.Fatalf("mismatched dynamic binding should report needs_hook_repair/hook_binding_mismatch, got %+v", gotDesktop)
	}
	var apiRows api.ListConnectionsResponse
	check(control.RequestWithHeaders(ctx, http.MethodGet, "/api/connections", nil, nil, &apiRows, 0))
	gotAPI := findAPI(apiRows.Connections)
	if !gotAPI.NeedsHookRepair || gotAPI.Capture == nil || gotAPI.Capture.Reason != "hook_binding_mismatch" {
		t.Fatalf("API /api/connections mismatch assertion failed: %+v", gotAPI)
	}
}

type compactRestoreWireEngine struct {
	wireEngine
	hits []engine.SearchHit
}

func (e compactRestoreWireEngine) Search(_ context.Context, req engine.SearchRequest) (engine.SearchResult, error) {
	if strings.Contains(req.Query, "UNRELATED_ZERO_HIT") {
		return engine.SearchResult{OK: true}, nil
	}
	return engine.SearchResult{OK: true, Hits: e.hits}, nil
}

func TestGatewayWireParityCompactRestoreAndFollowupRecall(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	store, err := domain.OpenStore(filepath.Join(t.TempDir(), "memlane.sqlite3"))
	check(err)
	t.Cleanup(func() { check(store.Close()) })

	const (
		datasetID  = "12345678-9abc-4def-8123-123456789abc"
		docMemID   = "87654321-cba9-4fed-8123-987654321abc"
		sessionID  = "sess-compact-wire-1"
		agentID    = "agent-compact-wire"
		agentToken = "wire-parity-compact-agent-token-32"
		mgmtToken  = "wire-parity-compact-mgmt-token-32"
	)

	check(store.UpsertProject(ctx, domain.Project{
		ID:        "proj-compact",
		Name:      "CompactProject",
		DatasetID: datasetID,
		Aliases:   []string{"/tmp/proj-compact"},
	}))
	check(store.UpsertCatalogDoc(ctx, domain.CatalogDoc{
		DatasetID:   datasetID,
		DocID:       docMemID,
		Kind:        "knowledge",
		IsKnowledge: true,
	}))
	agentKeyFile := filepath.Join(t.TempDir(), "agent.token")
	check(os.WriteFile(agentKeyFile, []byte(agentToken), 0o600))
	check(store.UpsertAgent(ctx, domain.Agent{
		ID:          agentID,
		Name:        "Codex",
		Kind:        "codex",
		PrincipalID: "11111111-2222-3333-4444-555555555555",
		KeyFile:     agentKeyFile,
	}))
	readAccess := domain.AccessRead
	check(store.SetACLOverride(ctx, domain.ACLOverride{
		TargetKind: "project",
		TargetID:   "proj-compact",
		AgentID:    agentID,
		Access:     &readAccess,
	}))

	// Archive 3 QA turns in current session.
	turns := []struct {
		key, msg, entry, ts, q, a string
	}{
		{"ck-1", "m-1", "e-1", "2026-12-03T10:00:00Z", "ALPHA_TOKEN_901 question", "ALPHA_TOKEN_901 answer"},
		{"ck-2", "m-2", "e-2", "2026-12-03T10:01:00Z", "BETA_TOKEN_902 question", "BETA_TOKEN_902 answer"},
		{"ck-3", "m-3", "e-3", "2026-12-03T10:02:00Z", "GAMMA_TOKEN_903 question", "GAMMA_TOKEN_903 answer"},
	}
	var rawHits []engine.SearchHit
	for _, tr := range turns {
		payload, _ := json.Marshal(map[string]any{"content": map[string]any{"question": tr.q, "answer": tr.a}})
		_, err := store.ReserveAndEnqueueCapture(ctx, domain.EnqueueCaptureInput{
			Receipt: domain.CaptureReceipt{
				CaptureKey: tr.key, UserID: "11111111-2222-3333-4444-555555555555",
				DatasetID: datasetID, SessionID: sessionID, MessageID: tr.msg,
				PayloadSHA256: "sha-" + tr.key, EntryType: "capture_qa", Status: "pending",
			},
			Inbox: domain.CaptureInboxItem{
				ProjectID: "proj-compact", DatasetID: datasetID, AgentID: agentID,
				SessionID: sessionID, MessageID: tr.msg, CaptureKey: tr.key,
				Kind: "capture_qa", PayloadJSON: string(payload),
			},
			Archive: &domain.CaptureArchiveInput{EventAt: tr.ts, DeliveryPurpose: "qa"},
		})
		check(err)
		check(store.MarkCaptureReceiptSaved(ctx, tr.key, tr.entry))
		rawHits = append(rawHits, engine.SearchHit{
			DatasetID:  datasetID,
			DocumentID: "rawqa:" + tr.entry,
			Snippet:    tr.q + " " + tr.a,
			Metadata:   map[string]any{"session_id": sessionID, "entry_id": tr.entry},
		})
	}

	eng := compactRestoreWireEngine{hits: rawHits}
	server, err := gateway.NewServer(gateway.Config{
		Store:           store,
		Engine:          eng,
		ManagementToken: mgmtToken,
	})
	check(err)
	t.Cleanup(func() { check(server.Shutdown(context.Background())) })

	const base = "http://127.0.0.1:61259"
	httpClient := &http.Client{Transport: queueTestTransport(server.Handler().ServeHTTP)}

	// 1. compact_restore deduplicates current-session rawqa hits (each token appears only once in Recent session history).
	compactBody := `{"query":"ALPHA_TOKEN_901 BETA_TOKEN_902 GAMMA_TOKEN_903","project_id":"proj-compact","session_id":"` + sessionID + `","channel":"automatic","purpose":"compact_restore","include_session_context":true,"limit":8}`
	reqCompact, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/recall", strings.NewReader(compactBody))
	check(err)
	reqCompact.Header.Set("Content-Type", "application/json")
	reqCompact.Header.Set("X-Api-Key", agentToken)
	respCompactHTTP, err := httpClient.Do(reqCompact)
	check(err)
	defer respCompactHTTP.Body.Close()
	if respCompactHTTP.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(respCompactHTTP.Body)
		t.Fatalf("compact_restore status = %d body=%s", respCompactHTTP.StatusCode, string(body))
	}
	var compactResp struct {
		Context string `json:"context"`
	}
	check(json.NewDecoder(respCompactHTTP.Body).Decode(&compactResp))
	if !strings.Contains(compactResp.Context, "Recent session history") {
		t.Fatalf("expected Recent session history in compact_restore context: %q", compactResp.Context)
	}
	for _, tok := range []string{"ALPHA_TOKEN_901 question", "BETA_TOKEN_902 question", "GAMMA_TOKEN_903 question"} {
		if c := strings.Count(compactResp.Context, tok); c != 1 {
			t.Fatalf("expected %q once in compact_restore context, got %d in %q", tok, c, compactResp.Context)
		}
	}

	// 2. Follow-up ordinary UserPromptSubmit with 0 hits returns empty context (no Recent session history).
	nextBody := `{"query":"UNRELATED_ZERO_HIT_XYZ","project_id":"proj-compact","session_id":"` + sessionID + `","channel":"automatic","purpose":"","include_session_context":true,"limit":5}`
	reqNext, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/recall", strings.NewReader(nextBody))
	check(err)
	reqNext.Header.Set("Content-Type", "application/json")
	reqNext.Header.Set("X-Api-Key", agentToken)
	respNextHTTP, err := httpClient.Do(reqNext)
	check(err)
	defer respNextHTTP.Body.Close()
	if respNextHTTP.StatusCode != http.StatusOK {
		t.Fatalf("followup recall status = %d", respNextHTTP.StatusCode)
	}
	var nextResp struct {
		Context string `json:"context"`
	}
	check(json.NewDecoder(respNextHTTP.Body).Decode(&nextResp))
	if nextResp.Context != "" {
		t.Fatalf("expected empty context for 0-hit followup, got %q", nextResp.Context)
	}

	// 3. Overview activity distinguishes "3 条原始问答" vs "1 条记忆 · 2 条原始问答".
	_, err = store.RecordRecallEvent(ctx, domain.RecallEventInput{
		AgentID: agentID, EventID: "evt-3-rawqa", Channel: "explicit",
		Hits: []domain.RecallHit{
			{DatasetID: datasetID, DocumentID: "rawqa:e-1"},
			{DatasetID: datasetID, DocumentID: "rawqa:e-2"},
			{DatasetID: datasetID, DocumentID: "rawqa:e-3"},
		},
	})
	check(err)
	_, err = store.RecordRecallEvent(ctx, domain.RecallEventInput{
		AgentID: agentID, EventID: "evt-1mem-2qa", Channel: "explicit",
		Hits: []domain.RecallHit{
			{DatasetID: datasetID, DocumentID: docMemID},
			{DatasetID: datasetID, DocumentID: "rawqa:e-1"},
			{DatasetID: datasetID, DocumentID: "rawqa:e-2"},
		},
	})
	check(err)

	client, err := api.NewClient(api.Config{BaseURL: base, ManagementToken: mgmtToken, HTTPClient: httpClient})
	check(err)
	snap, err := client.OverviewBootstrap(ctx, api.OverviewOptions{})
	check(err)
	hydrated := FromBootstrap(snap, []shell.ProjectRef{{ID: "proj-compact", DatasetID: datasetID, Name: "CompactProject"}})

	summaries := make(map[string]string)
	for _, ev := range hydrated.Events {
		if ev.Recall != nil {
			label, _ := RecallSummary(*ev.Recall, "CompactProject")
			summaries[ev.Recall.ID] = label
		}
	}
	if got := summaries["evt-3-rawqa"]; !strings.Contains(got, "3 条原始问答") {
		t.Fatalf("evt-3-rawqa summary = %q, want containing '3 条原始问答'", got)
	}
	if got := summaries["evt-1mem-2qa"]; !strings.Contains(got, "1 条记忆 · 2 条原始问答") {
		t.Fatalf("evt-1mem-2qa summary = %q, want containing '1 条记忆 · 2 条原始问答'", got)
	}
}

type forgottenWireEngine struct {
	wireEngine
	synced atomic.Int32
}

func (e *forgottenWireEngine) SyncForgottenIndex(_ context.Context, _ *sql.Tx, _ string, _ string, _ []string) error {
	e.synced.Add(1)
	return nil
}

func TestGatewayWireParityEventsSSEClient(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	store, err := domain.OpenUnifiedStore(filepath.Join(t.TempDir(), "memlane.sqlite3"))
	check(err)
	t.Cleanup(func() { check(store.Close()) })

	const token = "wire-parity-sse-management-token-32"
	server, err := gateway.NewServer(gateway.Config{
		Store:           store,
		Engine:          &forgottenWireEngine{},
		ManagementToken: token,
	})
	check(err)
	ts := httptest.NewServer(server.Handler())
	t.Cleanup(func() {
		check(server.Shutdown(context.Background()))
		ts.Close()
	})

	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	connectedCh := make(chan api.EventConnected, 4)
	eventCh := make(chan api.GatewayEvent, 8)
	resyncCh := make(chan api.EventResync, 4)

	sseClient, err := api.NewEventStreamClient(api.EventStreamConfig{
		BaseURL:         ts.URL,
		ManagementToken: token,
		InitialBackoff:  10 * time.Millisecond,
		OnConnected: func(c api.EventConnected) {
			connectedCh <- c
		},
		OnEvent: func(ev api.GatewayEvent) {
			eventCh <- ev
		},
		OnResync: func(r api.EventResync) {
			resyncCh <- r
		},
	})
	check(err)

	done := make(chan struct{})
	go func() {
		defer close(done)
		sseClient.Run(streamCtx)
	}()

	var epoch string
	select {
	case conn := <-connectedCh:
		epoch = conn.DaemonEpoch
		if epoch == "" {
			t.Fatal("empty daemon_epoch from real gateway /api/events")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for connected frame from real gateway")
	}

	server.PublishEvent("memory_updated", "proj-sse", "ds-sse")
	select {
	case ev := <-eventCh:
		if ev.Kind != "memory_updated" || ev.ProjectID != "proj-sse" || ev.DatasetID != "ds-sse" || ev.DaemonEpoch != epoch || ev.Seq == 0 {
			t.Fatalf("unexpected real gateway SSE event: %+v", ev)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for real gateway SSE event")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("SSE client did not exit cleanly on cancel")
	}

	// Verify reconnect with stale daemon_epoch triggers real gateway resync_required.
	resyncCtx, resyncCancel := context.WithCancel(ctx)
	defer resyncCancel()
	req, err := http.NewRequestWithContext(resyncCtx, http.MethodGet, ts.URL+"/api/events", nil)
	check(err)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Last-Event-ID", "stale-previous-daemon-epoch:1")
	resp, err := http.DefaultClient.Do(req)
	check(err)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("resync check status = %d, want 200", resp.StatusCode)
	}
	buf := make([]byte, 2048)
	n, _ := resp.Body.Read(buf)
	if !strings.Contains(string(buf[:n]), "event: resync_required") || !strings.Contains(string(buf[:n]), "daemon_epoch_changed") {
		t.Fatalf("expected resync_required on stale epoch, got %q", string(buf[:n]))
	}
}

func TestGatewayWireParityForgottenBox(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	store, err := domain.OpenUnifiedStore(filepath.Join(dir, "memlane.sqlite3"))
	check(err)
	t.Cleanup(func() { check(store.Close()) })

	check(store.UpsertProject(ctx, domain.Project{ID: "proj-fg", Name: "ForgottenProj", DatasetID: "ds-fg"}, 0))
	check(store.WriteTx(ctx, func(tx *sql.Tx) error {
		_, execErr := tx.ExecContext(ctx, `INSERT INTO memories(id,dataset_id,kind,lifecycle_state,superseded_by_id,lesson_type,state_key,title,content,content_hash,recall_total,created_at,updated_at)
 VALUES('mem-new','ds-fg','memory','active',NULL,'state','default-model','默认模型改为 B','现在使用 B','hash-b',2,'2026-12-05T00:00:00Z','2026-12-05T00:00:00Z'),
 ('mem-old','ds-fg','memory','superseded','mem-new','state','default-model','旧默认模型 A','原先使用 A','hash-a',1,'2026-12-04T00:00:00Z','2026-12-04T00:00:00Z')`)
		return execErr
	}))

	const token = "wire-parity-forgotten-mgmt-token-32"
	tokenFile := filepath.Join(dir, "management.token")
	check(os.WriteFile(tokenFile, []byte(token), 0o600))

	eng := &forgottenWireEngine{}
	server, err := gateway.NewServer(gateway.Config{
		Store:           store,
		Engine:          eng,
		ManagementToken: token,
	})
	check(err)
	ts := httptest.NewServer(server.Handler())
	t.Cleanup(func() {
		check(server.Shutdown(context.Background()))
		ts.Close()
	})

	// Subscribe SSE to assert restore broadcasts forgotten_updated and memory_updated.
	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()
	connectedCh := make(chan struct{}, 1)
	sseKinds := make(chan string, 8)
	sseClient, err := api.NewEventStreamClient(api.EventStreamConfig{
		BaseURL:         ts.URL,
		ManagementToken: token,
		OnConnected: func(api.EventConnected) {
			select {
			case connectedCh <- struct{}{}:
			default:
			}
		},
		OnEvent: func(ev api.GatewayEvent) {
			sseKinds <- ev.Kind
		},
	})
	check(err)
	sseDone := make(chan struct{})
	go func() {
		defer close(sseDone)
		sseClient.Run(streamCtx)
	}()
	select {
	case <-connectedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("SSE client did not connect before forgotten restore")
	}

	client, err := api.NewClient(api.Config{BaseURL: ts.URL, ManagementToken: token})
	check(err)

	// 1. ListForgottenMemories aligns wire fields with core/gateway/unified_forgotten.go.
	page, err := client.ListForgottenMemories(ctx, "proj-fg", api.ForgottenMemoriesOptions{Limit: 10})
	check(err)
	if len(page.Items) != 1 || page.Items[0].ID != "mem-old" || page.Items[0].Title != "旧默认模型 A" || page.Items[0].SupersededBy != "mem-new" {
		t.Fatalf("unexpected forgotten page from real gateway: %+v", page)
	}

	// 2. RestoreForgottenMemory restores mem-old, moves mem-new into forgotten box, syncs index, and broadcasts SSE events.
	res, err := client.RestoreForgottenMemory(ctx, "proj-fg", "mem-old")
	check(err)
	if !res.OK || res.MemoryID != "mem-old" || eng.synced.Load() != 1 {
		t.Fatalf("unexpected restore result: %+v synced=%d", res, eng.synced.Load())
	}

	after, err := client.ListForgottenMemories(ctx, "proj-fg", api.ForgottenMemoriesOptions{Limit: 10})
	check(err)
	if len(after.Items) != 1 || after.Items[0].ID != "mem-new" || after.Items[0].SupersededBy != "mem-old" {
		t.Fatalf("unexpected forgotten list after restore: %+v", after)
	}

	gotKinds := map[string]bool{}
	deadline := time.After(3 * time.Second)
	for !(gotKinds["forgotten_updated"] && gotKinds["memory_updated"]) {
		select {
		case k := <-sseKinds:
			gotKinds[k] = true
		case <-deadline:
			t.Fatalf("missing SSE broadcast after restore, got=%v", gotKinds)
		}
	}

	cancelStream()
	<-sseDone
}

type cuaFixesWireEngine struct {
	wireEngine
	mu         sync.Mutex
	ingested   []engine.IngestRequest
	docs       map[string]engine.Item
	searchHits []engine.SearchHit
	nextDocNum int
}

func (e *cuaFixesWireEngine) Ingest(_ context.Context, req engine.IngestRequest) (engine.IngestResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ingested = append(e.ingested, req)
	e.nextDocNum++
	id := fmt.Sprintf("wire-doc-%d", e.nextDocNum)
	body, _ := req.Content.(string)
	if body == "" {
		if raw, ok := req.Content.(json.RawMessage); ok {
			_ = json.Unmarshal(raw, &body)
		}
	}
	if e.docs == nil {
		e.docs = map[string]engine.Item{}
	}
	e.docs[id] = engine.Item{ID: id, DatasetID: req.Scope.DatasetID, Content: body, MimeType: "text/markdown"}
	return engine.IngestResult{OK: true, EntryID: id, DocumentID: id}, nil
}

func (e *cuaFixesWireEngine) Extract(_ context.Context, _ engine.ExtractRequest) (engine.ExtractResult, error) {
	return engine.ExtractResult{OK: true}, nil
}

func (e *cuaFixesWireEngine) DeleteItem(_ context.Context, scope engine.Scope, id string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.docs, id)
	e.searchHits = slices.DeleteFunc(e.searchHits, func(h engine.SearchHit) bool {
		return h.DatasetID == scope.DatasetID && h.DocumentID == id
	})
	return nil
}

func (e *cuaFixesWireEngine) GetItem(_ context.Context, scope engine.Scope, id string) (engine.Item, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if item, ok := e.docs[id]; ok {
		return item, nil
	}
	return engine.Item{ID: id, DatasetID: scope.DatasetID, Content: "Document body for " + id, MimeType: "text/markdown"}, nil
}

func (e *cuaFixesWireEngine) Search(_ context.Context, req engine.SearchRequest) (engine.SearchResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	hits := make([]engine.SearchHit, 0, len(e.searchHits))
	allowed := map[string]bool{}
	for _, sc := range req.Scopes {
		allowed[sc.DatasetID] = true
	}
	for _, h := range e.searchHits {
		if len(allowed) == 0 || allowed[h.DatasetID] {
			hits = append(hits, h)
		}
	}
	return engine.SearchResult{OK: true, Hits: hits}, nil
}

func TestGatewayWireParityCUAEDefectFixesB1ToB4AndU1(t *testing.T) {
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	dir := t.TempDir()
	store, err := domain.OpenStore(filepath.Join(dir, "memlane.sqlite3"))
	check(err)
	t.Cleanup(func() { check(store.Close()) })

	const (
		mgmtToken  = "wire-parity-cua-mgmt-token-32bytes"
		agentToken = "wire-parity-cua-agent-token-32byte"
		projectID  = "proj-cua"
		datasetID  = "ds-cua"
		agentID    = "agent-agy"
		userID     = "owner-1"
	)
	tokenFile := filepath.Join(dir, "management.token")
	check(os.WriteFile(tokenFile, []byte(mgmtToken), 0o600))

	// Deliberately start with NO common_datasets binding to verify B1 startup auto-binding.
	check(store.UpsertProject(ctx, domain.Project{
		ID: projectID, Name: "CUA Project", DatasetID: datasetID,
		Aliases: []string{dir}, Status: "active", AutoCapture: true,
	}))
	check(store.UpsertAgent(ctx, domain.Agent{
		ID: agentID, Kind: "antigravity", Name: "Gemini App", DefaultAccess: domain.AccessMaintain,
	}))
	maintain := domain.AccessMaintain
	check(store.SetACLOverride(ctx, domain.ACLOverride{
		TargetKind: "project", TargetID: projectID, AgentID: agentID, Access: &maintain,
	}))

	eng := &cuaFixesWireEngine{docs: map[string]engine.Item{}}
	server, err := gateway.NewServer(gateway.Config{
		Store:                  store,
		Engine:                 eng,
		ManagementToken:        mgmtToken,
		AgentTokens:            map[string]string{agentID: agentToken},
		SessionExtractFallback: 24 * time.Hour,
	})
	check(err)
	t.Cleanup(func() { check(server.Shutdown(context.Background())) })

	const base = "http://127.0.0.1:61268"
	httpClient := &http.Client{Transport: queueTestTransport(server.Handler().ServeHTTP)}
	control := settings.ProjectControlClient{
		Config: settings.ProjectControlConfig{URL: base, ManagementTokenFile: tokenFile},
		HTTP:   httpClient,
	}
	desktop := ProjectControlClient(control)
	apiClient, err := api.NewClient(api.Config{BaseURL: base, ManagementToken: mgmtToken, HTTPClient: httpClient})
	check(err)

	// --- B1: Default common binding on GET /api/projects + POST /api/common & /api/common/reconcile ---
	projectsResp, err := apiClient.ListProjects(ctx)
	check(err)
	if projectsResp.Common == nil || projectsResp.Common.ID != domain.DefaultCommonID ||
		projectsResp.Common.DatasetID != domain.DefaultCommonDatasetID {
		t.Fatalf("B1 apiClient.ListProjects common = %+v, want default (%s/%s)",
			projectsResp.Common, domain.DefaultCommonID, domain.DefaultCommonDatasetID)
	}
	dirResp, err := desktop.directory(ctx)
	check(err)
	if dirResp.Common == nil || dirResp.Common.Dataset != domain.DefaultCommonDatasetID {
		t.Fatalf("B1 desktop.directory common = %+v", dirResp.Common)
	}
	for _, endpoint := range []string{"/api/common", "/api/common/reconcile"} {
		var refreshed settings.AccessDirectory
		check(control.RequestWithHeaders(ctx, http.MethodPost, endpoint, nil, map[string]any{
			"expected_revision": dirResp.Revision,
		}, &refreshed, 0))
		if refreshed.Common == nil || refreshed.Common.Dataset != domain.DefaultCommonDatasetID {
			t.Fatalf("B1 POST %s returned common = %+v", endpoint, refreshed.Common)
		}
	}
	var commonCreated map[string]any
	check(control.RequestWithHeaders(ctx, http.MethodPost, "/api/common", nil, map[string]any{
		"common_category": "preference",
		"title":           "缩进约定",
		"content":         "Go 文件保持 gofmt Tab 缩进。",
	}, &commonCreated, 0))
	commonPage, err := desktop.commonPage(ctx, domain.DefaultCommonDatasetID, "preference", 10, api.KnowledgePageOptions{})
	check(err)
	if len(commonPage.Items) != 1 || commonPage.Items[0].MemoryKind != "common" {
		t.Fatalf("B1/B2 commonPage = %+v, want 1 item with memory_kind=common", commonPage)
	}

	// --- B2: Direct document ingest (empty session_id + default effective_date) & catalog memory_kind/source_entry_ids ---
	today := time.Now().Format(time.DateOnly)
	ingestReq, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/ingest",
		strings.NewReader(`{"project_id":"`+projectID+`","kind":"document","mode":"manual","content":"# 架构约定\n无会话文档"}`))
	check(err)
	ingestReq.Header.Set("Content-Type", "application/json")
	ingestReq.Header.Set("X-Api-Key", agentToken)
	ingestRes, err := httpClient.Do(ingestReq)
	check(err)
	rawIngest, err := io.ReadAll(ingestRes.Body)
	check(err)
	check(ingestRes.Body.Close())
	if ingestRes.StatusCode != http.StatusAccepted {
		t.Fatalf("B2 POST /ingest document = %d (%s), want 202", ingestRes.StatusCode, string(rawIngest))
	}
	worked, err := server.Inbox().ProcessOnce(ctx)
	check(err)
	if !worked {
		t.Fatal("B2 expected Inbox().ProcessOnce to process document ingest")
	}
	eng.mu.Lock()
	var docMeta *engine.SourceMeta
	for i := range eng.ingested {
		if eng.ingested[i].Kind == engine.IngestKindDocument && eng.ingested[i].Scope.DatasetID == datasetID {
			m := eng.ingested[i].SourceMeta
			docMeta = &m
		}
	}
	eng.mu.Unlock()
	if docMeta == nil || docMeta.SessionID != "" || docMeta.ContextDate != today {
		t.Fatalf("B2 document ingest SourceMeta = %+v, want empty SessionID and ContextDate=%s", docMeta, today)
	}

	// Seed a distilled memory ("memory" + source_entry_ids using real entry_id UUID distinct from row_id & message_id)
	// and a direct memory ("direct" + empty session_id + today date).
	const (
		doneEntryID1 = "entry-uuid-done-1"
		doneEntryID2 = "entry-uuid-done-2"
	)
	now := time.Now()
	check(store.UpsertCatalogDoc(ctx, domain.CatalogDoc{
		DatasetID: datasetID, DocID: "mem-distilled", Kind: "memory", IsKnowledge: true,
		DocName: "Distilled Lesson", DocLabel: "Distilled Lesson", SessionID: "sess-done",
		EffectiveDate: today, CreatedAtNS: domain.FormatUTCNS(now), ContentHash: "h-distilled",
	}))
	check(store.UpsertCatalogDoc(ctx, domain.CatalogDoc{
		DatasetID: datasetID, DocID: "mem-direct", Kind: "direct", IsKnowledge: true,
		DocName: "Direct Note", DocLabel: "Direct Note", SessionID: "",
		EffectiveDate: today, CreatedAtNS: domain.FormatUTCNS(now.Add(-time.Second)), ContentHash: "h-direct",
	}))
	check(store.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE memories SET source_message_ids_json=? WHERE id='mem-distilled'`,
			fmt.Sprintf("[%q]", doneEntryID1))
		return err
	}))

	knowledgePage, err := desktop.listKnowledgePage(ctx, projectID, "date", "", "", "", 10, api.KnowledgePageOptions{})
	check(err)
	apiKnowledge, err := apiClient.ListKnowledge(ctx, api.KnowledgePageOptions{ProjectID: projectID, Limit: 10})
	check(err)
	var mappedDistilled Item
	assertB2Items := func(label string, items []api.CatalogItem) {
		t.Helper()
		byID := map[string]api.CatalogItem{}
		for _, it := range items {
			byID[it.DocID] = it
		}
		dist, ok1 := byID["mem-distilled"]
		dirItem, ok2 := byID["mem-direct"]
		if !ok1 || !ok2 {
			t.Fatalf("B2 %s missing seeded items: %+v", label, items)
		}
		if dist.MemoryKind != "memory" || !slices.Equal(dist.SourceEntryIDs, []string{doneEntryID1}) || dist.SessionID != "sess-done" {
			t.Fatalf("B2 %s distilled = %+v", label, dist)
		}
		if dirItem.MemoryKind != "direct" || len(dirItem.SourceEntryIDs) != 0 || dirItem.SessionID != "" || dirItem.EffectiveDate != today {
			t.Fatalf("B2 %s direct = %+v", label, dirItem)
		}
		mapped := catalogItemToItem(dist, "")
		if !slices.Equal(mapped.SourceEntryIDs, []string{doneEntryID1}) {
			t.Fatalf("B2 %s catalogItemToItem dropped SourceEntryIDs: %+v", label, mapped)
		}
		mappedDistilled = mapped
	}
	assertB2Items("desktop.listKnowledgePage", knowledgePage.Items)
	assertB2Items("apiClient.ListKnowledge", apiKnowledge.Items)

	distBody, err := apiClient.GetKnowledgeDocument(ctx, datasetID, "mem-distilled")
	check(err)
	if distBody.MemoryKind != "memory" || !slices.Equal(distBody.SourceEntryIDs, []string{doneEntryID1}) {
		t.Fatalf("B2 document detail distilled = %+v", distBody)
	}
	directBody, err := apiClient.GetKnowledgeDocument(ctx, datasetID, "mem-direct")
	check(err)
	if directBody.MemoryKind != "direct" || directBody.SessionID != "" || directBody.EffectiveDate != today || len(directBody.SourceEntryIDs) != 0 {
		t.Fatalf("B2 document detail direct = %+v", directBody)
	}

	// --- B4 & U1 setup: ingest a real deferred QA (held behind +24h fallback) + seed a succeeded extraction session ---
	qaReq, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/ingest",
		strings.NewReader(`{"project_id":"`+projectID+`","session_id":"sess-deferred","message_id":"msg-def-1","user_id":"`+userID+`","kind":"capture_qa","content":{"question":"延迟提炼问题","answer":"延迟提炼回答"}}`))
	check(err)
	qaReq.Header.Set("Content-Type", "application/json")
	qaReq.Header.Set("X-Api-Key", agentToken)
	qaRes, err := httpClient.Do(qaReq)
	check(err)
	rawQA, err := io.ReadAll(qaRes.Body)
	check(err)
	check(qaRes.Body.Close())
	if qaRes.StatusCode != http.StatusAccepted {
		t.Fatalf("B4 POST /ingest capture_qa = %d (%s), want 202", qaRes.StatusCode, string(rawQA))
	}
	worked, err = server.Inbox().ProcessOnce(ctx)
	check(err)
	if !worked {
		t.Fatal("B4 expected Inbox().ProcessOnce to archive deferred capture_qa")
	}

	for _, seed := range []struct {
		key, taskID, msgID, entryID, question, answer string
		offset                                        time.Duration
	}{
		{"ck-done-1", "task-done-1", "msg-done-1", doneEntryID1, "已完成提炼问题", "已完成提炼回答", -2 * time.Minute},
		{"ck-done-2", "task-done-2", "msg-done-2", doneEntryID2, "同会话另一问题", "同会话另一回答", -1 * time.Minute},
	} {
		_, err = store.ReserveAndEnqueueCapture(ctx, domain.EnqueueCaptureInput{
			Receipt: domain.CaptureReceipt{
				CaptureKey: seed.key, UserID: userID, DatasetID: datasetID, SessionID: "sess-done",
				MessageID: seed.msgID, PayloadSHA256: "sha-" + seed.key, EntryType: "capture_qa", Status: "succeeded",
			},
			Inbox: domain.CaptureInboxItem{
				ID: seed.taskID, ProjectID: projectID, DatasetID: datasetID, AgentID: agentID,
				SessionID: "sess-done", MessageID: seed.msgID, CaptureKey: seed.key,
				Kind: "capture_qa", PayloadJSON: fmt.Sprintf(`{"question":%q,"answer":%q}`, seed.question, seed.answer),
			},
			Archive: &domain.CaptureArchiveInput{
				EventAt: domain.FormatUTCNS(now.Add(seed.offset)), Title: "已提炼会话", DeliveryPurpose: "qa",
			},
		})
		check(err)
		check(store.WriteTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx,
				`UPDATE messages SET entry_id=?,capture_phase='saved',extract_phase='succeeded',extract_ready_at='' WHERE task_id=?`,
				seed.entryID, seed.taskID)
			return err
		}))
	}

	// Verify real desktop.rawSessionHistory returns distinct ArchiveID (row_id), ID (message_id), and EntryID (entry_id),
	// and that U2 qaMatchesEntrySet anchors the exact QA turn from mem-distilled's source_entry_ids.
	doneItem := Item{
		ID: "sess-done", Dataset: datasetID, Kind: "会话",
		Session: &api.Session{ID: "sess-done", Dataset: datasetID, User: userID, Agent: agentID, ArchiveBacked: true},
	}
	doneHist, err := desktop.rawSessionHistory(ctx, doneItem, 0, 0)
	check(err)
	if len(doneHist.QAs) != 2 {
		t.Fatalf("B2/U2 done session-history QAs len = %d, want 2: %+v", len(doneHist.QAs), doneHist.QAs)
	}
	qa0, qa1 := doneHist.QAs[0], doneHist.QAs[1]
	if qa0.ArchiveID == "" || qa0.ID != "msg-done-1" || qa0.EntryID != doneEntryID1 ||
		qa0.ArchiveID == qa0.ID || qa0.ArchiveID == qa0.EntryID || qa0.ID == qa0.EntryID {
		t.Fatalf("B2/U2 expected distinct row_id/message_id/entry_id on real rawSessionHistory QA: %+v", qa0)
	}
	entrySet := sourceEntryIDSet(mappedDistilled)
	if !qaMatchesEntrySet(entrySet, qa0) || qaMatchesEntrySet(entrySet, qa1) {
		t.Fatalf("B2/U2 qaMatchesEntrySet failed against real rawSessionHistory output: set=%v qa0=%+v qa1=%+v", entrySet, qa0, qa1)
	}

	// --- B4a: Deferred queued QA exposes manual_extract_state="available", and apiClient.ExtractRawSessionQA releases it ---
	deferredItem := Item{
		ID: "sess-deferred", Dataset: datasetID, Kind: "会话",
		Session: &api.Session{ID: "sess-deferred", Dataset: datasetID, User: userID, Agent: agentID, ArchiveBacked: true},
	}
	histBefore, err := desktop.rawSessionHistory(ctx, deferredItem, 0, 0)
	check(err)
	if len(histBefore.QAs) != 1 || histBefore.QAs[0].ManualExtractState != "available" || histBefore.QAs[0].ArchiveID == "" {
		t.Fatalf("B4 deferred QA session-history before = %+v, want manual_extract_state=available", histBefore.QAs)
	}
	check(apiClient.ExtractRawSessionQA(ctx, projectID, "sess-deferred", agentID, userID, histBefore.QAs[0].ArchiveID))
	histAfter, err := desktop.rawSessionHistory(ctx, deferredItem, 0, 0)
	check(err)
	if len(histAfter.QAs) != 1 || histAfter.QAs[0].ManualExtractState != "queued" {
		t.Fatalf("B4 deferred QA session-history after release = %+v, want manual_extract_state=queued", histAfter.QAs)
	}

	// --- B4b: GET /api/overview/bootstrap & GET /api/knowledge/recall-events return pipeline_runs & pipeline_runs_more ---
	apiOv, err := apiClient.OverviewBootstrap(ctx, api.OverviewOptions{Days: 7, RecentLimit: 10, ActivityLimit: 10, RecallLimit: 10})
	check(err)
	ctrlOv, err := desktop.overviewBootstrap(ctx, 7, 10, 10, 10)
	check(err)
	_, _, recallRuns, recallRunsMore, err := desktop.recallActivityPage(ctx, 10)
	check(err)
	assertPipelineRuns := func(label string, runs []api.ActivityRow) {
		t.Helper()
		var hasAdd, hasCognify bool
		for _, r := range runs {
			if r.Dataset == datasetID && r.Operation == "add" && r.Status == "captured" {
				hasAdd = true
			}
			if r.Dataset == datasetID && r.Operation == "cognify" && r.Status == "succeeded" {
				hasCognify = true
			}
		}
		if !hasAdd || !hasCognify {
			t.Fatalf("B4 %s pipeline_runs missing add/cognify runs: %+v", label, runs)
		}
	}
	assertPipelineRuns("apiClient.OverviewBootstrap", apiOv.PipelineRuns)
	assertPipelineRuns("desktop.overviewBootstrap", ctrlOv.PipelineRuns)
	assertPipelineRuns("desktop.recallActivityPage", recallRuns)
	if recallRunsMore {
		t.Fatalf("B4 recallRunsMore = true with limit=10 and 2 sessions")
	}
	// Verify pipeline_runs_more=true when activity_limit=1 and 2 active sessions exist.
	apiOvLimited, err := apiClient.OverviewBootstrap(ctx, api.OverviewOptions{Days: 7, RecentLimit: 10, ActivityLimit: 1, RecallLimit: 10})
	check(err)
	if !apiOvLimited.PipelineRunsMore {
		t.Fatalf("B4 expected pipeline_runs_more=true with activity_limit=1 and 2 sessions: %+v", apiOvLimited.PipelineRuns)
	}
	hydrated := FromBootstrap(apiOv, []shell.ProjectRef{{ID: projectID, DatasetID: datasetID, Name: "CUA Project"}})
	_, _, ctrlEvents, _ := buildOverviewFromBootstrap([]Project{{ID: projectID, Name: "CUA Project", Dataset: datasetID}}, ctrlOv, 10)
	if len(hydrated.Events) < 2 || len(ctrlEvents) < 2 {
		t.Fatalf("B4 overview events not hydrated from pipeline_runs: hydrated=%+v ctrl=%+v", hydrated.Events, ctrlEvents)
	}
	assertB2Items("overview.RecentItems", apiOv.RecentItems)

	// --- B3: /api/search & /recall SearchHit fields + descending relevance score + rawqa enrichment ---
	eng.mu.Lock()
	// Supply hits intentionally unsorted (and omit AgentID/UserID on rawqa: hit to verify /api/search enrichment).
	eng.searchHits = []engine.SearchHit{
		{DatasetID: datasetID, DocumentID: "rawqa:" + doneEntryID1, Title: "Raw QA", Snippet: "raw answer", Score: 0.62, SessionID: "sess-done", SourceEntryIDs: []string{doneEntryID1}, NativeKind: "qa", SourceType: engine.SearchSourceRawQA},
		{DatasetID: datasetID, DocumentID: "mem-distilled", Title: "Distilled Lesson", Snippet: "distilled body", Score: 0.91, SessionID: "sess-done", SourceEntryIDs: []string{doneEntryID1}, NativeKind: "memory", SourceType: engine.SearchSourceMemory},
		{DatasetID: datasetID, DocumentID: "mem-direct", Title: "Direct Note", Snippet: "direct body", Score: 0.78, SessionID: "", SourceEntryIDs: nil, NativeKind: "direct", SourceType: engine.SearchSourceMemory},
	}
	eng.mu.Unlock()

	recallReq, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/recall",
		strings.NewReader(`{"project_id":"`+projectID+`","query":"distilled","limit":10}`))
	check(err)
	recallReq.Header.Set("Content-Type", "application/json")
	recallReq.Header.Set("X-Api-Key", agentToken)
	recallRes, err := httpClient.Do(recallReq)
	check(err)
	rawRecall, err := io.ReadAll(recallRes.Body)
	check(err)
	check(recallRes.Body.Close())
	if recallRes.StatusCode != http.StatusOK {
		t.Fatalf("B3 POST /recall = %d (%s), want 200", recallRes.StatusCode, string(rawRecall))
	}
	var recallWire struct {
		Hits []map[string]any `json:"hits"`
	}
	check(json.Unmarshal(rawRecall, &recallWire))
	if len(recallWire.Hits) != 3 {
		t.Fatalf("B3 /recall hits len = %d, want 3: %s", len(recallWire.Hits), string(rawRecall))
	}
	if recallWire.Hits[0]["document_id"] != "mem-distilled" || recallWire.Hits[1]["document_id"] != "mem-direct" || recallWire.Hits[2]["document_id"] != "rawqa:"+doneEntryID1 {
		t.Fatalf("B3 /recall hits not sorted descending by relevance score: %s", string(rawRecall))
	}
	// Verify source_entry_ids is always a JSON array (never null) and session_id is always present.
	if arr, ok := recallWire.Hits[1]["source_entry_ids"].([]any); !ok || len(arr) != 0 {
		t.Fatalf("B3 /recall empty source_entry_ids should serialize as [], got %#v", recallWire.Hits[1]["source_entry_ids"])
	}
	if _, present := recallWire.Hits[1]["session_id"]; !present || recallWire.Hits[2]["source_type"] != "raw_qa" || recallWire.Hits[2]["native_kind"] != "qa" {
		t.Fatalf("B3 /recall provenance fields missing: %s", string(rawRecall))
	}

	// Arrange engine hits in descending order (mirroring native engine) for /api/search wire parity.
	eng.mu.Lock()
	eng.searchHits = []engine.SearchHit{eng.searchHits[1], eng.searchHits[2], eng.searchHits[0]}
	eng.mu.Unlock()
	searchResp, err := apiClient.Search(ctx, api.SearchRequest{Query: "Distilled", Filter: "all", ProjectID: projectID, Limit: 10, Semantic: true})
	check(err)
	if len(searchResp.SemanticHits) != 3 {
		t.Fatalf("B3 apiClient.Search semantic_hits = %+v, want 3", searchResp.SemanticHits)
	}
	if !(searchResp.SemanticHits[0].Score > searchResp.SemanticHits[1].Score && searchResp.SemanticHits[1].Score > searchResp.SemanticHits[2].Score) {
		t.Fatalf("B3 apiClient.Search scores not descending: %+v", searchResp.SemanticHits)
	}
	h0, h2 := searchResp.SemanticHits[0], searchResp.SemanticHits[2]
	if h0.SessionID != "sess-done" || !slices.Equal(h0.SourceEntryIDs, []string{doneEntryID1}) || h0.NativeKind != "memory" || h0.SourceType != "memory" {
		t.Fatalf("B3 api.SearchHit[0] parity mismatch: %+v", h0)
	}
	if h2.DocumentID != "rawqa:"+doneEntryID1 || h2.SessionID != "sess-done" || h2.AgentID != agentID || h2.UserID != userID ||
		!slices.Equal(h2.SourceEntryIDs, []string{doneEntryID1}) || h2.NativeKind != "qa" || h2.SourceType != "raw_qa" {
		t.Fatalf("B3 api.SearchHit[2] parity/enrichment mismatch: %+v", h2)
	}
	mappedSearch := MapSearchResponse(searchResp, "Distilled", map[string]bool{datasetID: true})
	var rawQASearchItem *Item
	var foundMem bool
	for i := range mappedSearch {
		it := mappedSearch[i]
		if IsRawQA(it) && it.Source == "sess-done" && it.SourceDocument == "rawqa:"+doneEntryID1 {
			copyItem := it
			rawQASearchItem = &copyItem
		}
		if !IsRawQA(it) && it.ID == "mem-distilled" {
			foundMem = true
		}
	}
	if rawQASearchItem == nil || !foundMem {
		t.Fatalf("B3/U1 MapSearchResponse did not classify memory vs raw_qa: %+v", mappedSearch)
	}

	// End-to-end U1 search click: openRawQAResult -> real gateway rawSessionHistory -> qaMatchesRawRecall matches exact QA by EntryID!
	appInst, updates := p1TestApp(t, base, base, tokenFile)
	appInst.Client.HTTP = httpClient
	appInst.Config.Projects = []Project{{ID: projectID, Name: "CUA Project", Dataset: datasetID}}
	check(appInst.openRawQAResult(*rawQASearchItem, appInst.readingLocation()))
	rawPane := appInst.state()
	drainReading(t, updates, func() bool { return !rawPane.Loading && !rawPane.Reading })
	if rawPane.RawRecall == nil || !rawPane.RawRecall.EntryIDs[doneEntryID1] || len(rawPane.RawRecall.ArchiveIDs) != 0 ||
		rawPane.RawRecall.AgentID != agentID || rawPane.RawRecall.UserID != userID {
		t.Fatalf("U1 openRawQAResult recall context mismatch: %+v", rawPane.RawRecall)
	}
	if rawPane.Selected == nil || rawPane.Selected.Detail == nil || len(rawPane.Selected.Detail.QAs) != 2 {
		t.Fatalf("U1 openRawQAResult did not load real session history: selected=%+v err=%q", rawPane.Selected, rawPane.Error)
	}
	if !qaMatchesRawRecall(rawPane.RawRecall, rawPane.Selected.Detail.QAs[0]) || qaMatchesRawRecall(rawPane.RawRecall, rawPane.Selected.Detail.QAs[1]) {
		t.Fatalf("U1 qaMatchesRawRecall failed on real gateway session history: recall=%+v qas=%+v", rawPane.RawRecall, rawPane.Selected.Detail.QAs)
	}

	// --- U1: GET /api/search/recent returns session_items decoded by api.RecentSearchResponse ---
	recentResp, err := apiClient.RecentSearch(ctx, 10)
	check(err)
	if len(recentResp.SessionItems) < 2 {
		t.Fatalf("U1 apiClient.RecentSearch session_items = %+v, want >= 2", recentResp.SessionItems)
	}
	seenSessions := map[string]bool{}
	for _, si := range recentResp.SessionItems {
		if si.DatasetID == datasetID && si.SessionID != "" && si.UserID == userID && si.AgentID == agentID && si.LastActivityAt != "" {
			seenSessions[si.SessionID] = true
		}
	}
	if !seenSessions["sess-deferred"] || !seenSessions["sess-done"] {
		t.Fatalf("U1 RecentSearchResponse.SessionItems missing expected sessions: %+v", recentResp.SessionItems)
	}
	// Verify MapRecentResponse yields sessions even when RecentItems is empty.
	sessionsOnly := MapRecentResponse(api.RecentSearchResponse{SessionItems: recentResp.SessionItems}, map[string]bool{datasetID: true})
	if len(sessionsOnly) < 2 || sessionsOnly[0].Kind != "会话" || sessionsOnly[0].Session == nil || sessionsOnly[0].Session.User != userID {
		t.Fatalf("U1 MapRecentResponse(sessions only) = %+v", sessionsOnly)
	}

	// --- B5: DELETE /api/knowledge/{ds}/{doc} via api.Client.DeleteKnowledgeDocument ---
	check(apiClient.DeleteKnowledgeDocument(ctx, datasetID, "mem-direct"))
	afterDeleteKnowledge, err := apiClient.ListKnowledge(ctx, api.KnowledgePageOptions{ProjectID: projectID, Limit: 10})
	check(err)
	for _, it := range afterDeleteKnowledge.Items {
		if it.DocID == "mem-direct" {
			t.Fatalf("B5 deleted memory mem-direct still present in ListKnowledge: %+v", afterDeleteKnowledge.Items)
		}
	}
	recallAfterDelReq, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/recall",
		strings.NewReader(`{"project_id":"`+projectID+`","query":"distilled","limit":10}`))
	check(err)
	recallAfterDelReq.Header.Set("Content-Type", "application/json")
	recallAfterDelReq.Header.Set("X-Api-Key", agentToken)
	recallAfterDelRes, err := httpClient.Do(recallAfterDelReq)
	check(err)
	rawRecallAfterDel, err := io.ReadAll(recallAfterDelRes.Body)
	check(err)
	check(recallAfterDelRes.Body.Close())
	if recallAfterDelRes.StatusCode != http.StatusOK || strings.Contains(string(rawRecallAfterDel), `"mem-direct"`) {
		t.Fatalf("B5 deleted memory mem-direct still returned by /recall (%d): %s", recallAfterDelRes.StatusCode, string(rawRecallAfterDel))
	}
	if err := apiClient.DeleteKnowledgeDocument(ctx, datasetID, "mem-direct"); err == nil {
		t.Fatal("B5 expected second DeleteKnowledgeDocument to return 404")
	}
}

type bridgeFailureWireEngine struct {
	wireEngine
	extractFn func(context.Context, engine.ExtractRequest) (engine.ExtractResult, error)
}

func (bridgeFailureWireEngine) Ingest(_ context.Context, req engine.IngestRequest) (engine.IngestResult, error) {
	return engine.IngestResult{OK: true, EntryID: "entry-" + req.IdempotencyKey}, nil
}

func (e bridgeFailureWireEngine) Extract(ctx context.Context, req engine.ExtractRequest) (engine.ExtractResult, error) {
	return e.extractFn(ctx, req)
}

func TestGatewayWireParityInboxBridgeTimeoutSleepAndSchemaDiagnostics(t *testing.T) {
	ctx := context.Background()
	check := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	setup := func(t *testing.T, port int, extractFn func(context.Context, engine.ExtractRequest) (engine.ExtractResult, error)) (*domain.Store, *gateway.Server, *api.Client, *http.Client, string, string, string) {
		t.Helper()
		dir := t.TempDir()
		store, err := domain.OpenStore(filepath.Join(dir, "memlane.sqlite3"))
		check(t, err)
		t.Cleanup(func() { check(t, store.Close()) })

		const (
			token     = "wire-parity-bridge-failure-mgmt-token"
			agentKey  = "wire-parity-bridge-failure-agent-key"
			projectID = "memlane"
			datasetID = "memlane-ds"
		)
		tokenFile := filepath.Join(dir, "management.token")
		check(t, os.WriteFile(tokenFile, []byte(token), 0o600))
		check(t, store.UpsertProject(ctx, domain.Project{
			ID: projectID, Name: "memlane", DatasetID: datasetID, DatasetName: "memlane",
			Aliases: []string{filepath.Join(dir, "memlane")}, Status: "verified", DesiredRevision: 1, AutoCapture: true,
		}))
		check(t, store.UpsertAgent(ctx, domain.Agent{
			ID: "pi-agent", Kind: "pi", Name: "pi", DefaultAccess: domain.AccessMaintain,
		}))
		activeGen, err := store.PutGenerationProfile(ctx, domain.GenerationProfile{
			ProfileID: "wire-pi-bridge", Mode: "agent_bridge", BridgeKind: "pi", BridgeProvider: "deepseek", Model: "deepseek-chat",
		})
		check(t, err)
		check(t, store.SetActiveGeneration(ctx, activeGen.ProfileID, activeGen.Revision))

		server, err := gateway.NewServer(gateway.Config{
			Store:                  store,
			Engine:                 bridgeFailureWireEngine{extractFn: extractFn},
			ManagementToken:        token,
			AgentTokens:            map[string]string{"pi-agent": agentKey},
			SessionExtractFallback: time.Hour,
		})
		check(t, err)
		t.Cleanup(func() { check(t, server.Shutdown(context.Background())) })

		baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
		httpClient := &http.Client{Transport: queueTestTransport(server.Handler().ServeHTTP)}
		apiClient, err := api.NewClient(api.Config{
			BaseURL: baseURL, ManagementToken: token, HTTPClient: httpClient,
		})
		check(t, err)
		return store, server, apiClient, httpClient, baseURL, tokenFile, agentKey
	}

	postAgent := func(t *testing.T, httpClient *http.Client, url, agentKey, body string, wantStatus int) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewBufferString(body))
		check(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Api-Key", agentKey)
		res, err := httpClient.Do(req)
		check(t, err)
		raw, err := io.ReadAll(res.Body)
		check(t, err)
		check(t, res.Body.Close())
		if res.StatusCode != wantStatus {
			t.Fatalf("POST %s = %d (%s), want %d", url, res.StatusCode, string(raw), wantStatus)
		}
	}

	t.Run("pi_timeout", func(t *testing.T) {
		_, server, apiClient, httpClient, baseURL, tokenFile, agentKey := setup(t, 61291, func(context.Context, engine.ExtractRequest) (engine.ExtractResult, error) {
			return engine.ExtractResult{}, &engine.EngineError{
				StatusCode: http.StatusGatewayTimeout,
				Code:       "pi_timeout",
			}
		})
		postAgent(t, httpClient, baseURL+"/ingest", agentKey,
			`{"project_id":"memlane","session_id":"sess-timeout","message_id":"msg-timeout","kind":"capture_qa","content":{"question":"为什么超时","answer":"宿主等待模型超时"}}`,
			http.StatusAccepted)
		if worked, err := server.Inbox().ProcessOnce(ctx); err != nil || !worked {
			t.Fatalf("deliver ProcessOnce = (%v, %v), want (true, nil)", worked, err)
		}
		postAgent(t, httpClient, baseURL+"/session-end", agentKey,
			`{"project_id":"memlane","session_id":"sess-timeout"}`,
			http.StatusAccepted)
		if worked, err := server.Inbox().ProcessOnce(ctx); err != nil || !worked {
			t.Fatalf("extract ProcessOnce = (%v, %v), want (true, nil)", worked, err)
		}

		proj, err := apiClient.GetProject(ctx, "memlane")
		check(t, err)
		inbox := proj.Inbox
		if inbox.Failed != 1 || len(inbox.RecentFailures) != 1 {
			t.Fatalf("pi_timeout inbox = %+v, want 1 failure", inbox)
		}
		f := inbox.RecentFailures[0]
		if f.ErrorCode != "pi_timeout" || f.LastError != "pi_timeout" {
			t.Fatalf("pi_timeout failure codes = (ErrorCode=%q LastError=%q), want both pi_timeout", f.ErrorCode, f.LastError)
		}
		if !strings.Contains(f.Summary, "等待模型提炼响应超时") || strings.Contains(f.Summary, "提炼服务连接超时") {
			t.Fatalf("pi_timeout failure.Summary = %q, want 等待模型提炼响应超时 and NOT 提炼服务连接超时", f.Summary)
		}

		// Verify real settings UI never renders contradictory "engine_timeout · pi_timeout".
		a := New(Config{
			ServiceURL:     baseURL,
			ProjectControl: &ProjectControlConfig{URL: baseURL, ManagementTokenFile: tokenFile},
			Projects:       []Project{{ID: "memlane", Name: "memlane", Dataset: "memlane-ds"}},
		}, nil)
		a.Client.HTTP = httpClient
		a.syncSettingsTransport()
		a.access.Loaded = true
		a.access.Next = time.Now().Add(time.Hour)
		a.access.Directory.Projects = []settings.AccessProject{{ID: "memlane", Name: "memlane", Dataset: "memlane-ds"}}
		a.monitor.EngineStatus = "已连接"
		updates := make(chan func(), 64)
		a.Update = func(fn func()) { updates <- fn }
		t.Cleanup(func() { a.cancelAndResetPanes() })

		q := a.settingsController.ProjectQueue(a.access.Directory.Projects[0])
		a.loadProjectQueue(q, a.access.Directory.Projects[0])
		drainReading(t, updates, func() bool { return q.Loaded && !q.Loading })
		q.ShowFailureTech = true
		a.openProjectSettings(0)
		tt := ui.NewTester(a.View, 1200, 1200)
		tt.Frame()
		rendered := strings.Join(tt.Texts(), "\n")
		if !strings.Contains(rendered, "等待模型提炼响应超时") || !strings.Contains(rendered, "pi_timeout") {
			t.Fatalf("UI missing expected pi_timeout presentation; texts=%q", rendered)
		}
		if strings.Contains(rendered, "engine_timeout · pi_timeout") || strings.Contains(rendered, "提炼服务连接超时") {
			t.Fatalf("UI rendered misleading timeout copy; texts=%q", rendered)
		}
	})

	t.Run("pi_sleep_interrupted", func(t *testing.T) {
		store, _, apiClient, _, _, _, _ := setup(t, 61292, func(context.Context, engine.ExtractRequest) (engine.ExtractResult, error) {
			return engine.ExtractResult{OK: true}, nil
		})
		now := domain.NowUTCNS()
		_, err := store.ReserveAndEnqueueCapture(ctx, domain.EnqueueCaptureInput{
			Receipt: domain.CaptureReceipt{
				CaptureKey: "sleep-cap-1", UserID: "user-1", DatasetID: "memlane-ds", SessionID: "sess-sleep",
				MessageID: "msg-sleep", PayloadSHA256: "sha-sleep", EntryType: "capture_qa", Status: "saved",
			},
			Inbox: domain.CaptureInboxItem{
				ID: "task-sleep-1", ProjectID: "memlane", DatasetID: "memlane-ds", AgentID: "pi-agent",
				SessionID: "sess-sleep", MessageID: "msg-sleep", CaptureKey: "sleep-cap-1", Kind: "capture_qa",
				PayloadJSON: `{"question":"休眠中断","answer":"唤醒后应清晰提示"}`,
			},
			Archive: &domain.CaptureArchiveInput{EventAt: now, Title: "休眠中断", DeliveryPurpose: "qa"},
		})
		check(t, err)
		_, err = store.DB().ExecContext(ctx, `UPDATE messages
			SET capture_phase='saved', extract_phase='failed_permanent', extract_attempt_id='att-sleep-1',
				meta_json=json_set(coalesce(meta_json,'{}'),'$.extract_error','pi_sleep_interrupted','$.extract_error_code','pi_sleep_interrupted','$.extract_error_at',?)
			WHERE task_id='task-sleep-1'`, now)
		check(t, err)

		proj, err := apiClient.GetProject(ctx, "memlane")
		check(t, err)
		inbox := proj.Inbox
		if inbox.Failed != 1 || len(inbox.RecentFailures) != 1 {
			t.Fatalf("pi_sleep_interrupted inbox = %+v, want 1 failure", inbox)
		}
		f := inbox.RecentFailures[0]
		if f.ErrorCode != "pi_sleep_interrupted" || f.LastError != "pi_sleep_interrupted" {
			t.Fatalf("pi_sleep_interrupted failure codes = (ErrorCode=%q LastError=%q), want both pi_sleep_interrupted", f.ErrorCode, f.LastError)
		}
		if !strings.Contains(f.Summary, "休眠") {
			t.Fatalf("pi_sleep_interrupted failure.Summary = %q, want summary mentioning 休眠", f.Summary)
		}
		if !strings.Contains(f.NextAction, "已超过自动重试次数") || !strings.Contains(f.NextAction, "一键重试") {
			t.Fatalf("pi_sleep_interrupted failure.NextAction = %q, want exhausted-retry guidance", f.NextAction)
		}
	})

	t.Run("pi_schema_failed_diagnostic_location", func(t *testing.T) {
		_, server, apiClient, httpClient, baseURL, _, agentKey := setup(t, 61293, func(context.Context, engine.ExtractRequest) (engine.ExtractResult, error) {
			return engine.ExtractResult{
				ModelCalls: 2,
				Failure: &engine.ExtractionDiagnostic{
					Group: 1,
					Field: "lessons[0].source_phrases",
					Code:  "pi_schema_failed",
				},
			}, errors.New("pi_schema_failed")
		})
		postAgent(t, httpClient, baseURL+"/ingest", agentKey,
			`{"project_id":"memlane","session_id":"sess-schema","message_id":"msg-schema","kind":"capture_qa","content":{"question":"格式错误","answer":"保留定位字段"}}`,
			http.StatusAccepted)
		if worked, err := server.Inbox().ProcessOnce(ctx); err != nil || !worked {
			t.Fatalf("deliver ProcessOnce = (%v, %v), want (true, nil)", worked, err)
		}
		postAgent(t, httpClient, baseURL+"/session-end", agentKey,
			`{"project_id":"memlane","session_id":"sess-schema"}`,
			http.StatusAccepted)
		if worked, err := server.Inbox().ProcessOnce(ctx); err != nil || !worked {
			t.Fatalf("extract ProcessOnce = (%v, %v), want (true, nil)", worked, err)
		}

		proj, err := apiClient.GetProject(ctx, "memlane")
		check(t, err)
		inbox := proj.Inbox
		if inbox.Failed != 1 || len(inbox.RecentFailures) != 1 {
			t.Fatalf("pi_schema_failed inbox = %+v, want 1 failure", inbox)
		}
		f := inbox.RecentFailures[0]
		if f.ErrorCode != "pi_schema_failed" {
			t.Fatalf("pi_schema_failed ErrorCode = %q, want pi_schema_failed", f.ErrorCode)
		}
		if !strings.Contains(f.LastError, "group 1 lessons[0].source_phrases") {
			t.Fatalf("pi_schema_failed LastError = %q, want group 1 lessons[0].source_phrases preserved", f.LastError)
		}
	})
}

type forgottenDetailWireEngine struct {
	wireEngine
	store *domain.UnifiedStore
}

func (e *forgottenDetailWireEngine) GetItem(ctx context.Context, scope engine.Scope, id string) (engine.Item, error) {
	var title, content string
	err := e.store.Reader().QueryRowContext(ctx,
		`SELECT title, content FROM memories WHERE dataset_id=? AND id=? AND lifecycle_state IN ('active','stale')`,
		scope.DatasetID, id).Scan(&title, &content)
	if errors.Is(err, sql.ErrNoRows) {
		return engine.Item{}, engine.ErrNotFound
	}
	if err != nil {
		return engine.Item{}, err
	}
	return engine.Item{ID: id, DatasetID: scope.DatasetID, Name: title, Label: title, Content: content, MimeType: "text/markdown"}, nil
}

func (e *forgottenDetailWireEngine) Search(ctx context.Context, req engine.SearchRequest) (engine.SearchResult, error) {
	var hits []engine.SearchHit
	for _, scope := range req.Scopes {
		rows, err := e.store.Reader().QueryContext(ctx,
			`SELECT id, dataset_id, title, content FROM memories WHERE dataset_id=? AND lifecycle_state IN ('active','stale')`,
			scope.DatasetID)
		if err != nil {
			return engine.SearchResult{}, err
		}
		for rows.Next() {
			var id, ds, title, content string
			if scanErr := rows.Scan(&id, &ds, &title, &content); scanErr != nil {
				_ = rows.Close()
				return engine.SearchResult{}, scanErr
			}
			if req.Query == "" || strings.Contains(title, req.Query) || strings.Contains(content, req.Query) {
				hits = append(hits, engine.SearchHit{DocumentID: id, DatasetID: ds, Title: title, Snippet: content, SourceType: engine.SearchSourceMemory})
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return engine.SearchResult{}, err
		}
		_ = rows.Close()
	}
	return engine.SearchResult{OK: true, Hits: hits}, nil
}

func TestGatewayWireParityForgottenDetailAndVisibility(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	store, err := domain.OpenUnifiedStore(filepath.Join(dir, "memlane.sqlite3"))
	check(err)
	t.Cleanup(func() { check(store.Close()) })

	check(store.UpsertProject(ctx, domain.Project{ID: "proj-fg-detail", Name: "ForgottenDetailProj", DatasetID: "ds-fg-detail"}, 0))
	const oldBody = "原先默认提炼模型设置为 A，后续已被模型 B 完整替代。"
	check(store.WriteTx(ctx, func(tx *sql.Tx) error {
		_, execErr := tx.ExecContext(ctx, `INSERT INTO memories(id,dataset_id,kind,lifecycle_state,superseded_by_id,lesson_type,state_key,title,content,content_hash,effective_date,recall_total,created_at,updated_at)
 VALUES('mem-new','ds-fg-detail','memory','active',NULL,'state','default-model','默认模型改为 B','现在默认使用模型 B','hash-b','2026-12-05',2,'2026-12-05T00:00:00Z','2026-12-05T00:00:00Z'),
 ('mem-old','ds-fg-detail','memory','superseded','mem-new','state','default-model','旧默认模型 A',?,'hash-a','2026-12-04',1,'2026-12-04T00:00:00Z','2026-12-04T00:00:00Z')`, oldBody)
		return execErr
	}))

	const token = "wire-parity-forgotten-detail-tok-32"
	server, err := gateway.NewServer(gateway.Config{
		Store:           store,
		Engine:          &forgottenDetailWireEngine{store: store},
		ManagementToken: token,
	})
	check(err)
	ts := httptest.NewServer(server.Handler())
	t.Cleanup(func() {
		check(server.Shutdown(context.Background()))
		ts.Close()
	})

	client, err := api.NewClient(api.Config{BaseURL: ts.URL, ManagementToken: token})
	check(err)

	// 1. Dedicated read-only forgotten detail endpoint returns 200 with full body and replacement metadata.
	detail, err := client.GetForgottenMemory(ctx, "proj-fg-detail", "mem-old")
	check(err)
	if detail.ID != "mem-old" || detail.DatasetID != "ds-fg-detail" || detail.Title != "旧默认模型 A" ||
		detail.Content != oldBody || detail.MimeType != "text/markdown" ||
		detail.SupersededBy != "mem-new" || detail.SupersededByTitle != "默认模型改为 B" ||
		detail.EffectiveDate != "2026-12-04" || detail.BytesTotal != len(oldBody) || detail.Truncated {
		t.Fatalf("unexpected forgotten detail from real gateway: %+v", detail)
	}

	// 2. Active knowledge body route MUST still return 404 for superseded memories (CE-02).
	_, err = client.GetKnowledgeDocumentBody(ctx, "ds-fg-detail", "mem-old")
	var apiErr *api.APIError
	if !errors.As(err, &apiErr) || !apiErr.IsNotFound() {
		t.Fatalf("expected 404 from /api/knowledge/.../body for superseded memory, got %v", err)
	}

	// 3. ListKnowledge and Search MUST NOT leak superseded memories.
	knPage, err := client.ListKnowledge(ctx, api.KnowledgePageOptions{ProjectID: "proj-fg-detail", Limit: 20})
	check(err)
	if len(knPage.Items) != 1 || knPage.Items[0].DocID != "mem-new" {
		t.Fatalf("ListKnowledge leaked superseded memory or missed active memory: %+v", knPage.Items)
	}
	searchRes, err := client.Search(ctx, api.SearchRequest{Query: "模型", ProjectID: "proj-fg-detail", Limit: 10, Semantic: true})
	check(err)
	for _, it := range searchRes.Items {
		if it.DocumentID == "mem-old" || it.DocID == "mem-old" {
			t.Fatalf("Search items leaked superseded memory mem-old: %+v", searchRes.Items)
		}
	}
	for _, hit := range searchRes.SemanticHits {
		if hit.DocumentID == "mem-old" {
			t.Fatalf("Search semantic_hits leaked superseded memory mem-old: %+v", searchRes.SemanticHits)
		}
	}
}

type historyFTSWireEngine struct {
	wireEngine
	store *domain.UnifiedStore
}

func (e *historyFTSWireEngine) Search(ctx context.Context, req engine.SearchRequest) (engine.SearchResult, error) {
	exact, words := engine.TokenizeLexical(req.Query)
	terms := append(slices.Clone(exact), words...)
	var matchParts []string
	seen := make(map[string]bool)
	for _, tok := range terms {
		tok = strings.TrimSpace(tok)
		if tok == "" || seen[tok] {
			continue
		}
		seen[tok] = true
		escaped := strings.ReplaceAll(tok, `"`, `""`)
		matchParts = append(matchParts, `"`+escaped+`"`)
	}
	if len(matchParts) == 0 {
		return engine.SearchResult{OK: true}, nil
	}
	ftsQuery := strings.Join(matchParts, " OR ")

	var hits []engine.SearchHit
	seenEntries := make(map[string]bool)
	for _, scope := range req.Scopes {
		rows, err := e.store.Reader().QueryContext(ctx, `
			SELECT q.entry_id, q.dataset_id, q.session_id,
			       coalesce(json_extract(q.meta_json,'$.archive_title'),''),
			       c.content
			FROM search_fts
			JOIN search_chunks c ON c.chunk_rowid = search_fts.rowid
			JOIN messages q ON q.dataset_id = c.dataset_id AND q.row_id = c.message_row_id
			WHERE search_fts MATCH ?
			  AND c.dataset_id = ?
			  AND c.source_kind = 'qa'
			  AND q.kind = 'capture_qa'
			  AND q.archive_state = 'available'
			  AND q.delivery_purpose IN ('qa','archive_only')
			  AND q.auxiliary_kind = ''
			  AND q.entry_id <> ''
			  AND (? = '' OR coalesce(nullif(json_extract(q.meta_json,'$.engine_user_id'),''), q.user_id) = ?
			       OR coalesce(json_extract(q.meta_json,'$.capture_origin'),'') = 'history_import')
			ORDER BY bm25(search_fts) ASC`,
			ftsQuery, scope.DatasetID, scope.UserID, scope.UserID)
		if err != nil {
			return engine.SearchResult{}, err
		}
		for rows.Next() {
			var entryID, ds, sid, title, snippet string
			if scanErr := rows.Scan(&entryID, &ds, &sid, &title, &snippet); scanErr != nil {
				_ = rows.Close()
				return engine.SearchResult{}, scanErr
			}
			key := ds + "\x00" + entryID
			if seenEntries[key] {
				continue
			}
			seenEntries[key] = true
			hits = append(hits, engine.SearchHit{
				DocumentID: "rawqa:" + entryID,
				DatasetID:  ds,
				Title:      title,
				Snippet:    snippet,
				Score:      0.92,
				NativeKind: "qa",
				SourceType: engine.SearchSourceRawQA,
				Metadata: map[string]any{
					"native_kind":      "qa",
					"session_id":       sid,
					"source_entry_ids": []string{entryID},
				},
			})
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return engine.SearchResult{}, err
		}
		_ = rows.Close()
	}
	return engine.SearchResult{OK: true, Hits: hits}, nil
}

func TestGatewayWireParityHistoricalConversationImport(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	writeFile := func(p, body string) {
		t.Helper()
		check(os.MkdirAll(filepath.Dir(p), 0o700))
		check(os.WriteFile(p, []byte(body), 0o600))
	}

	home := t.TempDir()
	projectDir := filepath.Join(home, "work", "memlane-parity")
	unmatchedDir := filepath.Join(home, "work", "unmatched-parity")
	check(os.MkdirAll(projectDir, 0o700))
	check(os.MkdirAll(unmatchedDir, 0o700))

	const (
		codexSessID = "11111111-aaaa-4111-8111-111111111111"
		claudeSess  = "claude-parity-sess"
		piSess      = "pi-parity-sess"
		agyUUID     = "22222222-bbbb-4222-8222-222222222222"
	)

	// 1. Synthetic transcripts across all 4 supported v1 hosts (codex, claude_code, pi, antigravity) + 1 unmatched workspace.
	codexPath := filepath.Join(home, ".codex", "sessions", "2026", "12", "12", "rollout-"+codexSessID+".jsonl")
	writeFile(codexPath, strings.Join([]string{
		`{"type":"session_meta","timestamp":"2026-12-12T08:00:00Z","payload":{"id":"` + codexSessID + `","cwd":"` + projectDir + `","thread_source":"user"}}`,
		`{"timestamp":"2026-12-12T08:01:00Z","type":"event_msg","payload":{"type":"user_message","turn_id":"cx-t1","message":"Explain Codex RolloutWatermarkToken persistence"}}`,
		`{"timestamp":"2026-12-12T08:01:04Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"cx-t1","last_agent_message":"RolloutWatermarkToken persists cursor offsets in ops_records."}}`,
	}, "\n")+"\n")

	claudePath := filepath.Join(home, ".claude", "projects", "-work-memlane-parity", claudeSess+".jsonl")
	writeFile(claudePath, strings.Join([]string{
		`{"type":"user","uuid":"cl-u1","sessionId":"` + claudeSess + `","cwd":"` + projectDir + `","timestamp":"2026-12-12T09:00:00Z","message":{"role":"user","content":"Verify ClaudeSlugCwdCanonicalToken routing"}}`,
		`{"type":"assistant","uuid":"cl-a1","timestamp":"2026-12-12T09:00:03Z","message":{"role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"ClaudeSlugCwdCanonicalToken reads JSONL cwd directly without slug reversal."}]}}`,
	}, "\n")+"\n")

	piPath := filepath.Join(home, ".pi", "agent", "sessions", "parity", "pi-parity.jsonl")
	piInitialLines := []string{
		`{"type":"session","version":3,"id":"` + piSess + `","timestamp":"2026-12-12T10:00:00Z","cwd":"` + projectDir + `"}`,
		`{"type":"message","id":"pi-u1","timestamp":"2026-12-12T10:01:00Z","message":{"role":"user","content":[{"type":"text","text":"Check PiArchiveOnlyDistillZeroToken invariant"}]}}`,
		`{"type":"message","id":"pi-a1","timestamp":"2026-12-12T10:01:02Z","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"PiArchiveOnlyDistillZeroToken guarantees InboxPending stays zero."}]}}`,
	}
	writeFile(piPath, strings.Join(piInitialLines, "\n")+"\n")

	check(os.MkdirAll(filepath.Join(home, ".gemini", "config"), 0o700))
	agyTranscript := filepath.Join(home, ".gemini", "antigravity", "brain", agyUUID, ".system_generated", "logs", "transcript.jsonl")
	writeFile(agyTranscript, strings.Join([]string{
		`{"step_index":1,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-12T11:00:00Z","content":"<USER_REQUEST>\nVerify AntigravityPrefixToken normalization\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\n{\"workspace\":\"` + projectDir + `\"}\n</ADDITIONAL_METADATA>"}`,
		`{"step_index":2,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-12T11:00:05Z","content":"AntigravityPrefixToken normalizes session IDs as antigravity-<uuid>."}`,
	}, "\n")+"\n")

	unmatchedPath := filepath.Join(home, ".claude", "projects", "-work-unmatched-parity", "unmatched.jsonl")
	writeFile(unmatchedPath, strings.Join([]string{
		`{"type":"user","uuid":"un-u1","sessionId":"unmatched-1","cwd":"` + unmatchedDir + `","timestamp":"2026-12-12T11:30:00Z","message":{"role":"user","content":"Unmatched prompt"}}`,
		`{"type":"assistant","uuid":"un-a1","timestamp":"2026-12-12T11:30:02Z","message":{"role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"Unmatched reply"}]}}`,
	}, "\n")+"\n")

	storeDir := t.TempDir()
	store, err := domain.OpenUnifiedStore(filepath.Join(storeDir, "memlane.sqlite3"))
	check(err)
	t.Cleanup(func() { check(store.Close()) })

	check(store.UpsertProject(ctx, domain.Project{
		ID: "proj-parity", Name: "ParityProject", DatasetID: "ds-parity", AutoCapture: true, Aliases: []string{projectDir},
	}))

	// Configure a Pi connection in waiting_session state to verify historical import never spoofs it to healthy.
	const (
		mgmtTok  = "wire-parity-history-import-mgmt-tok-32"
		piKeyTok = "wire-parity-history-import-pi-agent-32"
		mcpTok   = "wire-parity-history-import-mcp-agent-32"
	)
	piProfile := filepath.Join(home, ".pi", "agent")
	piKeyFile := filepath.Join(storeDir, "pi.key")
	writeFile(piKeyFile, piKeyTok)
	_, err = hooks.InstallHostConfig(hooks.InstallOptions{
		Host:       hooks.HostPi,
		ProfileDir: piProfile,
		HomeDir:    home,
		GatewayURL: "http://127.0.0.1:18791",
		KeyFile:    piKeyFile,
		StoreRoot:  storeDir,
		Apply:      true,
	})
	check(err)
	check(store.UpsertAgent(ctx, domain.Agent{
		ID:            "pi",
		Name:          "pi",
		Kind:          agents.HostPi,
		HostProfile:   piProfile,
		KeyFile:       piKeyFile,
		DefaultAccess: domain.AccessMaintain,
	}))
	// Register an MCP agent with UUID PrincipalID to also verify v30_search user filter compatibility.
	check(store.UpsertAgent(ctx, domain.Agent{
		ID:            "mcp-caller",
		Name:          "MCP Caller",
		Kind:          agents.HostClaudeCode,
		PrincipalID:   "33333333-cccc-4333-8333-333333333333",
		DefaultAccess: domain.AccessRead,
	}))

	eng := &historyFTSWireEngine{store: store}
	mcpSrv, err := mcp.NewServer(mcp.Config{Store: store, Engine: eng})
	check(err)

	srv, err := gateway.NewServer(gateway.Config{
		Store:           store,
		Engine:          eng,
		MCPHandler:      mcpSrv.Handler(),
		ManagementToken: mgmtTok,
		AgentTokens:     map[string]string{"pi": piKeyTok, "mcp-caller": mcpTok},
		DiscoveryOptions: agents.DiscoveryOptions{
			Home:     home,
			AppDirs:  []string{},
			LookPath: func(string) (string, error) { return "", os.ErrNotExist },
			Environ:  func(string) string { return "" },
		},
	})
	check(err)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		check(srv.Shutdown(context.Background()))
		ts.Close()
	})

	client, err := api.NewClient(api.Config{BaseURL: ts.URL, ManagementToken: mgmtTok})
	check(err)

	// Step 1: ScanHistoryImports -> 0 DB writes, matched preview counts for all 4 hosts, unmatched workspace preview.
	scan1, err := client.ScanHistoryImports(ctx, wire.HistoryImportScanRequest{})
	check(err)
	if scan1.NewSessions != 4 || scan1.NewQACount != 4 || len(scan1.MatchedProjects) != 1 || len(scan1.MatchedProjects[0].Agents) != 4 {
		t.Fatalf("unexpected initial scan preview across 4 hosts: %+v", scan1)
	}
	if len(scan1.UnmatchedWorkspaces) != 1 || scan1.UnmatchedWorkspaces[0].SessionCount != 1 {
		t.Fatalf("unexpected unmatched workspace preview: %+v", scan1.UnmatchedWorkspaces)
	}
	var msgCount, opsCount int
	check(store.Reader().QueryRowContext(ctx, `SELECT count(*) FROM messages`).Scan(&msgCount))
	check(store.Reader().QueryRowContext(ctx, `SELECT count(*) FROM ops_records WHERE kind='legacy_history'`).Scan(&opsCount))
	if msgCount != 0 || opsCount != 0 {
		t.Fatalf("ScanHistoryImports performed DB writes: messages=%d legacy_history_ops=%d", msgCount, opsCount)
	}

	// Step 2: RunHistoryImport -> 4 sessions imported, InboxPending == 0, /api/connections waiting_session NOT spoofed.
	run1, err := client.RunHistoryImport(ctx, wire.HistoryImportRunRequest{Trigger: "desktop_ui"})
	check(err)
	if run1.Run.Status != domain.HistoryStatusSucceeded || run1.Run.SessionsTouched != 4 || run1.Run.ImportedQACount != 4 {
		t.Fatalf("unexpected RunHistoryImport result: %+v", run1.Run)
	}
	projView, err := client.GetProject(ctx, "proj-parity")
	check(err)
	if projView.Inbox.Pending != 0 || projView.Inbox.Processing != 0 {
		t.Fatalf("archive-only historical import queued inbox distillation work: %+v", projView.Inbox)
	}

	var connResp struct {
		Connections []struct {
			ID      string `json:"instance_id"`
			Kind    string `json:"kind"`
			Status  string `json:"status"`
			Capture *struct {
				State string `json:"state"`
			} `json:"capture"`
		} `json:"connections"`
	}
	check(client.ControlConnections(ctx, true, &connResp))
	foundPiWaiting := false
	for _, c := range connResp.Connections {
		if c.ID == "pi" {
			if c.Capture == nil || c.Capture.State != "waiting_session" {
				t.Fatalf("historical import spoofed pi connection capture state: %+v", c)
			}
			foundPiWaiting = true
		}
	}
	if !foundPiWaiting {
		t.Fatalf("pi connection row missing from /api/connections: %+v", connResp.Connections)
	}

	// Step 3: Re-run RunHistoryImport -> O(1) unchanged skip + 0 duplicates; append a new turn -> incremental resume imports only 1 turn.
	run2, err := client.RunHistoryImport(ctx, wire.HistoryImportRunRequest{ProjectID: "proj-parity"})
	check(err)
	if run2.Run.FilesUnchanged != 4 || run2.Run.ImportedQACount != 0 || run2.Run.DedupSkippedCount != 0 {
		t.Fatalf("expected O(1) fast skip of all 4 unchanged files, got %+v", run2.Run)
	}

	piAppended := append(piInitialLines,
		`{"type":"message","id":"pi-u2","timestamp":"2026-12-12T10:05:00Z","message":{"role":"user","content":[{"type":"text","text":"Verify IncrementalCursorAppendToken resume"}]}}`,
		`{"type":"message","id":"pi-a2","timestamp":"2026-12-12T10:05:03Z","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"IncrementalCursorAppendToken resumes at ResumeByteOffset without duplicating turn 1."}]}}`,
	)
	writeFile(piPath, strings.Join(piAppended, "\n")+"\n")

	run3, err := client.RunHistoryImport(ctx, wire.HistoryImportRunRequest{ProjectID: "proj-parity"})
	check(err)
	if run3.Run.FilesUnchanged != 3 || run3.Run.ImportedQACount != 1 || run3.Run.SessionsTouched != 1 {
		t.Fatalf("expected incremental resume of 1 new turn (3 unchanged files), got %+v", run3.Run)
	}
	check(store.Reader().QueryRowContext(ctx, `SELECT count(*) FROM messages WHERE dataset_id='ds-parity'`).Scan(&msgCount))
	if msgCount != 5 {
		t.Fatalf("total messages in ds-parity = %d, want 5 (zero duplicates)", msgCount)
	}

	// Step 4a: Verify /api/projects/{id}/raw-records & /api/raw-records/session-history.
	rawPage, err := client.ListRawRecords(ctx, api.RawRecordsOptions{ProjectID: "proj-parity", Limit: 20})
	check(err)
	if len(rawPage.Items) != 4 {
		t.Fatalf("ListRawRecords items = %d, want 4: %+v", len(rawPage.Items), rawPage.Items)
	}
	var histPage map[string]any
	check(client.ControlSessionHistory(ctx, "ds-parity", "antigravity-"+agyUUID, domain.HistoryLocalUserID, agents.HostAntigravity, "", 0, 0, 20, &histPage))
	qasRaw, _ := histPage["qas"].([]any)
	if len(qasRaw) != 1 {
		t.Fatalf("expected 1 QA in antigravity session-history, got %+v", histPage)
	}
	qa0, _ := qasRaw[0].(map[string]any)
	if ms, _ := qa0["manual_extract_state"].(string); ms != "" {
		t.Fatalf("imported QA exposed manual_extract_state=%q, want empty", ms)
	}

	// Step 4b: Verify POST /api/search (⌘K Semantic:true FTS5 rawqa: hit with SessionID / AgentID / UserID jump fields).
	searchOut, err := client.Search(ctx, api.SearchRequest{
		Query:     "IncrementalCursorAppendToken",
		ProjectID: "proj-parity",
		Limit:     10,
		Semantic:  true,
	})
	check(err)
	foundRawQAHit := false
	for _, hit := range searchOut.SemanticHits {
		if strings.HasPrefix(hit.DocumentID, "rawqa:lh_") &&
			hit.SessionID == piSess && hit.AgentID == "pi" && hit.UserID == "pi" {
			foundRawQAHit = true
		}
	}
	if !foundRawQAHit {
		t.Fatalf("POST /api/search missed enriched rawqa:lh_ hit with jump fields: %+v", searchOut.SemanticHits)
	}

	// Step 4c: Verify MCP recall (raw_qa) & MCP read_archive across imported historical sessions.
	callMCP := func(name string, args map[string]any) string {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params":  map[string]any{"name": name, "arguments": args},
		})
		req, rErr := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/mcp", bytes.NewReader(payload))
		check(rErr)
		req.Header.Set("X-Api-Key", mcpTok)
		req.Header.Set("Content-Type", "application/json")
		res, dErr := ts.Client().Do(req)
		check(dErr)
		raw, _ := io.ReadAll(res.Body)
		check(res.Body.Close())
		var reply struct {
			Result struct {
				IsError bool `json:"isError"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		check(json.Unmarshal(raw, &reply))
		if reply.Result.IsError || len(reply.Result.Content) == 0 {
			t.Fatalf("MCP %s error: %s", name, raw)
		}
		return reply.Result.Content[0].Text
	}

	recallJSON := callMCP("recall", map[string]any{
		"project_id": "proj-parity",
		"query":      "ClaudeSlugCwdCanonicalToken",
	})
	if !strings.Contains(recallJSON, `"raw_qa"`) || !strings.Contains(recallJSON, `"rawqa:lh_`) || !strings.Contains(recallJSON, claudeSess) {
		t.Fatalf("MCP recall missed historical Claude raw_qa hit: %s", recallJSON)
	}

	archiveJSON := callMCP("read_archive", map[string]any{
		"project_id": "proj-parity",
		"session_id": codexSessID,
	})
	if !strings.Contains(archiveJSON, "RolloutWatermarkToken") {
		t.Fatalf("MCP read_archive missed historical Codex session turn: %s", archiveJSON)
	}

	// Step 5: Verify IncludeToolTraces backfill & GetHistoryImportStatus wire parity.
	runTrace, err := client.RunHistoryImport(ctx, wire.HistoryImportRunRequest{
		ProjectID:         "proj-parity",
		IncludeToolTraces: true,
	})
	check(err)
	if !runTrace.Run.IncludeToolTraces || runTrace.Run.ImportedQACount != 0 || runTrace.Run.DedupSkippedCount < 5 {
		t.Fatalf("expected QA dedup during IncludeToolTraces backfill run, got %+v", runTrace.Run)
	}

	statusOut, err := client.GetHistoryImportStatus(ctx, "proj-parity")
	check(err)
	if statusOut.Running || statusOut.ProjectID != "proj-parity" || statusOut.WatermarkCount != 4 || len(statusOut.LatestRuns) < 3 {
		t.Fatalf("unexpected GetHistoryImportStatus response: %+v", statusOut)
	}
	foundTraceFlaggedRun := false
	for _, runSummary := range statusOut.LatestRuns {
		if runSummary.RunID == runTrace.Run.RunID && runSummary.IncludeToolTraces {
			foundTraceFlaggedRun = true
		}
	}
	if !foundTraceFlaggedRun {
		t.Fatalf("GetHistoryImportStatus lost persisted IncludeToolTraces=true on run %s: %+v", runTrace.Run.RunID, statusOut.LatestRuns)
	}
}

func TestGatewayWireParityAsyncHistoryImportMultiProject(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	home := t.TempDir()
	wsA := filepath.Join(home, "work", "proj-a")
	wsB := filepath.Join(home, "work", "proj-b")
	wsC := filepath.Join(home, "work", "proj-c")
	wsZero := filepath.Join(home, "work", "proj-zero")
	for _, dir := range []string{wsA, wsB, wsC, wsZero} {
		check(os.MkdirAll(dir, 0o700))
	}

	// Seed Codex JSONL sessions for proj-a, proj-b, and proj-c (proj-zero has 0 sessions).
	writeCodexSess := func(dir, name, sessID, cwd, q, a string) {
		t.Helper()
		check(os.MkdirAll(dir, 0o700))
		lines := []string{
			fmt.Sprintf(`{"type":"session_meta","timestamp":"2026-12-13T01:00:00Z","payload":{"id":%q,"cwd":%q}}`, sessID, cwd),
			fmt.Sprintf(`{"type":"event_msg","timestamp":"2026-12-13T01:00:01Z","payload":{"type":"user_message","turn_id":"t1","message":%q}}`, q),
			fmt.Sprintf(`{"type":"event_msg","timestamp":"2026-12-13T01:00:02Z","payload":{"type":"task_complete","turn_id":"t1","last_agent_message":%q}}`, a),
		}
		check(os.WriteFile(filepath.Join(dir, name), []byte(strings.Join(lines, "\n")+"\n"), 0o600))
	}
	sessDir := filepath.Join(home, ".codex", "sessions", "2026", "12", "13")
	writeCodexSess(sessDir, "rollout-a.jsonl", "aaaaaaaa-1111-4111-8111-111111111111", wsA, "Question for A", "Answer for A")
	writeCodexSess(sessDir, "rollout-b.jsonl", "bbbbbbbb-2222-4222-8222-222222222222", wsB, "Question for B", "Answer for B")
	writeCodexSess(sessDir, "rollout-c.jsonl", "cccccccc-3333-4333-8333-333333333333", wsC, "Question for C", "Answer for C")

	store, err := domain.OpenStore(filepath.Join(t.TempDir(), "memlane.sqlite3"))
	check(err)
	t.Cleanup(func() { check(store.Close()) })

	projA := domain.Project{ID: "proj-a", Name: "Proj A", DatasetID: "11111111-1111-4111-8111-aaaaaaaaaaaa", Aliases: []string{wsA}}
	projB := domain.Project{ID: "proj-b", Name: "Proj B", DatasetID: "22222222-2222-4222-8222-bbbbbbbbbbbb", Aliases: []string{wsB}}
	projC := domain.Project{ID: "proj-c", Name: "Proj C", DatasetID: "33333333-3333-4333-8333-cccccccccccc", Aliases: []string{wsC}}
	projZero := domain.Project{ID: "proj-zero", Name: "Proj Zero", DatasetID: "44444444-4444-4444-8444-dddddddddddd", Aliases: []string{wsZero}}
	for _, p := range []domain.Project{projA, projB, projC, projZero} {
		check(store.UpsertProject(ctx, p))
	}

	const token = "wire-parity-async-history-import-token-32"
	server, err := gateway.NewServer(gateway.Config{
		Store:           store,
		Engine:          wireEngine{},
		ManagementToken: token,
		DiscoveryOptions: agents.DiscoveryOptions{
			Home:    home,
			Environ: func(string) string { return "" },
		},
	})
	check(err)
	t.Cleanup(func() { check(server.Shutdown(context.Background())) })

	const base = "http://127.0.0.1:61258"
	httpClient := &http.Client{Transport: queueTestTransport(server.Handler().ServeHTTP)}
	client, err := api.NewClient(api.Config{BaseURL: base, ManagementToken: token, HTTPClient: httpClient})
	check(err)

	// Wire parity contract: POST /api/projects must decode directly into flat settings.AccessProject with non-empty ID & Dataset.
	wsCreated := filepath.Join(home, "work", "proj-created-wire")
	check(os.MkdirAll(wsCreated, 0o700))
	var dirBefore settings.AccessDirectory
	check(client.ControlProjects(ctx, &dirBefore))
	var createdProj settings.AccessProject
	check(client.ControlCreateProject(ctx, dirBefore.Revision, "Proj Created", wsCreated, "", nil, &createdProj))
	if strings.TrimSpace(createdProj.ID) == "" || strings.TrimSpace(createdProj.Dataset) == "" {
		t.Fatalf("expected flat POST /api/projects response to decode into settings.AccessProject with ID & Dataset, got %+v", createdProj)
	}

	// R1-02: Explicit empty project_ids, blank entry, protected common, and unknown project ID must be rejected synchronously.
	assertStatus := func(req wire.HistoryImportRunRequest, wantStatus int) {
		t.Helper()
		_, err := client.RunHistoryImport(ctx, req)
		if err == nil {
			t.Fatalf("expected HTTP %d for req=%+v, got nil", wantStatus, req)
		}
		var apiErr *api.APIError
		if !errors.As(err, &apiErr) || apiErr.Status != wantStatus {
			t.Fatalf("expected HTTP %d for req=%+v, got %v", wantStatus, req, err)
		}
	}
	assertStatus(wire.HistoryImportRunRequest{ProjectIDs: []string{""}, Async: true}, http.StatusBadRequest)
	assertStatus(wire.HistoryImportRunRequest{ProjectIDs: []string{domain.DefaultCommonID}, Async: true}, http.StatusForbidden)
	assertStatus(wire.HistoryImportRunRequest{ProjectIDs: []string{"proj-missing"}, Async: true}, http.StatusNotFound)
	// Also test raw JSON {"project_ids":[],"async":true} directly.
	rawReq, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/history-imports", strings.NewReader(`{"project_ids":[],"async":true}`))
	check(err)
	rawReq.Header.Set("Authorization", "Bearer "+token)
	rawReq.Header.Set("Content-Type", "application/json")
	rawResp, err := httpClient.Do(rawReq)
	check(err)
	_ = rawResp.Body.Close()
	if rawResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected HTTP 400 for explicit empty project_ids [], got %d", rawResp.StatusCode)
	}

	// Start async import restricted to [proj-a, proj-b, proj-zero].
	runResp, err := client.RunHistoryImport(ctx, wire.HistoryImportRunRequest{
		ProjectIDs: []string{projA.ID, projB.ID, projZero.ID},
		Async:      true,
		Trigger:    "onboarding",
	})
	check(err)
	if !runResp.Accepted || runResp.Run.Status != "running" || runResp.Run.RunID == "" {
		t.Fatalf("expected Accepted=true & running status, got %+v", runResp)
	}

	// Poll status until finished.
	var finalStatus wire.HistoryImportStatusResponse
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		st, err := client.GetHistoryImportStatus(ctx, "")
		check(err)
		if !st.Running {
			finalStatus = st
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if finalStatus.Running || len(finalStatus.LatestRuns) == 0 {
		t.Fatalf("async history import did not finish in time: %+v", finalStatus)
	}
	var matchedRun *wire.HistoryImportRunSummary
	for i := range finalStatus.LatestRuns {
		if finalStatus.LatestRuns[i].RunID == runResp.Run.RunID {
			r := finalStatus.LatestRuns[i]
			matchedRun = &r
			break
		}
	}
	if matchedRun == nil || matchedRun.Status != "succeeded" {
		t.Fatalf("expected succeeded run %s, got %+v", runResp.Run.RunID, finalStatus.LatestRuns)
	}
	if matchedRun.ImportedQACount != 2 || matchedRun.SessionsTouched != 2 {
		t.Fatalf("expected 2 sessions / 2 QA imported for [proj-a, proj-b, proj-zero], got %+v", matchedRun)
	}

	// R1-04: Single-project status for proj-zero (0 new records in multi-project run) must still return this run
	// AND carry per-project breakdown so proj-zero sees 0 imported (not global 2).
	stZero, err := client.GetHistoryImportStatus(ctx, projZero.ID)
	check(err)
	var zeroRun *wire.HistoryImportRunSummary
	for i := range stZero.LatestRuns {
		if stZero.LatestRuns[i].RunID == runResp.Run.RunID {
			r := stZero.LatestRuns[i]
			zeroRun = &r
			break
		}
	}
	if zeroRun == nil {
		t.Fatalf("expected single-project status for zero-new proj-zero to include run %s, got %+v", runResp.Run.RunID, stZero.LatestRuns)
	}
	foundZeroProjRes := false
	for _, pr := range zeroRun.Projects {
		if pr.ProjectID == projZero.ID {
			foundZeroProjRes = true
			if pr.ImportedQACount != 0 || pr.SessionsTouched != 0 {
				t.Fatalf("expected zero counts for proj-zero breakdown, got %+v", pr)
			}
		}
	}
	if !foundZeroProjRes {
		t.Fatalf("expected per-project breakdown for proj-zero in run.Projects, got %+v", zeroRun.Projects)
	}

	// Verify proj-c (not in ProjectIDs) has ZERO imported records and does NOT see this run!
	stC, err := client.GetHistoryImportStatus(ctx, projC.ID)
	check(err)
	if stC.WatermarkCount != 0 || len(stC.LatestRuns) != 0 {
		t.Fatalf("expected zero watermarks and zero runs for excluded proj-c, got %+v", stC)
	}
	var countC int
	check(store.Reader().QueryRowContext(ctx, `SELECT count(*) FROM messages WHERE dataset_id=?`, projC.DatasetID).Scan(&countC))
	if countC != 0 {
		t.Fatalf("expected zero messages in excluded proj-c, got %d", countC)
	}
}

func TestGatewayWireParityStep1RecallAdoptionAndSessionRecalls(t *testing.T) {
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	dir := t.TempDir()
	store, err := domain.OpenStore(filepath.Join(dir, "memlane.sqlite3"))
	check(err)
	t.Cleanup(func() { check(store.Close()) })

	const (
		token       = "wire-parity-step1-recall-adoption-token"
		projectID   = "proj-step1"
		datasetID   = "proj-step1-ds"
		otherProjDS = "other-step1-ds"
		commonDS    = "common-step1-ds"
		agentID     = "codex-step1"
		userID      = "owner-step1"
		sessionID   = "sess-step1-1"
		prevSessID  = "sess-step1-prev"
	)
	tokenFile := filepath.Join(dir, "management.token")
	check(os.WriteFile(tokenFile, []byte(token), 0o600))

	check(store.UpsertProject(ctx, domain.Project{
		ID: projectID, Name: "Step1Proj", DatasetID: datasetID, DatasetName: "step1",
		Aliases: []string{filepath.Join(dir, "repo")}, Status: "verified", DesiredRevision: 1, AutoCapture: true,
	}))
	check(store.UpsertProject(ctx, domain.Project{
		ID: "other-step1", Name: "OtherProj", DatasetID: otherProjDS, DatasetName: "other",
		Aliases: []string{filepath.Join(dir, "other")}, Status: "verified", DesiredRevision: 1, AutoCapture: true,
	}))
	check(store.UpsertCommonConfig(ctx, domain.CommonConfig{
		ID: "common", Name: "Common", DatasetID: commonDS, Status: "verified", DesiredRevision: 1,
	}))
	check(store.UpsertAgent(ctx, domain.Agent{
		ID: agentID, Kind: "codex", Name: "Codex", DefaultAccess: domain.AccessMaintain,
	}))

	// Seed memories: anchored, conceptual, superseded (older than 35 newer forgotten items),
	// soft-deleted, common, and unrelated other-project memory.
	_, err = store.Writer().ExecContext(ctx, `INSERT INTO memories(id,dataset_id,kind,title,content,content_hash,code_anchors_json,lifecycle_state,meta_json,created_at,updated_at,effective_date,sort_ts_desc_key)
		VALUES
		('mem-anchored','proj-step1-ds','memory','锚点记忆标题','详细说明位于 core/gateway/hooks.go 尾部。','h1','[]','active','{}','2026-12-15T01:00:00Z','2026-12-15T01:00:00Z','2026-12-15',1000),
		('mem-concept','proj-step1-ds','memory','纯概念约定','所有对外接口必须返回脱敏错误码。','h2','[]','active','{}','2026-12-15T01:00:00Z','2026-12-15T01:00:00Z','2026-12-15',1001),
		('mem-old','proj-step1-ds','memory','已换版旧记忆','旧版流程说明','h3','[]','superseded','{}','2026-12-10T01:00:00Z','2026-12-10T01:00:00Z','2026-12-10',9999),
		('mem-deleted','proj-step1-ds','memory','机密已删除标题','不可泄露正文','h5','[]','deleted','{}','2026-12-14T01:00:00Z','2026-12-14T01:00:00Z','2026-12-14',1002),
		('mem-common','common-step1-ds','common','通用规范','通用记忆里提到 core/gateway/hooks.go 不统计单仓采纳。','h4','[]','active','{}','2026-12-15T01:00:00Z','2026-12-15T01:00:00Z','2026-12-15',1003),
		('mem-other','other-step1-ds','memory','他仓机密记忆','不应跨仓泄露','h6','[]','active','{}','2026-12-15T01:00:00Z','2026-12-15T01:00:00Z','2026-12-15',1004)`)
	check(err)
	// Seed 35 newer superseded memories so mem-old (sort_ts_desc_key=9999) falls off page 1 (limit 30).
	for idx := range 35 {
		_, err = store.Writer().ExecContext(ctx, `INSERT INTO memories(id,dataset_id,kind,title,content,content_hash,code_anchors_json,lifecycle_state,meta_json,created_at,updated_at,effective_date,sort_ts_desc_key)
			VALUES(?,?,?,?,?,'hf','[]','superseded','{}','2026-12-14T01:00:00Z','2026-12-14T01:00:00Z','2026-12-14',?)`,
			fmt.Sprintf("mem-newer-old-%02d", idx), datasetID, "memory", fmt.Sprintf("较新遗忘记忆 %02d", idx), "body", int64(100+idx))
		check(err)
	}

	// Seed archived session QAs: current session + previous session referenced by rawqa hit.
	now := time.Date(2026, 12, 15, 2, 0, 0, 0, time.UTC)
	_, err = store.ReserveAndEnqueueCapture(ctx, domain.EnqueueCaptureInput{
		Receipt: domain.CaptureReceipt{
			CaptureKey: "qa-step1-prev", UserID: userID, DatasetID: datasetID, SessionID: prevSessID,
			MessageID: "qa-step1-prev", PayloadSHA256: "qa-step1-prev", EntryType: "capture_qa", Status: "pending",
		},
		Inbox: domain.CaptureInboxItem{
			ID: "qa-step1-prev", ProjectID: projectID, DatasetID: datasetID, AgentID: agentID,
			SessionID: prevSessID, MessageID: "qa-step1-prev", CaptureKey: "qa-step1-prev", Kind: "capture_qa",
			PayloadJSON: `{"question":"历史会话问题","answer":"历史会话回答"}`,
		},
		Archive: &domain.CaptureArchiveInput{
			EventAt: domain.FormatUTCNS(now.Add(-time.Hour)), Title: "历史会话问题", DeliveryPurpose: "qa",
		},
	})
	check(err)
	const prevEntryID = "prev-entry-1"
	_, err = store.Writer().ExecContext(ctx, `UPDATE messages SET entry_id=? WHERE dataset_id=? AND session_id=? AND kind='capture_qa'`, prevEntryID, datasetID, prevSessID)
	check(err)

	_, err = store.ReserveAndEnqueueCapture(ctx, domain.EnqueueCaptureInput{
		Receipt: domain.CaptureReceipt{
			CaptureKey: "qa-step1-1", UserID: userID, DatasetID: datasetID, SessionID: sessionID,
			MessageID: "qa-step1-1", PayloadSHA256: "qa-step1-1", EntryType: "capture_qa", Status: "pending",
		},
		Inbox: domain.CaptureInboxItem{
			ID: "qa-step1-1", ProjectID: projectID, DatasetID: datasetID, AgentID: agentID,
			SessionID: sessionID, MessageID: "qa-step1-1", CaptureKey: "qa-step1-1", Kind: "capture_qa",
			PayloadJSON: `{"question":"检查召回与采纳链路","answer":"已核对完成"}`,
		},
		Archive: &domain.CaptureArchiveInput{
			EventAt: domain.FormatUTCNS(now), Title: "检查召回与采纳链路", DeliveryPurpose: "qa",
		},
	})
	check(err)
	check(store.UpsertCatalogSyncState(ctx, domain.CatalogSyncState{DatasetID: datasetID, CatalogVersion: "step1-v1"}))

	// Record session-bound recall events:
	// - ev-s1-1 with HistoryLocalUserID (verifies imported-session continuation compatibility)
	// - ev-s1-2 with scope_id="" containing common + rawqa + deleted + cross-project mem-other (must filter mem-other!)
	// - ev-legacy-no-session without session_id (must NOT leak into session_recalls)
	_, err = store.RecordRecallQuery(ctx, domain.RecallEventInput{
		AgentID: agentID, EventID: "ev-s1-1", Channel: "automatic",
		ProjectDatasetID: datasetID, SessionID: sessionID, UserID: domain.HistoryLocalUserID,
		Hits: []domain.RecallHit{
			{DatasetID: datasetID, DocumentID: "mem-anchored"},
			{DatasetID: datasetID, DocumentID: "mem-old"},
		},
	})
	check(err)
	_, err = store.RecordRecallQuery(ctx, domain.RecallEventInput{
		AgentID: agentID, EventID: "ev-s1-2", Channel: "automatic",
		SessionID: sessionID, UserID: userID,
		Hits: []domain.RecallHit{
			{DatasetID: datasetID, DocumentID: "mem-anchored"},
			{DatasetID: datasetID, DocumentID: "mem-deleted"},
			{DatasetID: commonDS, DocumentID: "mem-common"},
			{DatasetID: otherProjDS, DocumentID: "mem-other"},
			{DatasetID: datasetID, DocumentID: "rawqa:" + prevEntryID},
		},
	})
	check(err)
	_, err = store.RecordRecallQuery(ctx, domain.RecallEventInput{
		AgentID: agentID, EventID: "ev-legacy-no-session", Channel: "explicit",
		Hits: []domain.RecallHit{
			{DatasetID: datasetID, DocumentID: "mem-anchored"},
			{DatasetID: datasetID, DocumentID: "mem-concept"},
			{DatasetID: commonDS, DocumentID: "mem-common"},
		},
	})
	check(err)

	// Credit read on ev-s1-1 and edit on ev-s1-2 -> cross-event merge must upgrade mem-anchored to "edit".
	_, err = store.RecordMemoryAnchorAdoption(ctx, domain.AnchorAdoptionInput{
		DatasetID: datasetID, DocumentID: "mem-anchored", AgentID: agentID, EventID: "ev-s1-1",
		AddSession: true, AddRead: true, AdoptedAt: "2026-12-15T02:01:00.000000Z",
	})
	check(err)
	_, err = store.RecordMemoryAnchorAdoption(ctx, domain.AnchorAdoptionInput{
		DatasetID: datasetID, DocumentID: "mem-anchored", AgentID: agentID, EventID: "ev-s1-2",
		AddEdit: true, AdoptedAt: "2026-12-15T02:02:00.000000Z",
	})
	check(err)

	server, err := gateway.NewServer(gateway.Config{
		Store: store, Engine: wireEngine{}, ManagementToken: token,
	})
	check(err)
	t.Cleanup(func() { check(server.Shutdown(context.Background())) })

	const gatewayURL = "http://127.0.0.1:61291"
	httpClient := &http.Client{Transport: queueTestTransport(server.Handler().ServeHTTP)}
	control := ProjectControlClient{
		Config: settings.ProjectControlConfig{URL: gatewayURL, ManagementTokenFile: tokenFile},
		HTTP:   httpClient,
	}

	// 1. Wire parity: GET /api/knowledge/recalls decodes new fields and marks DetailLoaded.
	anchoredStats, err := control.knowledgeRecall(ctx, Item{ID: "mem-anchored", Dataset: datasetID, Kind: "知识"})
	check(err)
	if !anchoredStats.DetailLoaded || anchoredStats.Count != 3 || anchoredStats.AutoCount != 2 || anchoredStats.ExplicitCount != 1 ||
		!anchoredStats.HasFileAnchors || anchoredStats.AdoptedSessions != 1 || anchoredStats.AdoptedReads != 1 ||
		anchoredStats.AdoptedEdits != 1 || anchoredStats.LastAdoptedAt != "2026-12-15T02:02:00.000000Z" {
		t.Fatalf("anchored knowledgeRecall parity mismatch: %+v", anchoredStats)
	}
	conceptStats, err := control.knowledgeRecall(ctx, Item{ID: "mem-concept", Dataset: datasetID, Kind: "知识"})
	check(err)
	if !conceptStats.DetailLoaded || conceptStats.Count != 1 || conceptStats.HasFileAnchors || conceptStats.AdoptedSessions != 0 {
		t.Fatalf("concept knowledgeRecall parity mismatch: %+v", conceptStats)
	}
	commonStats, err := control.knowledgeRecall(ctx, Item{ID: "mem-common", Dataset: commonDS, Kind: "知识"})
	check(err)
	if !commonStats.DetailLoaded || commonStats.Count != 2 || commonStats.HasFileAnchors || commonStats.AdoptedSessions != 0 {
		t.Fatalf("common knowledgeRecall parity mismatch: %+v", commonStats)
	}
	// List-card stats without DetailLoaded must NOT emit false negative anchor message.
	_, listTip := knowledgeCardRecall(Item{ID: "mem-anchored", Dataset: datasetID, Kind: "知识", RecallStats: &KnowledgeRecallStats{Count: 3}})
	if strings.Contains(listTip, "不含单仓文件路径锚点") {
		t.Fatalf("unloaded list-card tooltip falsely claimed no file anchors: %q", listTip)
	}
	_, loadedConceptTip := knowledgeCardRecall(Item{ID: "mem-concept", Dataset: datasetID, Kind: "知识", RecallStats: conceptStats})
	if !strings.Contains(loadedConceptTip, "不含单仓文件路径锚点") {
		t.Fatalf("loaded concept tooltip missing anchor note: %q", loadedConceptTip)
	}

	// 2. Wire parity: GET /api/raw-records/session-history decodes deduplicated session_recalls.
	sessItem := Item{
		ID: sessionID, Dataset: datasetID, Kind: "会话",
		Session: &Session{ID: sessionID, Dataset: datasetID, User: userID, Agent: agentID, ArchiveBacked: true},
	}
	histPage, err := control.rawSessionHistory(ctx, sessItem, 0, 0)
	check(err)
	if len(histPage.SessionRecalls) != 5 {
		t.Fatalf("session_recalls len = %d, want 5 (deduped, including common/deleted/rawqa, excluding other-proj & legacy): %+v", len(histPage.SessionRecalls), histPage.SessionRecalls)
	}
	byDoc := map[string]api.SessionRecallHit{}
	for _, h := range histPage.SessionRecalls {
		byDoc[h.DocumentID] = h
	}
	if h := byDoc["mem-anchored"]; h.HitKind != "memory" || h.Title != "锚点记忆标题" || h.LifecycleState != "active" || h.AdoptionStatus != "edit" {
		t.Fatalf("mem-anchored session recall = %+v", h)
	}
	if h := byDoc["mem-old"]; h.HitKind != "memory" || h.Title != "已换版旧记忆" || h.LifecycleState != "superseded" || h.AdoptionStatus != "none" {
		t.Fatalf("mem-old session recall = %+v", h)
	}
	if h := byDoc["mem-deleted"]; h.HitKind != "memory" || h.Title != "" || h.LifecycleState != "deleted" {
		t.Fatalf("mem-deleted must sanitize title and mark deleted: %+v", h)
	}
	if h := byDoc["mem-common"]; h.HitKind != "memory" || h.DatasetID != commonDS || h.Title != "通用规范" {
		t.Fatalf("mem-common session recall = %+v", h)
	}
	if h := byDoc["rawqa:"+prevEntryID]; h.HitKind != "raw_qa" || h.SessionID != prevSessID || h.EntryID != prevEntryID || h.ArchiveID == "" {
		t.Fatalf("rawqa session recall missing target session identity: %+v", h)
	}
	if _, leaked := byDoc["mem-other"]; leaked {
		t.Fatalf("cross-project memory leaked into session_recalls: %+v", histPage.SessionRecalls)
	}
	if _, leaked := byDoc["mem-concept"]; leaked {
		t.Fatalf("legacy recall without session_id leaked into session_recalls: %+v", histPage.SessionRecalls)
	}

	// 3. UI verification: memory detail recall chip + session detail recalls round-trips.
	anchoredItem := Item{ID: "mem-anchored", Dataset: datasetID, Kind: "知识", RecallStats: anchoredStats}
	ttChip := ui.NewTester(func(c *ui.Context) {
		ui.Row(c).Gap(8).Children(func() { knowledgeRecallLabel(c, anchoredItem) })
	}, 600, 80)
	ttChip.Frame()
	if !ttChip.HasText("召回 3") || !ttChip.HasText("· 1 场会话用到") {
		t.Fatalf("memory detail recall chip missing adoption subtext: %v", ttChip.Texts())
	}
	conceptItem := Item{ID: "mem-concept", Dataset: datasetID, Kind: "知识", RecallStats: conceptStats}
	ttConcept := ui.NewTester(func(c *ui.Context) {
		ui.Row(c).Gap(8).Children(func() { knowledgeRecallLabel(c, conceptItem) })
	}, 600, 80)
	ttConcept.Frame()
	if !ttConcept.HasText("召回 1") || ttConcept.HasText("场会话用到") {
		t.Fatalf("concept memory recall chip should not show adoption subtext: %v", ttConcept.Texts())
	}

	a := New(Config{
		ServiceURL:     gatewayURL,
		ProjectControl: &ProjectControlConfig{URL: gatewayURL, ManagementTokenFile: tokenFile},
		Projects:       []Project{{ID: projectID, Name: "Step1Proj", Path: filepath.Join(dir, "repo"), Dataset: datasetID}},
		Common:         []Project{{ID: "common", Name: "Common", Dataset: commonDS}},
	}, nil)
	a.Client.HTTP = httpClient
	a.syncSettingsTransport()
	a.access.Loaded = true
	a.access.Next = time.Now().Add(time.Hour)
	a.monitor.EngineStatus = "已连接"
	updates := make(chan func(), 128)
	a.Update = func(fn func()) { updates <- fn }
	t.Cleanup(func() { a.cancelAndResetPanes() })

	a.navigateKind("知识", 0, "原始记录")
	s := a.state()
	drainReading(t, updates, func() bool {
		return s.Loaded && !s.Loading && !s.Reading && s.Selected != nil && s.Selected.ID == sessionID && s.SourcePage != nil
	})
	tt := ui.NewTester(a.View, 1200, 820)
	tt.Frame()
	const wantRecallTab = "召回 5 条记忆"
	if !tt.HasText(wantRecallTab) || !tt.HasText("读取文档") {
		t.Fatalf("session detail missing recall/doc-reads tabs %q; texts=%v", wantRecallTab, tt.Texts())
	}
	clickProjectUI(t, tt, "读取文档")
	if !tt.HasText("没有读取项目文档") {
		t.Fatalf("session detail doc-reads tab missing empty reads notice; texts=%v", tt.Texts())
	}
	clickProjectUI(t, tt, wantRecallTab)
	for _, wantText := range []string{"锚点记忆标题", "已换版旧记忆", "已入遗忘盒子", "已删除记忆", "通用规范", "历史问答片段"} {
		if !tt.HasText(wantText) {
			t.Fatalf("session recalls tab missing %q; texts=%v", wantText, tt.Texts())
		}
	}
	if _, ok := tt.Find("召回记忆说明"); !ok {
		t.Fatalf("session recalls tab missing info icon 召回记忆说明")
	}
	for _, retired := range []string{"被用到", "未用到", "改过它提到的文件", "读过它提到的文件"} {
		if tt.HasText(retired) {
			t.Fatalf("session recalls tab still rendered retired adoption text %q: %v", retired, tt.Texts())
		}
	}
	if tt.HasText("机密已删除标题") || tt.HasText("mem-deleted") {
		t.Fatalf("deleted memory leaked title or raw UUID: %v", tt.Texts())
	}

	// Round-trip 1: active project memory -> returnFromSessionRecall -> restores session & !searchUI.Open.
	clickProjectUI(t, tt, "锚点记忆标题")
	tt.Frame()
	if a.page != "知识" || a.kind != "知识" || a.searchOrigin == nil || !a.searchOrigin.FromSessionRecall {
		t.Fatalf("clicking active memory did not set session recall origin: page=%q kind=%q origin=%+v", a.page, a.kind, a.searchOrigin)
	}
	clickProjectUI(t, tt, "返回会话")
	if a.page != "知识" || a.kind != "原始记录" || a.searchUI.Open || a.state().Selected == nil || a.state().Selected.ID != sessionID {
		t.Fatalf("return from active memory failed: page=%q kind=%q searchOpen=%v sel=%+v", a.page, a.kind, a.searchUI.Open, a.state().Selected)
	}

	// Round-trip 2: off-page superseded memory -> 遗忘盒子 preserves pinned mem-old after async list load -> return cleanly.
	tt.Frame()
	clickProjectUI(t, tt, "已换版旧记忆")
	forgottenPane := a.state()
	drainReading(t, updates, func() bool {
		return forgottenPane.Loaded && !forgottenPane.Loading && !forgottenPane.Reading && forgottenPane.Selected != nil
	})
	if a.page != "知识" || a.kind != "遗忘盒子" || forgottenPane.Selected == nil || forgottenPane.Selected.ID != "mem-old" {
		t.Fatalf("off-page superseded memory was not preserved in 遗忘盒子: page=%q kind=%q sel=%+v", a.page, a.kind, forgottenPane.Selected)
	}
	tt.Frame()
	clickProjectUI(t, tt, "返回会话")
	if a.page != "知识" || a.kind != "原始记录" || a.searchUI.Open || a.state().Selected == nil || a.state().Selected.ID != sessionID {
		t.Fatalf("return from forgotten memory failed: page=%q kind=%q searchOpen=%v sel=%+v", a.page, a.kind, a.searchUI.Open, a.state().Selected)
	}

	// Round-trip 3: common memory -> 通用知识 -> return cleanly.
	tt.Frame()
	clickProjectUI(t, tt, "通用规范")
	if a.page != "通用知识" || a.searchOrigin == nil || !a.searchOrigin.FromSessionRecall {
		t.Fatalf("clicking common memory did not open 通用知识: page=%q origin=%+v", a.page, a.searchOrigin)
	}
	tt.Frame()
	clickProjectUI(t, tt, "返回会话")
	if a.page != "知识" || a.kind != "原始记录" || a.searchUI.Open || a.state().Selected == nil || a.state().Selected.ID != sessionID {
		t.Fatalf("return from common memory failed: page=%q kind=%q searchOpen=%v sel=%+v", a.page, a.kind, a.searchUI.Open, a.state().Selected)
	}

	// Round-trip 4: raw_qa hit -> opens previous session (not UnavailableOnly), banner shows "返回会话" (never "返回搜索") -> return restores original session.
	tt.Frame()
	clickProjectUI(t, tt, "历史问答片段")
	rawPane := a.state()
	drainReading(t, updates, func() bool {
		return !rawPane.Loading && !rawPane.Reading && rawPane.Selected != nil && rawPane.Selected.ID == prevSessID
	})
	if rawPane.RawRecall == nil || rawPane.RawRecall.UnavailableOnly || rawPane.Selected == nil || rawPane.Selected.ID != prevSessID {
		t.Fatalf("clicking raw_qa hit failed to open target session %q: rawRecall=%+v sel=%+v", prevSessID, rawPane.RawRecall, rawPane.Selected)
	}
	tt.Frame()
	if tt.HasText("搜索命中 · 原始问答") || tt.HasText("返回搜索") {
		t.Fatalf("raw_qa banner from session recall must not show search text: %v", tt.Texts())
	}
	if !tt.HasText("本次召回 · 1 条原始问答") {
		t.Fatalf("raw_qa banner missing session recall title: %v", tt.Texts())
	}
	// Click the banner's "返回会话" button (FindAll returns toolbar + banner buttons; click the last one which is in the banner).
	clickProjectUI(t, tt, "返回会话")
	if a.page != "知识" || a.kind != "原始记录" || a.searchUI.Open || a.state().Selected == nil || a.state().Selected.ID != sessionID {
		t.Fatalf("return from raw_qa session failed: page=%q kind=%q searchOpen=%v sel=%+v", a.page, a.kind, a.searchUI.Open, a.state().Selected)
	}

	// Deleted hit is disabled and clicking it stays on the current session.
	tt.Frame()
	a.openSessionRecallHit(a.state(), byDoc["mem-deleted"])
	if a.page != "知识" || a.kind != "原始记录" || a.state().Selected == nil || a.state().Selected.ID != sessionID {
		t.Fatalf("clicking deleted recall hit should be a no-op: page=%q kind=%q sel=%+v", a.page, a.kind, a.state().Selected)
	}

	// Round-trip 5 & 6: off-page (>30 sessions) and subagent (is_top_level=0) source sessions survive return + async drain without being cleared.
	for idx := range 32 {
		sid := fmt.Sprintf("sess-newer-%02d", idx)
		_, err = store.ReserveAndEnqueueCapture(ctx, domain.EnqueueCaptureInput{
			Receipt: domain.CaptureReceipt{
				CaptureKey: "qa-" + sid, UserID: userID, DatasetID: datasetID, SessionID: sid,
				MessageID: "qa-" + sid, PayloadSHA256: "qa-" + sid, EntryType: "capture_qa", Status: "pending",
			},
			Inbox: domain.CaptureInboxItem{
				ID: "qa-" + sid, ProjectID: projectID, DatasetID: datasetID, AgentID: agentID,
				SessionID: sid, MessageID: "qa-" + sid, CaptureKey: "qa-" + sid, Kind: "capture_qa",
				PayloadJSON: fmt.Sprintf(`{"question":"较新会话 %02d","answer":"回答"}`, idx),
			},
			Archive: &domain.CaptureArchiveInput{
				EventAt: domain.FormatUTCNS(now.Add(time.Duration(idx+1) * time.Minute)), Title: fmt.Sprintf("较新会话 %02d", idx), DeliveryPurpose: "qa",
			},
		})
		check(err)
	}
	const subSessID = "sess-step1-sub"
	_, err = store.ReserveAndEnqueueCapture(ctx, domain.EnqueueCaptureInput{
		Receipt: domain.CaptureReceipt{
			CaptureKey: "qa-sub-1", UserID: userID, DatasetID: datasetID, SessionID: subSessID,
			MessageID: "qa-sub-1", PayloadSHA256: "qa-sub-1", EntryType: "capture_qa", Status: "pending",
		},
		Inbox: domain.CaptureInboxItem{
			ID: "qa-sub-1", ProjectID: projectID, DatasetID: datasetID, AgentID: agentID,
			SessionID: subSessID, MessageID: "qa-sub-1", CaptureKey: "qa-sub-1", Kind: "capture_qa",
			PayloadJSON: `{"question":"子会话任务","answer":"子会话完成"}`,
		},
		Archive: &domain.CaptureArchiveInput{
			EventAt: domain.FormatUTCNS(now.Add(-2 * time.Minute)), Title: "子会话任务", DeliveryPurpose: "qa",
			ParentSessionID: sessionID, SubagentRole: "verifier",
		},
	})
	check(err)

	// 5. Off-page top-level session (sessionID is now >32 items behind newest) -> jump to memory -> return -> drain async load.
	rawPane = a.state()
	a.openSessionRecallHit(rawPane, byDoc["mem-anchored"])
	a.returnFromSessionRecall()
	// Also verify defensive preservation if a list reload runs right after return.
	a.load(a.state())
	drainReading(t, updates, func() bool { return !a.state().Loading && !a.state().Reading })
	if a.state().Selected == nil || a.state().Selected.ID != sessionID || a.state().SourcePage == nil || a.state().Error != "" || a.searchUI.Open {
		t.Fatalf("off-page source session lost after return+reload: sel=%+v page=%v err=%q searchOpen=%v",
			a.state().Selected, a.state().SourcePage != nil, a.state().Error, a.searchUI.Open)
	}

	// 6. Subagent session (is_top_level=0) -> jump to same-pane raw_qa -> return -> drain async queue.
	parentCopy := *a.state().Selected
	parentPageCopy := a.state().SourcePage
	subItem := Item{
		ID: subSessID, Dataset: datasetID, Kind: "会话", Title: "子会话任务",
		Session: &Session{ID: subSessID, Dataset: datasetID, User: userID, Agent: agentID, ArchiveBacked: true, IsSubagent: true, ParentSessionID: sessionID, SubagentRole: "verifier"},
	}
	subPage, err := control.rawSessionHistory(ctx, subItem, 0, 0)
	check(err)
	subItem, subPagePtr := sessionItemFromHistoryPage(subItem, subPage)
	rawPane = a.state()
	rawPane.Selected = &subItem
	rawPane.SourcePage = subPagePtr
	rawPane.SubagentParent = &parentCopy
	rawPane.SubagentParentPage = parentPageCopy

	a.openSessionRecallHit(rawPane, byDoc["rawqa:"+prevEntryID])
	drainReading(t, updates, func() bool { return !a.state().Loading && !a.state().Reading })
	a.returnFromSessionRecall()
	drainReading(t, updates, func() bool { return !a.state().Loading && !a.state().Reading })
	if a.state().Selected == nil || a.state().Selected.ID != subSessID ||
		a.state().SubagentParent == nil || a.state().SubagentParent.ID != sessionID ||
		a.state().SourcePage == nil || a.state().Error != "" || a.searchUI.Open {
		t.Fatalf("subagent source session lost after raw_qa return: sel=%+v parent=%+v page=%v err=%q searchOpen=%v",
			a.state().Selected, a.state().SubagentParent, a.state().SourcePage != nil, a.state().Error, a.searchUI.Open)
	}
}

func TestGatewayWireParityStep2DocReadsAndSessionReadPaths(t *testing.T) {
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	dir := t.TempDir()
	repoDir := filepath.Join(dir, "repo")
	check(os.MkdirAll(filepath.Join(repoDir, "docs"), 0o700))
	check(os.WriteFile(filepath.Join(repoDir, "AGENTS.md"), []byte("# Agents\n"), 0o600))
	check(os.WriteFile(filepath.Join(repoDir, "docs", "guide.md"), []byte("# Guide\n"), 0o600))
	check(os.WriteFile(filepath.Join(repoDir, "docs", "unread.md"), []byte("# Unread\n"), 0o600))

	// Prepare a Pi transcript under temp Home/.pi/agent for on-demand enrich_read_paths verification.
	piSessDir := filepath.Join(dir, ".pi", "agent", "sessions", "repo")
	check(os.MkdirAll(piSessDir, 0o700))
	piFile := filepath.Join(piSessDir, "sess-pi-hist.jsonl")
	piLines := strings.Join([]string{
		fmt.Sprintf(`{"type":"session","id":"sess-pi-hist","cwd":%q,"timestamp":"2026-12-14T10:00:00Z"}`, repoDir),
		`{"type":"message","id":"m1","timestamp":"2026-12-14T10:00:01Z","message":{"role":"user","content":[{"type":"text","text":"阅读未读文档"}]}}`,
		`{"type":"message","id":"m2","timestamp":"2026-12-14T10:00:02Z","message":{"role":"assistant","stopReason":"toolUse","content":[{"type":"toolCall","id":"c1","name":"read","arguments":{"path":"docs/unread.md"}}]}}`,
		`{"type":"message","id":"m3","timestamp":"2026-12-14T10:00:03Z","message":{"role":"toolResult","toolCallId":"c1","toolName":"read","content":[{"type":"text","text":"# Unread"}]}}`,
		`{"type":"message","id":"m4","timestamp":"2026-12-14T10:00:04Z","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"已阅读 docs/unread.md"}]}}`,
	}, "\n") + "\n"
	check(os.WriteFile(piFile, []byte(piLines), 0o600))

	store, err := domain.OpenStore(filepath.Join(dir, "memlane.sqlite3"))
	check(err)
	t.Cleanup(func() { check(store.Close()) })

	const (
		token      = "wire-parity-step2-management-token"
		agentToken = "wire-parity-step2-agent-token"
		projectID  = "proj-step2"
		datasetID  = "proj-step2-ds"
		agentID    = "codex-step2"
		userID     = "codex-step2"
	)
	tokenFile := filepath.Join(dir, "management.token")
	check(os.WriteFile(tokenFile, []byte(token), 0o600))

	check(store.UpsertProject(ctx, domain.Project{
		ID: projectID, Name: "Step2Proj", DatasetID: datasetID, DatasetName: "step2",
		Aliases: []string{repoDir}, Status: "verified", DesiredRevision: 1, AutoCapture: true,
	}))
	check(store.UpsertAgent(ctx, domain.Agent{
		ID: agentID, Kind: "codex", Name: "Codex", DefaultAccess: domain.AccessMaintain,
	}))

	// Pre-seed a legacy successful read capture_trace + capture_qa for docs/removed.md (not on disk)
	// BEFORE gateway.NewServer so H1 startup backfill runs automatically.
	baseTime := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	_, err = store.ReserveAndEnqueueCapture(ctx, domain.EnqueueCaptureInput{
		Receipt: domain.CaptureReceipt{
			CaptureKey: "legacy-tr-1", UserID: userID, DatasetID: datasetID, SessionID: "sess-legacy-h1",
			MessageID: "legacy-tr-1", PayloadSHA256: "legacy-tr-1", EntryType: "capture_trace", Status: "pending",
		},
		Inbox: domain.CaptureInboxItem{
			ID: "legacy-tr-1", ProjectID: projectID, DatasetID: datasetID, AgentID: agentID,
			SessionID: "sess-legacy-h1", MessageID: "legacy-tr-1", CaptureKey: "legacy-tr-1", Kind: "capture_trace",
			PayloadJSON: fmt.Sprintf(`{"origin_function":"read_file","status":"success","method_params":{"path":%q}}`, filepath.Join(repoDir, "docs", "removed.md")),
		},
		Archive: &domain.CaptureArchiveInput{EventAt: domain.FormatUTCNS(baseTime), DeliveryPurpose: "archive_only"},
	})
	check(err)
	_, err = store.ReserveAndEnqueueCapture(ctx, domain.EnqueueCaptureInput{
		Receipt: domain.CaptureReceipt{
			CaptureKey: "legacy-qa-1", UserID: userID, DatasetID: datasetID, SessionID: "sess-legacy-h1",
			MessageID: "legacy-qa-1", PayloadSHA256: "legacy-qa-1", EntryType: "capture_qa", Status: "pending",
		},
		Inbox: domain.CaptureInboxItem{
			ID: "legacy-qa-1", ProjectID: projectID, DatasetID: datasetID, AgentID: agentID,
			SessionID: "sess-legacy-h1", MessageID: "legacy-qa-1", CaptureKey: "legacy-qa-1", Kind: "capture_qa",
			PayloadJSON: `{"question":"旧会话检查已移除文档","answer":"已核对"}`,
		},
		Archive: &domain.CaptureArchiveInput{EventAt: domain.FormatUTCNS(baseTime.Add(time.Second)), Title: "旧会话检查已移除文档", DeliveryPurpose: "qa"},
	})
	check(err)

	server, err := gateway.NewServer(gateway.Config{
		Store: store, Engine: wireEngine{}, ManagementToken: token,
		AgentTokens: map[string]string{agentID: agentToken},
		DiscoveryOptions: agents.DiscoveryOptions{
			Home:    dir,
			Kinds:   []string{"pi"},
			Environ: func(string) string { return "" },
		},
	})
	check(err)
	t.Cleanup(func() { check(server.Shutdown(context.Background())) })

	const gatewayURL = "http://127.0.0.1:61292"
	httpClient := &http.Client{Transport: queueTestTransport(server.Handler().ServeHTTP)}
	apiClient, err := api.NewClient(api.Config{BaseURL: gatewayURL, ManagementToken: token, HTTPClient: httpClient})
	check(err)

	// 1. Verify lazy H1 backfill on real gateway.NewServer surfaces docs/removed.md (exists_on_disk=false, 91-day buckets)
	// and docs/unread.md (exists_on_disk=true, 0 reads).
	docResp, err := apiClient.ProjectDocReads(ctx, projectID, 0)
	check(err)
	if docResp.TodayDate == "" || docResp.ActiveSessions30d < 1 || docResp.ActiveSessions90d < 1 {
		t.Fatalf("V3 doc-reads missing today_date or active_sessions counts: %+v", docResp)
	}
	foundRemoved, foundUnread := false, false
	for _, it := range docResp.Items {
		if len(it.DailySessions) != 91 {
			t.Fatalf("doc-reads item %q daily_sessions len=%d, want 91", it.Path, len(it.DailySessions))
		}
		if it.Path == "docs/removed.md" && !it.ExistsOnDisk && it.Sessions30d == 1 && it.Sessions90d == 1 {
			foundRemoved = true
		}
		if it.Path == "docs/unread.md" && it.ExistsOnDisk && it.Sessions30d == 0 {
			foundUnread = true
		}
	}
	if !foundRemoved || !foundUnread {
		t.Fatalf("V3 doc-reads missing removed/unread items: removed=%v unread=%v items=%+v", foundRemoved, foundUnread, docResp.Items)
	}

	// 2. Realtime /ingest: read AGENTS.md -> failed command -> post-error read docs/guide.md -> capture_qa.
	postIngest := func(body string) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, gatewayURL+"/ingest", strings.NewReader(body))
		check(err)
		req.Header.Set("Authorization", "Bearer "+agentToken)
		req.Header.Set("Content-Type", "application/json")
		res, err := httpClient.Do(req)
		check(err)
		raw, _ := io.ReadAll(res.Body)
		check(res.Body.Close())
		if res.StatusCode != 200 && res.StatusCode != 202 {
			t.Fatalf("POST /ingest status %d: %s", res.StatusCode, string(raw))
		}
	}
	postIngest(fmt.Sprintf(`{"project_id":%q,"session_id":"sess-live-1","kind":"capture_trace","content":{"origin_function":"read_file","status":"success","method_params":{"path":%q}}}`, projectID, filepath.Join(repoDir, "AGENTS.md")))
	postIngest(fmt.Sprintf(`{"project_id":%q,"session_id":"sess-live-1","kind":"capture_trace","content":{"origin_function":"run_command","status":"error","method_params":{"command":"go test ./..."}}}`, projectID))
	postIngest(fmt.Sprintf(`{"project_id":%q,"session_id":"sess-live-1","kind":"capture_trace","content":{"origin_function":"read_file","status":"success","method_params":{"path":%q}}}`, projectID, filepath.Join(repoDir, "docs", "guide.md")))
	postIngest(fmt.Sprintf(`{"project_id":%q,"session_id":"sess-live-1","kind":"capture_qa","message_id":"live-qa-1","content":{"question":"核对实时文档读取","answer":"已完成核对"}}`, projectID))

	// 2b. Direct real-gateway wire parity for L2 /doc-reads/sessions (day filter + non-doc .go 400 rejection)
	// and session_recalls_recorded (legacy pre-feature=false vs live post-feature=true).
	todayUTC := time.Now().UTC().Format(time.DateOnly)
	sessResp, err := apiClient.ProjectDocReadSessions(ctx, projectID, api.ProjectDocReadSessionsOptions{
		Path:        "AGENTS.md",
		From:        todayUTC,
		To:          todayUTC,
		TZOffsetMin: 0,
		Limit:       30,
	})
	check(err)
	if sessResp.Total != 1 || len(sessResp.Items) != 1 || sessResp.Items[0].SessionID != "sess-live-1" || len(sessResp.Items[0].ReadTurns) != 1 || sessResp.Items[0].ReadTurns[0] != 1 {
		t.Fatalf("real gateway /doc-reads/sessions day filter mismatch: %+v", sessResp)
	}
	_, nonDocErr := apiClient.ProjectDocReadSessions(ctx, projectID, api.ProjectDocReadSessionsOptions{
		Path:        "main.go",
		TZOffsetMin: 0,
	})
	var nonDocAPIErr *api.APIError
	if !errors.As(nonDocErr, &nonDocAPIErr) || nonDocAPIErr.Status != http.StatusBadRequest {
		t.Fatalf("expected HTTP 400 for non-doc path main.go, got err=%v", nonDocErr)
	}
	// Seed session_recall_tracking_started_at between legacy baseTime (2026-12-14) and live now, then verify both sessions.
	_, err = store.Writer().ExecContext(ctx, `
		INSERT INTO ops_records (id, kind, scope_id, subject_id, status, payload_json, created_at, updated_at)
		VALUES ('app:feature:session_recall_tracking_started_at', 'app_config', '', '', 'active', ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET payload_json=excluded.payload_json`,
		`{"started_at":"2026-12-15T00:00:00Z"}`, "2026-12-15T00:00:00Z", "2026-12-15T00:00:00Z")
	check(err)
	legacyHist, err := apiClient.RawSessionHistory(ctx, api.SessionHistoryOptions{DatasetID: datasetID, SessionID: "sess-legacy-h1", UserID: userID, AgentID: agentID})
	check(err)
	if legacyHist.SessionRecallsRecorded {
		t.Fatalf("expected pre-feature sess-legacy-h1 to decode session_recalls_recorded=false")
	}
	liveHist, err := apiClient.RawSessionHistory(ctx, api.SessionHistoryOptions{DatasetID: datasetID, SessionID: "sess-live-1", UserID: userID, AgentID: agentID})
	check(err)
	if !liveHist.SessionRecallsRecorded {
		t.Fatalf("expected post-feature sess-live-1 to decode session_recalls_recorded=true")
	}

	// Import Pi history first, then downgrade its watermark read_paths_ver to 0 (and clear its read_paths)
	// to simulate a legacy watermark needing on-demand enrich_read_paths.
	_, err = apiClient.RunHistoryImport(ctx, wire.HistoryImportRunRequest{ProjectIDs: []string{projectID}, Async: false})
	check(err)
	_, err = store.Writer().ExecContext(ctx, `UPDATE messages SET meta_json=json_remove(meta_json,'$.read_paths','$.post_error_read_paths') WHERE dataset_id=? AND session_id='sess-pi-hist'`, datasetID)
	check(err)
	_, err = store.Writer().ExecContext(ctx, `UPDATE ops_records SET payload_json=json_set(payload_json,'$.read_paths_ver',0) WHERE kind='legacy_history' AND scope_id=? AND subject_id LIKE 'watermark:%'`, datasetID)
	check(err)

	// 3. Render real MyGo App: verify session detail Context Footprint + collapsible per-turn read_paths.
	a := New(Config{
		ServiceURL:     gatewayURL,
		ProjectControl: &ProjectControlConfig{URL: gatewayURL, ManagementTokenFile: tokenFile},
		Projects:       []Project{{ID: projectID, Name: "Step2Proj", Path: repoDir, Dataset: datasetID}},
	}, nil)
	a.Client.HTTP = httpClient
	a.syncSettingsTransport()
	a.access.Loaded = true
	a.access.Directory = settings.AccessDirectory{
		Projects: []settings.AccessProject{{ID: projectID, Name: "Step2Proj", Dataset: datasetID, Aliases: []string{repoDir}}},
	}
	a.access.Next = time.Now().Add(time.Hour)
	a.monitor.EngineStatus = "已连接"
	updates := make(chan func(), 128)
	a.Update = func(fn func()) { updates <- fn }
	t.Cleanup(func() { a.cancelAndResetPanes() })

	a.navigateKind("知识", 0, "原始记录")
	rawPane := a.state()
	drainReading(t, updates, func() bool {
		return rawPane.Loaded && !rawPane.Loading && !rawPane.Reading && rawPane.Selected != nil && rawPane.SourcePage != nil
	})
	// Select sess-live-1 if not already first.
	for _, it := range rawPane.Items {
		if it.ID == "sess-live-1" {
			a.selectReadingItem(rawPane, it, false)
			drainReading(t, updates, func() bool {
				return !rawPane.Reading && rawPane.Selected != nil && rawPane.Selected.ID == "sess-live-1" && rawPane.SourcePage != nil
			})
			break
		}
	}
	tt := ui.NewTester(a.View, 1200, 900)
	tt.Frame()
	if !tt.HasText("读取 2 个文件") {
		t.Fatalf("session detail missing top reads summary row: %v", tt.Texts())
	}
	const wantTurnRP = "读取 2 个文件 · AGENTS.md、guide.md"
	if !tt.HasText(wantTurnRP) {
		t.Fatalf("session detail missing per-turn read_paths summary %q: %v", wantTurnRP, tt.Texts())
	}
	if tt.HasText("含报错后补读") {
		t.Fatalf("V3 UI must not show Step 3 post-error label: %v", tt.Texts())
	}
	clickProjectUI(t, tt, wantTurnRP)
	if !tt.HasText("AGENTS.md") || !tt.HasText("guide.md") {
		t.Fatalf("expanded per-turn read_paths missing path details: %v", tt.Texts())
	}
	if tt.HasText("报错后补读") {
		t.Fatalf("V3 expanded read_paths must not show Step 3 报错后补读 tag: %v", tt.Texts())
	}
	// Clicking AGENTS.md jumps to「文档读取」tab L2 for AGENTS.md.
	clickProjectUI(t, tt, "AGENTS.md")
	stDoc := a.docReads[projectID]
	if a.page != "知识" || a.kind != "文档读取" || stDoc == nil || stDoc.Level != 2 || stDoc.SelectedPath != "AGENTS.md" {
		t.Fatalf("clicking file row did not jump to 文档读取 L2: page=%q kind=%q st=%+v", a.page, a.kind, stDoc)
	}

	// 4. Open Project「管理」: verify「补齐历史会话的文件读取」row inside 历史对话导入 without manual scan,
	// trigger「开始补齐」, and verify completion badge.
	a.openProjectSettings(0)
	a.settingsController.OpenProjectManagement(projectID)
	ttTall := ui.NewTester(a.View, 1200, 1800)
	ttTall.Frame()
	drainReading(t, updates, func() bool {
		st := a.access.HistoryImports[projectID]
		return st != nil && st.LegacyChecked && st.LegacyWatermarks > 0
	})
	ttTall.Frame()
	if !ttTall.HasText("补齐历史会话的文件读取") || !ttTall.HasText("开始补齐") {
		t.Fatalf("expected 补齐历史会话的文件读取 row in project management; texts=%v", ttTall.Texts())
	}
	if ttTall.HasText("项目文档与 Skill 触达") {
		t.Fatalf("retired V1 doc-reads table must not appear in project management: %v", ttTall.Texts())
	}
	clickProjectUI(t, ttTall, "开始补齐")
	drainReading(t, updates, func() bool {
		st := a.access.HistoryImports[projectID]
		return st != nil && !st.Enriching && st.EnrichDone
	})
	ttTall.Frame()
	if !ttTall.HasText("已补齐 1 场") || ttTall.HasText("开始补齐") {
		t.Fatalf("enrich_read_paths did not update management row to completed state: %v", ttTall.Texts())
	}
}

func TestGatewayWireParityWave6DocReadsTreeDirsIgnoredAndRefresh(t *testing.T) {
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	repoDir := filepath.Join(dir, "repo-w6")
	check(os.MkdirAll(filepath.Join(repoDir, ".agent", "skills", "dual-code-review"), 0o755))
	check(os.MkdirAll(filepath.Join(repoDir, "docs", "process"), 0o755))
	check(os.WriteFile(filepath.Join(repoDir, ".gitignore"), []byte("docs/process/*\n!docs/process/README.md\n"), 0o644))
	check(os.WriteFile(filepath.Join(repoDir, "AGENTS.md"), []byte("# Root Agents\n"), 0o644))
	check(os.WriteFile(filepath.Join(repoDir, ".agent", "skills", "dual-code-review", "SKILL.md"), []byte("# Dual Review Skill\n"), 0o644))
	check(os.WriteFile(filepath.Join(repoDir, "docs", "process", "README.md"), []byte("# Process README\n"), 0o644))
	check(os.WriteFile(filepath.Join(repoDir, "docs", "process", "plan.md"), []byte("# Ignored Plan\n"), 0o644))

	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repoDir}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v (%s)", args, err, string(out))
		}
	}
	runGit("init", "-q")
	runGit("config", "user.name", "test")
	runGit("config", "user.email", "test@example.com")
	runGit("add", ".gitignore", "AGENTS.md", ".agent/skills/dual-code-review/SKILL.md", "docs/process/README.md")
	runGit("commit", "-q", "-m", "init")

	store, err := domain.OpenStore(filepath.Join(dir, "memlane.sqlite3"))
	check(err)
	t.Cleanup(func() { check(store.Close()) })

	const (
		token      = "wire-parity-w6-mgmt-token"
		agentToken = "wire-parity-w6-agent-token"
		projectID  = "proj-w6"
		datasetID  = "proj-w6-ds"
		agentID    = "codex-w6"
		userID     = "codex-w6"
	)
	tokenFile := filepath.Join(dir, "management.token")
	check(os.WriteFile(tokenFile, []byte(token), 0o600))
	check(store.UpsertProject(ctx, domain.Project{
		ID: projectID, Name: "Wave6Proj", DatasetID: datasetID, DatasetName: "wave6",
		Aliases: []string{repoDir}, Status: "verified", DesiredRevision: 1, AutoCapture: true,
	}))
	check(store.UpsertAgent(ctx, domain.Agent{
		ID: agentID, Kind: "codex", Name: "Codex", DefaultAccess: domain.AccessMaintain,
	}))

	server, err := gateway.NewServer(gateway.Config{
		Store: store, Engine: wireEngine{}, ManagementToken: token,
		AgentTokens: map[string]string{agentID: agentToken},
	})
	check(err)
	t.Cleanup(func() { check(server.Shutdown(context.Background())) })

	const gatewayURL = "http://127.0.0.1:61296"
	httpClient := &http.Client{Transport: queueTestTransport(server.Handler().ServeHTTP)}
	apiClient, err := api.NewClient(api.Config{BaseURL: gatewayURL, ManagementToken: token, HTTPClient: httpClient})
	check(err)

	// Ingest 1 root session reading AGENTS.md + docs/process/plan.md, plus 1 subagent session reading
	// .agent/skills/dual-code-review/SKILL.md + docs/process/README.md — both belong to root "sess-root-1",
	// so directory-level dedup counts under docs/ and docs/process/ MUST equal 1 (not 2!).
	postIngest := func(body string) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, gatewayURL+"/ingest", strings.NewReader(body))
		check(err)
		req.Header.Set("Authorization", "Bearer "+agentToken)
		req.Header.Set("Content-Type", "application/json")
		res, err := httpClient.Do(req)
		check(err)
		raw, _ := io.ReadAll(res.Body)
		check(res.Body.Close())
		if res.StatusCode != 200 && res.StatusCode != 202 {
			t.Fatalf("POST /ingest status %d: %s", res.StatusCode, string(raw))
		}
	}
	postIngest(fmt.Sprintf(`{"project_id":%q,"session_id":"sess-root-1","kind":"capture_trace","content":{"origin_function":"read_file","status":"success","method_params":{"path":%q}}}`, projectID, filepath.Join(repoDir, "AGENTS.md")))
	postIngest(fmt.Sprintf(`{"project_id":%q,"session_id":"sess-root-1","kind":"capture_trace","content":{"origin_function":"read_file","status":"success","method_params":{"path":%q}}}`, projectID, filepath.Join(repoDir, "docs", "process", "plan.md")))
	postIngest(fmt.Sprintf(`{"project_id":%q,"session_id":"sess-root-1","kind":"capture_qa","message_id":"w6-root-qa","content":{"question":"检查文档与草稿","answer":"已核对"}}`, projectID))
	postIngest(fmt.Sprintf(`{"project_id":%q,"session_id":"sess-sub-1","parent_session_id":"sess-root-1","subagent_role":"reviewer","kind":"capture_trace","content":{"origin_function":"read_file","status":"success","method_params":{"path":%q}}}`, projectID, filepath.Join(repoDir, ".agent", "skills", "dual-code-review", "SKILL.md")))
	postIngest(fmt.Sprintf(`{"project_id":%q,"session_id":"sess-sub-1","parent_session_id":"sess-root-1","subagent_role":"reviewer","kind":"capture_trace","content":{"origin_function":"read_file","status":"success","method_params":{"path":%q}}}`, projectID, filepath.Join(repoDir, "docs", "process", "README.md")))
	postIngest(fmt.Sprintf(`{"project_id":%q,"session_id":"sess-sub-1","parent_session_id":"sess-root-1","subagent_role":"reviewer","kind":"capture_qa","message_id":"w6-sub-qa","content":{"question":"子会话读取 Skill 与说明","answer":"完成"}}`, projectID))

	// 1. Decode real gateway ProjectDocReadsWithRefresh(..., false): verify Dirs dedup, IgnoredRoots, and GitIgnored flags.
	resp1, err := apiClient.ProjectDocReadsWithRefresh(ctx, projectID, 0, false)
	check(err)
	if !slices.Contains(resp1.IgnoredRoots, "docs/process") {
		t.Fatalf("expected IgnoredRoots to contain docs/process, got %v", resp1.IgnoredRoots)
	}
	dirByPath := map[string]api.ProjectDocReadDir{}
	for _, d := range resp1.Dirs {
		dirByPath[d.Path] = d
	}
	dpDir, okDP := dirByPath["docs/process"]
	if !okDP || dpDir.Sessions30d != 1 || len(dpDir.DailySessions) != 91 || !dpDir.GitIgnored {
		t.Fatalf("expected docs/process dedup dir Sessions30d=1 len=91 GitIgnored=true, got ok=%v dir=%+v", okDP, dpDir)
	}
	docsDir, okDocs := dirByPath["docs"]
	if !okDocs || docsDir.Sessions30d != 1 {
		t.Fatalf("expected docs dedup dir Sessions30d=1 (parent+subagent collapsed to root), got ok=%v dir=%+v", okDocs, docsDir)
	}
	itemByPath := map[string]api.ProjectDocReadItem{}
	for _, it := range resp1.Items {
		itemByPath[it.Path] = it
	}
	if it, ok := itemByPath["docs/process/README.md"]; !ok || it.GitIgnored {
		t.Fatalf("expected negated !docs/process/README.md to have GitIgnored=false, got ok=%v item=%+v", ok, it)
	}
	if it, ok := itemByPath["docs/process/plan.md"]; !ok || !it.GitIgnored {
		t.Fatalf("expected ignored docs/process/plan.md to have GitIgnored=true, got ok=%v item=%+v", ok, it)
	}

	// 2. Drive real MyGo UI to render L1 Rule-1 directory tree from real gateway response.
	a := New(Config{
		ServiceURL:     gatewayURL,
		ProjectControl: &ProjectControlConfig{URL: gatewayURL, ManagementTokenFile: tokenFile},
		Projects:       []Project{{ID: projectID, Name: "Wave6Proj", Path: repoDir, Dataset: datasetID}},
	}, nil)
	a.Client.HTTP = httpClient
	a.syncSettingsTransport()
	a.access.Loaded = true
	a.access.Next = time.Now().Add(time.Hour)
	a.monitor.EngineStatus = "已连接"
	updates := make(chan func(), 64)
	a.Update = func(fn func()) { updates <- fn }
	t.Cleanup(func() { a.cancelAndResetPanes() })

	a.navigateKind("知识", 0, "文档读取")
	st := a.docReadsStateFor(a.Config.Projects[0])
	drainReading(t, updates, func() bool { return st.Loaded && !st.Loading })
	tt := ui.NewTester(a.View, 1280, 900)
	tt.Frame()
	for _, want := range []string{"AGENTS.md", ".agent/skills/", "docs/", "process/", "· Git 忽略"} {
		if !tt.HasText(want) {
			t.Fatalf("L1 tree from real gateway missing %q; texts=%v", want, tt.Texts())
		}
	}

	// 3. Create a new markdown doc on disk: cached call (refresh=false) stays on 30s cache,
	// while manual refresh (refresh=true -> ?refresh=1) immediately busts cache and surfaces the new doc!
	check(os.WriteFile(filepath.Join(repoDir, "NEW_GUIDE.md"), []byte("# New Guide\n"), 0o644))
	respCached, err := apiClient.ProjectDocReadsWithRefresh(ctx, projectID, 0, false)
	check(err)
	if len(respCached.Items) != len(resp1.Items) {
		t.Fatalf("expected 30s cache hit without refresh=1: got %d items, want %d", len(respCached.Items), len(resp1.Items))
	}
	respFresh, err := apiClient.ProjectDocReadsWithRefresh(ctx, projectID, 0, true)
	check(err)
	foundNew := false
	for _, it := range respFresh.Items {
		if it.Path == "NEW_GUIDE.md" && it.ExistsOnDisk {
			foundNew = true
			break
		}
	}
	if !foundNew {
		t.Fatalf("expected refresh=1 to bust 30s cache and include NEW_GUIDE.md; items=%+v", respFresh.Items)
	}
}
