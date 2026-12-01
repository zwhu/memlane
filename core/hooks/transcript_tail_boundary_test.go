package hooks

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestStopTranscriptPreservesCompleteLinesAtOneMiBBoundary(t *testing.T) {
	t.Setenv("MEMLANE_PROCESSING_SESSION", "")
	const question = "Question at the tail boundary"
	const answer = "Answer after a damaged record"
	const promptTime = "2026-11-26T07:00:00Z"
	const answerTime = "2026-11-26T07:00:05Z"
	const tailLimit = 1 << 20
	for _, host := range []struct {
		name, question, answer, messageID string
		payload                           func(workspace, path string) object
	}{
		{
			name:      HostAntigravity,
			question:  `{"step_index":8,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"` + promptTime + `","content":"` + question + `"}`,
			answer:    `{"step_index":9,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"` + answerTime + `","content":"` + answer + `"}`,
			messageID: "turn:bounded:8:9",
			payload: func(workspace, path string) object {
				return object{"conversationId": "bounded", "cwd": workspace, "transcriptPath": path}
			},
		},
		{
			name:      HostCodex,
			question:  `{"timestamp":"` + promptTime + `","type":"event_msg","payload":{"type":"item_completed","turn_id":"bounded","item":{"type":"UserMessage","id":"u","content":[{"type":"text","text":"` + question + `"}]}}}`,
			answer:    `{"timestamp":"` + answerTime + `","type":"event_msg","payload":{"type":"task_complete","turn_id":"bounded","last_agent_message":"` + answer + `"}}`,
			messageID: "bounded",
			payload: func(workspace, path string) object {
				return object{"session_id": "bounded", "cwd": workspace, "transcript_path": path}
			},
		},
	} {
		t.Run(host.name, func(t *testing.T) {
			for _, tc := range []struct {
				name, prefix string
				wantCapture  bool
			}{
				{name: "starts_at_complete_question", prefix: "previous damaged line\n", wantCapture: true},
				{name: "starts_inside_a_line", prefix: strings.Replace(host.question, question, "Question before the tail window", 1) + "\ndamaged-prefix:"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					lines := host.question + "\n{damaged json\n" + host.answer + "\n"
					// writeTranscriptJSONL adds the final newline. Put the first question byte exactly at the tail limit.
					path := writeTranscriptJSONL(t, tc.prefix+lines+strings.Repeat(" ", tailLimit-len(lines)-1))
					var requests []object
					cfg := Config{GatewayURL: "http://127.0.0.1:1234", KeyFile: privateKey(t),
						HTTPClient: localHandler(func(w http.ResponseWriter, r *http.Request) {
							if r.Method != http.MethodPost || r.URL.Path != "/ingest" {
								t.Errorf("unexpected hook request %s %s", r.Method, r.URL.Path)
							}
							var request object
							if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
								t.Errorf("decode hook request: %v", err)
							}
							requests = append(requests, request)
							w.WriteHeader(http.StatusAccepted)
						}),
					}
					out, err := Handle(context.Background(), host.name, Stop, mustJSON(t, host.payload(t.TempDir(), path)), cfg)
					if err != nil || string(out) != "{}" {
						t.Fatalf("Stop returned %s, err=%v", out, err)
					}
					if !tc.wantCapture {
						if len(requests) != 0 {
							t.Fatalf("Stop used a question outside the tail or inside a damaged line: %+v", requests)
						}
						return
					}
					if len(requests) != 1 {
						t.Fatalf("complete lines at the limit should capture one turn: %+v", requests)
					}
					got := requests[0]
					content, ok := got["content"].(object)
					if !ok || got["host"] != host.name || got["kind"] != "capture_qa" || got["message_id"] != host.messageID ||
						content["question"] != question || content["answer"] != answer || content["prompt_time"] != promptTime || content["time"] != answerTime {
						t.Fatalf("Stop did not capture the complete turn at the tail boundary: %+v", got)
					}
				})
			}
		})
	}
}
