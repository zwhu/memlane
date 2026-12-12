package engine

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"strings"
	"time"
	"unicode"
)

const (
	// MaxSearchChunkRunes bounds a single lexical FTS chunk so large Markdown
	// transcripts or documents rank with consistent BM25 length normalization.
	MaxSearchChunkRunes = 1600

	// CaptureOriginHistoryImport marks archive-only rows imported from local
	// Coding Agent historical session logs.
	CaptureOriginHistoryImport = "history_import"

	qaFTSTimestampLayout = "2006-01-02T15:04:05.000000000Z"
	qaSearchIndexColumns = "exact_tokens,fts_tokens,title,heading_path,phrase_exact_tokens,phrase_fts_tokens,synonym_tokens"
)

// TextChunk represents one heading-scoped Markdown chunk produced for search_chunks.
type TextChunk struct {
	Index       int
	HeadingPath string
	Text        string
}

var (
	qaAsciiIdentifier = regexp.MustCompile(`\$?_*[A-Za-z0-9]+(?:[_.\-/]+[A-Za-z0-9]+)*`)
	qaAcronymBoundary = regexp.MustCompile(`([A-Z])([A-Z][a-z])`)
	qaCamelBoundary   = regexp.MustCompile(`([a-z0-9])([A-Z])`)

	qaSessionRequest      = regexp.MustCompile(`(?is)<USER_REQUEST>\s*(.*?)\s*</USER_REQUEST>`)
	qaSessionIgnoredBlock = []*regexp.Regexp{
		regexp.MustCompile(`(?is)<ADDITIONAL_METADATA>.*?</ADDITIONAL_METADATA>`),
		regexp.MustCompile(`(?is)<ADDITIONAL_METADATA>.*$`),
		regexp.MustCompile(`(?is)<USER_SETTINGS_CHANGE>.*?</USER_SETTINGS_CHANGE>`),
		regexp.MustCompile(`(?is)<USER_SETTINGS_CHANGE>.*$`),
		regexp.MustCompile(`(?i)</?USER_REQUEST>`),
	}
)

// NormalizeLexicalText folds fullwidth ASCII punctuation, lowercases runes, and
// collapses runs of whitespace into single spaces.
func NormalizeLexicalText(text string) string {
	return strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if r >= '！' && r <= '～' {
			r -= '！' - '!'
		}
		return unicode.ToLower(r)
	}, text)), " ")
}

// IsCJK reports whether r belongs to Han, Hiragana, Katakana, or Hangul scripts.
func IsCJK(r rune) bool {
	return unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul)
}

// TokenizeLexical extracts hex-encoded exact code/path identifiers (mlid<hex>)
// alongside normalized camelCase subwords and CJK unigrams/bigrams.
func TokenizeLexical(text string) (exact, words []string) {
	// Preserve case until camelCase boundaries have been located.
	text = strings.Map(func(r rune) rune {
		if r >= '！' && r <= '～' {
			return r - ('！' - '!')
		}
		return r
	}, text)
	for _, identifier := range qaAsciiIdentifier.FindAllString(text, -1) {
		normalized := NormalizeLexicalText(identifier)
		split := qaAcronymBoundary.ReplaceAllString(identifier, "${1} ${2}")
		subwords := strings.FieldsFunc(qaCamelBoundary.ReplaceAllString(split, "${1} ${2}"), func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r)
		})
		if len(subwords) > 1 || strings.ContainsAny(identifier, "$_.-/") ||
			strings.ContainsAny(normalized, "0123456789") && strings.ContainsAny(normalized, "abcdefghijklmnopqrstuvwxyz") {
			exact = append(exact, "mlid"+hex.EncodeToString([]byte(normalized)))
		}
		for _, word := range subwords {
			words = append(words, NormalizeLexicalText(word))
		}
	}
	for _, run := range strings.FieldsFunc(text, func(r rune) bool { return !IsCJK(r) }) {
		chars := []rune(run)
		for i, r := range chars {
			if i+1 < len(chars) {
				words = append(words, string(chars[i:i+2]))
			}
			words = append(words, string(r))
		}
	}
	return exact, words
}

// TokenizeForSearchIndex builds space-delimited exact_tokens and fts_tokens
// across title, headingPath, and chunk body text.
func TokenizeForSearchIndex(text, title, headingPath string) (exactTokens, ftsTokens string) {
	exact, words := TokenizeLexical(strings.Join([]string{title, headingPath, text}, " "))
	return strings.Join(exact, " "), strings.Join(words, " ")
}

// UnwrapQAPrompt strips host envelope blocks (<USER_REQUEST>, <ADDITIONAL_METADATA>,
// <USER_SETTINGS_CHANGE>) from raw user prompt text without truncating its length.
func UnwrapQAPrompt(raw string) string {
	text := strings.TrimSpace(raw)
	if m := qaSessionRequest.FindStringSubmatch(text); len(m) == 2 {
		text = m[1]
	}
	for _, pattern := range qaSessionIgnoredBlock {
		text = pattern.ReplaceAllString(text, "")
	}
	return strings.TrimSpace(text)
}

// CleanQATitle extracts a clean, 120-rune-bounded display title from a user prompt.
func CleanQATitle(raw string) string {
	label, _ := truncateQARunes(UnwrapQAPrompt(raw), 120)
	return label
}

// FormatQABody formats a user/assistant turn into the canonical Markdown indexed
// in search_chunks and returned by rawqa: GetItem lookups.
func FormatQABody(question, answer string) string {
	return "## Question\n\n" + question + "\n\n## Answer\n\n" + answer
}

func truncateQARunes(text string, limit int) (string, bool) {
	for offset := range text {
		if limit <= 0 {
			return text[:offset], true
		}
		limit--
	}
	return text, false
}

// SplitSearchChunks splits Markdown text at top-level headings (ignoring headings
// inside fenced code blocks) and bounds large sections to MaxSearchChunkRunes.
func SplitSearchChunks(text string) []TextChunk {
	var chunks []TextChunk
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
			end := min(MaxSearchChunkRunes, len(runes))
			if end < len(runes) {
				for i := end - 1; i >= end/2; i-- {
					if runes[i] == '\n' {
						end = i + 1
						break
					}
				}
			}
			chunks = append(chunks, TextChunk{
				Index:       len(chunks),
				HeadingPath: headingPath,
				Text:        string(runes[:end]),
			})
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

func qaContentSHA256(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// InsertQASearchChunksTx indexes one archived Q&A message row into the 7-column
// external-content search_chunks + search_fts tables inside the caller's transaction.
func InsertQASearchChunksTx(ctx context.Context, tx *sql.Tx, datasetID string, messageRowID int64, question, answer, updatedAt string) error {
	datasetID = strings.TrimSpace(datasetID)
	if tx == nil || datasetID == "" || messageRowID <= 0 {
		return ErrInvalidArgument
	}
	if strings.TrimSpace(question) == "" && strings.TrimSpace(answer) == "" {
		return nil
	}
	if err := DeleteQASearchChunksTx(ctx, tx, datasetID, []int64{messageRowID}); err != nil {
		return err
	}
	if strings.TrimSpace(updatedAt) == "" {
		updatedAt = time.Now().UTC().Format(qaFTSTimestampLayout)
	}
	title := CleanQATitle(question)
	body := FormatQABody(question, answer)
	for _, chunk := range SplitSearchChunks(body) {
		exactTokens, ftsTokens := TokenizeForSearchIndex(chunk.Text, title, chunk.HeadingPath)
		hash := qaContentSHA256(chunk.Text)
		var chunkRowID int64
		if err := tx.QueryRowContext(ctx, `INSERT INTO search_chunks
			(dataset_id,source_kind,memory_id,message_row_id,ordinal,lifecycle_state,content,content_hash,updated_at,`+qaSearchIndexColumns+`)
			VALUES(?,'qa',NULL,?,?,'active',?,?,?, ?,?,?,?,'','','') RETURNING chunk_rowid`,
			datasetID, messageRowID, chunk.Index, chunk.Text, hash, updatedAt,
			exactTokens, ftsTokens, title, chunk.HeadingPath).Scan(&chunkRowID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO search_fts(rowid,`+qaSearchIndexColumns+`)
			SELECT chunk_rowid,`+qaSearchIndexColumns+` FROM search_chunks WHERE chunk_rowid=?`, chunkRowID); err != nil {
			return err
		}
	}
	return nil
}

// DeleteQASearchChunksTx deletes external-content FTS5 entries and search_chunks
// rows owned by the given Q&A message row IDs inside the caller's transaction.
func DeleteQASearchChunksTx(ctx context.Context, tx *sql.Tx, datasetID string, messageRowIDs []int64) error {
	if tx == nil {
		return ErrInvalidArgument
	}
	datasetID = strings.TrimSpace(datasetID)
	if len(messageRowIDs) == 0 {
		return nil
	}
	if datasetID == "" {
		return ErrInvalidArgument
	}
	seen := make(map[int64]struct{}, len(messageRowIDs))
	unique := make([]int64, 0, len(messageRowIDs))
	for _, id := range messageRowIDs {
		if id <= 0 {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	if len(unique) == 0 {
		return nil
	}
	encoded, err := json.Marshal(unique)
	if err != nil {
		return err
	}
	const predicate = `dataset_id=? AND source_kind='qa' AND message_row_id IN (SELECT CAST(value AS INTEGER) FROM json_each(?))`
	if _, err := tx.ExecContext(ctx, `INSERT INTO search_fts(search_fts,rowid,`+qaSearchIndexColumns+`)
		SELECT 'delete',chunk_rowid,`+qaSearchIndexColumns+` FROM search_chunks WHERE `+predicate,
		datasetID, string(encoded)); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM search_chunks WHERE `+predicate, datasetID, string(encoded))
	return err
}
