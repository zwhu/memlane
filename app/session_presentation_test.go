package app

import (
	"context"
	"encoding/json"
	"image/color"
	"image/png"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
	appsearch "github.com/zwhu/memlane/app/search"
	"github.com/zwhu/memlane/app/settings"
	"github.com/zwhu/memlane/core/domain"
	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/gateway"
)

func TestSessionIdentityAndRecentAgentIcon(t *testing.T) {
	codexIcon := agentBrandIcon("codex")
	agyIcon := agentBrandIcon("antigravity")
	geminiIcon := agentBrandIcon("gemini")
	if agyIcon == codexIcon || agyIcon == homeDocument {
		t.Fatal("Agy icon must not be Codex or fallback document icon")
	}
	if geminiIcon == codexIcon || geminiIcon == homeDocument {
		t.Fatal("Gemini icon must not be Codex or fallback document icon")
	}

	cases := []struct {
		id       string
		identity string
		agent    string
		icon     *ui.SVG
		notCodex bool
	}{
		{
			id:       "antigravity-1234567890abcdef",
			identity: "Agy 会话 · antigrav…90abcdef",
			agent:    "Agy",
			icon:     agyIcon,
			notCodex: true,
		},
		{
			id:       "antigravity-short",
			identity: "Agy 会话 · antigravity-short",
			agent:    "Agy",
			icon:     agyIcon,
			notCodex: true,
		},
		{
			id:       "antigravity-abc_def",
			identity: "Agy 会话 · antigrav…-abc_def",
			agent:    "Agy",
			icon:     agyIcon,
			notCodex: true,
		},
		{
			id:       "antigravity_1234567890abcdef",
			identity: "Agy 会话 · 1234567890abcdef",
			agent:    "Agy",
			icon:     agyIcon,
			notCodex: true,
		},
		{
			id:       "agy_1234567890abcdef",
			identity: "Agy 会话 · 1234567890abcdef",
			agent:    "Agy",
			icon:     agyIcon,
			notCodex: true,
		},
		{
			id:       "agy-1234567890abcdef",
			identity: "Agy 会话 · agy-1234…90abcdef",
			agent:    "Agy",
			icon:     agyIcon,
			notCodex: true,
		},
		{
			id:       "gemini-1234567890abcdef",
			identity: "Gemini 会话 · gemini-1…90abcdef",
			agent:    "Gemini",
			icon:     geminiIcon,
			notCodex: true,
		},
		{
			id:       "gemini_1234567890abcdef",
			identity: "Gemini 会话 · 1234567890abcdef",
			agent:    "Gemini",
			icon:     geminiIcon,
			notCodex: true,
		},
		{
			id:       "traex-1234567890abcdef",
			identity: "TRAE CLI 会话 · traex-12…90abcdef",
			agent:    "TRAE CLI",
			icon:     agentBrandIcon("traex"),
			notCodex: true,
		},
		{
			id:       "trae_ide-1234567890abcdef",
			identity: "TRAE CN 会话 · trae_ide…90abcdef",
			agent:    "TRAE CN",
			icon:     agentBrandIcon("trae_ide"),
			notCodex: true,
		},
		{
			id:       "pi-1234567890abcdef",
			identity: "pi 会话 · pi-12345…90abcdef",
			agent:    "pi",
			icon:     agentBrandIcon("pi"),
			notCodex: true,
		},
		{
			id:       "opencode-1234567890abcdef",
			identity: "opencode 会话 · opencode…90abcdef",
			agent:    "opencode",
			icon:     agentBrandIcon("opencode"),
			notCodex: true,
		},
		{
			id:       "codex_1234567890abcdef",
			identity: "Codex 会话 · 1234567890abcdef",
			agent:    "Codex",
			icon:     codexIcon,
		},
		{
			id:       "claude_123456",
			identity: "Claude Code 会话 · 123456",
			agent:    "Claude Code",
			icon:     agentBrandIcon("claude_code"),
			notCodex: true,
		},
		{
			id:       "plain-session-id",
			identity: "Agent 会话 · plain-session-id",
			agent:    "Agent 未记录",
			icon:     homeDocument,
			notCodex: true,
		},
	}

	for _, tc := range cases {
		if got := sessionIdentity(tc.id); got != tc.identity {
			t.Errorf("sessionIdentity(%q) = %q, want %q", tc.id, got, tc.identity)
		}

		sessionItem := Item{ID: tc.id, Session: &Session{ID: tc.id}}
		docItem := Item{
			ID: "doc-" + tc.id,
			Document: &Document{
				Metadata: map[string]any{
					"node_set":   []any{"session_learnings", "session_learnings:" + tc.id},
					"session_id": tc.id,
				},
			},
		}
		for label, item := range map[string]Item{"session": sessionItem, "document": docItem} {
			if got := sourceAgentName(item); got != tc.agent {
				t.Errorf("%s sourceAgentName(%q) = %q, want %q", label, tc.id, got, tc.agent)
			}
			gotIcon := recentAgentIcon(item)
			if gotIcon != tc.icon {
				t.Errorf("%s recentAgentIcon(%q) mismatch", label, tc.id)
			}
			if tc.notCodex && gotIcon == codexIcon {
				t.Errorf("%s recentAgentIcon(%q) unexpectedly resolved to Codex icon", label, tc.id)
			}
		}
	}
}

func TestAgentBrandIconAgyAndGeminiAliases(t *testing.T) {
	agyIcon := agentBrandIcon("antigravity")
	geminiIcon := agentBrandIcon("gemini")
	codexIcon := agentBrandIcon("codex")

	for _, kind := range []string{"agy", "Agy", "antigravity", "ANTIGRAVITY"} {
		if got := agentBrandIcon(kind); got != agyIcon || got == codexIcon {
			t.Errorf("agentBrandIcon(%q) did not resolve to antigravity icon", kind)
		}
		if got := agentBrandIconFor(kind, ""); got != agyIcon || got == codexIcon {
			t.Errorf("agentBrandIconFor(%q, \"\") did not resolve to antigravity icon", kind)
		}
	}
	for _, name := range []string{"Agy", "本机 Agy", "Antigravity", "Gemini App"} {
		if got := agentBrandIconFor("", name); got != agyIcon || got == codexIcon {
			t.Errorf("agentBrandIconFor(\"\", %q) did not resolve to antigravity icon", name)
		}
	}
	for _, name := range []string{"Gemini", "本机 Gemini", "Gemini CLI"} {
		if got := agentBrandIconFor("", name); got != geminiIcon || got == codexIcon {
			t.Errorf("agentBrandIconFor(\"\", %q) did not resolve to gemini icon", name)
		}
	}
	if got := agentBrandIconFor("gemini", ""); got != geminiIcon || got == codexIcon {
		t.Error("agentBrandIconFor(\"gemini\", \"\") did not resolve to gemini icon")
	}
}

func TestTraeXIconUsesMonochromeCurrentColorInLightAndDarkAppearances(t *testing.T) {
	traeIcon := agentBrandIcon("traex")
	codexIcon := agentBrandIcon("codex")
	if traeIcon == nil || traeIcon == homeDocument || traeIcon == codexIcon {
		t.Fatalf("unexpected TraeX icon: %v", traeIcon)
	}
	if got := agentBrandIcon("traex"); got != traeIcon {
		t.Fatal("agentBrandIcon(\"traex\") did not match agentBrandIcon(\"traex\")")
	}
	for _, name := range []string{"TRAE CLI", "TraeX", "TRAE"} {
		if got := agentBrandIconFor("", name); got != traeIcon {
			t.Fatalf("agentBrandIconFor(\"\", %q) did not resolve to TraeX icon", name)
		}
	}

	t.Cleanup(func() { applyAppearance(false) })

	absDiff := func(a, b uint8) int {
		if a > b {
			return int(a - b)
		}
		return int(b - a)
	}
	closeColor := func(got color.RGBA, want ui.Color) bool {
		return absDiff(got.R, want.R) <= 20 && absDiff(got.G, want.G) <= 20 && absDiff(got.B, want.B) <= 20
	}

	for _, tc := range []struct {
		name string
		dark bool
	}{
		{name: "light", dark: false},
		{name: "dark", dark: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			applyAppearance(tc.dark)
			tt := ui.NewTester(func(c *ui.Context) {
				applyAppearance(tc.dark)
				ui.Themed(c, homeTheme).Fill().Background(tok.Bg).
					AlignItems(ui.Center).Justify(ui.Center).
					Children(func() {
						agentLogo(c, traeIcon, 24)
					})
			}, 48, 48)
			tt.SetDark(tc.dark)
			tt.Frame()

			img := tt.Image()
			b := img.Bounds()
			fgCount := 0
			minX, minY := b.Max.X, b.Max.Y
			maxX, maxY := b.Min.X-1, b.Min.Y-1
			for y := b.Min.Y; y < b.Max.Y; y++ {
				for x := b.Min.X; x < b.Max.X; x++ {
					p := img.RGBAAt(x, y)
					if int(p.G)-int(p.R) > 25 && int(p.G)-int(p.B) > 25 {
						t.Fatalf("found bright green pixel at (%d,%d): %+v", x, y, p)
					}
					if closeColor(p, tok.Text1) {
						fgCount++
						if x < minX {
							minX = x
						}
						if x > maxX {
							maxX = x
						}
						if y < minY {
							minY = y
						}
						if y > maxY {
							maxY = y
						}
					}
				}
			}
			if fgCount == 0 {
				t.Fatalf("expected foreground pixels matching tok.Text1 (%+v), found none", tok.Text1)
			}
			innerBgCount := 0
			for y := minY; y <= maxY; y++ {
				for x := minX; x <= maxX; x++ {
					if closeColor(img.RGBAAt(x, y), tok.Bg) {
						innerBgCount++
					}
				}
			}
			if innerBgCount == 0 {
				t.Fatalf("expected inner background cutout pixels matching tok.Bg (%+v) within icon bbox (%d,%d)-(%d,%d)", tok.Bg, minX, minY, maxX, maxY)
			}
		})
	}
}

func TestTraeCNIconAcceptsHistoricalNames(t *testing.T) {
	icon := agentBrandIcon("trae_ide")
	for _, name := range []string{"TRAE CN", "traecn", "TRAE IDE", "本机 TRAE IDE"} {
		if agentBrandIconFor("", name) != icon {
			t.Errorf("display name %q did not resolve to TRAE CN", name)
		}
	}
	for _, key := range []string{"trae_ide", "TRAE CN", "traecn", "TRAE IDE"} {
		if agentBrandIcon(key) != icon {
			t.Errorf("host key %q did not resolve to TRAE CN", key)
		}
	}
	if settings.AgentDisplayName("本机 TRAE IDE") != "TRAE CN" {
		t.Fatal("historical registered name did not use the current display name")
	}
}

func TestBareUUIDSessionAgentIDResolution(t *testing.T) {
	const bareUUID = "01a2201c-ff97-7430-8035-dd1c06201848"
	const shortUUID = "01a2201c…06201848"

	cases := []struct {
		agentID  string
		wantName string
		wantIcon *ui.SVG
		wantID   string
	}{
		{
			agentID:  "traex-7859e85d2cf88d393366e77e",
			wantName: "TRAE CLI",
			wantIcon: agentBrandIcon("traex"),
			wantID:   "TRAE CLI 会话 · " + shortUUID,
		},
		{
			agentID:  "codex-2564787a11223344",
			wantName: "Codex",
			wantIcon: agentBrandIcon("codex"),
			wantID:   "Codex 会话 · " + shortUUID,
		},
		{
			agentID:  "trae_ide-99887766",
			wantName: "TRAE CN",
			wantIcon: agentBrandIcon("trae_ide"),
			wantID:   "TRAE CN 会话 · " + shortUUID,
		},
		{
			agentID:  "antigravity-11223344",
			wantName: "Agy",
			wantIcon: agentBrandIcon("antigravity"),
			wantID:   "Agy 会话 · " + shortUUID,
		},
		{
			agentID:  "agy-11223344",
			wantName: "Agy",
			wantIcon: agentBrandIcon("antigravity"),
			wantID:   "Agy 会话 · " + shortUUID,
		},
		{
			agentID:  "pi-55667788",
			wantName: "pi",
			wantIcon: agentBrandIcon("pi"),
			wantID:   "pi 会话 · " + shortUUID,
		},
		{
			agentID:  "claude_code-aabbccdd",
			wantName: "Claude Code",
			wantIcon: agentBrandIcon("claude_code"),
			wantID:   "Claude Code 会话 · " + shortUUID,
		},
		{
			agentID:  "opencode-eeff0011",
			wantName: "opencode",
			wantIcon: agentBrandIcon("opencode"),
			wantID:   "opencode 会话 · " + shortUUID,
		},
		{
			agentID:  "cursor-12345678",
			wantName: "Cursor",
			wantIcon: agentBrandIcon("cursor"),
			wantID:   "Cursor 会话 · " + shortUUID,
		},
		{
			agentID:  "gemini-abcdef12",
			wantName: "Gemini",
			wantIcon: agentBrandIcon("gemini"),
			wantID:   "Gemini 会话 · " + shortUUID,
		},
	}

	for _, tc := range cases {
		if tc.wantIcon == nil || tc.wantIcon == homeDocument {
			t.Fatalf("expected real brand icon for %q", tc.agentID)
		}
		sessItem := Item{
			ID:      bareUUID,
			Kind:    "会话",
			Title:   bareUUID,
			Session: &Session{ID: bareUUID, Agent: tc.agentID},
		}
		docItem := Item{
			ID:          "doc-" + tc.agentID,
			Kind:        "知识",
			Source:      bareUUID,
			SourceAgent: tc.agentID,
			Document: &Document{
				ID: "doc-" + tc.agentID,
				Metadata: map[string]any{
					"node_set":   []any{"session_learnings", "session_learnings:" + bareUUID},
					"session_id": bareUUID,
				},
			},
		}
		for label, item := range map[string]Item{"session": sessItem, "knowledge": docItem} {
			if got := recentAgentIcon(item); got != tc.wantIcon {
				t.Errorf("%s (%q): recentAgentIcon returned generic/wrong icon", label, tc.agentID)
			}
			if got := sourceAgentName(item); got != tc.wantName {
				t.Errorf("%s (%q): sourceAgentName = %q, want %q", label, tc.agentID, got, tc.wantName)
			}
			if got := sessionSourceAgentDisplay(item); got != tc.wantName {
				t.Errorf("%s (%q): sessionSourceAgentDisplay = %q, want %q", label, tc.agentID, got, tc.wantName)
			}
		}
		if got := itemSessionIdentity(sessItem); got != tc.wantID {
			t.Errorf("%q: itemSessionIdentity = %q, want %q", tc.agentID, got, tc.wantID)
		}
		if got := sessionFallbackTitle(sessItem); got != tc.wantID {
			t.Errorf("%q: sessionFallbackTitle = %q, want %q", tc.agentID, got, tc.wantID)
		}
		if got := sessionReadableParentTitle(sessItem); got != tc.wantID {
			t.Errorf("%q: sessionReadableParentTitle = %q, want %q", tc.agentID, got, tc.wantID)
		}
		if got, _ := searchItemPrimaryText(sessItem, ""); got != tc.wantID {
			t.Errorf("%q: searchItemPrimaryText = %q, want %q", tc.agentID, got, tc.wantID)
		}
		if got := sessionIdentityWithAgent(docItem.Source, itemSourceAgentID(docItem)); got != tc.wantID {
			t.Errorf("%q: knowledge source identity = %q, want %q", tc.agentID, got, tc.wantID)
		}
	}

	// Non-brand prefixes like "pixel-123" must NOT falsely match "pi".
	unknown := Item{
		ID:      bareUUID,
		Kind:    "会话",
		Title:   bareUUID,
		Session: &Session{ID: bareUUID, Agent: "pixel-123"},
	}
	if got := recentAgentIcon(unknown); got != homeDocument {
		t.Fatal("unrecognized agent_id pixel-123 must fall back to homeDocument")
	}
	if got := sourceAgentName(unknown); got != "Agent 未记录" {
		t.Fatalf("sourceAgentName(pixel-123) = %q, want Agent 未记录", got)
	}
	if got := sessionSourceAgentDisplay(unknown); got != "pixel-123" {
		t.Fatalf("sessionSourceAgentDisplay(pixel-123) = %q, want pixel-123", got)
	}
	if got := itemSessionIdentity(unknown); got != "Agent 会话 · "+shortUUID {
		t.Fatalf("itemSessionIdentity(pixel-123) = %q", got)
	}
}

func TestSessionPreloadKeepsListRowGeometry(t *testing.T) {
	a := projectUIFixture()
	a.kind = "原始记录"
	s := a.state()
	session := Session{ID: "codex_first-session"}
	next := Session{ID: "codex_second-session"}
	s.Items = []Item{{ID: session.ID, Kind: "会话", Title: session.ID, Session: &session}, {ID: next.ID, Kind: "会话", Title: next.ID, Session: &next}}
	s.Selected = nil
	tt := ui.NewTester(func(c *ui.Context) { ui.Column(c).Fill().Children(func() { a.itemList(c, s, false) }) }, 300, 820)
	before, ok := tt.Find(sessionIdentity(next.ID))
	if !ok {
		t.Fatal("second row missing")
	}
	s.Items[0].Title = "An asynchronously loaded preview that wraps over two lines in the list"
	s.Items[0].SessionSummary = "已保存 2 轮问答 · 3 条工具记录"
	tt.Frame()
	after, _ := tt.Find(sessionIdentity(next.ID))
	if math.Abs(float64(before.X-after.X)) > .5 || math.Abs(float64(before.Y-after.Y)) > .5 || math.Abs(float64(before.H-after.H)) > .5 {
		t.Fatalf("title hydration shifts following row: before=%+v after=%+v", before, after)
	}
}

type rawAgentParityEngine struct {
	wireEngine
	cache   map[engine.SessionRef]engine.SessionCacheInfo
	history map[string]engine.SessionHistoryResult
}

func (e rawAgentParityEngine) HydrateSessionsFromCache(_ context.Context, refs []engine.SessionRef) (map[engine.SessionRef]engine.SessionCacheInfo, error) {
	out := make(map[engine.SessionRef]engine.SessionCacheInfo, len(refs))
	for _, ref := range refs {
		out[ref] = e.cache[ref]
	}
	return out, nil
}

func (e rawAgentParityEngine) ReadSessionHistory(_ context.Context, req engine.SessionHistoryRequest) (engine.SessionHistoryResult, error) {
	if h, ok := e.history[req.SessionID]; ok {
		return h, nil
	}
	return engine.SessionHistoryResult{QAs: []engine.SessionQA{}, Traces: []engine.SessionTrace{}}, nil
}

func TestRawRecordsBareUUIDAgentIconGatewayParity(t *testing.T) {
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
		token        = "raw-agent-icon-parity-management-token"
		gatewayURL   = "http://127.0.0.1:61256"
		projectID    = "proj-native-hooks"
		datasetID    = "11111111-1111-4111-8111-111111111111"
		traeAgentID  = "traex-7859e85d2cf88d393366e77e"
		codexAgentID = "codex-2564787a1122334455667788"
		traeUUID     = "01a2201c-ff97-7430-8035-dd1c06201848"
		codexUUID    = "01a2201c-ff97-7430-8035-dd1c06209999"
	)

	tokenFile := filepath.Join(dir, "management.token")
	check(os.WriteFile(tokenFile, []byte(token), 0o600))
	check(store.UpsertProject(ctx, domain.Project{ID: projectID, Name: "Memlane", DatasetID: datasetID}))
	check(store.UpsertAgent(ctx, domain.Agent{ID: traeAgentID, Kind: "traex", Name: "TRAE CLI"}))
	check(store.UpsertAgent(ctx, domain.Agent{ID: codexAgentID, Kind: "codex", Name: "Codex"}))

	// Seed capture_inbox with real agent_ids + bare UUID session_ids, while catalog_sessions.agent_id is EMPTY.
	_, err = store.EnqueueInboxItem(ctx, domain.CaptureInboxItem{
		ID: "inbox-trae-1", ProjectID: projectID, DatasetID: datasetID,
		AgentID: traeAgentID, SessionID: traeUUID, MessageID: "m-trae-1",
		Kind: "capture_qa", PayloadJSON: `{"question":"检查 TRAE 图标","answer":"已核实"}`,
	})
	check(err)
	_, err = store.EnqueueInboxItem(ctx, domain.CaptureInboxItem{
		ID: "inbox-codex-1", ProjectID: projectID, DatasetID: datasetID,
		AgentID: codexAgentID, SessionID: codexUUID, MessageID: "m-codex-1",
		Kind: "capture_qa", PayloadJSON: `{"question":"检查 Codex 图标","answer":"已核实"}`,
	})
	check(err)

	now := time.Now().UTC()
	check(store.UpsertCatalogSession(ctx, domain.CatalogSession{
		DatasetID: datasetID, UserID: "u-default", SessionID: traeUUID, AgentID: "",
		Status: "active", StartedAt: domain.FormatUTCNS(now), LastActivityAt: domain.FormatUTCNS(now),
		IsTopLevel: true, SortTSDescKey: -200,
	}))
	check(store.UpsertCatalogSession(ctx, domain.CatalogSession{
		DatasetID: datasetID, UserID: "u-default", SessionID: codexUUID, AgentID: "",
		Status: "active", StartedAt: domain.FormatUTCNS(now), LastActivityAt: domain.FormatUTCNS(now),
		IsTopLevel: true, SortTSDescKey: -100,
	}))
	check(store.UpsertCatalogDoc(ctx, domain.CatalogDoc{
		DatasetID: datasetID, DocID: "doc-trae-lesson", Kind: "knowledge", IsKnowledge: true,
		Category: "踩坑经验", SessionID: traeUUID, DocName: "text_0123456789abcdef0123456789abcdef",
		DocLabel: "TRAE CLI 原生 Hook 会话归属修复", EffectiveDate: now.Format(time.DateOnly),
		DayDescKey: -20261128, SortTSDescKey: -50, CreatedAtRaw: domain.FormatUTCNS(now), CreatedAtNS: domain.FormatUTCNS(now),
	}))

	eng := rawAgentParityEngine{
		cache: map[engine.SessionRef]engine.SessionCacheInfo{
			{UserID: "u-default", SessionID: codexUUID}: {Label: "Codex 原生 UUID 会话标题", MsgCount: 2, ToolCalls: 1},
		},
		history: map[string]engine.SessionHistoryResult{
			traeUUID: {
				Label:     "",
				MsgCount:  1,
				ToolCalls: 0,
				QAs:       []engine.SessionQA{{ID: "qa-1", Question: "为什么显示文档图标", Answer: "因为 agent_id 为空"}},
			},
			codexUUID: {
				Label:     "Codex 原生 UUID 会话标题",
				MsgCount:  2,
				ToolCalls: 1,
				QAs:       []engine.SessionQA{{ID: "qa-2", Question: "Codex 原生 UUID 会话标题", Answer: "已修复"}},
			},
		},
	}
	server, err := gateway.NewServer(gateway.Config{
		Store:           store,
		ManagementToken: token,
		Engine:          eng,
	})
	check(err)

	httpClient := &http.Client{Transport: queueTestTransport(server.Handler().ServeHTTP)}
	control := ProjectControlClient(settings.ProjectControlClient{
		Config: settings.ProjectControlConfig{URL: gatewayURL, ManagementTokenFile: tokenFile},
		HTTP:   httpClient,
	})
	apiClient, err := api.NewClient(api.Config{
		BaseURL: gatewayURL, ManagementToken: token, HTTPClient: httpClient,
	})
	check(err)

	traeIcon := agentBrandIcon("traex")
	codexIcon := agentBrandIcon("codex")
	if traeIcon == homeDocument || codexIcon == homeDocument || traeIcon == codexIcon {
		t.Fatal("brand icon fixtures invalid")
	}

	// 1. Raw records list via real gateway -> app/api -> v2RawRecordsToItems.
	rawResp, err := control.rawPage(ctx, projectID, "会话", "")
	check(err)
	rawItems, err := v2RawRecordsToItems(datasetID, rawResp)
	check(err)
	if len(rawItems) != 2 {
		t.Fatalf("raw items count = %d, want 2", len(rawItems))
	}
	traeItem, codexItem := rawItems[0], rawItems[1]
	if traeItem.Session == nil || traeItem.Session.Agent != traeAgentID {
		t.Fatalf("trae raw item agent = %+v, want %q", traeItem.Session, traeAgentID)
	}
	if codexItem.Session == nil || codexItem.Session.Agent != codexAgentID {
		t.Fatalf("codex raw item agent = %+v, want %q", codexItem.Session, codexAgentID)
	}
	if recentAgentIcon(traeItem) != traeIcon || sourceAgentName(traeItem) != "TRAE CLI" ||
		itemSessionIdentity(traeItem) != "TRAE CLI 会话 · 01a2201c…06201848" {
		t.Fatalf("trae raw item presentation mismatch: name=%q id=%q", sourceAgentName(traeItem), itemSessionIdentity(traeItem))
	}
	if recentAgentIcon(codexItem) != codexIcon || sourceAgentName(codexItem) != "Codex" ||
		itemSessionIdentity(codexItem) != "Codex 会话 · 01a2201c…06209999" {
		t.Fatalf("codex raw item presentation mismatch: name=%q id=%q", sourceAgentName(codexItem), itemSessionIdentity(codexItem))
	}

	// 2. Session history detail via real gateway.
	histPage, err := control.rawSessionHistory(ctx, traeItem, 0, 0)
	check(err)
	detailItem, _ := sessionItemFromHistoryPage(traeItem, histPage)
	if detailItem.Session == nil || detailItem.Session.Agent != traeAgentID ||
		recentAgentIcon(detailItem) != traeIcon || sessionSourceAgentDisplay(detailItem) != "TRAE CLI" {
		t.Fatalf("session history presentation mismatch: %+v", detailItem.Session)
	}

	// 3. Source session jump via real gateway.
	sourceSess, err := control.readingSourceSession(ctx, datasetID, traeUUID, "")
	check(err)
	sourceItem := Item{ID: sourceSess.ID, Dataset: sourceSess.Dataset, Kind: "会话", Session: &sourceSess}
	if sourceSess.Agent != traeAgentID || recentAgentIcon(sourceItem) != traeIcon || itemSessionIdentity(sourceItem) != "TRAE CLI 会话 · 01a2201c…06201848" {
		t.Fatalf("readingSourceSession mismatch: %+v", sourceSess)
	}

	// 4. Knowledge list + Overview bootstrap -> bare-UUID knowledge item resolves TRAE icon & source identity.
	kPage, err := control.listKnowledgePage(ctx, projectID, "date", "", "", "", 10, v2KnowledgePageOpts{})
	check(err)
	if len(kPage.Items) != 1 {
		t.Fatalf("knowledge items = %d, want 1", len(kPage.Items))
	}
	kItem := kPage.Items[0].toItem("")
	if kItem.SourceAgent != traeAgentID || recentAgentIcon(kItem) != traeIcon || sourceAgentName(kItem) != "TRAE CLI" ||
		sessionIdentityWithAgent(kItem.Source, itemSourceAgentID(kItem)) != "TRAE CLI 会话 · 01a2201c…06201848" {
		t.Fatalf("knowledge item source agent mismatch: source=%q agent=%q name=%q", kItem.Source, kItem.SourceAgent, sourceAgentName(kItem))
	}

	ovResp, err := control.overviewBootstrap(ctx, 30, 10, 10, 10)
	check(err)
	ovSnap, _, _, _ := buildOverviewFromV2Bootstrap([]Project{{ID: projectID, Name: "Memlane", Dataset: datasetID}}, ovResp, 10)
	if len(ovSnap.Knowledge) != 1 || recentAgentIcon(ovSnap.Knowledge[0]) != traeIcon || sourceAgentName(ovSnap.Knowledge[0]) != "TRAE CLI" {
		t.Fatalf("overview recent knowledge mismatch: %+v", ovSnap.Knowledge)
	}

	// 5. Unified search via real gateway -> app/search -> desktopSearchItems preserves TRAE icon & identity.
	searchResp, err := apiClient.Search(ctx, api.SearchRequest{Query: traeUUID, Filter: "all", Limit: 10})
	check(err)
	mapped := appsearch.MapSearchResponse(searchResp, traeUUID, map[string]bool{datasetID: true})
	desktopItems := desktopSearchItems(mapped)
	if len(desktopItems) < 2 {
		t.Fatalf("unified search desktop items = %d, want >=2", len(desktopItems))
	}
	for _, item := range desktopItems {
		if recentAgentIcon(item) != traeIcon || sourceAgentName(item) != "TRAE CLI" {
			t.Fatalf("unified search item (%s %s) lost TRAE brand: name=%q session=%+v sourceAgent=%q",
				item.Kind, item.ID, sourceAgentName(item), item.Session, item.SourceAgent)
		}
		if item.Session != nil {
			if topic, _ := searchItemPrimaryText(item, traeUUID); topic != "TRAE CLI 会话 · 01a2201c…06201848" {
				t.Fatalf("unified search session topic = %q, want TRAE CLI 会话 · 01a2201c…06201848", topic)
			}
		}
	}

	// 6. Render raw records list & detail UI to confirm TRAE CLI identity text (never "Agent 会话").
	a := projectUIFixture()
	a.kind = "原始记录"
	s := a.state()
	s.Loaded = true
	s.Items = rawItems
	s.Selected = &detailItem
	darkMode := false
	tt := ui.NewTester(func(c *ui.Context) {
		applyAppearance(darkMode)
		ui.Themed(c, homeTheme).Fill().Background(tok.Bg).Children(func() {
			ui.Row(c).Fill().Children(func() {
				ui.Column(c).Width(360).FillHeight().BorderWidth(0, 1, 0, 0).BorderColor(tok.Border).Children(func() { a.itemList(c, s, false) })
				a.projectDetail(c, s)
			})
		})
	}, 1100, 720)
	t.Cleanup(func() { applyAppearance(false) })
	tt.SetPreferences(ui.Preferences{ReduceMotion: true})
	tt.Frame()
	if _, ok := tt.Find("TRAE CLI 会话 · 01a2201c…06201848"); !ok {
		t.Fatal("rendered raw records UI missing TRAE CLI session identity")
	}
	if _, ok := tt.Find("Agent 会话 · 01a2201c…06201848"); ok {
		t.Fatal("rendered raw records UI must not fall back to generic Agent 会话")
	}

	// Optional @2x light/dark visual check capture when MEMLANE_CAPTURE_UI_DIR is set.
	if outDir := os.Getenv("MEMLANE_CAPTURE_UI_DIR"); outDir != "" {
		check(os.MkdirAll(outDir, 0o755))
		save := func(name string, tester *ui.Tester, dark bool) {
			darkMode = dark
			applyAppearance(dark)
			tester.SetScale(2)
			tester.SetDark(dark)
			tester.SetPreferences(ui.Preferences{ReduceMotion: true})
			tester.Advance(time.Second)
			tester.Frame()
			suffix := "light"
			if dark {
				suffix = "dark"
			}
			f, err := os.Create(filepath.Join(outDir, name+"-"+suffix+".png"))
			check(err)
			check(png.Encode(f, tester.Image()))
			check(f.Close())
		}
		save("raw-records-uuid-agent-icon", tt, false)
		save("raw-records-uuid-agent-icon", tt, true)

		ka := projectUIFixture()
		ka.kind = "知识"
		ks := ka.state()
		ks.Loaded = true
		kItem.Body = "# Session learning (session " + traeUUID + ")\n\nTRAE CLI 原生 Hook 会话归属修复已完成，原始记录列表与知识出处均显示 TRAE 品牌图标。"
		kItem.BodyLoaded = true
		ks.Items = []Item{kItem}
		ks.Selected = &kItem
		ktt := ui.NewTester(func(c *ui.Context) {
			applyAppearance(darkMode)
			ui.Themed(c, homeTheme).Fill().Background(tok.Bg).Children(func() {
				ui.Row(c).Fill().Children(func() {
					ui.Column(c).Width(360).FillHeight().BorderWidth(0, 1, 0, 0).BorderColor(tok.Border).Children(func() { ka.knowledgeList(c, ks) })
					ka.projectDetail(c, ks)
				})
			})
		}, 1100, 720)
		ktt.SetPreferences(ui.Preferences{ReduceMotion: true})
		save("knowledge-source-uuid-agent-icon", ktt, false)
		save("knowledge-source-uuid-agent-icon", ktt, true)
	}
}

func TestSessionSubjectUsesOfficialFirstLabelNotRecentTail(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"session_id": "codex_real-session", "dataset_id": "ds", "user_id": "owner", "label": "会话最初的问题", "msg_count": 1, "tool_calls": 0, "history_paging": true, "page_limit": 20, "qas": []QA{{Question: "带有首条label的保存问答", Answer: "saved"}}})
	}))
	defer server.Close()
	s := Session{ID: "codex_real-session", Dataset: "ds", User: "owner"}
	i, err := (Client{Config: Config{ProjectControl: readingControlConfig(t, server.URL)}}).read(context.Background(), Item{ID: s.ID, Dataset: s.Dataset, Kind: "会话", Session: &s})
	if err != nil || i.Title != "会话最初的问题" {
		t.Fatalf("session subject followed a moving tail: %q %v", i.Title, err)
	}
}

func TestAgentKindIconParityWithoutIDPrefix(t *testing.T) {
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	const (
		projectID  = "e2e-native-proj"
		datasetID  = "5c7be6c1-5f9c-408b-bccc-53ecec37e798"
		token      = "non-prefix-agent-kind-management-token"
		agentID    = "e2e-codex-agent"
		randomID   = "x9k2m8p1"
		sessionID  = "e2e-sess-reversal-3"
		claudeSess = "plain-sess-77"
		docID      = "doc-non-prefix-codex"
	)

	store, err := domain.OpenStore(filepath.Join(t.TempDir(), "memlane.sqlite3"))
	check(err)
	t.Cleanup(func() { _ = store.Close() })

	check(store.UpsertProject(ctx, domain.Project{
		ID: projectID, Name: "E2E Native Project", DatasetID: datasetID, Aliases: []string{t.TempDir()},
	}))
	check(store.UpsertAgent(ctx, domain.Agent{ID: agentID, Kind: "codex", Name: "E2E Codex Agent"}))
	check(store.UpsertAgent(ctx, domain.Agent{ID: randomID, Kind: "claude_code", Name: "Custom Claude"}))

	check(store.UpsertCatalogSession(ctx, domain.CatalogSession{
		DatasetID: datasetID, UserID: "u-codex", SessionID: sessionID, AgentID: agentID,
		LastActivityAt: "2026-12-02T02:30:00Z", IsTopLevel: true, SortTSDescKey: -300,
	}))
	check(store.UpsertCatalogSession(ctx, domain.CatalogSession{
		DatasetID: datasetID, UserID: "u-claude", SessionID: claudeSess, AgentID: randomID,
		LastActivityAt: "2026-12-02T02:20:00Z", IsTopLevel: true, SortTSDescKey: -200,
	}))
	check(store.UpsertCatalogDoc(ctx, domain.CatalogDoc{
		DatasetID: datasetID, DocID: docID, Kind: "knowledge", IsKnowledge: true,
		LessonType: "state", Category: "项目状态", SessionID: sessionID,
		DocName: "WAL 检查点改为每 5 分钟执行 TRUNCATE", DocLabel: "WAL 检查点改为每 5 分钟执行 TRUNCATE",
		EffectiveDate: "2026-12-02", CreatedAtRaw: "2026-12-02T02:30:00Z", CreatedAtNS: "2026-12-02T02:30:00Z",
		UpdatedAtNS: "2026-12-02T02:30:00Z", DayDescKey: -20261202, SortTSDescKey: -300,
	}))

	eng := rawAgentParityEngine{
		history: map[string]engine.SessionHistoryResult{
			sessionID: {
				Label: "WAL 检查点改造", MsgCount: 1,
				QAs: []engine.SessionQA{{ID: "qa-1", Question: "WAL 检查点？", Answer: "改为 TRUNCATE"}},
			},
		},
	}
	srv, err := gateway.NewServer(gateway.Config{
		Store: store, Engine: eng, ManagementToken: token,
	})
	check(err)
	httpClient := &http.Client{Transport: queueTestTransport(srv.Handler().ServeHTTP)}

	evalDir, err := filepath.EvalSymlinks(t.TempDir())
	check(err)
	check(os.Chmod(evalDir, 0o700))
	tokenFile := filepath.Join(evalDir, "mgmt.token")
	check(os.WriteFile(tokenFile, []byte(token), 0o600))
	control := ProjectControlClient(settings.ProjectControlClient{
		Config: settings.ProjectControlConfig{URL: "http://127.0.0.1:61256", ManagementTokenFile: tokenFile},
		HTTP:   httpClient,
	})
	apiClient, err := api.NewClient(api.Config{
		BaseURL: "http://127.0.0.1:61256", ManagementToken: token, HTTPClient: httpClient,
	})
	check(err)

	codexIcon := agentBrandIcon("codex")
	claudeIcon := agentBrandIcon("claude_code")

	// 1. Knowledge list returns agent_kind="codex" -> Codex icon & display name despite "e2e-codex-agent" ID.
	kPage, err := control.listKnowledgePage(ctx, projectID, "date", "", "", "", 10, v2KnowledgePageOpts{})
	check(err)
	if len(kPage.Items) != 1 || kPage.Items[0].AgentKind != "codex" {
		t.Fatalf("knowledge page missing agent_kind: %+v", kPage.Items)
	}
	kItem := kPage.Items[0].toItem("")
	if recentAgentIcon(kItem) != codexIcon || sourceAgentName(kItem) != "Codex" || sessionSourceAgentDisplay(kItem) != "Codex" {
		t.Fatalf("knowledge item failed non-prefix agent_kind icon/name: kind=%q name=%q display=%q", kItem.SourceAgentKind, sourceAgentName(kItem), sessionSourceAgentDisplay(kItem))
	}
	if got := sessionIdentityWithAgentKind(kItem.Source, itemSourceAgentID(kItem), itemSourceAgentKind(kItem)); got != "Codex 会话 · e2e-sess…versal-3" {
		t.Fatalf("source session identity = %q, want Codex 会话 · e2e-sess…versal-3", got)
	}

	// 2. Single document lookup preserves agent_kind="codex".
	client := Client{Config: Config{ProjectControl: &control.Config}, HTTP: httpClient}
	docItem, err := client.documentInfoByID(ctx, datasetID, docID)
	check(err)
	if recentAgentIcon(docItem) != codexIcon || sourceAgentName(docItem) != "Codex" {
		t.Fatalf("documentInfoByID failed agent_kind: kind=%q name=%q", docItem.SourceAgentKind, sourceAgentName(docItem))
	}

	// 3. Raw records list resolves both "e2e-codex-agent" (codex) and random "x9k2m8p1" (claude_code).
	rawResp, err := control.rawPage(ctx, projectID, "会话", "")
	check(err)
	rawItems, err := v2RawRecordsToItems(datasetID, rawResp)
	check(err)
	if len(rawItems) != 2 {
		t.Fatalf("raw items = %d, want 2", len(rawItems))
	}
	byID := map[string]Item{}
	for _, it := range rawItems {
		byID[it.ID] = it
	}
	if recentAgentIcon(byID[sessionID]) != codexIcon || sourceAgentName(byID[sessionID]) != "Codex" {
		t.Fatalf("raw codex session lost brand: %+v", byID[sessionID].Session)
	}
	if recentAgentIcon(byID[claudeSess]) != claudeIcon || sourceAgentName(byID[claudeSess]) != "Claude Code" {
		t.Fatalf("raw random-ID claude session lost brand: %+v", byID[claudeSess].Session)
	}

	// 4. Session history detail preserves agent_kind="codex".
	histPage, err := control.rawSessionHistory(ctx, byID[sessionID], 0, 0)
	check(err)
	detailItem, _ := sessionItemFromHistoryPage(byID[sessionID], histPage)
	if detailItem.Session == nil || detailItem.Session.AgentKind != "codex" || recentAgentIcon(detailItem) != codexIcon {
		t.Fatalf("session history lost agent_kind: %+v", detailItem.Session)
	}

	// 5. Unified search preserves agent_kind="codex" on both knowledge & session hits.
	searchResp, err := apiClient.Search(ctx, api.SearchRequest{Query: sessionID, Filter: "all", Limit: 10})
	check(err)
	desktopItems := desktopSearchItems(appsearch.MapSearchResponse(searchResp, sessionID, map[string]bool{datasetID: true}))
	if len(desktopItems) < 2 {
		t.Fatalf("search items = %d, want >=2", len(desktopItems))
	}
	for _, item := range desktopItems {
		if recentAgentIcon(item) != codexIcon || sourceAgentName(item) != "Codex" {
			t.Fatalf("search item (%s %s) lost codex kind: kind=%q agent=%q", item.Kind, item.ID, item.SourceAgentKind, item.SourceAgent)
		}
	}
}
