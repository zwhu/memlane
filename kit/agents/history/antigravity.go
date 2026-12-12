package history

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/zwhu/memlane/kit/agents"
)

const (
	maxAntigravityHeadSystemScan = 64
	maxAntigravitySwarmBytes     = 128 << 10
)

var (
	agySwarmWakeupStubPattern = regexp.MustCompile(`^\[swarm\] new board message #[0-9]+$`)
	agySwarmRolePattern       = regexp.MustCompile("for @([a-zA-Z0-9][a-zA-Z0-9_-]{0,63})[ \\t]*\\)?:")
)

type agyToolCall struct {
	ID   string         `json:"id"`
	Name string         `json:"name"`
	Args map[string]any `json:"args"`
}

type agyMedia struct {
	MimeType string `json:"mime_type"`
	URI      string `json:"uri"`
}

type agyRecord struct {
	StepIndex       *int          `json:"step_index"`
	Source          string        `json:"source"`
	Type            string        `json:"type"`
	Status          string        `json:"status"`
	CreatedAt       string        `json:"created_at"`
	Content         string        `json:"content"`
	Media           []agyMedia    `json:"media"`
	ToolCalls       []agyToolCall `json:"tool_calls"`
	TruncatedFields []string      `json:"truncated_fields"`
}

type agySummaryRow struct {
	ID                  string
	Title               string
	Preview             string
	ParentID            string
	WorkspacePath       string
	WorkspaceCandidates []string
	LastModified        string
	Ignored             bool
}

func scanAntigravityProfile(
	ctx context.Context,
	profileDir string,
	includeSubagent bool,
	wsFilter workspaceProbeFilter,
	seenFiles *agents.FileIdentitySet,
) ([]SourceFile, error) {
	agyDirs := resolveAntigravityDataDirs(profileDir)
	var out []SourceFile
	for _, agyDir := range agyDirs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		brainRoot := filepath.Join(agyDir, "brain")
		entries, err := os.ReadDir(brainRoot)
		if err != nil {
			continue
		}
		summaries := readAntigravitySummaryIndex(ctx, agyDir)

		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if entry.Type()&os.ModeSymlink != 0 || !entry.IsDir() {
				continue
			}
			convID := strings.TrimSpace(entry.Name())
			if convID == "" || convID == "." || convID == ".." {
				continue
			}
			summary := summaries[convID]
			if summary.Ignored {
				continue
			}
			transcriptPath := filepath.Join(brainRoot, convID, ".system_generated", "logs", "transcript.jsonl")
			if verifyNoSymlinkBetween(agyDir, transcriptPath) != nil {
				continue
			}
			src, head, ok := inspectSourceHeader(transcriptPath, seenFiles)
			if !ok {
				continue
			}

			var auxFullPath string
			fullCandidate := filepath.Join(brainRoot, convID, ".system_generated", "logs", "transcript_full.jsonl")
			if verifyNoSymlinkBetween(agyDir, fullCandidate) == nil {
				if fullFile, _, fErr := openRegularNoFollow(fullCandidate); fErr == nil {
					_ = fullFile.Close()
					auxFullPath = fullCandidate
				}
			}

			hdr := parseAntigravityHeader(head, agyDir, brainRoot, convID, summary, summaries)
			if !includeSubagent && isNonBTWSubagent(hdr.ParentSessionID, hdr.SubagentRole) {
				continue
			}
			if wsFilter.excludes(hdr.WorkspacePath) {
				continue
			}

			src.AgentKind = agents.HostAntigravity
			src.ProfileDir = profileDir
			src.AuxFullPath = auxFullPath
			src.SessionIDHint = hdr.SessionID
			src.ParentSessionIDHint = hdr.ParentSessionID
			src.SubagentRoleHint = hdr.SubagentRole
			src.TitleHint = summary.Title
			src.WorkspacePath = hdr.WorkspacePath
			src.StartedAtHint = hdr.StartedAt
			out = append(out, src)
		}
	}
	return out, nil
}

func resolveAntigravityDataDirs(profileDir string) []string {
	cleaned := filepath.Clean(profileDir)
	var candidates []string
	if info, err := os.Stat(filepath.Join(cleaned, "brain")); err == nil && info.IsDir() {
		candidates = append(candidates, cleaned)
	}
	sibling := filepath.Join(filepath.Dir(cleaned), "antigravity")
	if sibling != cleaned {
		if info, err := os.Stat(sibling); err == nil && info.IsDir() {
			candidates = append(candidates, sibling)
		}
	}
	return candidates
}

func readAntigravitySummaryIndex(ctx context.Context, agyDir string) map[string]agySummaryRow {
	dbPath := filepath.Join(agyDir, "conversation_summaries.db")
	if verifyNoSymlinkBetween(agyDir, dbPath) != nil {
		return nil
	}
	if _, err := os.Lstat(dbPath); err != nil {
		return nil
	}
	rows, err := agents.ReadHostSessionDB(dbPath, func(db *sql.DB) (map[string]agySummaryRow, error) {
		cols, cErr := sqliteTableColumns(ctx, db, "conversation_summaries")
		if cErr != nil || !slices.Contains(cols, "conversation_id") {
			return nil, cErr
		}
		selectExpr := func(col, empty string) string {
			if slices.Contains(cols, col) {
				return "coalesce(" + col + ", " + empty + ")"
			}
			return empty
		}
		query := fmt.Sprintf(
			"SELECT conversation_id, %s, %s, %s, %s, %s FROM conversation_summaries",
			selectExpr("title", "''"),
			selectExpr("preview", "''"),
			selectExpr("workspace_uris", "''"),
			selectExpr("parent_conversation_id", "''"),
			selectExpr("last_modified_time", "''"),
		)
		sqlRows, qErr := db.QueryContext(ctx, query)
		if qErr != nil {
			return nil, qErr
		}
		defer sqlRows.Close()

		index := make(map[string]agySummaryRow)
		for sqlRows.Next() {
			var id, title, preview, urisRaw, parentID, lastMod string
			if err := sqlRows.Scan(&id, &title, &preview, &urisRaw, &parentID, &lastMod); err != nil {
				return nil, err
			}
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}
			wsSingle, wsCandidates := parseAntigravityWorkspaceURIs(urisRaw)
			ignored := strings.HasPrefix(strings.TrimSpace(preview), "请整理并导出你关于我的全部已保存记忆")
			index[id] = agySummaryRow{
				ID:                  id,
				Title:               strings.Join(strings.Fields(strings.TrimSpace(title)), " "),
				Preview:             strings.TrimSpace(preview),
				ParentID:            strings.TrimSpace(parentID),
				WorkspacePath:       wsSingle,
				WorkspaceCandidates: wsCandidates,
				LastModified:        normalizeTimestamp(lastMod),
				Ignored:             ignored,
			}
		}
		return index, sqlRows.Err()
	})
	if err != nil {
		return nil
	}
	return rows
}

func sqliteTableColumns(ctx context.Context, db *sql.DB, table string) ([]string, error) {
	rows, err := db.QueryContext(ctx, "PRAGMA table_info("+table+")")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var cols []string
	for rows.Next() {
		var name string
		var cid, typ, notNull, dflt, pk any
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
			return nil, err
		}
		cols = append(cols, name)
	}
	return cols, rows.Err()
}

func parseAntigravityWorkspaceURIs(raw string) (string, []string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	var items []string
	if strings.HasPrefix(trimmed, "[") {
		_ = json.Unmarshal([]byte(trimmed), &items)
	} else {
		items = []string{trimmed}
	}
	var (
		uniqueCanon []string
		uniqueRaw   []string
	)
	for _, item := range items {
		p := antigravityURIToPath(item)
		if p == "" {
			continue
		}
		_, canon := agents.ResolveExistingAncestorSymlinks(p)
		canon = cmp.Or(canon, p)
		if !slices.Contains(uniqueCanon, canon) {
			uniqueCanon = append(uniqueCanon, canon)
			uniqueRaw = append(uniqueRaw, p)
		}
	}
	if len(uniqueRaw) == 1 {
		return uniqueRaw[0], uniqueRaw
	}
	return "", uniqueRaw
}

func antigravityURIToPath(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if filepath.IsAbs(trimmed) {
		return cleanAbsPath(trimmed)
	}
	u, err := url.Parse(trimmed)
	if err != nil || !strings.EqualFold(u.Scheme, "file") {
		return ""
	}
	if u.User != nil || (u.Host != "" && !strings.EqualFold(u.Host, "localhost")) {
		return ""
	}
	unescaped, err := url.PathUnescape(u.EscapedPath())
	if err != nil {
		unescaped = u.Path
	}
	return cleanAbsPath(unescaped)
}

type antigravityHeaderInfo struct {
	ConvUUID        string
	SessionID       string
	ParentSessionID string
	SubagentRole    string
	WorkspacePath   string
	StartedAt       string
}

func parseAntigravityHeader(
	head []byte,
	agyDir, brainRoot, convID string,
	summary agySummaryRow,
	allSummaries map[string]agySummaryRow,
) antigravityHeaderInfo {
	sessionID := normalizeAntigravitySessionID(convID)
	out := antigravityHeaderInfo{
		ConvUUID:      convID,
		SessionID:     sessionID,
		WorkspacePath: summary.WorkspacePath,
	}

	var (
		parentUUID        string
		matchedSysContent string
		initialSysSender  string
		initialSysContent string
		metadataWorkspace string
		scanned           int
		stoppedSystemScan bool
	)

	for line := range bytes.SplitSeq(head, []byte{'\n'}) {
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}
		var rec agyRecord
		if json.Unmarshal(trimmed, &rec) != nil {
			continue
		}
		if out.StartedAt == "" {
			out.StartedAt = normalizeTimestamp(rec.CreatedAt)
		}
		if metadataWorkspace == "" && rec.Content != "" {
			metadataWorkspace = extractAntigravityMetadataWorkspace(rec.Content)
		}
		if !stoppedSystemScan && scanned < maxAntigravityHeadSystemScan {
			scanned++
			if rec.Source == "USER_EXPLICIT" || rec.Type == "USER_INPUT" || rec.Source == "MODEL" {
				stoppedSystemScan = true
				continue
			}
			if rec.Type != "SYSTEM_MESSAGE" {
				continue
			}
			sender := extractAntigravityMessageSender(rec.Content)
			if sender == "" || strings.EqualFold(normalizeAntigravitySessionID(sender), sessionID) {
				continue
			}
			if isAntigravitySwarmBoardNotice(rec.Content) {
				continue
			}
			if isAntigravitySwarmAssignment(rec.Content) {
				parentUUID = sender
				matchedSysContent = rec.Content
				stoppedSystemScan = true
				continue
			}
			if initialSysSender == "" {
				initialSysSender = sender
				initialSysContent = rec.Content
			}
		}
	}

	if parentUUID == "" {
		parentUUID = initialSysSender
		matchedSysContent = initialSysContent
	}

	if parentUUID != "" {
		out.ParentSessionID = normalizeAntigravitySessionID(parentUUID)
		role := extractAntigravitySwarmRoleFromContent(matchedSysContent)
		if role == "" {
			role = lookupAntigravitySwarmMemberRole(agyDir, brainRoot, parentUUID, sessionID)
		}
		if role == "" {
			role = extractAntigravitySubagentRoleLine(matchedSysContent)
		}
		if strings.EqualFold(role, "btw") {
			role = "subagent"
		}
		out.SubagentRole = cmp.Or(role, "subagent")
	} else if btwParent := readAntigravityBTWParent(agyDir, convID, sessionID); btwParent != "" {
		out.ParentSessionID = btwParent
		out.SubagentRole = "btw"
		parentUUID = strings.TrimPrefix(btwParent, "antigravity-")
	} else if summary.ParentID != "" && !strings.EqualFold(summary.ParentID, convID) {
		out.ParentSessionID = normalizeAntigravitySessionID(summary.ParentID)
		out.SubagentRole = "subagent"
		parentUUID = summary.ParentID
	}

	if out.WorkspacePath == "" && len(summary.WorkspaceCandidates) > 1 && metadataWorkspace != "" {
		out.WorkspacePath = disambiguateAntigravityMultiRoot(metadataWorkspace, summary.WorkspaceCandidates)
	}
	if out.WorkspacePath == "" && len(summary.WorkspaceCandidates) == 0 && metadataWorkspace != "" {
		out.WorkspacePath = metadataWorkspace
	}

	if isAntigravityInternalWorktreePath(out.WorkspacePath, agyDir) || out.WorkspacePath == "" {
		if inherited := inheritAntigravityParentWorkspace(agyDir, cmp.Or(parentUUID, summary.ParentID), allSummaries); inherited != "" {
			out.WorkspacePath = inherited
		}
	}
	if summary.Ignored || isParentSummaryIgnored(cmp.Or(parentUUID, summary.ParentID), allSummaries) {
		out.WorkspacePath = "/"
	}
	return out
}

func isAntigravityInternalWorktreePath(wsPath, agyDir string) bool {
	if wsPath == "" || agyDir == "" {
		return false
	}
	wtRoots := pathAliases(filepath.Join(filepath.Clean(agyDir), "worktrees"))
	for _, candidate := range pathAliases(wsPath) {
		if pathUnderAny(candidate, wtRoots) {
			return true
		}
	}
	return false
}

func inheritAntigravityParentWorkspace(agyDir, startParentID string, summaries map[string]agySummaryRow) string {
	if len(summaries) == 0 || startParentID == "" {
		return ""
	}
	cur := strings.TrimPrefix(strings.TrimSpace(startParentID), "antigravity-")
	visited := make(map[string]bool, 8)
	for range 8 {
		if cur == "" || visited[cur] {
			return ""
		}
		visited[cur] = true
		row, ok := summaries[cur]
		if !ok {
			return ""
		}
		if row.WorkspacePath != "" && !isAntigravityInternalWorktreePath(row.WorkspacePath, agyDir) {
			return row.WorkspacePath
		}
		cur = strings.TrimPrefix(strings.TrimSpace(row.ParentID), "antigravity-")
	}
	return ""
}

func isParentSummaryIgnored(startParentID string, summaries map[string]agySummaryRow) bool {
	if len(summaries) == 0 || startParentID == "" {
		return false
	}
	cur := strings.TrimPrefix(strings.TrimSpace(startParentID), "antigravity-")
	visited := make(map[string]bool, 8)
	for range 8 {
		if cur == "" || visited[cur] {
			return false
		}
		visited[cur] = true
		row, ok := summaries[cur]
		if !ok {
			return false
		}
		if row.Ignored {
			return true
		}
		cur = strings.TrimPrefix(strings.TrimSpace(row.ParentID), "antigravity-")
	}
	return false
}

func disambiguateAntigravityMultiRoot(cwd string, roots []string) string {
	cleanCWD := cleanAbsPath(cwd)
	if cleanCWD == "" {
		return ""
	}
	_, canonCWD := agents.ResolveExistingAncestorSymlinks(cleanCWD)
	canonCWD = cmp.Or(canonCWD, cleanCWD)
	matchedRoot := ""
	for _, root := range roots {
		_, canonRoot := agents.ResolveExistingAncestorSymlinks(root)
		canonRoot = cmp.Or(canonRoot, root)
		if _, under := relUnderRoot(canonRoot, canonCWD); !under {
			continue
		}
		if matchedRoot != "" && matchedRoot != canonRoot {
			return ""
		}
		matchedRoot = canonRoot
	}
	if matchedRoot == "" {
		return ""
	}
	return cleanCWD
}

func extractAntigravityMetadataWorkspace(content string) string {
	const openTag, closeTag = "<ADDITIONAL_METADATA>", "</ADDITIONAL_METADATA>"
	_, after, found := strings.Cut(content, openTag)
	if !found {
		return ""
	}
	body, _, found := strings.Cut(after, closeTag)
	if !found {
		return ""
	}
	trimmed := strings.TrimSpace(body)
	if !strings.HasPrefix(trimmed, "{") {
		return ""
	}
	var meta jsonObject
	if json.Unmarshal([]byte(trimmed), &meta) != nil {
		return ""
	}
	return cleanAbsPath(stringField(meta, "cwd", "workspace"))
}

func antigravityBrainRootAndConvID(transcriptPath string) (agyDir, brainRoot, convID string, ok bool) {
	if !filepath.IsAbs(transcriptPath) {
		return "", "", "", false
	}
	clean := filepath.Clean(transcriptPath)
	logsDir := filepath.Dir(clean)
	sysDir := filepath.Dir(logsDir)
	convDir := filepath.Dir(sysDir)
	brainRoot = filepath.Dir(convDir)
	if filepath.Base(logsDir) != "logs" || filepath.Base(sysDir) != ".system_generated" {
		return "", "", "", false
	}
	convID = filepath.Base(convDir)
	if convID == "" || convID == "." || convID == string(filepath.Separator) || brainRoot == convDir {
		return "", "", "", false
	}
	if filepath.Base(brainRoot) == "brain" {
		agyDir = filepath.Dir(brainRoot)
	}
	return agyDir, brainRoot, convID, true
}

func normalizeAntigravitySessionID(id string) string {
	id = strings.TrimSpace(id)
	if id == "" || hasAnyPrefix(strings.ToLower(id), []string{"antigravity-", "antigravity_", "agy-", "agy_"}) {
		return id
	}
	return "antigravity-" + id
}

func unprefixedAntigravityConvID(sessionOrConvID string) string {
	trimmed := strings.TrimSpace(sessionOrConvID)
	lower := strings.ToLower(trimmed)
	for _, prefix := range []string{"antigravity-", "antigravity_", "agy-", "agy_"} {
		if strings.HasPrefix(lower, prefix) {
			return trimmed[len(prefix):]
		}
	}
	return trimmed
}

func lookupAntigravitySwarmMemberRole(agyDir, brainRoot, parentUUID, currentSessionID string) string {
	if brainRoot == "" || !isUUID(parentUUID) {
		return ""
	}
	membersPath := filepath.Join(brainRoot, parentUUID, ".system_generated", "swarm", "members.json")
	checkRoot := cmp.Or(agyDir, brainRoot)
	if verifyNoSymlinkBetween(checkRoot, membersPath) != nil {
		return ""
	}
	f, info, err := openRegularNoFollow(membersPath)
	if err != nil {
		return ""
	}
	defer f.Close()
	raw, err := readAtBounded(f, 0, min(info.Size(), maxAntigravitySwarmBytes))
	if err != nil || len(raw) == 0 {
		return ""
	}
	var doc struct {
		Members map[string]struct {
			ConversationID string `json:"conversation_id"`
		} `json:"members"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return ""
	}
	for _, key := range slices.Sorted(maps.Keys(doc.Members)) {
		member := doc.Members[key]
		if member.ConversationID != "" && strings.EqualFold(normalizeAntigravitySessionID(member.ConversationID), currentSessionID) {
			role := strings.TrimSpace(key)
			if isValidRoleName(role) {
				return role
			}
		}
	}
	return ""
}

func readAntigravityBTWParent(agyDir, convID, currentSessionID string) string {
	if agyDir == "" || !isUUID(convID) || normalizeAntigravitySessionID(convID) != currentSessionID {
		return ""
	}
	dbPath := filepath.Join(agyDir, "conversations", convID+".db")
	if verifyNoSymlinkBetween(agyDir, dbPath) != nil {
		return ""
	}
	if _, err := os.Lstat(dbPath); err != nil {
		return ""
	}
	parent, err := agents.ReadHostSessionDB(dbPath, func(db *sql.DB) (string, error) {
		rows, qErr := db.Query(`SELECT data FROM parent_references WHERE length(data) <= 1024
			AND EXISTS (SELECT 1 FROM trajectory_meta WHERE cascade_id=? AND trajectory_type=22)`, convID)
		if qErr != nil {
			return "", qErr
		}
		defer rows.Close()
		var resolved string
		for rows.Next() {
			var ref []byte
			if err := rows.Scan(&ref); err != nil {
				return "", err
			}
			if candidate := parseAntigravityForkReference(ref); candidate != "" {
				if strings.EqualFold(candidate, convID) || (resolved != "" && candidate != resolved) {
					return "", nil
				}
				resolved = candidate
			}
		}
		return resolved, rows.Err()
	})
	if err != nil || parent == "" {
		return ""
	}
	return normalizeAntigravitySessionID(parent)
}

func parseAntigravityForkReference(data []byte) string {
	var refType uint64
	var convID string
	for len(data) > 0 {
		tag, n := binary.Uvarint(data)
		if n <= 0 || tag>>3 == 0 {
			return ""
		}
		data = data[n:]
		val, n := binary.Uvarint(data)
		if n <= 0 {
			return ""
		}
		data = data[n:]
		switch tag & 7 {
		case 0:
			if tag>>3 == 5 {
				refType = val
			}
		case 2:
			if val > uint64(len(data)) {
				return ""
			}
			if tag>>3 == 6 {
				convID = string(data[:val])
			}
			data = data[val:]
		default:
			return ""
		}
	}
	if refType != 2 || !isUUID(convID) {
		return ""
	}
	return convID
}

func stripXMLTagBlock(s, tag string) string {
	openTag, closeTag := "<"+tag+">", "</"+tag+">"
	for {
		before, after, found := strings.Cut(s, openTag)
		if !found {
			return s
		}
		_, remainder, _ := strings.Cut(after, closeTag)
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

func unwrapAntigravitySystemMessage(raw string) string {
	if _, after, found := strings.Cut(raw, "<SYSTEM_MESSAGE>"); found {
		if end := strings.LastIndex(after, "</SYSTEM_MESSAGE>"); end >= 0 {
			return strings.TrimSpace(after[:end])
		}
		return strings.TrimSpace(after)
	}
	return strings.TrimSpace(raw)
}

func extractAntigravitySystemBody(raw string) string {
	unwrapped := unwrapAntigravitySystemMessage(raw)
	_, body, found := strings.Cut(unwrapped, "content=")
	if !found {
		return ""
	}
	return strings.TrimSpace(body)
}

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

func isAntigravitySwarmWakeupStub(body string) bool {
	return agySwarmWakeupStubPattern.MatchString(strings.TrimSpace(body))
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

func extractAntigravitySwarmRoleFromContent(content string) string {
	if match := agySwarmRolePattern.FindStringSubmatch(antigravityMessageOpening(content)); match != nil {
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

func unescapeTruncatedJSONString(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			switch s[i+1] {
			case 'n':
				b.WriteByte('\n')
				i++
				continue
			case 't':
				b.WriteByte('\t')
				i++
				continue
			case 'r':
				b.WriteByte('\r')
				i++
				continue
			case '"':
				b.WriteByte('"')
				i++
				continue
			case '\\':
				b.WriteByte('\\')
				i++
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func decodeAntigravityToolArgString(raw any) string {
	s, ok := raw.(string)
	if !ok {
		return ""
	}
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return ""
	}
	if strings.HasPrefix(trimmed, `"`) {
		var decoded string
		if err := json.Unmarshal([]byte(trimmed), &decoded); err == nil {
			return strings.TrimSpace(decoded)
		}
		return strings.TrimSpace(unescapeTruncatedJSONString(trimmed[1:]))
	}
	return trimmed
}

func extractAntigravityToolReply(rec agyRecord) string {
	for _, call := range slices.Backward(rec.ToolCalls) {
		var keys []string
		switch call.Name {
		case "post_message":
			keys = []string{"text"}
		case "send_message":
			keys = []string{"Message", "message", "text"}
		default:
			continue
		}
		for _, key := range keys {
			if val := decodeAntigravityToolArgString(call.Args[key]); val != "" {
				return val
			}
		}
	}
	return ""
}

func hasAntigravityReplyToolCall(rec agyRecord) bool {
	return slices.ContainsFunc(rec.ToolCalls, func(call agyToolCall) bool {
		return call.Name == "post_message" || call.Name == "send_message"
	})
}

func antigravityMediaOnlyPlaceholder(items []agyMedia) string {
	var images, others int
	for _, m := range items {
		mime, uri := strings.TrimSpace(m.MimeType), strings.TrimSpace(m.URI)
		if mime == "" && uri == "" {
			continue
		}
		if isImageMimeOrPath(mime, uri) {
			images++
		} else {
			others++
		}
	}
	return mediaOnlyPromptPlaceholder(images, others)
}

func antigravityTurnMessageID(convUUID string, promptStep, answerStep *int, question, answer string) string {
	if promptStep == nil || answerStep == nil {
		return hashedTurnID(convUUID, question, answer)
	}
	prefix := strings.TrimSpace(convUUID)
	if prefix != "" {
		prefix += ":"
	}
	return fmt.Sprintf("turn:%s%d:%d", prefix, *promptStep, *answerStep)
}

type agyPendingTurn struct {
	ChildMode     bool
	PromptRec     agyRecord
	AnswerRec     agyRecord
	ToolSummaries []ToolCallSummary
	EndByteOffset int64
}

type agyOpenTurn struct {
	StartOff           int64
	ChildMode          bool
	PromptRec          agyRecord
	PromptIsWakeupStub bool
	BestAnswer         *agyRecord
	BestEndOff         int64
	PreambleAnswer     *agyRecord
	PreambleEndOff     int64
	TerminalAtEOF      bool
	HasInProgress      bool
	ToolSummaries      []ToolCallSummary
}

func parseAntigravityStream(st *streamState) error {
	agyDir, brainRoot, convID, pathOK := antigravityBrainRootAndConvID(st.src.SourcePath)
	if !pathOK {
		convID = unprefixedAntigravityConvID(cmp.Or(st.src.SessionIDHint, stemSessionID(st.src.SourcePath)))
	}
	var hdr antigravityHeaderInfo
	if st.src.SessionIDHint != "" && (st.src.ParentSessionIDHint != "" || st.src.WorkspacePath != "") {
		hdr = antigravityHeaderInfo{
			ConvUUID:        convID,
			SessionID:       normalizeAntigravitySessionID(cmp.Or(st.src.SessionIDHint, convID)),
			ParentSessionID: st.src.ParentSessionIDHint,
			SubagentRole:    st.src.SubagentRoleHint,
			WorkspacePath:   st.src.WorkspacePath,
			StartedAt:       st.src.StartedAtHint,
		}
		parsedHead := parseAntigravityHeader(st.headBytes, agyDir, brainRoot, convID, agySummaryRow{WorkspacePath: st.src.WorkspacePath}, nil)
		hdr.StartedAt = cmp.Or(hdr.StartedAt, parsedHead.StartedAt)
		if hdr.ParentSessionID == "" && parsedHead.ParentSessionID != "" {
			hdr.ParentSessionID = parsedHead.ParentSessionID
			hdr.SubagentRole = parsedHead.SubagentRole
		}
		if hdr.WorkspacePath == "" {
			hdr.WorkspacePath = parsedHead.WorkspacePath
		}
	} else {
		var summaries map[string]agySummaryRow
		var summary agySummaryRow
		if agyDir != "" {
			summaries = readAntigravitySummaryIndex(st.ctx, agyDir)
			summary = summaries[convID]
		}
		hdr = parseAntigravityHeader(st.headBytes, agyDir, brainRoot, convID, summary, summaries)
		if summary.Title != "" && st.src.TitleHint == "" {
			st.src.TitleHint = summary.Title
		}
	}

	st.initMeta(hdr.SessionID, hdr.ParentSessionID, hdr.SubagentRole, hdr.WorkspacePath, st.src.TitleHint, hdr.StartedAt)
	rawConvID := unprefixedAntigravityConvID(st.meta.SessionID)
	childSession := isNonBTWSubagent(st.meta.ParentSessionID, st.meta.SubagentRole)

	lr, err := st.newReader()
	if err != nil {
		return err
	}

	var (
		open    *agyOpenTurn
		pending []agyPendingTurn
	)

	queueOpen := func(allowNonTerminalPreamble bool) {
		if open == nil {
			return
		}
		ans := open.BestAnswer
		endOff := open.BestEndOff
		if ans == nil && allowNonTerminalPreamble && !open.ChildMode {
			ans = open.PreambleAnswer
			endOff = open.PreambleEndOff
		}
		if ans != nil {
			pending = append(pending, agyPendingTurn{
				ChildMode:     open.ChildMode,
				PromptRec:     open.PromptRec,
				AnswerRec:     *ans,
				ToolSummaries: open.ToolSummaries,
				EndByteOffset: endOff,
			})
		}
		open = nil
	}

	for {
		if err := st.ctx.Err(); err != nil {
			return err
		}
		line, ok, err := lr.next()
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		st.diagnostics.LinesRead++
		if line.oversized {
			st.diagnostics.OversizedLinesSkipped++
			st.committedOffset = line.endOff
			continue
		}
		trimmed := bytes.TrimSpace(line.raw)
		if len(trimmed) == 0 {
			st.committedOffset = line.endOff
			continue
		}
		var rec agyRecord
		if json.Unmarshal(trimmed, &rec) != nil {
			st.diagnostics.MalformedLinesSkipped++
			st.committedOffset = line.endOff
			continue
		}
		st.committedOffset = line.endOff
		st.observeTime(rec.CreatedAt)
		if st.meta.WorkspacePath == "" && rec.Content != "" {
			if ws := extractAntigravityMetadataWorkspace(rec.Content); ws != "" {
				st.meta.WorkspacePath = ws
			}
		}

		if rec.Source == "USER_EXPLICIT" && rec.Type == "USER_INPUT" && rec.Status == "DONE" {
			// Any explicit human input puts this session in human/btw turn mode.
			childSession = false
			if open != nil {
				queueOpen(true)
			}
			open = &agyOpenTurn{
				StartOff:  line.startOff,
				ChildMode: false,
				PromptRec: rec,
			}
			continue
		}

		if childSession && rec.Type == "SYSTEM_MESSAGE" && rec.Status == "DONE" {
			sender := extractAntigravityMessageSender(rec.Content)
			body := extractAntigravitySystemBody(rec.Content)
			if sender != "" && body != "" && !strings.EqualFold(normalizeAntigravitySessionID(sender), st.meta.SessionID) {
				stub := isAntigravitySwarmWakeupStub(body)
				switch {
				case open == nil:
					open = &agyOpenTurn{
						StartOff:           line.startOff,
						ChildMode:          true,
						PromptRec:          rec,
						PromptIsWakeupStub: stub,
					}
				case open.BestAnswer != nil:
					queueOpen(false)
					open = &agyOpenTurn{
						StartOff:           line.startOff,
						ChildMode:          true,
						PromptRec:          rec,
						PromptIsWakeupStub: stub,
					}
				case open.PromptIsWakeupStub && !stub:
					open.PromptRec = rec
					open.PromptIsWakeupStub = false
				}
			}
			continue
		}

		if rec.Source == "MODEL" && rec.Type == "PLANNER_RESPONSE" {
			if open == nil {
				continue
			}
			if rec.Status != "DONE" {
				open.HasInProgress = true
				open.TerminalAtEOF = false
				continue
			}
			open.HasInProgress = false
			for _, tc := range rec.ToolCalls {
				if tc.Name == "" || isSelfCaptureTool(tc.Name) {
					continue
				}
				open.ToolSummaries = append(open.ToolSummaries, ToolCallSummary{
					CallID:   tc.ID,
					ToolName: tc.Name,
					Status:   ToolStatusUnknown,
				})
			}

			if open.ChildMode {
				hasToolReply := extractAntigravityToolReply(rec) != "" || (hasAntigravityReplyToolCall(rec) && len(rec.TruncatedFields) > 0)
				isTerminalText := len(rec.ToolCalls) == 0 && (strings.TrimSpace(rec.Content) != "" || len(rec.TruncatedFields) > 0)
				if hasToolReply || isTerminalText {
					recCopy := rec
					open.BestAnswer = &recCopy
					open.BestEndOff = line.endOff
					open.TerminalAtEOF = true
				} else {
					open.TerminalAtEOF = false
				}
			} else {
				hasContent := strings.TrimSpace(rec.Content) != "" || len(rec.TruncatedFields) > 0
				if len(rec.ToolCalls) == 0 && hasContent {
					recCopy := rec
					open.BestAnswer = &recCopy
					open.BestEndOff = line.endOff
					open.TerminalAtEOF = true
				} else {
					open.TerminalAtEOF = false
					if hasContent {
						recCopy := rec
						open.PreambleAnswer = &recCopy
						open.PreambleEndOff = line.endOff
					}
				}
			}
		}
	}

	st.partialTail = lr.partialTail
	if open != nil {
		if open.BestAnswer != nil && open.TerminalAtEOF && !open.HasInProgress && !st.partialTail {
			queueOpen(false)
		} else {
			st.hasOpenTurn = true
			st.openTurnStartOffset = open.StartOff
		}
	}

	if len(pending) == 0 {
		return nil
	}

	if err := untruncateAntigravityPendingTurns(st.ctx, st.src, st.maxLineBytes, pending); err != nil {
		return err
	}

	for _, item := range pending {
		var question, answer, promptRole string
		if item.ChildMode {
			promptRole = PromptRoleSystem
			question = cleanAntigravityUserText(extractAntigravitySystemBody(item.PromptRec.Content))
			answer = cmp.Or(strings.TrimSpace(extractAntigravityToolReply(item.AnswerRec)), strings.TrimSpace(item.AnswerRec.Content))
		} else {
			promptRole = PromptRoleUser
			question = cleanAntigravityUserText(item.PromptRec.Content)
			if question == "" {
				question = antigravityMediaOnlyPlaceholder(item.PromptRec.Media)
			}
			answer = strings.TrimSpace(item.AnswerRec.Content)
		}
		if question == "" || answer == "" {
			continue
		}
		promptAt := normalizeTimestamp(item.PromptRec.CreatedAt)
		answerAt := cmp.Or(normalizeTimestamp(item.AnswerRec.CreatedAt), promptAt)
		msgID := antigravityTurnMessageID(rawConvID, item.PromptRec.StepIndex, item.AnswerRec.StepIndex, question, answer)
		var turnID string
		if item.PromptRec.StepIndex != nil && item.AnswerRec.StepIndex != nil {
			turnID = fmt.Sprintf("%d:%d", *item.PromptRec.StepIndex, *item.AnswerRec.StepIndex)
		}
		turn := ParsedTurn{
			TurnID:        turnID,
			MessageID:     msgID,
			PromptRole:    promptRole,
			Question:      question,
			Answer:        answer,
			PromptAt:      promptAt,
			AnswerAt:      answerAt,
			ToolCount:     len(item.ToolSummaries),
			ToolSummary:   item.ToolSummaries,
			EndByteOffset: item.EndByteOffset,
		}
		if err := st.emitTurn(turn, nil); err != nil {
			return err
		}
	}
	return nil
}

func untruncateAntigravityPendingTurns(ctx context.Context, src SourceFile, maxLineBytes int64, pending []agyPendingTurn) error {
	wantSteps := make(map[int]bool)
	for _, item := range pending {
		if len(item.PromptRec.TruncatedFields) > 0 && item.PromptRec.StepIndex != nil {
			wantSteps[*item.PromptRec.StepIndex] = true
		}
		if len(item.AnswerRec.TruncatedFields) > 0 && item.AnswerRec.StepIndex != nil {
			wantSteps[*item.AnswerRec.StepIndex] = true
		}
	}
	if len(wantSteps) == 0 {
		return nil
	}

	explicitAux := strings.TrimSpace(src.AuxFullPath) != ""
	fullPath := strings.TrimSpace(src.AuxFullPath)
	if fullPath == "" && filepath.Base(src.SourcePath) == "transcript.jsonl" {
		candidate := filepath.Join(filepath.Dir(src.SourcePath), "transcript_full.jsonl")
		info, err := os.Lstat(candidate)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return fmt.Errorf("%w: non-regular aux transcript %s", ErrInvalidSource, candidate)
		}
		fullPath = candidate
	}
	if fullPath == "" {
		return nil
	}

	if agyDir, brainRoot, _, ok := antigravityBrainRootAndConvID(src.SourcePath); ok {
		checkRoot := cmp.Or(agyDir, brainRoot)
		if rel, relErr := filepath.Rel(checkRoot, filepath.Clean(fullPath)); relErr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			if err := verifyNoSymlinkBetween(checkRoot, fullPath); err != nil {
				return err
			}
		}
	}
	f, _, err := openRegularNoFollow(fullPath)
	if err != nil {
		if !explicitAux && os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer f.Close()

	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil
	}
	lr := newJSONLLineReader(f, 0, maxLineBytes)
	found := make(map[int]agyRecord, len(wantSteps))
	for len(found) < len(wantSteps) {
		if err := ctx.Err(); err != nil {
			return err
		}
		line, ok, readErr := lr.next()
		if readErr != nil || !ok {
			break
		}
		if line.oversized || len(bytes.TrimSpace(line.raw)) == 0 {
			continue
		}
		var rec agyRecord
		if json.Unmarshal(line.raw, &rec) != nil || rec.StepIndex == nil {
			continue
		}
		idx := *rec.StepIndex
		if wantSteps[idx] {
			if _, exists := found[idx]; !exists {
				found[idx] = rec
			}
		}
	}

	for i := range pending {
		p := &pending[i]
		if len(p.PromptRec.TruncatedFields) > 0 && p.PromptRec.StepIndex != nil {
			if full, ok := found[*p.PromptRec.StepIndex]; ok && strings.TrimSpace(full.Content) != "" {
				p.PromptRec.Content = full.Content
			}
		}
		if len(p.AnswerRec.TruncatedFields) > 0 && p.AnswerRec.StepIndex != nil {
			if full, ok := found[*p.AnswerRec.StepIndex]; ok {
				if strings.TrimSpace(full.Content) != "" {
					p.AnswerRec.Content = full.Content
				}
				if len(full.ToolCalls) > 0 {
					p.AnswerRec.ToolCalls = full.ToolCalls
				}
			}
		}
	}
	return nil
}
