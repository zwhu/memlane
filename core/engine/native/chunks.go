package native

import (
	"database/sql"
	"errors"
	"strings"
	"unicode"

	"github.com/zwhu/memlane/core/engine"
)

func jsonList(value any) string {
	data, err := marshalJSON(value)
	if err != nil {
		panic(err)
	}
	return data
}

// SplitChunks preserves source text, splitting at Markdown headings and bounding
// large sections. Headings inside fenced blocks remain part of the code.
func SplitChunks(text string) []ChunkRecord {
	split := engine.SplitSearchChunks(text)
	if len(split) == 0 {
		return nil
	}
	chunks := make([]ChunkRecord, len(split))
	for i, tc := range split {
		chunks[i] = ChunkRecord{
			ChunkIndex:  tc.Index,
			HeadingPath: tc.HeadingPath,
			Text:        tc.Text,
		}
	}
	return chunks
}

var genericDecoySearchTerms = wordSet(`
配置 状态 测试 连接 超时 代码 实现 函数 接口 请求 参数 返回 文件 命令 设置 使用
config status test timeout error`)

func isASCIIWordOnly(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_') {
			return false
		}
	}
	return true
}

func containsWholeTerm(haystack, needle string) bool {
	if needle == "" || haystack == "" {
		return false
	}
	if !isASCIIWordOnly(needle) {
		return strings.Contains(haystack, needle)
	}
	offset := 0
	for {
		idx := strings.Index(haystack[offset:], needle)
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len(needle)
		leftOK := start == 0 || !isASCIIWordByte(haystack[start-1])
		rightOK := end == len(haystack) || !isASCIIWordByte(haystack[end])
		if leftOK && rightOK {
			return true
		}
		offset = start + 1
	}
}

func isASCIIWordByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '_'
}

// filterSearchTerms removes generic 1-word decoy terms and terms already
// present verbatim (case-insensitive whole-term) in title + content.
func filterSearchTerms(terms []string, title, content string) []string {
	if len(terms) == 0 {
		return nil
	}
	haystack := NormalizeText(title + " " + content)
	seen := make(map[string]bool, len(terms))
	out := make([]string, 0, len(terms))
	for _, term := range terms {
		clean := strings.Join(strings.Fields(term), " ")
		norm := NormalizeText(clean)
		if norm == "" || seen[norm] || genericDecoySearchTerms[norm] ||
			len([]rune(clean)) > 80 || strings.ContainsFunc(clean, unicode.IsControl) ||
			isOpaqueOrSensitiveTraceValue("", clean) {
			continue
		}
		if containsWholeTerm(haystack, norm) {
			continue
		}
		seen[norm] = true
		out = append(out, clean)
		if len(out) == 6 {
			break
		}
	}
	return out
}

func joinNonEmptyTokens(parts ...string) string {
	var nonEmpty []string
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			nonEmpty = append(nonEmpty, trimmed)
		}
	}
	return strings.Join(nonEmpty, " ")
}

func isMissing(err error) bool { return errors.Is(err, sql.ErrNoRows) }

func prepareChunk(c *ChunkRecord) {
	c.ExactTokens, c.FTSTokens = TokenizeForIndex(c.Text, c.Title, c.HeadingPath)
	if len(c.SourcePhrases) > 0 {
		c.PhraseExactTokens, c.PhraseFTSTokens = TokenizeForIndex(strings.Join(c.SourcePhrases, "\n"), "", "")
	} else {
		c.PhraseExactTokens, c.PhraseFTSTokens = "", ""
	}
	if filtered := filterSearchTerms(c.SearchTerms, c.Title, c.Text); len(filtered) > 0 {
		synExact, synFTS := TokenizeForIndex(strings.Join(filtered, "\n"), "", "")
		c.SynonymTokens = joinNonEmptyTokens(synExact, synFTS)
	} else {
		c.SynonymTokens = ""
	}
	if c.ContentHash == "" {
		c.ContentHash = contentHash(c.Text)
	}
}

func optionalValue[T comparable](value T) any {
	var zero T
	if value == zero {
		return nil
	}
	return value
}
