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

	"github.com/zwhu/memlane/kit/cjk"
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

	cjkPureParticles = map[string]bool{
		"的": true, "了": true, "吗": true, "呢": true, "吧": true,
		"啊": true, "呀": true, "嘛": true, "哦": true, "嗯": true,
	}

	cjkIndexSubwordStopwords = map[string]bool{
		"我们": true, "你们": true, "这个": true, "那个": true, "的是": true,
		"可以": true, "一个": true, "什么": true, "如何": true, "进行": true,
		"以及": true, "时候": true, "今天": true, "明天": true, "中午": true,
		"晚上": true, "怎么": true, "为什么": true, "请问": true, "帮我": true,
		"一下": true, "有没有": true, "是不是": true, "怎么样": true, "怎样": true,
		"什么样": true, "需要": true, "应该": true, "已经": true, "还是": true,
		"或者": true, "因为": true, "所以": true, "但是": true, "如果": true,
		"问题": true, "方法": true, "东西": true, "吃什么": true, "好吗": true,
		"你好": true, "谢谢": true, "哪些": true, "几个": true,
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
	return cjk.IsCJK(r)
}

// SegmentCJKWords segments a CJK string into natural word tokens.
func SegmentCJKWords(text string) []string {
	return cjk.SegmentWords(text)
}

// IsPureCJKParticle reports whether word is a pure grammatical/modal particle
// stripped from the natural-position token stream.
func IsPureCJKParticle(word string) bool {
	return cjkPureParticles[word]
}

func isNumericASCII(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// FoldFullwidthASCII converts fullwidth ASCII characters (！..～) to halfwidth
// while preserving original letter casing for camelCase splitting.
func FoldFullwidthASCII(text string) string {
	return strings.Map(func(r rune) rune {
		if r >= '！' && r <= '～' {
			return r - ('！' - '!')
		}
		return r
	}, text)
}

// ExtractASCIIIdentifiers extracts compound code/path identifiers as mlid<hex>
// exact tokens alongside normalized camelCase/separator subwords. When
// filterCompoundShort is true (query time), pure-numeric or 1-character ASCII
// subwords derived from compound identifiers (e.g. "2" from "gemma-2") are
// omitted while standalone numbers (e.g. "429") are preserved.
func ExtractASCIIIdentifiers(folded string, filterCompoundShort bool) (exact, words []string) {
	for _, identifier := range qaAsciiIdentifier.FindAllString(folded, -1) {
		normalized := NormalizeLexicalText(identifier)
		split := qaAcronymBoundary.ReplaceAllString(identifier, "${1} ${2}")
		subwords := strings.FieldsFunc(qaCamelBoundary.ReplaceAllString(split, "${1} ${2}"), func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r)
		})
		isCompound := len(subwords) > 1 || strings.ContainsAny(identifier, "$_.-/") ||
			(strings.ContainsAny(normalized, "0123456789") && strings.ContainsAny(normalized, "abcdefghijklmnopqrstuvwxyz"))
		if isCompound {
			exact = append(exact, "mlid"+hex.EncodeToString([]byte(normalized)))
		}
		for _, word := range subwords {
			nsw := NormalizeLexicalText(word)
			if nsw == "" {
				continue
			}
			if filterCompoundShort && isCompound && (isNumericASCII(nsw) || len(nsw) <= 1) {
				continue
			}
			words = append(words, nsw)
		}
	}
	return exact, words
}

// TokenizeLexical extracts hex-encoded exact code/path identifiers (mlid<hex>)
// alongside normalized camelCase subwords and natural-order CJK word tokens.
// Pure modal particles are stripped while meaningful single-char CJK words and
// OOV characters retain their natural sequential positions; deduplicated
// internal 2-grams of >=3-char CJK words are appended after the "__sub__"
// sentinel so substring recall never disrupts primary token adjacency.
func TokenizeLexical(text string) (exact, words []string) {
	folded := FoldFullwidthASCII(text)
	exact, words = ExtractASCIIIdentifiers(folded, false)
	var tailSubwords []string
	var seenSub map[string]bool
	for _, run := range strings.FieldsFunc(folded, func(r rune) bool { return !IsCJK(r) }) {
		for _, seg := range cjk.SegmentWords(run) {
			seg = strings.TrimSpace(seg)
			if seg == "" || cjkPureParticles[seg] {
				continue
			}
			words = append(words, seg)
			runes := []rune(seg)
			if len(runes) >= 3 && !cjkIndexSubwordStopwords[seg] {
				for i := 0; i+1 < len(runes); i++ {
					bg := string(runes[i : i+2])
					if cjkIndexSubwordStopwords[bg] {
						continue
					}
					if seenSub == nil {
						seenSub = make(map[string]bool)
					}
					if !seenSub[bg] {
						seenSub[bg] = true
						tailSubwords = append(tailSubwords, bg)
					}
				}
			}
		}
	}
	if len(tailSubwords) > 0 {
		words = append(words, "__sub__")
		words = append(words, tailSubwords...)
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

// AppendQASearchPhrasesTx merges extraPhrases into the phrase_exact_tokens and
// phrase_fts_tokens columns of existing search_chunks rows owned by
// (datasetID, source_kind='qa', messageRowID) without disturbing title,
// content, or previously indexed trace phrases, and keeps external-content
// search_fts synchronized. If no QA chunks exist for messageRowID, it is a
// no-op and returns nil.
func AppendQASearchPhrasesTx(ctx context.Context, tx *sql.Tx, datasetID string, messageRowID int64, extraPhrases []string) error {
	datasetID = strings.TrimSpace(datasetID)
	if tx == nil || datasetID == "" || messageRowID <= 0 {
		return ErrInvalidArgument
	}
	cleaned := make([]string, 0, len(extraPhrases))
	for _, phrase := range extraPhrases {
		if trimmed := strings.TrimSpace(phrase); trimmed != "" {
			cleaned = append(cleaned, trimmed)
		}
	}
	if len(cleaned) == 0 {
		return nil
	}
	extraExact, extraWords := TokenizeLexical(strings.Join(cleaned, "\n"))
	if len(extraExact) == 0 && len(extraWords) == 0 {
		return nil
	}

	type existingChunk struct {
		chunkRowID        int64
		phraseExactTokens string
		phraseFTSTokens   string
	}
	rows, err := tx.QueryContext(ctx, `SELECT chunk_rowid,phrase_exact_tokens,phrase_fts_tokens
		FROM search_chunks
		WHERE dataset_id=? AND source_kind='qa' AND message_row_id=?
		ORDER BY ordinal,chunk_rowid`, datasetID, messageRowID)
	if err != nil {
		return err
	}
	var chunks []existingChunk
	for rows.Next() {
		var c existingChunk
		if err := rows.Scan(&c.chunkRowID, &c.phraseExactTokens, &c.phraseFTSTokens); err != nil {
			_ = rows.Close()
			return err
		}
		chunks = append(chunks, c)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if len(chunks) == 0 {
		return nil
	}

	for _, c := range chunks {
		mergedExact, exactChanged := mergeSearchTokenSet(c.phraseExactTokens, extraExact)
		mergedFTS, ftsChanged := mergeSearchTokenSet(c.phraseFTSTokens, extraWords)
		if !exactChanged && !ftsChanged {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO search_fts(search_fts,rowid,`+qaSearchIndexColumns+`)
			SELECT 'delete',chunk_rowid,`+qaSearchIndexColumns+` FROM search_chunks WHERE chunk_rowid=?`, c.chunkRowID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE search_chunks SET phrase_exact_tokens=?,phrase_fts_tokens=? WHERE chunk_rowid=?`,
			mergedExact, mergedFTS, c.chunkRowID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO search_fts(rowid,`+qaSearchIndexColumns+`)
			SELECT chunk_rowid,`+qaSearchIndexColumns+` FROM search_chunks WHERE chunk_rowid=?`, c.chunkRowID); err != nil {
			return err
		}
	}
	return nil
}

func mergeSearchTokenSet(existing string, extra []string) (string, bool) {
	if len(extra) == 0 {
		return existing, false
	}
	tokens := strings.Fields(existing)
	seen := make(map[string]struct{}, len(tokens)+len(extra))
	for _, tok := range tokens {
		seen[tok] = struct{}{}
	}
	added := false
	for _, tok := range extra {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			continue
		}
		if _, dup := seen[tok]; dup {
			continue
		}
		seen[tok] = struct{}{}
		tokens = append(tokens, tok)
		added = true
	}
	if !added {
		return existing, false
	}
	return strings.Join(tokens, " "), true
}
