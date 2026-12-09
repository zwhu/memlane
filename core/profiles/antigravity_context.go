package profiles

import (
	"bufio"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	_ "modernc.org/sqlite"
)

const (
	agyContextMaxBytes       = 28 * 1024
	agyGlobalRulesMaxBytes   = 4 * 1024
	agySummariesMaxBytes     = 10 * 1024
	agySummaryQueryLimit     = 200
	agySummaryEmitLimit      = 60
	agyTranscriptConvLimit   = 25
	agyTranscriptPerConvMax  = 6
	agyTranscriptScanBytes   = 256 * 1024
	agyTranscriptMinSteps    = 6
	agyUserInputMaxRunes     = 240
	agyUserInputMinRunes     = 8
	agyPreviewMaxRunes       = 140
)

type agyConversationSummary struct {
	ID            string
	Title         string
	Preview       string
	StepCount     int
	LastModified  string
	WorkspacePath string
	WorkspaceName string
}

// collectAntigravityContext builds a bounded, read-only summary of local Antigravity
// (Gemini App) history for profile export. It never reads ~/.memlane or modifies files.
func collectAntigravityContext(home string) string {
	if strings.TrimSpace(home) == "" {
		return ""
	}
	var b strings.Builder

	if rules := readAntigravityGlobalRules(home); rules != "" {
		b.WriteString("### 全局用户规则（~/.gemini/GEMINI.md）\n\n")
		b.WriteString(rules)
		b.WriteString("\n\n")
	}

	agyDir := filepath.Join(home, ".gemini", "antigravity")
	summaries := readAntigravitySummaries(agyDir, home)
	if len(summaries) > 0 {
		writeAntigravityWorkspaces(&b, summaries)
		writeAntigravitySessionList(&b, summaries)
		writeAntigravityUserQuotes(&b, agyDir, summaries)
	}

	out := strings.TrimSpace(b.String())
	if len(out) > agyContextMaxBytes {
		out = truncateUTF8Bytes(out, agyContextMaxBytes)
	}
	return out
}

func appendAntigravityContext(prompt, localContext string) string {
	if strings.TrimSpace(localContext) == "" {
		return prompt
	}
	return prompt + "\n\n---\n\n以下是从本机 Gemini App（Antigravity）历史会话摘要与对话记录中只读提取的真实上下文。请仅基于以下真实记录及你已知上下文整理用户画像，尽可能保留用户的原始偏好、规则与表述；未提及的分类请直接省略，严禁编造。\n\n" + localContext
}

func readAntigravityGlobalRules(home string) string {
	raw, err := os.ReadFile(filepath.Join(home, ".gemini", "GEMINI.md"))
	if err != nil {
		return ""
	}
	text := strings.TrimSpace(string(raw))
	if text == "" {
		return ""
	}
	if len(text) > agyGlobalRulesMaxBytes {
		text = truncateUTF8Bytes(text, agyGlobalRulesMaxBytes) + "…"
	}
	return text
}

func openAntigravitySummariesRO(dbPath string) (*sql.DB, error) {
	if _, err := os.Stat(dbPath); err != nil {
		return nil, err
	}
	u := (&url.URL{Scheme: "file", Path: dbPath}).String()
	for _, query := range []string{"mode=ro&_busy_timeout=1000", "mode=ro&immutable=1"} {
		db, err := sql.Open("sqlite", u+"?"+query)
		if err != nil {
			continue
		}
		var one int
		if err := db.QueryRow("SELECT 1 FROM conversation_summaries LIMIT 1").Scan(&one); err == nil || err == sql.ErrNoRows {
			return db, nil
		}
		_ = db.Close()
	}
	return nil, os.ErrNotExist
}

func readAntigravitySummaries(agyDir, home string) []agyConversationSummary {
	dbPath := filepath.Join(agyDir, "conversation_summaries.db")
	db, err := openAntigravitySummariesRO(dbPath)
	if err != nil {
		return nil
	}
	defer db.Close()

	rows, err := db.Query(`
		SELECT conversation_id, title, preview, step_count, last_modified_time, workspace_uris
		FROM conversation_summaries
		WHERE nesting_depth = 0 AND parent_conversation_id = ''
		ORDER BY last_modified_time DESC
		LIMIT ?`, agySummaryQueryLimit)
	if err != nil {
		return nil
	}
	defer rows.Close()

	var out []agyConversationSummary
	for rows.Next() {
		var id, title, preview, lastMod, urisJSON string
		var steps int
		if err := rows.Scan(&id, &title, &preview, &steps, &lastMod, &urisJSON); err != nil {
			continue
		}
		wsPath := firstAntigravityWorkspace(urisJSON)
		displayWS := shortenHomePath(wsPath, home)
		if isIgnoredAntigravitySession(displayWS, title, preview, steps) {
			continue
		}
		wsName := workspaceLabel(displayWS)
		out = append(out, agyConversationSummary{
			ID:            strings.TrimSpace(id),
			Title:         cleanSingleLine(title),
			Preview:       cleanSingleLine(preview),
			StepCount:     steps,
			LastModified:  extractDatePrefix(lastMod),
			WorkspacePath: displayWS,
			WorkspaceName: wsName,
		})
	}
	return out
}

func firstAntigravityWorkspace(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	var uris []string
	if json.Unmarshal([]byte(trimmed), &uris) == nil && len(uris) > 0 {
		return uriToPath(uris[0])
	}
	return uriToPath(trimmed)
}

func uriToPath(raw string) string {
	raw = strings.TrimSpace(raw)
	if !strings.HasPrefix(raw, "file://") {
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Path == "" {
		return strings.TrimPrefix(raw, "file://")
	}
	return u.Path
}

func isIgnoredAntigravitySession(wsPath, title, preview string, steps int) bool {
	lowerWS := strings.ToLower(wsPath)
	for _, needle := range []string{
		"/var/folders/", "/private/var/folders/", "/tmp/", "/private/tmp/",
		"memlane-profile-", "memlane-task-", "memlane-carbon-", "memlane-agy-",
		"memlane-bridge", "agy-profile-probe", "agy-init-",
	} {
		if strings.Contains(lowerWS, needle) {
			return true
		}
	}
	combined := strings.TrimSpace(title + " " + preview)
	if combined == "" {
		return true
	}
	if strings.HasPrefix(strings.TrimSpace(preview), "请整理并导出你关于我的全部已保存记忆") {
		return true
	}
	if steps <= 1 && utf8.RuneCountInString(combined) < agyUserInputMinRunes {
		return true
	}
	return false
}

func shortenHomePath(path, home string) string {
	if path == "" || home == "" {
		return path
	}
	cleanedHome := filepath.Clean(home)
	cleanedPath := filepath.Clean(path)
	if cleanedPath == cleanedHome {
		return "~"
	}
	if rest, ok := strings.CutPrefix(cleanedPath, cleanedHome+string(filepath.Separator)); ok {
		return "~/" + rest
	}
	return cleanedPath
}

func workspaceLabel(displayPath string) string {
	if displayPath == "" || displayPath == "~" {
		return "通用"
	}
	return filepath.Base(displayPath)
}

func writeAntigravityWorkspaces(b *strings.Builder, summaries []agyConversationSummary) {
	type wsStat struct {
		path   string
		count  int
		latest string
	}
	byPath := make(map[string]*wsStat)
	for _, s := range summaries {
		if s.WorkspacePath == "" || s.WorkspacePath == "~" {
			continue
		}
		st := byPath[s.WorkspacePath]
		if st == nil {
			st = &wsStat{path: s.WorkspacePath, latest: s.LastModified}
			byPath[s.WorkspacePath] = st
		}
		st.count++
		if s.LastModified > st.latest {
			st.latest = s.LastModified
		}
	}
	if len(byPath) == 0 {
		return
	}
	stats := make([]*wsStat, 0, len(byPath))
	for _, st := range byPath {
		stats = append(stats, st)
	}
	slices.SortFunc(stats, func(a, c *wsStat) int {
		if a.count != c.count {
			return c.count - a.count
		}
		return strings.Compare(c.latest, a.latest)
	})
	b.WriteString("### 活跃工作区与项目分布\n\n")
	for i, st := range stats {
		if i >= 15 {
			break
		}
		fmt.Fprintf(b, "- `%s`：%d 次主会话（最近活跃 %s）\n", st.path, st.count, st.latest)
	}
	b.WriteString("\n")
}

func writeAntigravitySessionList(b *strings.Builder, summaries []agyConversationSummary) {
	b.WriteString("### 近期主要会话主题\n\n")
	startLen := b.Len()
	emitted := 0
	for _, s := range summaries {
		if emitted >= agySummaryEmitLimit || b.Len()-startLen >= agySummariesMaxBytes {
			break
		}
		label := s.Title
		if label == "" {
			label = truncateRunes(s.Preview, agyPreviewMaxRunes)
		} else if s.Preview != "" && s.Preview != s.Title && !strings.HasPrefix(s.Preview, s.Title) {
			label += " — " + truncateRunes(s.Preview, agyPreviewMaxRunes)
		}
		if label == "" {
			continue
		}
		fmt.Fprintf(b, "- [%s] (%s, %d 步) %s\n", s.LastModified, s.WorkspaceName, s.StepCount, label)
		emitted++
	}
	b.WriteString("\n")
}

func writeAntigravityUserQuotes(b *strings.Builder, agyDir string, summaries []agyConversationSummary) {
	var quoteBuf strings.Builder
	convsCollected := 0
	for _, s := range summaries {
		if convsCollected >= agyTranscriptConvLimit || b.Len()+quoteBuf.Len() >= agyContextMaxBytes-512 {
			break
		}
		if s.ID == "" || s.StepCount < agyTranscriptMinSteps {
			continue
		}
		quotes := readTranscriptUserRequests(filepath.Join(agyDir, "brain", s.ID, ".system_generated", "logs", "transcript.jsonl"))
		if len(quotes) == 0 {
			continue
		}
		heading := s.Title
		if heading == "" {
			heading = s.WorkspaceName
		}
		fmt.Fprintf(&quoteBuf, "- [%s] (%s) %s：\n", s.LastModified, s.WorkspaceName, heading)
		for _, q := range quotes {
			fmt.Fprintf(&quoteBuf, "  - 「%s」\n", q)
		}
		convsCollected++
	}
	if quoteBuf.Len() == 0 {
		return
	}
	b.WriteString("### 过往会话中的用户原始表达与指示采样\n\n")
	b.WriteString(quoteBuf.String())
	b.WriteString("\n")
}

func readTranscriptUserRequests(path string) []string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 16*1024), 512*1024)
	var quotes []string
	seen := make(map[string]struct{})
	scannedBytes := 0
	for scanner.Scan() {
		line := scanner.Bytes()
		scannedBytes += len(line)
		if scannedBytes > agyTranscriptScanBytes && len(quotes) >= 2 {
			break
		}
		if !strings.Contains(string(line), `"USER_INPUT"`) {
			continue
		}
		var step struct {
			Source  string `json:"source"`
			Type    string `json:"type"`
			Content string `json:"content"`
		}
		if json.Unmarshal(line, &step) != nil || step.Type != "USER_INPUT" || step.Source != "USER_EXPLICIT" {
			continue
		}
		req := extractUserRequestTag(step.Content)
		if req == "" || looksSensitiveInput(req) {
			continue
		}
		cleaned := cleanSingleLine(req)
		if utf8.RuneCountInString(cleaned) < agyUserInputMinRunes {
			continue
		}
		cleaned = truncateRunes(cleaned, agyUserInputMaxRunes)
		if _, dup := seen[cleaned]; dup {
			continue
		}
		seen[cleaned] = struct{}{}
		quotes = append(quotes, cleaned)
		if len(quotes) >= agyTranscriptPerConvMax {
			break
		}
	}
	return quotes
}

func extractUserRequestTag(content string) string {
	const openTag = "<USER_REQUEST>"
	const closeTag = "</USER_REQUEST>"
	if _, after, ok := strings.Cut(content, openTag); ok {
		if body, _, ok := strings.Cut(after, closeTag); ok {
			return strings.TrimSpace(body)
		}
	}
	// If no wrapper tag is present, stop before any injected metadata/system block.
	for _, marker := range []string{"<ADDITIONAL_METADATA>", "<SYSTEM_MESSAGE>"} {
		if before, _, ok := strings.Cut(content, marker); ok {
			content = before
		}
	}
	return strings.TrimSpace(content)
}

func looksSensitiveInput(text string) bool {
	lower := strings.ToLower(text)
	for _, needle := range []string{"begin private key", "begin rsa private key", "bearer ", "api_key=", "apikey=", "sk-", "password="} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func extractDatePrefix(ts string) string {
	ts = strings.TrimSpace(ts)
	if len(ts) >= 10 {
		return ts[:10]
	}
	if ts == "" {
		return "未知日期"
	}
	return ts
}

func cleanSingleLine(s string) string {
	return strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	n := 0
	for i := range s {
		if n == maxRunes {
			return s[:i] + "…"
		}
		n++
	}
	return s
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
