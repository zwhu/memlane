package app

import (
	"errors"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/zwhu/memlane/app/reading"
	"github.com/zwhu/memlane/app/settings"
)

// Presentation is derived only. Body always remains the official raw bytes.
type Presentation struct {
	DisplayTitle, VisibleBody       string
	WrapperRecognized, Unrecognized bool
	TechnicalFields                 []ReadingField
}
type ReadingField struct{ Name, Value string }

var (
	machineName = regexp.MustCompile(`^(?:text_[0-9a-fA-F]{32}(?:\.(?:md|txt))?|(?:user_context|memory)-[0-9a-fA-F]{32}(?:\.txt)?|[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})$`)
	imageOnly   = regexp.MustCompile(`^!\[[^\]]*\]\([^)]*\)$`)
)

func readableName(s string) string {
	if s = strings.TrimSpace(s); machineName.MatchString(s) {
		return ""
	}
	return s
}

func readableDocumentTitle(d Document) string {
	if d.Label != nil {
		if s := readableName(*d.Label); s != "" {
			return s
		}
	}
	return readableName(d.Name)
}

func knowledgePlaceholder(date string) string {
	v := strings.TrimSpace(date)
	if day, ok := sourceCalendarDate(v); ok {
		return "记忆 · " + day
	}
	if t, ok := officialTime(v); ok {
		return "记忆 · " + t.In(time.Local).Format("2006-01-02")
	}
	return "记忆"
}

func uniqueLearningSession(d Document) string {
	var source string
	for _, s := range nodeSets(d) {
		if id, ok := strings.CutPrefix(s, "session_learnings:"); ok {
			if id == "" || (source != "" && id != source) {
				return ""
			}
			source = id
		}
	}
	if id, _ := d.Metadata["session_id"].(string); id != "" && id != source {
		return ""
	}
	return source
}

func presentKnowledge(d Document, raw string) Presentation {
	p := Presentation{
		DisplayTitle:    readableDocumentTitle(d),
		VisibleBody:     raw,
		TechnicalFields: []ReadingField{{"官方名称", d.Name}, {"数据组 ID", d.Dataset}, {"文档 ID", d.ID}, {"原始更新时间", d.Updated}, {"入库时间", d.Created}},
	}
	if documentKnowledge(d) {
		if day, ok := documentKnowledgeDay(d, time.Local); ok {
			p.TechnicalFields = append(p.TechnicalFields, ReadingField{"来源日期", day})
		}
	}
	if d.Label != nil {
		p.TechnicalFields = append(p.TechnicalFields, ReadingField{"官方 label", *d.Label})
	}
	if category := commonCategory(d); category != "" || documentDirectMemory(d) {
		if documentDirectMemory(d) {
			p.TechnicalFields = append(p.TechnicalFields, ReadingField{"内容类型", "直接保存的记忆"})
		} else {
			p.TechnicalFields = append(p.TechnicalFields, ReadingField{"内容类型", "通用记忆"}, ReadingField{"分类", category})
		}
		if source, _ := d.Metadata["source"].(string); source != "" {
			p.TechnicalFields = append(p.TechnicalFields, ReadingField{"原始来源", source})
		}
		pageTitle := readableDocumentTitle(d)
		p.DisplayTitle = firstNonEmptyTrimmed(pageTitle, firstReadingSentence(raw), knowledgePlaceholder(documentDate(d)))
		if pageTitle != "" && documentDirectMemory(d) {
			p.VisibleBody = stripDuplicateTitleHeading(raw, pageTitle)
		}
		return p
	}
	for _, key := range []string{"session_id", "lesson_type", "state_key"} {
		if s, _ := d.Metadata[key].(string); s != "" {
			p.TechnicalFields = append(p.TechnicalFields, ReadingField{key, s})
		}
	}
	if documentKnowledge(d) && !legacyLessonWrapper(raw) {
		// Native distilled memories store the plain statement; there is no
		// Lesson-Type / session-learning wrapper to recognise or to complain about.
		if pageTitle := readableDocumentTitle(d); pageTitle != "" {
			p.VisibleBody = stripDuplicateTitleHeading(raw, pageTitle)
		}
		if source := uniqueLearningSession(d); source != "" {
			p.TechnicalFields = append(p.TechnicalFields, ReadingField{"来源会话 ID", source})
		}
	} else if documentKnowledge(d) {
		source := uniqueLearningSession(d)
		if source != "" {
			p.TechnicalFields = append(p.TechnicalFields, ReadingField{"来源会话 ID", source})
		}
		lines, n, seen, valid := strings.SplitAfter(raw, "\n"), 0, map[string]bool{}, source != ""
		skipBlank := func() {
			for n < len(lines) && strings.TrimSpace(lines[n]) == "" {
				n++
			}
		}
		skipBlank()
		for n < len(lines) {
			field, value, found := strings.Cut(strings.TrimRight(lines[n], "\r\n"), ": ")
			key := map[string]string{"Lesson-Type": "lesson_type", "State-Key": "state_key"}[field]
			if !found || key == "" {
				break
			}
			if seen[key] || value == "" || (d.Metadata[key] != nil && d.Metadata[key] != value) {
				valid = false
			}
			seen[key] = true
			p.TechnicalFields = append(p.TechnicalFields, ReadingField{field, value})
			n++
		}
		skipBlank()
		if valid && n < len(lines) && strings.TrimRight(lines[n], "\r\n") == "# Session learning (session "+source+")" {
			n++
			skipBlank()
			p.VisibleBody, p.WrapperRecognized = strings.Join(lines[n:], ""), true
		} else if raw != "" {
			p.Unrecognized = true
		}
	}
	if p.DisplayTitle == "" && !p.Unrecognized {
		p.DisplayTitle = firstReadingSentence(p.VisibleBody)
	}
	p.DisplayTitle = orDefault(p.DisplayTitle, knowledgePlaceholder(documentDate(d)))
	return p
}

// legacyLessonWrapper reports whether raw starts like the retired
// "Lesson-Type / State-Key / # Session learning" wrapper. Only such bodies are
// subject to wrapper validation; plain native statements never are.
func legacyLessonWrapper(raw string) bool {
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		return strings.HasPrefix(line, "Lesson-Type:") || strings.HasPrefix(line, "State-Key:") ||
			strings.HasPrefix(line, "# Session learning (session ") || strings.HasPrefix(line, "## Session learning")
	}
	return false
}

// stripDuplicateTitleHeading drops a leading `# H1` line that merely repeats the
// page title, so the title is not rendered twice. Other bodies are returned as is.
func stripDuplicateTitleHeading(body, title string) string {
	title = strings.TrimSpace(title)
	if title == "" {
		return body
	}
	lines := strings.SplitAfter(body, "\n")
	n := 0
	for n < len(lines) && strings.TrimSpace(lines[n]) == "" {
		n++
	}
	if n >= len(lines) {
		return body
	}
	first := strings.TrimSpace(lines[n])
	heading, ok := strings.CutPrefix(first, "# ")
	if !ok {
		return body
	}
	heading = strings.TrimSpace(strings.TrimRight(heading, "#"))
	if heading != title && !(strings.HasSuffix(title, "…") && strings.HasPrefix(heading, strings.TrimSuffix(title, "…"))) {
		return body
	}
	n++
	for n < len(lines) && strings.TrimSpace(lines[n]) == "" {
		n++
	}
	return strings.Join(lines[n:], "")
}

func readingSourceLabel(i Item) string {
	if i.SourceDocument != "" {
		return "来源文档"
	}
	if i.Document != nil {
		if date, _ := i.Document.Metadata["session_date"].(string); date != "" {
			if t, err := time.Parse(time.RFC3339Nano, date); err == nil {
				return "来源会话 · " + t.In(time.Local).Format("2006-01-02 15:04")
			}
			if t, err := time.Parse("2006-01-02", date); err == nil {
				return "来源会话 · " + t.Format("2006-01-02")
			}
		}
	}
	return "来源会话"
}

func firstReadingSentence(body string) string { return firstReadingSentenceLimit(body, 80) }

func firstReadingSentenceLimit(body string, limit int) string {
	var paragraph []string
	fence := ""
	for _, line := range strings.Split(body, "\n") {
		s := strings.TrimSpace(line)
		if strings.HasPrefix(s, "```") || strings.HasPrefix(s, "~~~") {
			if fence == "" {
				fence = s[:3]
			} else if fence == s[:3] {
				fence = ""
			}
			continue
		}
		if fence != "" || strings.HasPrefix(line, "    ") || strings.HasPrefix(line, "\t") || imageOnly.MatchString(s) {
			continue
		}
		if s == "" {
			if len(paragraph) > 0 {
				break
			}
			continue
		}
		if s = strings.TrimLeft(s, "#>*-+ "); s != "" {
			paragraph = append(paragraph, s)
		}
	}
	runes := []rune(strings.Join(strings.Fields(strings.Join(paragraph, " ")), " "))
	end := len(runes)
	for n, r := range runes {
		if strings.ContainsRune("。！？", r) || ((r == '.' || r == '!' || r == '?') && (n+1 == len(runes) || unicode.IsSpace(runes[n+1]))) {
			end = n + 1
			break
		}
	}
	if runes = runes[:end]; len(runes) > limit {
		return string(runes[:limit]) + "…"
	}
	return string(runes)
}

func itemPresentation(i Item) Presentation {
	if i.Document != nil && i.Kind == "知识" {
		return presentKnowledge(*i.Document, i.Body)
	}
	p := Presentation{DisplayTitle: i.Title, VisibleBody: i.Body}
	if i.Kind == "知识片段" || i.Kind == "原始材料片段" {
		if readableName(p.DisplayTitle) == "" {
			start := strings.TrimSpace(i.Body)
			if strings.HasPrefix(start, "Lesson-Type:") || strings.HasPrefix(start, "State-Key:") || strings.HasPrefix(start, "# Session learning (session ") {
				p.DisplayTitle = "检索片段"
			} else {
				p.DisplayTitle = firstReadingSentence(i.Body)
			}
		}
		p.DisplayTitle = orDefault(p.DisplayTitle, "检索片段")
	}
	if i.Kind == "会话" && (i.Title == i.ID || readableName(i.Title) == "") {
		p.DisplayTitle = "来源会话"
	}
	if i.Session != nil {
		p.TechnicalFields = []ReadingField{{"会话 ID", i.ID}, {"数据组 ID", i.Dataset}, {"所属主体 ID", i.Session.User}, {"最近活动时间", i.Date}, {"服务端首次记录时间", i.Session.Started}}
		if agent := strings.TrimSpace(i.Session.Agent); agent != "" {
			p.TechnicalFields = append(p.TechnicalFields, ReadingField{"来源 Agent", sessionSourceAgentDisplay(i)})
		}
		if i.Session.IsSubagent {
			p.TechnicalFields = append(p.TechnicalFields, ReadingField{"子会话角色", orDefault(subagentRoleLabel(i.Session), "未命名角色")})
			if i.Session.ParentSessionID != "" {
				p.TechnicalFields = append(p.TechnicalFields, ReadingField{"所属主会话", i.Session.ParentSessionID})
			}
		}
	}
	return p
}

func readingUnavailable(err error) bool {
	return errors.Is(err, reading.ErrInvalidBody) || settings.ReadingUnavailable(err)
}
func readingAuthDenied(err error) bool { return settings.ReadingAuthDenied(err) }

func memoryKindLabel(kind string) string {
	if label, ok := map[string]string{"知识": "记忆", "知识片段": "记忆片段", "通用知识": "通用记忆"}[kind]; ok {
		return label
	}
	return kind
}
