package native

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/zwhu/memlane/core/engine"
	"github.com/zwhu/memlane/core/engine/native/internal/lexical"
	"github.com/zwhu/memlane/core/engine/native/internal/sqliteutil"
)

// memorySourcesSQL resolves the archive entry IDs a memory was distilled from:
// the source column first, then the legacy meta_json copy.
const memorySourcesSQL = `CASE WHEN json_array_length(m.source_message_ids_json)>0 THEN m.source_message_ids_json
 WHEN json_type(m.meta_json,'$.source_entry_ids')='array' THEN json_extract(m.meta_json,'$.source_entry_ids') ELSE '[]' END`

// rawQAScorePrior down-weights raw Q&A evidence relative to distilled memories
// (same multiplicative-prior style as the stale 0.75 factor): a distilled memory
// wins a comparable lexical match, while a clearly stronger raw match can still rank first.
const rawQAScorePrior = "0.8"

// anchorAdoptionPrior is a small, capped multiplicative boost for active
// memories whose anchored files were read or edited after recall in earlier
// sessions (meta_json counters written by the gateway). It is 1.0 for
// unadopted memories, 1.05 per adopted session (at most two), +0.05 once any
// session edited an anchored file, capped at 1.15. Stale memories keep only
// their 0.75 factor: adoption never outweighs a changed anchor.
const anchorAdoptionPrior = `CASE WHEN m.lifecycle_state='active' THEN 1.0 + min(0.15,
 0.05 * min(max(coalesce(json_extract(m.meta_json,'$.recall_adopted_sessions'),0),0),2)
 + 0.05 * (coalesce(json_extract(m.meta_json,'$.recall_adopted_edits'),0) > 0)) ELSE 1.0 END`

// weightedBM25SQL ranks the 7 search_fts columns:
// exact_tokens(10.0), fts_tokens(5.0), title(8.0), heading_path(3.0),
// phrase_exact_tokens(6.0), phrase_fts_tokens(3.0), synonym_tokens(0.8).
const weightedBM25SQL = `-bm25(search_fts, 10.0, 5.0, 8.0, 3.0, 6.0, 3.0, 0.8)`

func searchSourceEntryIDs(raw string) []string {
	var values []any
	if json.Unmarshal([]byte(raw), &values) != nil {
		return []string{}
	}
	ids := make([]string, 0, len(values))
	for _, value := range values {
		if id, ok := value.(string); ok && strings.TrimSpace(id) != "" && !slices.Contains(ids, strings.TrimSpace(id)) {
			ids = append(ids, strings.TrimSpace(id))
		}
	}
	return ids
}

func searchSourcePhrases(raw string) []string {
	var phrases []SourcePhrase
	if json.Unmarshal([]byte(raw), &phrases) == nil && len(phrases) > 0 {
		if extracted := extractPhraseStrings(phrases); len(extracted) > 0 {
			return extracted
		}
	}
	var plain []string
	if json.Unmarshal([]byte(raw), &plain) == nil {
		out := make([]string, 0, len(plain))
		for _, p := range plain {
			if s := strings.TrimSpace(p); s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func (e *Engine) Search(ctx context.Context, req engine.SearchRequest) (engine.SearchResult, error) {
	out := engine.SearchResult{Hits: []engine.SearchHit{}}
	end, err := e.begin()
	if err != nil {
		return out, err
	}
	defer end()
	if req.Mode != "" && req.Mode != engine.SearchModeChunks {
		return out, engine.ErrInvalidArgument
	}
	query := CompileFTSQuery(req.Query)
	var coverage *strictCoverage
	if req.Filters.StrictHookRelevance {
		strict, ok := newStrictCoverage(req.Query, query)
		if !ok {
			// Only single CJK characters or generic single tokens survived:
			// automatic hook recall abstains instead of matching noise.
			out.OK = true
			return out, nil
		}
		coverage = &strict
	}
	match := cmp.Or(query.ChunkMatch, query.ChunkFallbackMatch)
	if match == "" {
		out.OK = true
		return out, nil
	}
	match = "(" + match + ")"
	for _, term := range append(query.Terms, query.ExactTerms...) {
		match += " OR {title synonym_tokens}:" + ftsLiteral(term)
	}
	for _, phrase := range query.BoostPhrases {
		match += " OR {fts_tokens phrase_fts_tokens}:" + ftsLiteral(phrase)
	}
	out, err = e.searchMatch(ctx, req, out, match, coverage)
	if err == nil && len(out.Hits) == 0 && query.ChunkFallbackMatch != "" && query.ChunkMatch != "" && coverage == nil {
		return e.searchMatch(ctx, req, out, query.ChunkFallbackMatch, nil)
	}
	return out, err
}

// genericAnchorTokens are common programming/stdlib/web dotted or hyphenated
// tokens that must never trigger a 1-term identifier bypass in strict L1 recall.
var genericAnchorTokens = wordSet(`
http.client http.transport http.request http.response
context.context context.background sql.db
json.marshal json.unmarshal fmt.errorf errors.is time.duration
flex-basis content-type go.mod go.sum package.json`)

// genericQueryTerms are generic single-word programming, CLI, and decoy tokens
// that do not count toward the non-generic multi-term threshold in strict L1 recall.
var genericQueryTerms = wordSet(`
配置 状态 测试 连接 超时 代码 实现 函数 接口 请求 参数 返回 文件 命令 设置 使用 处理 问题 方法 时间
config status test timeout error
go git curl css sql sqlite sq lite http https json yaml toml xml html
nginx docker redis postgres mysql node npm python bash shell
client server request response header body code file path line
content errors errorf package mod fmt context duration marshal unmarshal
commit merge revert branch diff log pull push clone checkout
connect flag option arg param return value type func method
build run start stop check fix add remove update delete get set
true false null nil`)

var (
	rawAnchorIdentPattern = regexp.MustCompile(`(?:--?[A-Za-z0-9][A-Za-z0-9_.\-/]*|\$?_*[A-Za-z0-9]+(?:[_.\-/]+[A-Za-z0-9]+)*)`)
	internalCamelPattern  = regexp.MustCompile(`[a-z0-9][A-Z]`)
)

func isNumericOnly(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

// isStrongProjectAnchor reports whether a raw identifier from the query is a
// project-specific anchor strong enough to bypass multi-term coverage on its own.
func isStrongProjectAnchor(rawTerm string) bool {
	trimmed := strings.TrimSpace(rawTerm)
	norm := strings.ToLower(trimmed)
	if len(norm) < 5 || strings.HasPrefix(norm, "-") {
		return false
	}
	if versionNumberPattern.MatchString(norm) || isNumericOnly(norm) {
		return false
	}
	if genericAnchorTokens[norm] {
		return false
	}
	if strings.ContainsRune(norm, '/') || strings.ContainsRune(norm, '_') {
		return true
	}
	if strings.ContainsRune(norm, '.') {
		return true
	}
	return internalCamelPattern.MatchString(trimmed)
}

func isGenericQueryTerm(term string) bool {
	if term == "" || isNumericOnly(term) || len(term) == 1 {
		return true
	}
	return genericQueryTerms[term]
}

// strictCoverage is the minimum lexical evidence a direct chunk must carry for
// ordinary automatic hook recall (SearchFilters.StrictHookRelevance).
type strictCoverage struct {
	strongAnchors []string // mlid-encoded exact tokens that satisfy isStrongProjectAnchor
	terms         []string // informative non-single-CJK query terms
	nonGeneric    []string // subset of terms excluding genericQueryTerms
}

// newStrictCoverage builds the hardened L1 anti-noise filter from rawQuery and
// its compiled FTS query. ok is false when no informative term or strong anchor remains.
func newStrictCoverage(rawQuery string, query CompiledFTSQuery) (strictCoverage, bool) {
	// Map normalized mlid tokens back to raw identifiers in rawQuery so we can
	// preserve camelCase and leading CLI dashes when evaluating isStrongProjectAnchor.
	rawByExact := map[string]string{}
	cliFlagExact := map[string]bool{}
	normalizedQuery := strings.Map(func(r rune) rune {
		if r >= '！' && r <= '～' {
			return r - ('！' - '!')
		}
		return r
	}, rawQuery)
	for _, rawIdent := range rawAnchorIdentPattern.FindAllString(normalizedQuery, -1) {
		if strings.HasPrefix(rawIdent, "-") {
			stripped := strings.TrimLeft(rawIdent, "-")
			if stripped != "" {
				mlid := "mlid" + hex.EncodeToString([]byte(lexical.NormalizeText(stripped)))
				cliFlagExact[mlid] = true
			}
			continue
		}
		mlid := "mlid" + hex.EncodeToString([]byte(lexical.NormalizeText(rawIdent)))
		if _, exists := rawByExact[mlid]; !exists {
			rawByExact[mlid] = rawIdent
		}
	}

	var cov strictCoverage
	for _, exactTok := range query.ExactTerms {
		if cliFlagExact[exactTok] {
			continue
		}
		rawIdent := rawByExact[exactTok]
		if rawIdent == "" && strings.HasPrefix(exactTok, "mlid") {
			if decoded, err := hex.DecodeString(strings.TrimPrefix(exactTok, "mlid")); err == nil {
				rawIdent = string(decoded)
			}
		}
		if isStrongProjectAnchor(rawIdent) {
			cov.strongAnchors = append(cov.strongAnchors, exactTok)
		}
	}
	for _, term := range query.Terms {
		if r, n := utf8.DecodeRuneInString(term); n == len(term) && lexical.IsCJK(r) {
			continue
		}
		cov.terms = append(cov.terms, term)
		if !isGenericQueryTerm(term) {
			cov.nonGeneric = append(cov.nonGeneric, term)
		}
	}
	if len(cov.strongAnchors) == 0 && len(cov.nonGeneric) == 0 {
		return cov, false
	}
	return cov, true
}

// keeps reports whether a chunk carries sufficient primary lexical evidence and
// weighted BM25 relevance for automatic L1 hook recall.
func (s strictCoverage) keeps(exactTokens, wordTokens, title, synonyms string, relevance float64, enforceBM25 bool) bool {
	titleExact, titleWords := lexical.Tokenize(title)
	// Primary exactBag intentionally excludes cov_synonyms so synonym tokens
	// cannot trigger a 1-term identifier bypass.
	exactBag := " " + exactTokens + " " + strings.Join(titleExact, " ") + " "
	for _, anchor := range s.strongAnchors {
		if strings.Contains(exactBag, " "+anchor+" ") {
			return true
		}
	}

	if len(s.nonGeneric) == 0 {
		return false
	}
	needNonGeneric := min(2, len(s.nonGeneric))

	wordFields := strings.Fields(wordTokens)
	primarySet := make(map[string]bool, len(wordFields)+len(titleWords))
	for _, w := range wordFields {
		primarySet[w] = true
	}
	for _, w := range titleWords {
		primarySet[w] = true
	}
	primaryBag := " " + strings.Join(wordFields, " ") + " | " + strings.Join(titleWords, " ") + " "

	synFields := strings.Fields(synonyms)
	_, synWords := lexical.Tokenize(synonyms)
	synSet := make(map[string]bool, len(synFields)+len(synWords))
	for _, w := range synFields {
		synSet[w] = true
	}
	for _, w := range synWords {
		synSet[w] = true
	}
	synBag := " " + strings.Join(synFields, " ") + " | " + strings.Join(synWords, " ") + " "

	totalMatched := 0
	primaryMatched := 0
	synonymMatched := 0
	nonGenericMatched := 0
	for _, term := range s.terms {
		var inPrimary, inSyn bool
		if strings.ContainsRune(term, ' ') {
			inPrimary = strings.Contains(primaryBag, " "+term+" ")
			inSyn = strings.Contains(synBag, " "+term+" ")
		} else {
			inPrimary = primarySet[term]
			inSyn = synSet[term]
		}
		if !inPrimary && !inSyn {
			continue
		}
		totalMatched++
		if inPrimary {
			primaryMatched++
		} else {
			synonymMatched++
		}
		if !isGenericQueryTerm(term) {
			nonGenericMatched++
		}
	}
	if nonGenericMatched < needNonGeneric {
		return false
	}
	if len(s.terms) >= 2 && needNonGeneric == 1 && (totalMatched < 2 || primaryMatched < 1) {
		return false
	}
	if primaryMatched < 1 {
		if synonymMatched < 3 || (enforceBM25 && relevance < 3.5) {
			return false
		}
	}
	if enforceBM25 {
		strongPrimaryMatch := primaryMatched >= 2 && nonGenericMatched >= needNonGeneric
		minRel := 2.2
		if len(s.terms) >= 5 && totalMatched == 2 {
			minRel = 3.8
		}
		if relevance < minRel && !strongPrimaryMatch {
			return false
		}
	}
	return true
}

type searchRow struct {
	hit  engine.SearchHit
	keep bool
}

// searchMatchSQL builds the single-statement retrieval query for Search.
// Parameter slots:
//
//	?1 = FTS MATCH expression
//	?2 = scope.DatasetID
//	?3 = scope.UserID
//	?4 = session filter
//	?5 = JSON array of allowed kinds
//	?6 = JSON array of requested node_sets
func searchMatchSQL(withCoverage, withNodeSets bool) string {
	// Coverage columns are only materialized for strict hook recall; every other
	// caller selects constant empty strings and keeps its original SQL plan and scores.
	directCoverage := "'' AS cov_exact,'' AS cov_words,'' AS cov_title,'' AS cov_synonyms"
	if withCoverage {
		directCoverage = "c.exact_tokens||' '||c.phrase_exact_tokens AS cov_exact,c.fts_tokens||' | '||c.phrase_fts_tokens AS cov_words,c.title AS cov_title,c.synonym_tokens AS cov_synonyms"
	}
	qaMetaExpr := "'{}'"
	nodeSetsFilter := ` AND (?6 IS NOT NULL OR 1=1)`
	if withNodeSets {
		qaMetaExpr = `json_patch(CASE WHEN json_type(q.payload_json,'$.source_meta')='object' THEN json_extract(q.payload_json,'$.source_meta') ELSE '{}' END, ` + strings.ReplaceAll(messageContentSQL, "payload_json", "q.payload_json") + `)`
		nodeSetsFilter = ` AND (coalesce(json_array_length(?6),0)=0 OR EXISTS (
 SELECT 1 FROM (SELECT 1) WHERE 1=1 ` + recallNodeSets + `
))`
	}
	return `
WITH superseded_entries AS MATERIALIZED (
 SELECT DISTINCT je.value AS entry_id
 FROM memories sm, json_each(sm.source_message_ids_json) je
 WHERE sm.dataset_id=?2 AND sm.lifecycle_state='superseded' AND json_array_length(sm.source_message_ids_json)>0
), matches AS MATERIALIZED (
 SELECT c.*, ` + weightedBM25SQL + ` AS relevance FROM search_fts JOIN search_chunks c ON c.chunk_rowid=search_fts.rowid
 WHERE search_fts MATCH ?1 AND c.dataset_id=?2 AND c.lifecycle_state IN ('active','stale')
), candidates AS (
 SELECT m.id,m.kind,c.title,c.content,m.lifecycle_state,m.session_id,m.meta_json,
  (1.0 + c.relevance) * ` + anchorAdoptionPrior + ` AS score,
  c.relevance AS raw_relevance,
  true AS direct_match,` + memorySourcesSQL + ` AS sources,
  m.effective_date,m.code_anchors_json,m.source_phrases_json,0 AS superseded_memory_exists,
  ` + directCoverage + `
 FROM matches c CROSS JOIN memories m ON m.id=c.memory_id
 WHERE m.lifecycle_state IN ('active','stale') AND m.kind IN ('memory','direct','common','file')
 UNION ALL
 SELECT q.entry_id,'qa',c.title,c.content,'active',q.session_id,
  ` + qaMetaExpr + `,
  ` + rawQAScorePrior + ` * (1.0 + c.relevance),
  c.relevance AS raw_relevance,
  true,json_array(q.entry_id),
  '','[]','[]',
  EXISTS (SELECT 1 FROM superseded_entries se WHERE se.entry_id=q.entry_id),
  ` + directCoverage + `
 FROM matches c CROSS JOIN messages q ON q.row_id=c.message_row_id
 WHERE q.kind='capture_qa' AND q.archive_state='available' AND q.delivery_purpose IN ('qa','archive_only') AND q.auxiliary_kind='' AND q.extract_result_unknown=0 AND coalesce(json_extract(q.meta_json,'$.session_end_result_unknown'),0)=0 AND q.entry_id<>'' AND (?3='' OR coalesce(nullif(json_extract(q.meta_json,'$.engine_user_id'),''),q.user_id)=?3 OR coalesce(json_extract(q.meta_json,'$.capture_origin'),'')='history_import')
)
SELECT id,kind,title,content,score*CASE lifecycle_state WHEN 'stale' THEN 0.75 ELSE 1 END,raw_relevance,direct_match,session_id,sources,
 effective_date,code_anchors_json,source_phrases_json,superseded_memory_exists,
 cov_exact,cov_words,cov_title,cov_synonyms
FROM candidates WHERE (?4='' OR session_id=?4)
AND (coalesce(json_array_length(?5),0)=0 OR kind IN (SELECT value FROM json_each(?5)))` + nodeSetsFilter + `
ORDER BY 5 DESC,id`
}

func (e *Engine) searchMatch(ctx context.Context, req engine.SearchRequest, out engine.SearchResult, match string, coverage *strictCoverage) (engine.SearchResult, error) {
	limit := min(pageLimit(req.Limit, pageLimit(req.Filters.Limit, 20)), 1000)
	if req.Filters.Limit > 0 {
		limit = min(limit, req.Filters.Limit)
	}
	seen := map[[2]string]engine.SearchHit{}
	session, kinds, tags := recallSessionFilter(req.Filters), jsonList(recallKinds(req.Filters.Kind)), jsonList(req.Filters.NodeSets)
	querySQL := searchMatchSQL(coverage != nil, len(req.Filters.NodeSets) > 0)
	var rows []searchRow
	err := e.readTx(ctx, func(tx *sql.Tx) error {
		for _, scope := range req.Scopes {
			enforceBM25 := false
			if coverage != nil {
				var memChunkCount int
				if err := tx.QueryRowContext(ctx,
					`SELECT count(*) FROM search_chunks WHERE dataset_id=? AND source_kind IN ('memory','common','direct','file') AND lifecycle_state IN ('active','stale')`,
					scope.DatasetID).Scan(&memChunkCount); err == nil && memChunkCount >= 12 {
					enforceBM25 = true
				}
			}
			hits, err := sqliteutil.Query(ctx, tx, func(row *sql.Rows) (out searchRow, err error) {
				var kind, sources, effectiveDate, codeAnchorsRaw, sourcePhrasesRaw string
				var covExact, covWords, covTitle, covSynonyms string
				var rawRelevance float64
				var supersededExists bool
				hit := &out.hit
				hit.DatasetID = scope.DatasetID
				if err = row.Scan(&hit.DocumentID, &kind, &hit.Title, &hit.Snippet, &hit.Score, &rawRelevance,
					&hit.DirectMatch, &hit.SessionID, &sources,
					&effectiveDate, &codeAnchorsRaw, &sourcePhrasesRaw, &supersededExists,
					&covExact, &covWords, &covTitle, &covSynonyms); err != nil {
					return
				}
				hit.SourceEntryIDs = searchSourceEntryIDs(sources)
				if kind == "qa" {
					hit.DocumentID = RawQADocPrefix + hit.DocumentID
				}
				hit.NativeKind, hit.SourceType = kind, engine.SearchSourceType(kind)
				hit.Metadata = map[string]any{"native_kind": kind}
				if kind == "qa" {
					if supersededExists {
						hit.Metadata["superseded_memory_exists"] = true
					}
				} else {
					if effectiveDate != "" {
						hit.Metadata["effective_date"] = effectiveDate
					}
					if anchors := parseCodeAnchorPaths(codeAnchorsRaw); len(anchors) > 0 {
						hit.Metadata["code_anchors"] = anchors
					}
					if phrases := searchSourcePhrases(sourcePhrasesRaw); len(phrases) > 0 {
						hit.Metadata["source_phrases"] = phrases
					}
				}
				out.keep = coverage == nil || !hit.DirectMatch || coverage.keeps(covExact, covWords, covTitle, covSynonyms, rawRelevance, enforceBM25)
				return
			}, querySQL, match, scope.DatasetID, scope.UserID, session, kinds, tags)
			if err != nil {
				return err
			}
			rows = append(rows, hits...)
		}
		return nil
	})
	if err != nil {
		return out, err
	}
	for _, row := range rows {
		if !row.keep {
			continue
		}
		hit := row.hit
		key := [2]string{hit.DatasetID, hit.DocumentID}
		if old, ok := seen[key]; !ok || hit.Score > old.Score {
			seen[key] = hit
		}
	}
	for _, hit := range seen {
		out.Hits = append(out.Hits, hit)
	}
	slices.SortFunc(out.Hits, func(a, b engine.SearchHit) int {
		// Keep the original score order and stable identity tie-breaks.
		if a.Score != b.Score {
			return cmp.Compare(b.Score, a.Score)
		}
		return cmp.Or(cmp.Compare(a.DatasetID, b.DatasetID), cmp.Compare(a.DocumentID, b.DocumentID))
	})
	out.Hits = out.Hits[:min(limit, len(out.Hits))]
	out.OK = true
	return out, nil
}

// recallNodeSets filters candidates by requested node_sets using numbered
// parameter ?6 from searchMatchSQL.
const recallNodeSets = ` AND EXISTS(SELECT 1 FROM json_each(?6) requested WHERE requested.value IN (
  WITH tags AS (
   SELECT value FROM json_each(candidates.meta_json,'$.node_set')
    WHERE type='text' AND value<>'' AND json_type(candidates.meta_json,'$.node_set') IN ('array','text')
   UNION ALL
   SELECT value FROM json_each(candidates.meta_json,'$.node_sets')
    WHERE type='text' AND value<>'' AND json_type(candidates.meta_json,'$.node_sets') IN ('array','text')
  )
  SELECT value FROM tags UNION ALL SELECT 'uncategorized' WHERE NOT EXISTS(SELECT 1 FROM tags)
 ))`

func recallSessionFilter(filters engine.SearchFilters) string {
	if filters.IncludeSessionContext {
		return ""
	}
	return strings.TrimSpace(filters.SessionID)
}

func recallKinds(raw string) []string {
	var kinds []string
	for value := range strings.SplitSeq(strings.ToLower(raw), ",") {
		kind := strings.TrimSpace(value)
		switch kind {
		case "knowledge":
			kinds = append(kinds, "memory", "direct")
		case "distilled":
			kinds = append(kinds, "memory", "common", "direct")
		case "raw_doc":
			kinds = append(kinds, "file", "qa")
		case "":
		default:
			kinds = append(kinds, kind)
		}
	}
	return uniqueStrings(kinds)
}
