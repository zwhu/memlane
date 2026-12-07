package hooks

import (
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	maxTranscriptTailBytes = 1 << 20
	maxTranscriptHeadBytes = 64 << 10
	maxSwarmMembersBytes   = 128 << 10
	maxHeadSystemScan      = 64
)

type antigravityTranscriptRecord struct {
	StepIndex       *int     `json:"step_index"`
	Source          string   `json:"source"`
	Type            string   `json:"type"`
	Status          string   `json:"status"`
	CreatedAt       string   `json:"created_at"`
	Content         string   `json:"content"`
	TruncatedFields []string `json:"truncated_fields"`
}

func normalizeAntigravitySessionID(id string) string {
	id = strings.TrimSpace(id)
	if id == "" || hasAnyPrefix(strings.ToLower(id), []string{"antigravity-", "antigravity_", "agy-", "agy_"}) {
		return id
	}
	return "antigravity-" + id
}

func antigravitySessionID(in object) string {
	return normalizeAntigravitySessionID(stringField(in, "conversationId", "session_id"))
}

func stripXMLTagBlock(s, tag string) string {
	open, close := "<"+tag+">", "</"+tag+">"
	for {
		before, after, found := strings.Cut(s, open)
		if !found {
			return s
		}
		_, remainder, _ := strings.Cut(after, close)
		s = before + remainder
	}
}

func cleanAntigravityUserText(raw string) string {
	text := strings.TrimSpace(raw)
	const openReq, closeReq = "<USER_REQUEST>", "</USER_REQUEST>"
	if _, rest, found := strings.Cut(text, openReq); found {
		if end := strings.LastIndex(rest, closeReq); end >= 0 {
			return strings.TrimSpace(rest[:end])
		}
		text = rest
	}
	return strings.TrimSpace(stripXMLTagBlock(stripXMLTagBlock(text, "ADDITIONAL_METADATA"), "USER_SETTINGS_CHANGE"))
}

func firstStringElem(raw any) string {
	switch list := raw.(type) {
	case []any:
		if len(list) != 0 {
			value, _ := list[0].(string)
			return strings.TrimSpace(value)
		}
	case []string:
		if len(list) != 0 {
			return strings.TrimSpace(list[0])
		}
	}
	return ""
}

func intField(in object, key string) (int, bool) {
	switch value := in[key].(type) {
	case float64:
		return int(value), math.Trunc(value) == value
	case int:
		return value, true
	case int64:
		return int(value), true
	case json.Number:
		n, err := value.Int64()
		return int(n), err == nil
	}
	return 0, false
}

func readAntigravityTranscriptTail(path string) ([]antigravityTranscriptRecord, error) {
	raw, err := readTranscriptTailBytes(path)
	return slices.Collect(transcriptRecords[antigravityTranscriptRecord](raw)), err
}

func isAntigravityUserRecord(rec antigravityTranscriptRecord) bool {
	return rec.Source == "USER_EXPLICIT" && rec.Type == "USER_INPUT" && rec.Status == "DONE"
}

func isAntigravityAssistantRecord(rec antigravityTranscriptRecord) bool {
	return rec.Source == "MODEL" && rec.Type == "PLANNER_RESPONSE" && rec.Status == "DONE" && strings.TrimSpace(rec.Content) != ""
}

func latestAntigravityUser(records []antigravityTranscriptRecord) int {
	for i, record := range slices.Backward(records) {
		if isAntigravityUserRecord(record) {
			return i
		}
	}
	return -1
}

func openTranscriptFile(path string) (*os.File, os.FileInfo, error) {
	if path == "" {
		return nil, nil, nil
	}
	if !filepath.IsAbs(path) {
		return nil, nil, ErrInput
	}
	f, info, err := openVerifiedRegular(path, func(info os.FileInfo) bool { return info.Mode().IsRegular() })
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, ErrInput
	}
	return f, info, nil
}

func readRegularFileHead(path string, maxBytes int64) ([]byte, error) {
	return readTranscriptBytes(path, maxBytes, false)
}

var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
var roleNamePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)

func isUUID(s string) bool          { return uuidPattern.MatchString(s) }
func isValidRoleName(s string) bool { return roleNamePattern.MatchString(s) }

func extractAntigravityMessageSender(content string) string {
	header, _, _ := strings.Cut(content, "content=")
	for field := range strings.FieldsFuncSeq(header, func(r rune) bool { return strings.ContainsRune(" \t\r\n", r) }) {
		if sender, ok := strings.CutPrefix(field, "sender="); ok && isUUID(sender) {
			return sender
		}
	}
	return ""
}

func antigravityMessageBody(content string) string {
	_, body, found := strings.Cut(content, "content=")
	if !found {
		return ""
	}
	body, _, _ = strings.Cut(body, "</SYSTEM_MESSAGE>")
	return strings.TrimSpace(body)
}

func isAntigravitySwarmBoardNotice(content string) bool {
	return strings.HasPrefix(antigravityMessageBody(content), "[swarm] new board message")
}

func isAntigravitySwarmAssignment(content string) bool {
	body := antigravityMessageBody(content)
	if body == "" {
		return false
	}
	return strings.HasPrefix(body, "You have just started. Your assignment") ||
		extractAntigravitySwarmRoleFromContent(content) != ""
}

func antigravityMessageOpening(content string) string {
	if _, body, found := strings.Cut(content, "content="); found {
		content = body
	}
	opening, _, _ := strings.Cut(content, "\n\n")
	return opening
}

var swarmRolePattern = regexp.MustCompile("for @([a-zA-Z0-9][a-zA-Z0-9_-]{0,63})[ \\t]*\\)?:")

func extractAntigravitySwarmRoleFromContent(content string) string {
	if match := swarmRolePattern.FindStringSubmatch(antigravityMessageOpening(content)); match != nil {
		return match[1]
	}
	return ""
}

func extractAntigravitySubagentRoleLine(content string) string {
	opening := antigravityMessageOpening(content)
	for line := range strings.SplitSeq(opening, "\n") {
		trimmed := strings.TrimSpace(line)
		lower := strings.ToLower(trimmed)
		for _, prefix := range []string{"subagent_role:", "subagent_role=", "subagent role:"} {
			if strings.HasPrefix(lower, prefix) {
				candidate := strings.TrimSpace(trimmed[len(prefix):])
				if sep := strings.IndexAny(candidate, " \t,;.)"); sep >= 0 {
					candidate = candidate[:sep]
				}
				if isValidRoleName(candidate) {
					return candidate
				}
			}
		}
	}
	return ""
}

func antigravityBrainRootAndConvID(transcriptPath string) (string, string, bool) {
	if !filepath.IsAbs(transcriptPath) {
		return "", "", false
	}
	clean := filepath.Clean(transcriptPath)
	logsDir := filepath.Dir(clean)
	sysDir := filepath.Dir(logsDir)
	convDir := filepath.Dir(sysDir)
	brainRoot := filepath.Dir(convDir)
	if filepath.Base(logsDir) != "logs" || filepath.Base(sysDir) != ".system_generated" {
		return "", "", false
	}
	convID := filepath.Base(convDir)
	if convID == "" || convID == "." || convID == string(filepath.Separator) || brainRoot == convDir {
		return "", "", false
	}
	return brainRoot, convID, true
}

func lookupAntigravitySwarmMemberRole(transcriptPath, parentUUID, currentSessionID string) (string, error) {
	brainRoot, pathConvID, ok := antigravityBrainRootAndConvID(transcriptPath)
	if !ok || !isUUID(parentUUID) {
		return "", nil
	}
	currentSessionID = cmp.Or(currentSessionID, normalizeAntigravitySessionID(pathConvID))
	membersPath := filepath.Join(brainRoot, parentUUID, ".system_generated", "swarm", "members.json")
	raw, err := readRegularFileHead(membersPath, maxSwarmMembersBytes)
	if err != nil {
		return "", err
	}
	var doc struct {
		Members map[string]struct {
			ConversationID string `json:"conversation_id"`
		} `json:"members"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		// Malformed members.json should not block capture; allow role lookup to continue.
		return "", nil
	}
	for _, key := range slices.Sorted(maps.Keys(doc.Members)) {
		member := doc.Members[key]
		if member.ConversationID != "" && strings.EqualFold(normalizeAntigravitySessionID(member.ConversationID), currentSessionID) {
			return strings.TrimSpace(key), nil
		}
	}
	return "", nil
}

func resolveAntigravityParent(in object) (string, string, error) {
	transcriptPath := stringField(in, "transcriptPath", "transcript_path")
	currentSessionID := antigravitySessionID(in)
	if currentSessionID == "" {
		_, convID, _ := antigravityBrainRootAndConvID(transcriptPath)
		currentSessionID = normalizeAntigravitySessionID(convID)
	}
	explicitRole := stringField(in, "subagent_role", "subagentRole")
	if explicitParent := stringField(in, "parentConversationId", "parent_session_id"); explicitParent != "" {
		parentSessionID := normalizeAntigravitySessionID(explicitParent)
		if currentSessionID != "" && strings.EqualFold(parentSessionID, currentSessionID) {
			return "", "", nil
		}
		role := explicitRole
		if role == "" && antigravityBTWParent(transcriptPath, currentSessionID) == parentSessionID {
			role = "btw"
		}
		return parentSessionID, cmp.Or(role, "subagent"), nil
	}
	if transcriptPath == "" {
		return "", "", nil
	}
	raw, err := readRegularFileHead(transcriptPath, maxTranscriptHeadBytes)
	if err != nil {
		return "", "", err
	}
	var parentUUID, matchedContent string
	var fallbackParentUUID, fallbackContent string
	scanned := 0
	for rec := range transcriptRecords[antigravityTranscriptRecord](raw) {
		if scanned == maxHeadSystemScan {
			break
		}
		scanned++
		if rec.Source == "USER_EXPLICIT" || rec.Type == "USER_INPUT" || rec.Source == "MODEL" {
			break
		}
		if rec.Type != "SYSTEM_MESSAGE" {
			continue
		}
		sender := extractAntigravityMessageSender(rec.Content)
		if sender == "" {
			continue
		}
		if currentSessionID != "" && strings.EqualFold(normalizeAntigravitySessionID(sender), currentSessionID) {
			continue
		}
		if isAntigravitySwarmBoardNotice(rec.Content) {
			continue
		}
		if isAntigravitySwarmAssignment(rec.Content) {
			parentUUID = sender
			matchedContent = rec.Content
			break
		}
		if fallbackParentUUID == "" {
			fallbackParentUUID = sender
			fallbackContent = rec.Content
		}
	}
	if parentUUID == "" {
		parentUUID = fallbackParentUUID
		matchedContent = fallbackContent
	}
	if parentUUID == "" {
		if parent := antigravityBTWParent(transcriptPath, currentSessionID); parent != "" {
			return parent, "btw", nil
		}
		return "", "", nil
	}
	parentSessionID := normalizeAntigravitySessionID(parentUUID)
	role := explicitRole
	if role == "" {
		role = extractAntigravitySwarmRoleFromContent(matchedContent)
	}
	if role == "" {
		role, err = lookupAntigravitySwarmMemberRole(transcriptPath, parentUUID, currentSessionID)
		if err != nil {
			return "", "", err
		}
	}
	if role == "" {
		role = extractAntigravitySubagentRoleLine(matchedContent)
	}
	return parentSessionID, cmp.Or(role, "subagent"), nil
}

func antigravityUserMatchesQuery(user antigravityTranscriptRecord, query string) bool {
	content := cleanAntigravityUserText(user.Content)
	cleanQuery := cleanAntigravityUserText(query)
	if content == "" || cleanQuery == "" {
		return false
	}
	return content == cleanQuery ||
		len(user.TruncatedFields) > 0 && len(content) >= 64 && strings.HasPrefix(cleanQuery, content[:64])
}

func shouldSkipAntigravityRecall(in object, query string) (bool, error) {
	if path := stringField(in, "transcriptPath", "transcript_path"); path != "" {
		records, err := readAntigravityTranscriptTail(path)
		if err != nil {
			return false, err
		}
		if idx := latestAntigravityUser(records); idx >= 0 && antigravityUserMatchesQuery(records[idx], query) {
			return slices.ContainsFunc(records[idx+1:], func(rec antigravityTranscriptRecord) bool {
				return rec.Source == "MODEL"
			}), nil
		}
	}
	inv, ok := intField(in, "invocationNum")
	return ok && inv > 0, nil
}

func normalizeAntigravityToolCapture(in object) object {
	out := maps.Clone(in)
	if call, ok := in["toolCall"].(object); ok {
		if stringField(out, "tool_name", "origin_function") == "" {
			putString(out, "tool_name", rawStringField(call, "name"))
		}
		if stringField(out, "tool_use_id", "call_id") == "" {
			copyStringField(out, "tool_use_id", call, "id")
		}
		args, exists := call["args"]
		if _, key := presentField(out, "tool_input", "method_params"); key == "" && exists {
			out["tool_input"] = args
		}
	}
	if stringField(out, "tool_use_id", "call_id") == "" {
		if stepIdx, ok := intField(in, "stepIdx"); ok {
			out["tool_use_id"] = "step:" + strconv.Itoa(stepIdx)
		}
	}
	return out
}

func normalizeAntigravityStopCapture(in object) (object, bool, error) {
	if stringField(in, "terminationReason") == "USER_CANCELED" {
		return nil, false, nil
	}
	convID := stringField(in, "conversationId", "session_id")
	if answer := stringField(in, "answer", "last_assistant_message"); answer != "" {
		question := cleanAntigravityUserText(stringField(in, "question", "prompt"))
		if question == "" {
			question = cleanAntigravityUserText(stringField(in, "lastUserInput"))
		}
		if question == "" {
			return nil, false, nil
		}
		out := maps.Clone(in)
		out["question"] = question
		if stringField(out, "turn_id", "event_id", "message_id") == "" {
			out["message_id"] = hashedTurnID(convID, question, answer)
		}
		return out, true, nil
	}
	path := stringField(in, "transcriptPath", "transcript_path")
	if path == "" {
		return nil, false, nil
	}
	records, err := readAntigravityTranscriptTail(path)
	if err != nil {
		return nil, false, err
	}
	userIdx := latestAntigravityUser(records)
	if userIdx < 0 {
		return nil, false, nil
	}
	user := records[userIdx]
	var assistant antigravityTranscriptRecord
	for _, rec := range slices.Backward(records[userIdx+1:]) {
		if isAntigravityAssistantRecord(rec) {
			assistant = rec
			break
		}
	}
	question := cleanAntigravityUserText(user.Content)
	if lastInput := cleanAntigravityUserText(stringField(in, "lastUserInput", "question", "prompt")); lastInput != "" && (question == "" || len(user.TruncatedFields) > 0) {
		question = lastInput
	}
	answer := strings.TrimSpace(assistant.Content)
	if question == "" || answer == "" {
		return nil, false, nil
	}
	out := maps.Clone(in)
	out["question"] = question
	out["answer"] = answer
	out["message_id"] = antigravityTurnMessageID(convID, user.StepIndex, assistant.StepIndex, question, answer)
	if validRFC3339(user.CreatedAt) {
		out["prompt_time"], out["time"] = user.CreatedAt, user.CreatedAt
	}
	if validRFC3339(assistant.CreatedAt) {
		out["time"] = assistant.CreatedAt
	}
	return out, true, nil
}

func validRFC3339(value string) bool {
	_, err := time.Parse(time.RFC3339Nano, value)
	return err == nil
}

func antigravityTurnMessageID(convID string, userStep, assistantStep *int, question, answer string) string {
	if userStep == nil || assistantStep == nil {
		return hashedTurnID(convID, question, answer)
	}
	if convID != "" {
		convID += ":"
	}
	return fmt.Sprintf("turn:%s%d:%d", convID, *userStep, *assistantStep)
}

func hashedTurnID(fields ...string) string {
	raw, _ := json.Marshal(fields)
	sum := sha256.Sum256(raw)
	return fmt.Sprintf("turn:%x", sum[:12])
}
