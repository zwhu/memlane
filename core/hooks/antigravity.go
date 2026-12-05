package hooks

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	maxTranscriptTailBytes = 1 << 20
	maxTranscriptHeadBytes = 64 << 10
	maxSwarmMembersBytes   = 128 << 10
	maxHeadSystemScan      = 8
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
	if id == "" {
		return ""
	}
	lower := strings.ToLower(id)
	if hasAnyPrefix(lower, []string{"antigravity-", "antigravity_", "agy-", "agy_"}) {
		return id
	}
	return "antigravity-" + id
}

func antigravitySessionID(in object) string {
	return normalizeAntigravitySessionID(stringField(in, "conversationId", "session_id"))
}

func stripXMLTagBlock(s, tag string) string {
	openTag := "<" + tag + ">"
	closeTag := "</" + tag + ">"
	for {
		start := strings.Index(s, openTag)
		if start < 0 {
			return s
		}
		after := s[start+len(openTag):]
		end := strings.Index(after, closeTag)
		if end < 0 {
			return s[:start]
		}
		s = s[:start] + after[end+len(closeTag):]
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
		if len(list) > 0 {
			if val, ok := list[0].(string); ok {
				return strings.TrimSpace(val)
			}
		}
	case []string:
		if len(list) > 0 {
			return strings.TrimSpace(list[0])
		}
	}
	return ""
}

func intField(in object, keys ...string) (int, bool) {
	for _, key := range keys {
		raw, ok := in[key]
		if !ok || raw == nil {
			continue
		}
		switch v := raw.(type) {
		case float64:
			if math.Trunc(v) == v {
				return int(v), true
			}
		case int:
			return v, true
		case int64:
			return int(v), true
		case json.Number:
			if n, err := v.Int64(); err == nil {
				return int(n), true
			}
		}
	}
	return 0, false
}

func readAntigravityTranscriptTail(path string) ([]antigravityTranscriptRecord, error) {
	raw, err := readTranscriptTailBytes(path)
	if err != nil {
		return nil, err
	}
	return decodeAntigravityRecords(raw, 0), nil
}

func isAntigravityUserRecord(rec antigravityTranscriptRecord) bool {
	return rec.Source == "USER_EXPLICIT" && rec.Type == "USER_INPUT" && rec.Status == "DONE"
}

func isAntigravityAssistantRecord(rec antigravityTranscriptRecord) bool {
	return rec.Source == "MODEL" && rec.Type == "PLANNER_RESPONSE" && rec.Status == "DONE" && strings.TrimSpace(rec.Content) != ""
}

func latestAntigravityUser(records []antigravityTranscriptRecord) (int, antigravityTranscriptRecord, bool) {
	for i := len(records) - 1; i >= 0; i-- {
		if isAntigravityUserRecord(records[i]) {
			return i, records[i], true
		}
	}
	return -1, antigravityTranscriptRecord{}, false
}

func openTranscriptFile(path string) (*os.File, os.FileInfo, error) {
	if path == "" {
		return nil, nil, nil
	}
	if !filepath.IsAbs(path) {
		return nil, nil, ErrInput
	}
	initial, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil || !initial.Mode().IsRegular() {
		return nil, nil, ErrInput
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, ErrInput
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(initial, info) {
		f.Close()
		return nil, nil, ErrInput
	}
	return f, info, nil
}

func readRegularFileHead(path string, maxBytes int64) ([]byte, error) {
	f, info, err := openTranscriptFile(path)
	if f == nil {
		return nil, err
	}
	defer f.Close()
	if info.Size() == 0 {
		return nil, nil
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxBytes))
	if err != nil {
		return nil, ErrInput
	}
	return raw, nil
}

func readAntigravityTranscriptHead(path string) ([]antigravityTranscriptRecord, error) {
	raw, err := readRegularFileHead(path, maxTranscriptHeadBytes)
	if err != nil || len(raw) == 0 {
		return nil, err
	}
	return decodeAntigravityRecords(raw, maxHeadSystemScan), nil
}

func decodeAntigravityRecords(raw []byte, limit int) []antigravityTranscriptRecord {
	var records []antigravityTranscriptRecord
	for line := range bytes.SplitSeq(raw, []byte{'\n'}) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var rec antigravityTranscriptRecord
		if err := json.Unmarshal(line, &rec); err != nil {
			// Skip incomplete or malformed JSONL lines in the bounded head.
			continue
		}
		records = append(records, rec)
		if limit > 0 && len(records) >= limit {
			break
		}
	}
	return records
}

var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
var roleNamePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)

func isUUID(s string) bool          { return uuidPattern.MatchString(s) }
func isValidRoleName(s string) bool { return roleNamePattern.MatchString(s) }

func extractAntigravityMessageSender(content string) string {
	header, _, _ := strings.Cut(content, "content=")
	const whitespace = " \t\r\n"
	for pos := 0; pos < len(header); {
		idx := strings.Index(header[pos:], "sender=")
		if idx < 0 {
			break
		}
		start := pos + idx
		pos = start + len("sender=")
		if start > 0 && !strings.ContainsRune(whitespace, rune(header[start-1])) {
			continue
		}
		token := header[pos:]
		if end := strings.IndexAny(token, whitespace); end >= 0 {
			token = token[:end]
		}
		if isUUID(token) {
			return token
		}
	}
	return ""
}

func antigravityMessageOpening(content string) string {
	if _, body, found := strings.Cut(content, "content="); found {
		content = body
	}
	opening, _, _ := strings.Cut(content, "\n\n")
	return opening
}

func extractAntigravitySwarmRoleFromContent(content string) string {
	opening := antigravityMessageOpening(content)
	const marker = "for @"
	for pos := 0; pos < len(opening); {
		idx := strings.Index(opening[pos:], marker)
		if idx < 0 {
			return ""
		}
		start := pos + idx + len(marker)
		end := start
		for end < len(opening) {
			c := opening[end]
			if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
				end++
				continue
			}
			break
		}
		name := opening[start:end]
		tail := strings.TrimLeft(opening[end:], " \t")
		if isValidRoleName(name) && (strings.HasPrefix(tail, ":") || strings.HasPrefix(tail, "):")) {
			return name
		}
		pos = start
	}
	return ""
}

func extractAntigravitySubagentRoleLine(content string) string {
	opening := antigravityMessageOpening(content)
	for _, line := range strings.Split(opening, "\n") {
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
	if currentSessionID == "" {
		currentSessionID = normalizeAntigravitySessionID(pathConvID)
	}
	if currentSessionID == "" {
		return "", nil
	}
	membersPath := filepath.Join(brainRoot, parentUUID, ".system_generated", "swarm", "members.json")
	raw, err := readRegularFileHead(membersPath, maxSwarmMembersBytes)
	if err != nil {
		return "", err
	}
	if len(raw) == 0 {
		return "", nil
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
		if member.ConversationID == "" {
			continue
		}
		if strings.EqualFold(normalizeAntigravitySessionID(member.ConversationID), currentSessionID) {
			return strings.TrimSpace(key), nil
		}
	}
	return "", nil
}

func resolveAntigravityParent(in object) (string, string, error) {
	transcriptPath := stringField(in, "transcriptPath", "transcript_path")
	currentSessionID := antigravitySessionID(in)
	if currentSessionID == "" && transcriptPath != "" {
		if _, pathConvID, ok := antigravityBrainRootAndConvID(transcriptPath); ok {
			currentSessionID = normalizeAntigravitySessionID(pathConvID)
		}
	}
	explicitRole := stringField(in, "subagent_role", "subagentRole")
	if explicitParent := stringField(in, "parentConversationId", "parent_session_id"); explicitParent != "" {
		parentSessionID := normalizeAntigravitySessionID(explicitParent)
		if currentSessionID != "" && strings.EqualFold(parentSessionID, currentSessionID) {
			return "", "", nil
		}
		role := explicitRole
		if role == "" {
			if antigravityBTWParent(transcriptPath, currentSessionID) == parentSessionID {
				role = "btw"
			} else {
				role = "subagent"
			}
		}
		return parentSessionID, role, nil
	}
	if transcriptPath == "" {
		return "", "", nil
	}
	records, err := readAntigravityTranscriptHead(transcriptPath)
	if err != nil {
		return "", "", err
	}
	var parentUUID, matchedContent string
	for _, rec := range records {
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
		parentUUID = sender
		matchedContent = rec.Content
		break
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
	if role == "" {
		role = "subagent"
	}
	return parentSessionID, role, nil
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
		if idx, user, ok := latestAntigravityUser(records); ok && antigravityUserMatchesQuery(user, query) {
			for _, rec := range records[idx+1:] {
				if rec.Source == "MODEL" {
					return true, nil
				}
			}
			return false, nil
		}
	}
	inv, _ := intField(in, "invocationNum")
	return inv > 0, nil
}

func normalizeAntigravityCapture(in object, event string) (object, bool, error) {
	if event == PostToolUse || event == PostToolUseFailure {
		return normalizeAntigravityToolCapture(in), true, nil
	}
	if event == Stop || event == SessionEnd {
		return normalizeAntigravityStopCapture(in)
	}
	return in, true, nil
}

func normalizeAntigravityToolCapture(in object) object {
	out := maps.Clone(in)
	if call, ok := in["toolCall"].(object); ok {
		if name, ok := call["name"].(string); ok && strings.TrimSpace(name) != "" && stringField(out, "tool_name", "origin_function") == "" {
			out["tool_name"] = name
		}
		if callID := stringField(call, "id"); callID != "" && stringField(out, "tool_use_id", "call_id") == "" {
			out["tool_use_id"] = callID
		}
		if args, exists := call["args"]; exists {
			if _, hasInput := out["tool_input"]; !hasInput {
				if _, hasParams := out["method_params"]; !hasParams {
					out["tool_input"] = args
				}
			}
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
	userIdx, user, ok := latestAntigravityUser(records)
	if !ok {
		return nil, false, nil
	}
	var assistant antigravityTranscriptRecord
	foundAssistant := false
	for i := len(records) - 1; i > userIdx; i-- {
		if isAntigravityAssistantRecord(records[i]) {
			assistant = records[i]
			foundAssistant = true
			break
		}
	}
	if !foundAssistant {
		return nil, false, nil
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
		out["prompt_time"] = user.CreatedAt
	}
	if validRFC3339(assistant.CreatedAt) {
		out["time"] = assistant.CreatedAt
	} else if validRFC3339(user.CreatedAt) {
		out["time"] = user.CreatedAt
	}
	return out, true, nil
}

func validRFC3339(value string) bool {
	_, err := time.Parse(time.RFC3339Nano, value)
	return err == nil
}

func antigravityTurnMessageID(convID string, userStep, assistantStep *int, question, answer string) string {
	if userStep != nil && assistantStep != nil {
		if convID != "" {
			return fmt.Sprintf("turn:%s:%d:%d", convID, *userStep, *assistantStep)
		}
		return fmt.Sprintf("turn:%d:%d", *userStep, *assistantStep)
	}
	return hashedTurnID(convID, question, answer)
}

func hashedTurnID(fields ...string) string {
	raw, _ := json.Marshal(fields)
	sum := sha256.Sum256(raw)
	return fmt.Sprintf("turn:%x", sum[:12])
}

func formatAntigravityRecall(contextText string) ([]byte, error) {
	if contextText == "" {
		return []byte(neutral), nil
	}
	return json.Marshal(object{
		"injectSteps": []any{
			object{
				"systemMessage": object{
					"systemMessage": contextText,
				},
			},
		},
	})
}
