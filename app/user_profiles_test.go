package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
)

func profileUIFixture(t *testing.T) *App {
	a := overviewFixture(t)
	a.page = "用户画像"
	a.access.Next = time.Now().Add(time.Hour)
	a.overview.RefreshAt = time.Now().Add(time.Hour)
	a.userProfiles = userProfilesState{Loaded: true, Next: time.Now().Add(time.Hour), Selected: "codex", Directory: userProfilesDirectory{
		Prompt: "请导出你自己已经保存的关于我的记忆。尽可能保留我的原话；未知内容写未知。",
		Profiles: []userProfile{
			{ID: "codex", Kind: "codex", Name: "Codex", Status: "ready", Method: "automatic", Updated: 1794830400, Document: &userProfileDocument{Dataset: "synthetic", ID: "one"}},
			{ID: "manual:grok", Kind: "manual", Name: "Grok", Status: "manual"},
		},
	}}
	a.userProfiles.Body = "# 用户画像\n\n## 沟通与写作偏好\n\n用户原话：先给结论，再说明依据。\n\n## 依据与未知\n\n仅依据此 AI 的现有记忆；职业未知。"
	a.userProfiles.BodyKey = "codex/synthetic/one"
	return a
}

func TestUserProfileReadManualImportAndDraftContinuity(t *testing.T) {
	for _, wh := range [][2]int{{1200, 820}, {1440, 900}} {
		t.Run(fmt.Sprint(wh), func(t *testing.T) {
			a := profileUIFixture(t)
			tt := ui.NewTester(a.View, wh[0], wh[1])
			fixtureImage(t, tt, fmt.Sprintf("profiles-%dx%d-read", wh[0], wh[1]))
			require(t, !(!tt.HasText("Codex 对你的了解") || !tt.HasText("用户原话：先给结论，再说明依据。")), "saved profile not presented")
			clickProjectUI(t, tt, "Grok用户画像")
			require(t, !(a.userProfiles.Body != "" || tt.HasText("用户原话：先给结论，再说明依据。")), "previous source body leaked into new source")
			clickProjectUI(t, tt, "导入此来源画像")
			require(t, a.userProfiles.Open, "import action did not open dialog")
			fixtureImage(t, tt, fmt.Sprintf("profiles-%dx%d-import", wh[0], wh[1]))
			require(t, tt.HasText("复制提示词"), "manual import prompt action missing")
			clickProjectUI(t, tt, "复制提示词")
			require(t, tt.Clipboard() == a.userProfiles.Directory.Prompt, "wrong manual prompt copied")
			footer, ok := tt.Find("保存画像")
			require(t, !(!ok || footer.Y+footer.H > float32(wh[1])), "save action below viewport")
			clickProjectUI(t, tt, "用户画像文档")
			tt.Type("# Grok 对我的了解\n\n保留原话。")
			clickProjectUI(t, tt, "取消")
			clickProjectUI(t, tt, "导入此来源画像")
			require(t, strings.Contains(a.userProfiles.Draft, "保留原话"), "draft lost when reopening import")
		})
	}
}

func TestUserProfileBusyAndUnknownNeverOfferAnotherAutomaticRun(t *testing.T) {
	a := profileUIFixture(t)
	a.userProfiles.Directory.Profiles[0].CanGenerate = true
	a.userProfiles.Directory.Profiles[0].Status = "unknown"
	a.userProfiles.Directory.Profiles[0].SaveUnknown = true
	tt := ui.NewTester(a.View, 1200, 820)
	require(t, !(tt.HasText("自动生成") || tt.HasText("重新生成") || !tt.HasText("核对保存结果")), "unknown operation can be silently replayed")
}

func TestUserProfileLateReadCannotReplaceAnotherSource(t *testing.T) {
	a := profileUIFixture(t)
	a.userProfiles.Body, a.userProfiles.BodyKey = "", ""
	started, release := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"body":"OLD SOURCE MUST NOT APPEAR","document":{"dataset_id":"synthetic","data_id":"one"}}`)
	}))
	defer server.Close()
	key := filepath.Join(t.TempDir(), "manager-token")
	requireNoErr(t, os.WriteFile(key, []byte(strings.Repeat("m", 40)), 0600))
	a.Config.ProjectControl = &ProjectControlConfig{URL: server.URL, ManagementTokenFile: key}
	updates := make(chan func(), 1)
	a.Update = func(fn func()) { updates <- fn }
	a.readUserProfile()
	<-started
	a.selectUserProfile("manual:grok")
	close(release)
	select {
	case update := <-updates:
		update()
	case <-time.After(3 * time.Second):
		t.Fatal("document callback missing")
	}
	require(t, !(a.userProfiles.Body != "" || a.userProfiles.Selected != "manual:grok"), "late read crossed source boundaries")
}

func TestUserProfileExplicitImportEntryAfterFailure(t *testing.T) {
	a := profileUIFixture(t)
	a.userProfiles.Body, a.userProfiles.BodyKey = "", ""
	a.userProfiles.Directory.Profiles[0].Status = "failed"
	a.userProfiles.Directory.Profiles[0].CanGenerate = true
	a.userProfiles.Directory.Profiles[0].ErrorDetail = "Error loading config.toml: invalid transport"
	exit := 1
	a.userProfiles.Directory.Profiles[0].ExitCode = &exit
	tt := ui.NewTester(a.View, 1200, 820)
	require(t, !((!tt.HasText("尝试导入") && !tt.HasText("重新导入")) || !tt.HasText("手动导入") || tt.HasText("自动生成")), "explicit attempt or paste fallback missing")
	require(t, tt.HasText("导入失败：Error loading config.toml: invalid transport（退出码 1）"), "actual CLI error missing")
	require(t, !(a.userProfiles.Busy), "view started a profile operation")
	a.userProfiles.Directory.Profiles[0].Status = "unknown"
	tt = ui.NewTester(a.View, 1200, 820)
	require(t, !(tt.HasText("尝试导入") || tt.HasText("重新导入")), "unknown result offered another attempt")
}

func TestUserProfileWrappedMarkdownUsesTheSameReadingStyle(t *testing.T) {
	a := profileUIFixture(t)
	a.userProfiles.Body = "```text\n## Instructions\n\n[unknown] - 保留用户原话。\n```\n\nThis is the complete set."
	tt := ui.NewTester(a.View, 1200, 820)
	if _, ok := tt.Find("代码横向滚动"); ok {
		t.Fatal("entire profile rendered as a horizontal code block")
	}
	require(t, !(!tt.HasText("Instructions") || !tt.HasText("[unknown] - 保留用户原话。")), "Markdown exported inside an outer text fence is displayed as source code")
	require(t, tt.HasText("This is the complete set."), "export completeness note was lost")
}

func TestProfileExportEnvelopeKeepsInnerCodeAndSavedSource(t *testing.T) {
	for _, source := range []string{"## Instructions\n\nplain", "```go\npackage main\n```", "Before\n```text\n## sample\n```", "```text\nno closing fence"} {
		require(t, profileReadingMarkdown(source) == source, "non-envelope content changed", source)
	}
	body := "```markdown\n## Instructions\n\n- 原话\n```\n\nComplete."
	if got := profileReadingMarkdown(body); got != "## Instructions\n\n- 原话\n\nComplete." {
		t.Fatal(got)
	}
	if got := (userProfile{Status: "failed", Error: "profile_generation_timeout"}).FailureLabel(); !strings.Contains(got, "导出超时") {
		t.Fatal(got)
	}
}

func TestUserProfileAntigravityDisplaysGeminiAppAndAllowsAutomaticImport(t *testing.T) {
	called := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case called <- r.Method + " " + r.URL.Path:
		default:
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"profile":{"source":"antigravity-test","kind":"antigravity","name":"Gemini App","status":"queued","can_generate":true}}`)
	}))
	defer server.Close()
	key := filepath.Join(t.TempDir(), "manager-token")
	requireNoErr(t, os.WriteFile(key, []byte(strings.Repeat("m", 40)), 0600))
	a := profileUIFixture(t)
	a.Config.ProjectControl = &ProjectControlConfig{URL: server.URL, ManagementTokenFile: key}
	updates := make(chan func(), 4)
	a.Update = func(fn func()) { updates <- fn }
	a.userProfiles.Directory.Profiles = []userProfile{
		{ID: "antigravity-test", Kind: "antigravity", Name: "Gemini App", Status: "manual", CanGenerate: true},
	}
	a.userProfiles.Selected = "antigravity-test"
	a.userProfiles.Body, a.userProfiles.BodyKey = "", ""
	tt := ui.NewTester(a.View, 1200, 820)
	require(t, !(!tt.HasText("Gemini App") || !tt.HasText("Gemini App 对你的了解")), "Gemini App label missing for antigravity source")
	require(t, !(tt.HasText("antigravity") || tt.HasText("antigravity 对你的了解")), "raw antigravity identifier leaked into UI")
	if _, ok := tt.Find("尝试导入"); !ok {
		t.Fatal("automatic import button missing")
	}
	clickProjectUI(t, tt, "从Gemini App导入画像")
	var got string
	select {
	case got = <-called:
	case <-time.After(2 * time.Second):
		t.Fatal("automatic import request missing")
	}
	select {
	case update := <-updates:
		update()
	case <-time.After(2 * time.Second):
		t.Fatal("automatic import update callback missing")
	}
	requiref(t, got == "POST /api/profiles/antigravity-test/import", "expected enabled automatic import request, got %q", got)
}

func TestUserProfileV4UnifiedMarkdownFormatsAndVerbatimCopy(t *testing.T) {
	// Source meta must show only "<day> · 自动生成" or "<day> · 手动导入" with no entry count.
	autoMeta, autoFail, autoDot := profileSourceMeta(userProfile{Status: "ready", Method: "automatic", Updated: 1794830400})
	requiref(t, !(autoFail || autoDot != "ok" || !strings.HasSuffix(autoMeta, " · 自动生成") || strings.Contains(autoMeta, "条")), "unexpected automatic profile source meta: text=%q fail=%v dot=%q", autoMeta, autoFail, autoDot)
	manualMeta, manualFail, manualDot := profileSourceMeta(userProfile{Status: "ready", Method: "manual", Updated: 1794830400})
	requiref(t, !(manualFail || manualDot != "ok" || !strings.HasSuffix(manualMeta, " · 手动导入") || strings.Contains(manualMeta, "条")), "unexpected manual profile source meta: text=%q fail=%v dot=%q", manualMeta, manualFail, manualDot)

	cases := []struct {
		name     string
		body     string
		expected []string
	}{
		{
			name:     "chinese-five-section",
			body:     "# 用户画像\n\n## 身份与背景\n- [2026-11-18] - 程序员，专注桌面与 AI 工具\n\n## 工作与协作偏好\n- [2026-11-19] - 先给结论再给依据\n\n## 技术偏好\n- [2026-11-20] - 零侵入外置扩展\n\n## 沟通与写作风格\n- 简洁中文\n\n## 依据与未知\n- 仅依据现有记忆",
			expected: []string{"身份与背景", "工作与协作偏好", "零侵入外置扩展", "依据与未知"},
		},
		{
			name:     "english-headings-and-code-block",
			body:     "# User Profile\n\n## Engineering Stack\n\nPrefers Go and TypeScript tooling:\n\n```go\npackage main\nfunc main() {}\n```\n",
			expected: []string{"User Profile", "Engineering Stack", "package main"},
		},
		{
			name:     "dateless-prose",
			body:     "Plain prose without headings or dates. Keeps original phrasing intact.",
			expected: []string{"Plain prose without headings or dates. Keeps original phrasing intact."},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := profileUIFixture(t)
			a.userProfiles.Body = tc.body
			a.userProfiles.BodyKey = "codex/synthetic/" + tc.name
			tt := ui.NewTester(a.View, 1200, 820)
			for _, want := range tc.expected {
				requiref(t, tt.HasText(want), "missing expected markdown text %q in %v", want, tt.Texts())
			}
			for _, text := range tt.Texts() {
				requiref(t, !(strings.Contains(text, "条记录") || strings.Contains(text, " · 3 条")), "unexpected entry count leaked in UI: %q", text)
			}
			clickProjectUI(t, tt, "复制正文")
			requiref(t, tt.Clipboard() == tc.body, "copy body did not copy raw profile body verbatim: got %q want %q", tt.Clipboard(), tc.body)
		})
	}

	// Verify import dialog hint, ↑↓ keyboard switch, and failed profile "重新导入".
	a := profileUIFixture(t)
	tt := ui.NewTester(a.View, 1200, 820)
	clickProjectUI(t, tt, "导入此来源画像")
	requiref(t, tt.HasText("支持直接粘贴任意 Markdown 正文，保留原文不做改写"), "import dialog hint not updated: %v", tt.Texts())
	clickProjectUI(t, tt, "取消")

	// Window-level ↑↓ keyboard switch works immediately upon entering the profile page.
	tt.Key(0, ui.KeyDown)
	requiref(t, a.userProfiles.Selected == "manual:grok", "KeyDown did not select next source: %q", a.userProfiles.Selected)
	tt.Key(0, ui.KeyUp)
	requiref(t, a.userProfiles.Selected == "codex", "KeyUp did not return to previous source: %q", a.userProfiles.Selected)

	// Failed profile without a prior document must still show "重新导入" consistently.
	a.userProfiles.Body, a.userProfiles.BodyKey = "", ""
	a.userProfiles.Directory.Profiles[0].Document = nil
	a.userProfiles.Directory.Profiles[0].Status = "failed"
	a.userProfiles.Directory.Profiles[0].CanGenerate = true
	tt.Frame()
	requiref(t, tt.HasText("重新导入"), "failed profile without document should show 重新导入, got: %v", tt.Texts())
}

func TestUserProfileLargeMarkdownVirtualizedRenderingLightAndDark(t *testing.T) {
	t.Cleanup(func() { applyAppearance(false) })

	// Build an ~80 KiB Markdown profile with headings, prose, lists, and fenced code blocks.
	var sb strings.Builder
	sb.WriteString("# 大篇幅用户画像基线\n\n")
	for sec := 0; sec < 60; sec++ {
		fmt.Fprintf(&sb, "## 第 %d 节：工程实践与协作习惯\n\n", sec)
		fmt.Fprintf(&sb, "- [2026-11-20] - 保持零侵入外置扩展与严格权限边界，段落索引 %d。\n", sec)
		sb.WriteString(strings.Repeat("这是一段用于验证 256 KiB 画像分块虚拟化渲染性能与正确性的长中文说明文本。", 12))
		sb.WriteString("\n\n```go\n")
		fmt.Fprintf(&sb, "func section%d() {\n\t// blank line inside fence must not split chunk\n\n\tprintln(%d)\n}\n", sec, sec)
		sb.WriteString("```\n\n")
	}
	largeBody := sb.String()
	requiref(t, len(largeBody) >= 40*1024, "expected large profile body > 40KiB, got %d", len(largeBody))

	chunks := splitProfileMarkdownChunks(largeBody)
	requiref(t, len(chunks) >= 10, "expected large profile split into multiple chunks, got %d", len(chunks))
	for idx, ch := range chunks {
		// Every chunk must have balanced ``` fences (never split inside a code block).
		if count := strings.Count(ch, "```"); count%2 != 0 {
			t.Fatalf("chunk %d split inside a fenced code block (``` count=%d):\n%s", idx, count, ch)
		}
	}

	for _, tc := range []struct {
		name string
		dark bool
	}{
		{name: "light", dark: false},
		{name: "dark", dark: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := profileUIFixture(t)
			if tc.dark {
				a.setAppearancePreference(appearanceDark)
			} else {
				a.setAppearancePreference(appearanceLight)
			}
			a.userProfiles.Body = largeBody
			a.userProfiles.BodyKey = "codex/synthetic/large-" + tc.name
			tt := ui.NewTester(a.View, 1200, 820)
			tt.SetDark(tc.dark)
			// Warm up 2 frames.
			tt.Frame()
			tt.Frame()

			requiref(t, !(!tt.HasText("Codex 对你的了解") || !tt.HasText("大篇幅用户画像基线")), "[%s] virtualized large profile missing header/title text", tc.name)
			firstVis, lastVis := a.userProfiles.ReaderList.Visible()
			requiref(t, !(lastVis < firstVis || lastVis >= len(chunks)), "[%s] expected virtualized subset of %d chunks, got visible=[%d,%d]", tc.name, len(chunks), firstVis, lastVis)

			// Measure 10 frames and verify virtualized rendering stays well within 16ms budget.
			samples := make([]time.Duration, 0, 10)
			for n := 0; n < 10; n++ {
				start := time.Now()
				tt.Frame()
				samples = append(samples, time.Since(start))
			}
			sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
			if !raceDetectorEnabled {
				if median := samples[len(samples)/2]; median > 16*time.Millisecond {
					t.Fatalf("[%s] large virtualized profile median frame %v exceeds 16ms budget", tc.name, median)
				}
			}

			// Verbatim copy still copies the entire raw body.
			clickProjectUI(t, tt, "复制正文")
			requiref(t, tt.Clipboard() == largeBody, "[%s] verbatim copy truncated or altered large body (got %d bytes want %d)", tc.name, len(tt.Clipboard()), len(largeBody))
		})
	}
}

func TestNormalizeProfileSourceNamesUsesSharedAgentNames(t *testing.T) {
	dir := userProfilesDirectory{Profiles: []userProfile{
		{ID: "1", Kind: "traex", Name: "TraeX"},
		{ID: "2", Kind: "trae_ide", Name: "TRAE IDE"},
		{ID: "3", Kind: "antigravity", Name: "antigravity"},
		{ID: "4", Kind: "manual", Name: "ChatGPT"},
		{ID: "5", Kind: "codex", Name: "Codex"},
	}}
	normalizeProfileSourceNames(&dir)
	got := []string{}
	for _, p := range dir.Profiles {
		got = append(got, p.Name)
	}
	require(t, strings.Join(got, "|") == "TRAE CLI|TRAE CN|Gemini App|ChatGPT|Codex", got)
}

func TestUserProfileEmptyAndSingleGroupPresentation(t *testing.T) {
	a := profileUIFixture(t)
	a.userProfiles.Directory.Profiles = nil
	a.userProfiles.Selected = ""
	a.userProfiles.Body, a.userProfiles.BodyKey = "", ""
	tt := ui.NewTester(a.View, 1200, 820)
	requiref(t, tt.HasText("未检测到本机 AI 工具") && tt.HasText("暂未检测到本机已安装的编码 Agent"), "empty detected hosts state missing: %v", tt.Texts())

	a.userProfiles.Directory.Profiles = []userProfile{
		{ID: "codex", Kind: "codex", Name: "Codex", Status: "manual", CanGenerate: true},
		{ID: "antigravity", Kind: "antigravity", Name: "Gemini App", Status: "manual", CanGenerate: true},
	}
	a.userProfiles.Selected = "codex"
	tt = ui.NewTester(a.View, 1200, 820)
	requiref(t, !tt.HasText("其他 AI"), "unexpected manual group heading when only coding agents exist: %v", tt.Texts())
	if got := (userProfile{Status: "failed", Error: "profile_save_unconfirmed"}).FailureLabel(); !strings.Contains(got, "画像保存未确认") {
		t.Fatalf("unexpected profile_save_unconfirmed label: %q", got)
	}
}

func TestUserProfileBackendStatusContractAndWorkingProgressViews(t *testing.T) {
	// ProfileFromAPI must decode float64 progress seconds and failure_detail from backend ExtraJSON.
	apiRow := api.UserProfileView{
		InstanceID:  "codex",
		Kind:        "codex",
		Name:        "Codex",
		Status:      "waiting",
		CanGenerate: true,
		Progress:    json.RawMessage(`{"elapsed_seconds":12.6,"idle_seconds":3.2,"process_state":"running"}`),
		Extra:       json.RawMessage(`{"failure_reason":"quota_unavailable","failure_detail":"本月额度已用尽"}`),
	}
	decoded := ProfileFromAPI(apiRow)
	requiref(t, decoded.Working() && decoded.IsRunning(), "waiting status must be recognized as working/running")
	requiref(t, decoded.ElapsedSec() == 13 && decoded.IdleSec() == 3, "float64 progress seconds lost: elapsed=%d idle=%d", decoded.ElapsedSec(), decoded.IdleSec())
	requiref(t, decoded.FailureDetail == "本月额度已用尽", "failure_detail lost: %q", decoded.FailureDetail)

	// Saved backend status ("saved") must show OK dot and "自动生成" instead of "尚未导入".
	savedProfile := userProfile{ID: "pi", Kind: "pi", Name: "pi", Status: "saved", Method: "agent", Updated: float64(time.Now().Unix()), CanGenerate: true, Document: &userProfileDocument{Dataset: "ds", ID: "doc"}}
	meta, isFail, dot := profileSourceMeta(savedProfile)
	requiref(t, !isFail && dot == "ok" && strings.Contains(meta, "自动生成") && !strings.Contains(meta, "尚未导入"), "saved status misclassified: meta=%q dot=%q", meta, dot)
	requiref(t, savedProfile.Label() == "自动生成" && savedProfile.StatusTone() == "ok", "saved label/tone mismatch: %q %q", savedProfile.Label(), savedProfile.StatusTone())

	// Queued / waiting / activity / saving must all render visible progress copy (never blank screen).
	for _, tc := range []struct {
		status   string
		expected string
	}{
		{"queued", "正在排队等待导出"},
		{"waiting", "正在向 Codex 请求画像"},
		{"activity", "正在接收 Codex 返回内容"},
		{"saving", "正在保存 Codex 画像"},
	} {
		a := profileUIFixture(t)
		a.userProfiles.Body, a.userProfiles.BodyKey = "", ""
		a.userProfiles.Directory.Profiles[0].Document = nil
		a.userProfiles.Directory.Profiles[0].Status = tc.status
		a.userProfiles.Directory.Profiles[0].CanGenerate = true
		a.userProfiles.Directory.Profiles[0].Progress.Elapsed = 15.4
		tt := ui.NewTester(a.View, 1200, 820)
		requiref(t, tt.HasText(tc.expected), "[%s] progress copy missing from view: %v", tc.status, tt.Texts())
		if tc.status != "saving" {
			requiref(t, tt.HasText("停止导入"), "[%s] stop button missing", tc.status)
		}
	}

	// Failed source without document must NOT show misleading "更新于 今天".
	a := profileUIFixture(t)
	a.userProfiles.Body, a.userProfiles.BodyKey = "", ""
	a.userProfiles.Directory.Profiles[0].Document = nil
	a.userProfiles.Directory.Profiles[0].Status = "failed"
	a.userProfiles.Directory.Profiles[0].CanGenerate = true
	a.userProfiles.Directory.Profiles[0].Updated = float64(time.Now().Unix())
	tt := ui.NewTester(a.View, 1200, 820)
	requiref(t, !tt.HasText("更新于 今天"), "failed empty profile must not display 更新于 今天")
	requiref(t, tt.HasText("上次从 Codex 导入未完成") && tt.HasText("重新导入"), "failed empty state should present nearby retry CTA")
}

func TestProfileMarkdownUnwrapWithAssistantIntroAndNestedFences(t *testing.T) {
	piBody := "我已直接检索历史会话记录，整理如下：\n\n```markdown\n## 协作指令\n\n- **文档语言**：默认中文\n\n```go\npackage main\nfunc main() {}\n```\n\n## 通用偏好\n\n- 结论先行\n```\n\n本次导出已包含全部内容。"
	unwrapped := profileReadingMarkdown(piBody)
	requiref(t, strings.Contains(unwrapped, "## 协作指令") && strings.Contains(unwrapped, "```go\npackage main") && strings.Contains(unwrapped, "## 通用偏好") && strings.Contains(unwrapped, "本次导出已包含全部内容。"), "unexpected unwrap output:\n%s", unwrapped)
	requiref(t, !strings.Contains(unwrapped, "```markdown"), "outer markdown fence was not stripped:\n%s", unwrapped)

	geminiBody := "```markdown\n暂无可确认的已保存记忆或过往对话上下文。\n```\n\n本次导出已包含当前存储上下文中的全部内容。"
	geminiUnwrapped := profileReadingMarkdown(geminiBody)
	requiref(t, !strings.Contains(geminiUnwrapped, "```") && strings.Contains(geminiUnwrapped, "暂无可确认的已保存记忆"), "explicit markdown fence without heading should still unwrap:\n%s", geminiUnwrapped)

	// Rendered UI must not turn piBody into a horizontal code scroll block.
	a := profileUIFixture(t)
	a.userProfiles.Body = piBody
	a.userProfiles.BodyKey = "pi/ds/1"
	tt := ui.NewTester(a.View, 1200, 820)
	requiref(t, tt.HasText("协作指令") && tt.HasText("通用偏好"), "unwrapped markdown sections not rendered")
	// Verbatim copy still copies exact raw body.
	clickProjectUI(t, tt, "复制正文")
	requiref(t, tt.Clipboard() == piBody, "verbatim copy altered raw body")
}

func TestUserProfileImportDialogPromptPreviewAndCopyFeedback(t *testing.T) {
	a := profileUIFixture(t)
	a.userProfiles.Selected = "manual:grok"
	a.userProfiles.Body, a.userProfiles.BodyKey = "", ""
	tt := ui.NewTester(a.View, 1200, 820)
	clickProjectUI(t, tt, "导入此来源画像")
	require(t, a.userProfiles.Open, "import dialog did not open")
	require(t, tt.HasText("查看提示词"), "prompt preview toggle missing")
	clickProjectUI(t, tt, "查看提示词")
	requiref(t, a.userProfiles.PromptExpanded && tt.HasText("收起提示词") && tt.HasText("尽可能保留我的原话"), "prompt preview did not expand")
	clickProjectUI(t, tt, "复制提示词")
	requiref(t, tt.Clipboard() == a.userProfiles.Directory.Prompt && tt.HasText("已复制"), "copy prompt feedback missing")
}
