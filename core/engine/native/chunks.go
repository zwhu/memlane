package native

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
)

func jsonList(value any) string {
	data, err := marshalJSON(value)
	if err != nil {
		panic(err)
	}
	return data
}

const maxChunkRunes = 1600

// SplitChunks preserves source text, splitting at Markdown headings and bounding
// large sections. Headings inside fenced blocks remain part of the code.

func SplitChunks(text string) []ChunkRecord {
	var chunks []ChunkRecord
	var headings [6]string
	var body strings.Builder
	var fence string
	flush := func() {
		section := body.String()
		if strings.TrimSpace(section) == "" {
			return
		}
		body.Reset()
		var path []string
		for _, heading := range headings {
			if heading != "" {
				path = append(path, heading)
			}
		}
		headingPath := strings.Join(path, " > ")
		runes := []rune(section)
		for len(runes) > 0 {
			end := min(maxChunkRunes, len(runes))
			if end < len(runes) {
				for i := end - 1; i >= end/2; i-- {
					if runes[i] == '\n' {
						end = i + 1
						break
					}
				}
			}
			chunks = append(chunks, ChunkRecord{ChunkIndex: len(chunks), HeadingPath: headingPath, Text: string(runes[:end])})
			runes = runes[end:]
		}
	}
	for line := range strings.SplitAfterSeq(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if fence != "" {
			if strings.HasPrefix(trimmed, fence) && strings.Trim(trimmed, fence[:1]) == "" {
				fence = ""
			}
		} else if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			n := len(trimmed) - len(strings.TrimLeft(trimmed, trimmed[:1]))
			fence = trimmed[:n]
		} else {
			level := len(trimmed) - len(strings.TrimLeft(trimmed, "#"))
			if level >= 1 && level <= 6 && level < len(trimmed) && trimmed[level] == ' ' {
				flush()
				headings[level-1] = strings.TrimSpace(strings.TrimRight(trimmed[level:], "#"))
				clear(headings[level:])
			}
		}
		body.WriteString(line)
	}
	flush()
	return chunks
}

func isMissing(err error) bool { return errors.Is(err, sql.ErrNoRows) }
func prepareChunk(c *ChunkRecord) {
	c.ExactTokens, c.FTSTokens = TokenizeForIndex(c.Text, c.Title, c.HeadingPath)
	if phrases := slices.Concat(c.SourcePhrases, c.SearchTerms); len(phrases) > 0 {
		c.PhraseExactTokens, c.PhraseFTSTokens = TokenizeForIndex(strings.Join(phrases, "\n"), "", "")
	} else {
		c.PhraseExactTokens, c.PhraseFTSTokens = "", ""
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
