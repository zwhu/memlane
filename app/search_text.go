package app

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/kit/cjk"
)

var searchWrapperPrefixRe = regexp.MustCompile(`^(?:Lesson-Type:\s*\S+|State-Key:\s*\S+|(?:#\s*)?Session learning \(session [^\s)]+\)|Session ID:\s*\S+)\s*`)

func stripSearchWrapperPrefixes(s string) string {
	out := strings.TrimSpace(s)
	for {
		next := strings.TrimSpace(searchWrapperPrefixRe.ReplaceAllString(out, ""))
		if next == out {
			return out
		}
		out = next
	}
}

func looksLikeBareUUID(s string) bool {
	v := strings.TrimSpace(s)
	if len(v) < 32 || len(v) > 40 || strings.ContainsAny(v, " \t\n") {
		return false
	}
	hexCount := 0
	for _, r := range v {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F') {
			hexCount++
		} else if r != '-' {
			return false
		}
	}
	return hexCount >= 32 && utf8.RuneCountInString(v) == len(v)
}

// foldText gives simple Unicode case equivalents one representation, including
// forms such as the two lowercase Greek sigmas that ToLower leaves distinct,
// and folds fullwidth ASCII punctuation/letters to halfwidth 1-to-1 by rune.
func foldText(text string) string {
	return strings.Map(func(r rune) rune {
		if r >= '！' && r <= '～' {
			r -= '！' - '!'
		}
		if r < utf8.RuneSelf {
			return unicode.ToLower(r)
		}
		first := r
		for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
			first = min(first, next)
		}
		return unicode.ToLower(first)
	}, text)
}

var searchPureCJKParticles = map[string]bool{
	"的": true, "了": true, "吗": true, "呢": true, "吧": true,
	"啊": true, "呀": true, "嘛": true, "哦": true, "嗯": true,
}

var searchColloquialStopwords = map[string]bool{
	"为什么": true, "有没有": true, "是不是": true, "怎么样": true, "怎样": true,
	"怎么": true, "如何": true, "请问": true, "帮我": true, "一下": true, "什么": true,
}

var searchColloquialStripper = strings.NewReplacer(
	"为什么", " ",
	"有没有", " ",
	"是不是", " ",
	"怎么样", " ",
	"怎么", " ",
	"如何", " ",
	"请问", " ",
	"帮我", " ",
	"一下", " ",
	"什么", " ",
)

func trimSearchNonCJK(s string) string {
	trimmed := strings.TrimFunc(s, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	if trimmed == "" || !strings.ContainsFunc(trimmed, func(r rune) bool {
		return unicode.IsLetter(r) || unicode.IsDigit(r)
	}) {
		return ""
	}
	return trimmed
}

func queryTerms(query string) []string {
	folded := foldText(query)
	cleaned := searchColloquialStripper.Replace(folded)
	fields := strings.Fields(cleaned)
	if len(fields) == 0 {
		fields = strings.Fields(folded)
	}
	if len(fields) == 0 {
		return nil
	}
	var all, primary []string
	seenAll := make(map[string]bool, len(fields)*2)
	seenPrimary := make(map[string]bool, len(fields)*2)
	addAll := func(term string) {
		if term != "" && !seenAll[term] {
			seenAll[term] = true
			all = append(all, term)
		}
	}
	addPrimary := func(term string) {
		addAll(term)
		if term != "" && !seenPrimary[term] {
			seenPrimary[term] = true
			primary = append(primary, term)
		}
	}
	for _, field := range fields {
		if !strings.ContainsFunc(field, cjk.IsCJK) {
			if tok := trimSearchNonCJK(field); tok != "" {
				addPrimary(tok)
			}
			continue
		}
		runes := []rune(field)
		for i := 0; i < len(runes); {
			if !cjk.IsCJK(runes[i]) {
				j := i + 1
				for j < len(runes) && !cjk.IsCJK(runes[j]) {
					j++
				}
				if tok := trimSearchNonCJK(string(runes[i:j])); tok != "" {
					addPrimary(tok)
				}
				i = j
				continue
			}
			j := i + 1
			for j < len(runes) && cjk.IsCJK(runes[j]) {
				j++
			}
			segs := cjk.SegmentWords(string(runes[i:j]))
			var singleRun []string
			flushSingles := func() {
				if len(singleRun) == 0 {
					return
				}
				if len(singleRun) >= 2 {
					merged := strings.Join(singleRun, "")
					if !searchColloquialStopwords[merged] {
						addPrimary(merged)
					}
				} else {
					addAll(singleRun[0])
				}
				singleRun = singleRun[:0]
			}
			for _, seg := range segs {
				seg = strings.TrimSpace(seg)
				if seg == "" || searchPureCJKParticles[seg] || searchColloquialStopwords[seg] {
					flushSingles()
					continue
				}
				if utf8.RuneCountInString(seg) == 1 {
					singleRun = append(singleRun, seg)
					continue
				}
				flushSingles()
				addPrimary(seg)
			}
			flushSingles()
			i = j
		}
	}
	if len(primary) > 0 {
		return primary
	}
	return all
}

func KeywordMatch(title, body, query string) bool {
	terms := queryTerms(query)
	if len(terms) == 0 {
		return false
	}
	text := foldText(title + "\n" + body)
	for _, term := range terms {
		if !strings.Contains(text, term) {
			return false
		}
	}
	return true
}

func HitExcerpt(preview, query string) string {
	folded := foldText(preview)
	runes := []rune(preview)
	for _, term := range queryTerms(query) {
		start := strings.Index(folded, term)
		if start < 0 {
			continue
		}
		hit := min(utf8.RuneCountInString(folded[:start]), len(runes))
		end := min(len(runes), hit+utf8.RuneCountInString(term))
		from := min(wordStart(runes, max(0, hit-50)), hit)
		to := wordEnd(runes, min(len(runes), end+130), end)
		text := string(runes[from:to])
		if from > 0 {
			text = "…" + text
		}
		if to < len(runes) {
			text += "…"
		}
		return text
	}
	return preview
}

// HighlightSpans retains the original text and style at each rune boundary.
func HighlightSpans(sp ui.Span, lowerTerms []string, markBg ui.Color) []ui.Span {
	if sp.Text == "" || len(lowerTerms) == 0 {
		return []ui.Span{sp}
	}
	source, folded := []rune(sp.Text), []rune(foldText(sp.Text))
	if len(source) != len(folded) {
		return []ui.Span{sp}
	}
	terms := make([][]rune, 0, len(lowerTerms))
	for _, term := range lowerTerms {
		if term != "" {
			terms = append(terms, []rune(foldText(term)))
		}
	}
	var out []ui.Span
	start := 0
	for pos := 0; pos < len(folded); {
		longest := 0
		for _, term := range terms {
			if n := len(term); n > longest && pos+n <= len(folded) && slices.Equal(folded[pos:pos+n], term) {
				longest = n
			}
		}
		if longest == 0 {
			pos++
			continue
		}
		if start < pos {
			unmarked := sp
			unmarked.Text = string(source[start:pos])
			out = append(out, unmarked)
		}
		hit := sp
		hit.Text, hit.Background = string(source[pos:pos+longest]), markBg
		if hit.Radius == 0 {
			hit.Radius = 2
		}
		out = append(out, hit)
		pos += longest
		start = pos
	}
	if len(out) == 0 {
		return []ui.Span{sp}
	}
	if start < len(source) {
		sp.Text = string(source[start:])
		out = append(out, sp)
	}
	return out
}

var (
	mdFenceLineRe  = regexp.MustCompile("(?m)^\\s*(?:```|~~~)[\\w+-]*\\s*$")
	mdHeadingRe    = regexp.MustCompile(`(?m)^\s{0,3}#{1,6}\s*`)
	mdQuoteRe      = regexp.MustCompile(`(?m)^\s{0,3}>+\s?`)
	mdListMarkerRe = regexp.MustCompile(`(?m)^\s*(?:[-*+•]|\d{1,3}[.)、])\s+`)
	mdRuleLineRe   = regexp.MustCompile(`(?m)^\s*(?:-{3,}|\*{3,}|_{3,}|={3,})\s*$`)
	mdImageRe      = regexp.MustCompile(`!\[([^\]]*)\]\([^)]*\)`)
	mdLinkRe       = regexp.MustCompile(`\[([^\]]+)\]\((?:[^)\s]*)\)`)
	mdBoldPairRe   = regexp.MustCompile(`\*\*([^*\n]+?)\*\*`)
	mdStrayBoldRe  = regexp.MustCompile(`(^|[^/*])\*\*([^/*]|$)`)
	spaceRunRe     = regexp.MustCompile(`\s+`)
)

// CleanMarkdownText flattens Markdown noise (headings, emphasis, list markers,
// fences and backticks) into one plain line suitable for a search row. It is
// idempotent and keeps the visible words untouched.
func CleanMarkdownText(s string) string {
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = mdFenceLineRe.ReplaceAllString(s, "")
	s = mdRuleLineRe.ReplaceAllString(s, "")
	s = mdHeadingRe.ReplaceAllString(s, "")
	s = mdQuoteRe.ReplaceAllString(s, "")
	s = mdListMarkerRe.ReplaceAllString(s, "")
	s = mdImageRe.ReplaceAllString(s, "$1")
	s = mdLinkRe.ReplaceAllString(s, "$1")
	s = mdBoldPairRe.ReplaceAllString(s, "$1")
	for range 2 {
		s = mdStrayBoldRe.ReplaceAllString(s, "$1$2")
	}
	s = strings.ReplaceAll(s, "`", "")
	// An inline "N. " / "- " marker left in the middle of a flattened line.
	return strings.TrimSpace(spaceRunRe.ReplaceAllString(s, " "))
}

func isWordRune(r rune) bool {
	return r < utf8.RuneSelf && (unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_')
}

// TruncateText keeps at most limit runes. When the cut would split an ASCII
// word it backs up to the previous boundary; CJK text is cut at a rune.
func TruncateText(s string, limit int) string {
	runes := []rune(strings.TrimSpace(s))
	if limit <= 0 || len(runes) <= limit {
		return string(runes)
	}
	cut := limit
	if isWordRune(runes[cut-1]) && isWordRune(runes[cut]) {
		back := cut
		for back > 0 && isWordRune(runes[back-1]) {
			back--
		}
		if back > limit/2 {
			cut = back
		}
	}
	out := strings.TrimRightFunc(string(runes[:cut]), func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune(",，;；:：、-–—", r)
	})
	return out + "…"
}

// wordStart moves a left cut forward out of an ASCII word (at most 16 runes).
func wordStart(runes []rune, from int) int {
	if from <= 0 || from >= len(runes) || !isWordRune(runes[from-1]) || !isWordRune(runes[from]) {
		return from
	}
	for i := from; i < len(runes) && i < from+16; i++ {
		if !isWordRune(runes[i]) {
			return i
		}
	}
	return from
}

// wordEnd moves a right cut back out of an ASCII word (at most 16 runes).
func wordEnd(runes []rune, to, floor int) int {
	if to <= floor || to >= len(runes) || !isWordRune(runes[to-1]) || !isWordRune(runes[to]) {
		return to
	}
	for i := to; i > floor && i > to-16; i-- {
		if !isWordRune(runes[i-1]) {
			return i
		}
	}
	return to
}
