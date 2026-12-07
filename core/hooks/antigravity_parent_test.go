package hooks

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestResolveAntigravityParentAdversarial(t *testing.T) {
	const (
		coordinatorUUID = "11111111-1111-4111-8111-111111111111"
		siblingUUID     = "22222222-2222-4222-8222-222222222222"
		otherSibling    = "33333333-3333-4333-8333-333333333333"
		workerUUID      = "44444444-4444-4444-8444-444444444444"
		helperUUID      = "55555555-5555-4555-8555-555555555555"
		subagentUUID    = "66666666-6666-4666-8666-666666666666"
		mainSessionUUID = "77777777-7777-4777-8777-777777777777"
		btwUUID         = "88888888-8888-4888-8888-888888888888"
	)

	sysMsg := func(step int, sender, body string) string {
		if sender == "" {
			return agySystem(t, step, fmt.Sprintf("<SYSTEM_MESSAGE>\n%s\n</SYSTEM_MESSAGE>", body), nil)
		}
		return agySystem(t, step, fmt.Sprintf(
			"The following is a <SYSTEM_MESSAGE> not actually sent by the user.\n\n<SYSTEM_MESSAGE>\n[Message] timestamp=2026-12-07T12:00:00Z sender=%s priority=MESSAGE_PRIORITY_HIGH content=%s\n</SYSTEM_MESSAGE>",
			sender, body,
		), nil)
	}

	t.Run("skips sibling swarm board notice and ignores body mention", func(t *testing.T) {
		brainRoot := t.TempDir()
		transcript := writeBrainTranscript(t, brainRoot, workerUUID,
			sysMsg(0, siblingUUID, "[swarm] new board message #1"),
			sysMsg(1, coordinatorUUID, "You have just started. Your assignment (recorded on the board as #2 for @fixer):\n\nSkip [swarm] new board message notices safely."),
			agyAssistant(t, 2, "Working on it.", nil),
		)
		parent, role, err := resolveAntigravityParent(object{
			"conversationId": workerUUID,
			"transcriptPath": transcript,
		})
		reject(t, err != nil || parent != "antigravity-"+coordinatorUUID || role != "fixer",
			"got parent=%q role=%q err=%v", parent, role, err)
	})

	t.Run("scans past more than 8 notices and hooks and prefers swarm assignment over earlier fallback", func(t *testing.T) {
		brainRoot := t.TempDir()
		var lines []string
		for i := range 6 {
			lines = append(lines, sysMsg(len(lines), siblingUUID, fmt.Sprintf("[swarm] new board message #%d", i+1)))
		}
		for range 4 {
			lines = append(lines, sysMsg(len(lines), "", "PreInvocation hook injected memory context"))
		}
		// Earlier non-broadcast message from another sibling must not shadow the real swarm assignment.
		lines = append(lines, sysMsg(len(lines), otherSibling, "Early peer ping before assignment"))
		lines = append(lines, sysMsg(len(lines), coordinatorUUID, "You have just started. Your assignment (recorded on the board as #11 for @verifier):\n\nVerify results."))
		lines = append(lines, agyAssistant(t, len(lines), "Starting verification.", nil))

		transcript := writeBrainTranscript(t, brainRoot, workerUUID, lines...)
		parent, role, err := resolveAntigravityParent(object{
			"conversationId": workerUUID,
			"transcriptPath": transcript,
		})
		reject(t, err != nil || parent != "antigravity-"+coordinatorUUID || role != "verifier",
			"got parent=%q role=%q err=%v", parent, role, err)
	})

	t.Run("preserves legitimate two-level worker helper nesting without members.json", func(t *testing.T) {
		brainRoot := t.TempDir()
		// Coordinator has members.json, but worker does not.
		coordSwarmDir := filepath.Join(brainRoot, coordinatorUUID, ".system_generated", "swarm")
		requireOK(t, os.MkdirAll(coordSwarmDir, 0o700))
		writeConfig(t, filepath.Join(coordSwarmDir, "members.json"),
			fmt.Sprintf(`{"members":{"coordinator":{"conversation_id":%q},"worker":{"conversation_id":%q}}}`, coordinatorUUID, workerUUID))

		transcript := writeBrainTranscript(t, brainRoot, helperUUID,
			sysMsg(0, siblingUUID, "[swarm] new board message #5"),
			sysMsg(1, workerUUID, "You have just started. Your assignment (recorded on the board as #6 for @helper-parser):\n\nParse fixtures."),
			agyAssistant(t, 2, "Parsing.", nil),
		)
		parent, role, err := resolveAntigravityParent(object{
			"conversationId": helperUUID,
			"transcriptPath": transcript,
		})
		reject(t, err != nil || parent != "antigravity-"+workerUUID || role != "helper-parser",
			"got parent=%q role=%q err=%v", parent, role, err)
	})

	t.Run("falls back to first non-broadcast system sender for invoke_subagent", func(t *testing.T) {
		brainRoot := t.TempDir()
		defaultTranscript := writeBrainTranscript(t, brainRoot, subagentUUID,
			sysMsg(0, coordinatorUUID, "Audit core/hooks for dead code and report findings."),
			agyAssistant(t, 1, "Auditing.", nil),
		)
		parent, role, err := resolveAntigravityParent(object{
			"conversationId": subagentUUID,
			"transcriptPath": defaultTranscript,
		})
		reject(t, err != nil || parent != "antigravity-"+coordinatorUUID || role != "subagent",
			"default subagent: got parent=%q role=%q err=%v", parent, role, err)

		labeledTranscript := writeBrainTranscript(t, brainRoot, workerUUID,
			sysMsg(0, coordinatorUUID, "subagent_role: auditor\nAudit core/hooks for dead code."),
			agyAssistant(t, 1, "Auditing.", nil),
		)
		parent, role, err = resolveAntigravityParent(object{
			"conversationId": workerUUID,
			"transcriptPath": labeledTranscript,
		})
		reject(t, err != nil || parent != "antigravity-"+coordinatorUUID || role != "auditor",
			"labeled subagent: got parent=%q role=%q err=%v", parent, role, err)
	})

	t.Run("keeps main sessions and self-referenced or notice-only sessions unlinked", func(t *testing.T) {
		cases := []struct {
			name  string
			lines []string
		}{
			{
				name: "first record user explicit",
				lines: []string{
					agyUser(t, 0, "<USER_REQUEST>\nFix bug\n</USER_REQUEST>", nil),
					agyAssistant(t, 1, "Fixing.", nil),
				},
			},
			{
				name: "hook injection without sender before user",
				lines: []string{
					sysMsg(0, "", "PreInvocation hook context"),
					agyUser(t, 1, "<USER_REQUEST>\nFix bug\n</USER_REQUEST>", nil),
				},
			},
			{
				name: "only swarm board notice before model",
				lines: []string{
					sysMsg(0, siblingUUID, "[swarm] new board message #1"),
					agyAssistant(t, 1, "Idle.", nil),
				},
			},
			{
				name: "self-referenced sender ignored",
				lines: []string{
					sysMsg(0, mainSessionUUID, "You have just started. Your assignment (recorded on the board as #1 for @self):\n\nLoop."),
					agyAssistant(t, 1, "Done.", nil),
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				transcript := writeBrainTranscript(t, t.TempDir(), mainSessionUUID, tc.lines...)
				parent, role, err := resolveAntigravityParent(object{
					"conversationId": mainSessionUUID,
					"transcriptPath": transcript,
				})
				reject(t, err != nil || parent != "" || role != "",
					"got parent=%q role=%q err=%v", parent, role, err)
			})
		}
	})

	t.Run("preserves explicit parentConversationId and btw fallback", func(t *testing.T) {
		root := t.TempDir()
		transcript := writeBrainTranscript(t, filepath.Join(root, "brain"), btwUUID,
			agyUser(t, 0, "<USER_REQUEST>\nQuick question\n</USER_REQUEST>", nil),
		)
		requireOK(t, os.Mkdir(filepath.Join(root, "conversations"), 0o700))
		db, err := sql.Open("sqlite", filepath.Join(root, "conversations", btwUUID+".db"))
		requireOK(t, err)
		defer db.Close()
		_, err = db.Exec(`CREATE TABLE trajectory_meta(cascade_id TEXT, trajectory_type INTEGER);
			CREATE TABLE parent_references(idx INTEGER PRIMARY KEY, data BLOB)`)
		requireOK(t, err)
		ref := []byte("\x0a\x24" + btwUUID + "\x10\xb9\x04\x18\x04\x20\x84\x01\x28\x02\x32\x24" + coordinatorUUID)
		_, err = db.Exec("INSERT INTO parent_references VALUES(0,?)", ref)
		requireOK(t, err)
		_, err = db.Exec("INSERT INTO trajectory_meta VALUES(?,22)", btwUUID)
		requireOK(t, err)

		parent, role, err := resolveAntigravityParent(object{
			"conversationId": btwUUID,
			"transcriptPath": transcript,
		})
		reject(t, err != nil || parent != "antigravity-"+coordinatorUUID || role != "btw",
			"btw fallback: got parent=%q role=%q err=%v", parent, role, err)

		parent, role, err = resolveAntigravityParent(object{
			"conversationId":       btwUUID,
			"transcriptPath":       transcript,
			"parentConversationId": workerUUID,
			"subagent_role":        "custom-role",
		})
		reject(t, err != nil || parent != "antigravity-"+workerUUID || role != "custom-role",
			"explicit parent: got parent=%q role=%q err=%v", parent, role, err)

		parent, role, err = resolveAntigravityParent(object{
			"conversationId":       btwUUID,
			"transcriptPath":       transcript,
			"parentConversationId": btwUUID,
			"subagent_role":        "custom-role",
		})
		reject(t, err != nil || parent != "" || role != "",
			"explicit self parent: got parent=%q role=%q err=%v", parent, role, err)
	})
}
