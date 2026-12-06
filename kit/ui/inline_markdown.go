package ui

import (
	"strings"
	"sync"
	"unicode"

	mygoui "github.com/egoist/mygo/ui"
)

type inlineMarkdownCacheKey struct {
	raw                 string
	size                float32
	color, codeBg, link mygoui.Color
}

type inlineMarkdownCacheEntry struct {
	preview string
	spans   []mygoui.Span
}

var (
	inlineMarkdownMu    sync.RWMutex
	inlineMarkdownCache = map[inlineMarkdownCacheKey]inlineMarkdownCacheEntry{}
)

func PreviewMarkdownSource(s string) string {
	lines := strings.Split(s, "\n")
	parts := make([]string, 0, len(lines))
	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "```") {
			continue
		}
		if line = strings.Join(strings.Fields(stripBlockPrefix(line)), " "); line != "" {
			parts = append(parts, line)
		}
	}
	return strings.Join(parts, " ")
}

func stripBlockPrefix(line string) string {
	for {
		trimmed := strings.TrimLeft(line, " \t")
		switch {
		case strings.HasPrefix(trimmed, "> "), strings.HasPrefix(trimmed, "- "), strings.HasPrefix(trimmed, "* "), strings.HasPrefix(trimmed, "+ "):
			line = trimmed[2:]
		case strings.HasPrefix(trimmed, "#"):
			i := 0
			for i < len(trimmed) && i < 6 && trimmed[i] == '#' {
				i++
			}
			if i > 0 && i < len(trimmed) && trimmed[i] == ' ' {
				line = trimmed[i+1:]
				continue
			}
			return trimmed
		default:
			return trimmed
		}
	}
}

func ParseInlineMarkdown(src string, baseSize float32, textColor, codeBg, linkColor mygoui.Color) []mygoui.Span {
	if src == "" {
		return nil
	}
	spans := make([]mygoui.Span, 0, 8)
	var plain strings.Builder
	flush := func() {
		if plain.Len() > 0 {
			spans = append(spans, mygoui.Span{Text: plain.String()})
			plain.Reset()
		}
	}
	for i := 0; i < len(src); {
		switch {
		case src[i] == '`':
			if end := strings.IndexByte(src[i+1:], '`'); end > 0 {
				flush()
				spans = append(spans, mygoui.Span{Text: src[i+1 : i+1+end], Font: "SF Mono", Size: baseSize * 0.9, Weight: 400, Color: textColor, Background: codeBg, Radius: 3})
				i += end + 2
				continue
			}
		case strings.HasPrefix(src[i:], "**"):
			if end := strings.Index(src[i+2:], "**"); end > 0 {
				if inner := src[i+2 : i+2+end]; strings.TrimSpace(inner) != "" && !strings.HasPrefix(inner, " ") && !strings.HasSuffix(inner, " ") {
					flush()
					spans = append(spans, mygoui.Span{Text: inner, Weight: 600})
					i += end + 4
					continue
				}
			}
		case strings.HasPrefix(src[i:], "~~"):
			if end := strings.Index(src[i+2:], "~~"); end > 0 {
				if inner := src[i+2 : i+2+end]; strings.TrimSpace(inner) != "" {
					flush()
					spans = append(spans, mygoui.Span{Text: inner, Strikethrough: true})
					i += end + 4
					continue
				}
			}
		case src[i] == '*' && (i+1 >= len(src) || src[i+1] != '*'):
			if end := findClosingAsterisk(src, i+1); end > i+1 {
				if inner := src[i+1 : end]; !strings.HasPrefix(inner, " ") && !strings.HasSuffix(inner, " ") {
					flush()
					spans = append(spans, mygoui.Span{Text: inner, Italic: true})
					i = end + 1
					continue
				}
			}
		case src[i] == '[':
			if label, next, ok := parseInlineLink(src, i); ok {
				flush()
				spans = append(spans, mygoui.Span{Text: label, Color: linkColor})
				i = next
				continue
			}
		}
		plain.WriteByte(src[i])
		i++
	}
	flush()
	return spans
}

func findClosingAsterisk(src string, start int) int {
	for j := start; j < len(src); j++ {
		if src[j] == '`' {
			return -1
		}
		if src[j] == '*' {
			if j+1 < len(src) && src[j+1] == '*' {
				j++
				continue
			}
			if j > start && !unicode.IsSpace(rune(src[j-1])) {
				return j
			}
		}
	}
	return -1
}

func parseInlineLink(src string, start int) (string, int, bool) {
	closeBracket := strings.IndexByte(src[start+1:], ']')
	if closeBracket <= 0 {
		return "", 0, false
	}
	mid := start + 1 + closeBracket
	if mid+1 >= len(src) || src[mid+1] != '(' {
		return "", 0, false
	}
	closeParen := strings.IndexByte(src[mid+2:], ')')
	if closeParen <= 0 {
		return "", 0, false
	}
	label, url := src[start+1:mid], strings.TrimSpace(src[mid+2:mid+2+closeParen])
	if label == "" || url == "" || strings.ContainsAny(url, " \t\n") {
		return "", 0, false
	}
	return label, mid + 2 + closeParen + 1, true
}

func InlineMarkdown(c *mygoui.Context, tok *Tokens, raw string, size float32, weight int, lineHeight float32, color mygoui.Color) mygoui.Element {
	key := inlineMarkdownCacheKey{raw, size, color, tok.Fill2, tok.Accent}
	inlineMarkdownMu.RLock()
	entry, ok := inlineMarkdownCache[key]
	inlineMarkdownMu.RUnlock()
	if !ok {
		preview := PreviewMarkdownSource(raw)
		var spans []mygoui.Span
		if strings.ContainsAny(preview, "`*~[") {
			spans = ParseInlineMarkdown(preview, size, color, tok.Fill2, tok.Accent)
		}
		entry = inlineMarkdownCacheEntry{preview, spans}
		inlineMarkdownMu.Lock()
		if len(inlineMarkdownCache) > 512 {
			clear(inlineMarkdownCache)
		}
		inlineMarkdownCache[key] = entry
		inlineMarkdownMu.Unlock()
	}
	if len(entry.spans) == 0 {
		return mygoui.Text(c, entry.preview).Font(FontUI).FontSize(size).FontWeight(weight).LineHeight(lineHeight).TextColor(color)
	}
	return mygoui.RichText(c, entry.spans...).Font(FontUI).FontSize(size).FontWeight(weight).LineHeight(lineHeight).TextColor(color)
}
