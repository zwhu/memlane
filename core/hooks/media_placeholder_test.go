package hooks

import (
	"context"
	"slices"
	"strings"
	"testing"

	pi "github.com/zwhu/memlane/core/hooks/assets/pi"
)

func TestAntigravityImageOnlyTurnCapture(t *testing.T) {
	t.Setenv("MEMLANE_PROCESSING_SESSION", "")
	workspace := t.TempDir()
	cfg, requests := ingestGateway(t)

	t.Run("single image without text captures with placeholder deterministically", func(t *testing.T) {
		transcript := writeTranscriptJSONL(t,
			`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-08T03:30:00Z","content":"<USER_REQUEST>\n\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nThe current local time is: 2026-12-08T11:30:00+08:00.\n\nThe user has uploaded 1 image(s):\n- /tmp/media_1.jpg\n</ADDITIONAL_METADATA>","media":[{"mime_type":"image/png","uri":"/tmp/media_1.jpg"}]}`,
			`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-08T03:30:05Z","content":"这是截图里的报错原因。"}`,
		)
		payload := agyPayload(t, workspace, "conv-img-1", transcript, true, object{"lastUserInput": "", "terminationReason": "NO_TOOL_CALL"})
		got1 := capturedHook(t, HostAntigravity, Stop, payload, cfg, requests)
		got2 := capturedHook(t, HostAntigravity, Stop, payload, cfg, requests)
		content := got1["content"].(object)
		reject(t,
			got1["kind"] != "capture_qa" || got1["message_id"] != "turn:conv-img-1:0:1" ||
				content["question"] != "[图片]" || content["answer"] != "这是截图里的报错原因。" ||
				got1["message_id"] != got2["message_id"],
			"unexpected image-only capture: %+v", got1)
	})

	t.Run("multiple images without text count properly", func(t *testing.T) {
		transcript := writeTranscriptJSONL(t,
			`{"step_index":2,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-08T03:31:00Z","content":"","media":[{"uri":"/tmp/a.jpg"},{"mime_type":"image/png","uri":"/tmp/b.png"}]}`,
			`{"step_index":3,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-08T03:31:05Z","content":"两张图对比结果如下。"}`,
		)
		payload := agyPayload(t, workspace, "conv-img-2", transcript, true, nil)
		got := capturedHook(t, HostAntigravity, Stop, payload, cfg, requests)
		content := got["content"].(object)
		reject(t, content["question"] != "[图片 ×2]" || content["answer"] != "两张图对比结果如下。", "unexpected multi-image capture: %+v", got)
	})

	t.Run("non-image and mixed attachments use attachment placeholder", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			media string
			want  string
		}{
			{name: "single pdf", media: `[{"mime_type":"application/pdf","uri":"/tmp/spec.pdf"}]`, want: "[附件]"},
			{name: "image plus pdf", media: `[{"mime_type":"image/png","uri":"/tmp/a.png"},{"mime_type":"application/pdf","uri":"/tmp/spec.pdf"}]`, want: "[附件 ×2]"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				transcript := writeTranscriptJSONL(t,
					`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"","media":`+tc.media+`}`,
					`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","content":"已阅读附件。"}`,
				)
				payload := agyPayload(t, workspace, "conv-att-"+tc.name, transcript, true, nil)
				got := capturedHook(t, HostAntigravity, Stop, payload, cfg, requests)
				reject(t, got["content"].(object)["question"] != tc.want, "got question %q, want %q", got["content"].(object)["question"], tc.want)
			})
		}
	})

	t.Run("text plus image keeps original user text untouched", func(t *testing.T) {
		transcript := writeTranscriptJSONL(t,
			`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"<USER_REQUEST>\n为什么没有重试\n</USER_REQUEST>","media":[{"mime_type":"image/png","uri":"/tmp/a.jpg"}]}`,
			`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","content":"因为退避次数未清零。"}`,
		)
		payload := agyPayload(t, workspace, "conv-text-img", transcript, true, nil)
		got := capturedHook(t, HostAntigravity, Stop, payload, cfg, requests)
		reject(t, got["content"].(object)["question"] != "为什么没有重试", "text+image question altered: %+v", got)
	})

	t.Run("empty text without media is still skipped", func(t *testing.T) {
		transcript := writeTranscriptJSONL(t,
			`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"<USER_REQUEST>\n  \n</USER_REQUEST>","media":[]}`,
			`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","content":"你好"}`,
		)
		payload := agyPayload(t, workspace, "conv-empty", transcript, true, nil)
		skippedHook(t, HostAntigravity, Stop, payload, cfg, requests)
	})

	t.Run("inline stop payload with media captures without text", func(t *testing.T) {
		payload := mustJSON(t, object{
			"conversationId":         "conv-inline-img",
			"cwd":                    workspace,
			"last_assistant_message": "看到了截图中的错误。",
			"media":                  []object{{"mime_type": "image/png", "uri": "/tmp/shot.png"}},
		})
		got := capturedHook(t, HostAntigravity, Stop, payload, cfg, requests)
		reject(t, got["content"].(object)["question"] != "[图片]", "inline media capture failed: %+v", got)
	})

	t.Run("pre-invocation with empty text and media still skips recall", func(t *testing.T) {
		payload := mustJSON(t, object{
			"conversationId": "conv-img-recall",
			"cwd":            workspace,
			"lastUserInput":  "",
			"media":          []object{{"mime_type": "image/png", "uri": "/tmp/shot.png"}},
		})
		skippedHook(t, HostAntigravity, PreInvocation, payload, cfg, requests)
	})
}

func TestTranscriptImageOnlyTurnCapture(t *testing.T) {
	t.Setenv("MEMLANE_PROCESSING_SESSION", "")
	workspace := t.TempDir()
	cfg, requests := ingestGateway(t)

	for _, tc := range []struct {
		name  string
		host  string
		lines []string
		wantQ string
		wantA string
	}{
		{
			name: "codex item_completed UserMessage local_image only",
			host: HostCodex,
			lines: []string{
				`{"timestamp":"2026-12-08T03:00:00Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"t-1","item":{"type":"UserMessage","id":"u-1","content":[{"type":"local_image","path":"/var/folders/tmp/pasted.png"}]}}}`,
				`{"timestamp":"2026-12-08T03:00:05Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"t-1","item":{"type":"AgentMessage","content":[{"type":"Text","text":"这是 Codex 的分析结果。"}]}}}`,
			},
			wantQ: "[图片]",
			wantA: "这是 Codex 的分析结果。",
		},
		{
			name: "codex event_msg user_message with images and local_images only",
			host: HostCodex,
			lines: []string{
				`{"timestamp":"2026-12-08T03:01:00Z","type":"event_msg","payload":{"type":"user_message","turn_id":"t-2","message":"","images":["data:image/png;base64,AAA"],"local_images":["/tmp/b.png"]}}`,
				`{"timestamp":"2026-12-08T03:01:05Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"t-2","last_agent_message":"两张图我都看了。"}}`,
			},
			wantQ: "[图片 ×2]",
			wantA: "两张图我都看了。",
		},
		{
			name: "codex response_item input_image only",
			host: HostCodex,
			lines: []string{
				`{"timestamp":"2026-12-08T03:02:00Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,AAA"}]}}`,
				`{"timestamp":"2026-12-08T03:02:04Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"单张 input_image 回复。"}]}}`,
			},
			wantQ: "[图片]",
			wantA: "单张 input_image 回复。",
		},
		{
			name: "codex event_msg and response_item merge answer for same image-only turn",
			host: HostCodex,
			lines: []string{
				`{"timestamp":"2026-12-08T03:03:00Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,AAA"}]}}`,
				`{"timestamp":"2026-12-08T03:03:00Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"t-merge","item":{"type":"UserMessage","id":"u-merge","content":[{"type":"local_image","path":"/tmp/pasted.png"}]}}}`,
				`{"timestamp":"2026-12-08T03:03:06Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"来自 response_item 的回答。"}]}}`,
			},
			wantQ: "[图片]",
			wantA: "来自 response_item 的回答。",
		},
		{
			name: "traex item_completed UserMessage image only",
			host: HostTraeX,
			lines: []string{
				`{"timestamp":"2026-12-08T03:04:00Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"t-tr","item":{"type":"UserMessage","id":"u-tr","content":[{"type":"image","image_url":"tos-cn-beijing/sample"}]}}}`,
				`{"timestamp":"2026-12-08T03:04:04Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"t-tr","item":{"type":"AgentMessage","content":[{"type":"Text","text":"TRAE CLI 回复。"}]}}}`,
			},
			wantQ: "[图片]",
			wantA: "TRAE CLI 回复。",
		},
		{
			name: "claude-style user image block only",
			host: HostCodex,
			lines: []string{
				`{"timestamp":"2026-12-08T03:05:00Z","type":"user","uuid":"u-c1","message":{"content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAA"}}]}}`,
				`{"timestamp":"2026-12-08T03:05:03Z","type":"assistant","message":{"content":[{"type":"text","text":"图片里的按钮偏左了。"}]}}`,
			},
			wantQ: "[图片]",
			wantA: "图片里的按钮偏左了。",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			transcript := writeTranscriptJSONL(t, tc.lines...)
			payload := mustJSON(t, object{
				"session_id":      "sess-" + tc.name,
				"cwd":             workspace,
				"transcript_path": transcript,
			})
			got := capturedHook(t, tc.host, Stop, payload, cfg, requests)
			content := got["content"].(object)
			reject(t, content["question"] != tc.wantQ || content["answer"] != tc.wantA,
				"got (q=%q, a=%q), want (%q, %q)", content["question"], content["answer"], tc.wantQ, tc.wantA)
		})
	}

	t.Run("claude-style tool_result image is not treated as user prompt", func(t *testing.T) {
		transcript := writeTranscriptJSONL(t,
			`{"timestamp":"2026-12-08T03:06:00Z","type":"user","uuid":"u-tool","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAA"}}]}]}}`,
			`{"timestamp":"2026-12-08T03:06:03Z","type":"assistant","message":{"content":[{"type":"text","text":"工具截图已处理。"}]}}`,
		)
		units := parseTranscriptUnits([]byte(readConfig(t, transcript)))
		reject(t, len(units) != 0, "tool_result with image must not create a prompt unit, got %+v", units)
	})

	t.Run("pi inline capture with images array and empty question", func(t *testing.T) {
		payload := mustJSON(t, object{
			"session_id": "sess-pi-img",
			"cwd":        workspace,
			"turn_id":    "pi-turn-1",
			"images":     []object{{"type": "image", "mimeType": "image/png", "data": "AAA"}, {"type": "image", "mimeType": "image/jpeg", "data": "BBB"}},
			"answer":     "已查看两张截图。",
		})
		out, err := Handle(context.Background(), HostPi, "capture", payload, cfg)
		requireOK(t, err)
		reject(t, string(out) != `{"status":"complete"}`, "unexpected pi output: %s", out)
		got := receiveHook(t, requests)
		content := got["content"].(object)
		reject(t, content["question"] != "[图片 ×2]" || content["answer"] != "已查看两张截图。", "unexpected pi image capture: %+v", got)
	})
}

func TestPiIndexSupportsImageOnlyCaptureAndLegacyDigest(t *testing.T) {
	const previousIndexDigest = "75f4cf04330cbc162dcdf64cd95fe774653080b6639e0e6b9094e0c38ff31747"
	if !slices.Contains(piLegacyDigests["index.ts"], previousIndexDigest) {
		t.Fatalf("piLegacyDigests[index.ts] missing previous release digest %s", previousIndexDigest)
	}
	raw, err := pi.Assets.ReadFile("index.ts")
	requireOK(t, err)
	src := string(raw)
	for _, want := range []string{"mediaPlaceholder", "captureQuestion", "if (!prompt || processing())", "!captureQuestion"} {
		if !strings.Contains(src, want) {
			t.Fatalf("embedded pi index.ts missing %q", want)
		}
	}
}
