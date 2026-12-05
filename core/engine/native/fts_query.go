package native

import (
	"strings"
	"unicode/utf8"

	"github.com/zwhu/memlane/core/engine/native/internal/lexical"
)

type CompiledFTSQuery struct {
	Match              string
	FallbackMatch      string
	ChunkMatch         string
	ChunkFallbackMatch string
	FallbackTerms      []string
	Terms              []string
	ExactTerms         []string
}

func ftsLiteral(term string) string { return `"` + strings.ReplaceAll(term, `"`, `""`) + `"` }

var ftsStopwords = wordSet(`我们 你们 这个 那个 的是 可以 一个 什么 如何 进行
以及 时候 今天 明天 中午 晚上 怎么 为什么 请问 帮我
一下 有没有 是不是 需要 应该 已经 还是 或者 因为 所以
但是 如果 问题 方法 东西 吃什么 好吗 你好 谢谢

the is are was were what how why when where
who can could should would please help me with this
that for from have has had about just need want
check works work you your and but not all any
some there here`)

func CompileFTSQuery(rawQuery string) CompiledFTSQuery {
	exact, words := lexical.Tokenize(rawQuery)
	var single, informative []string
	for _, word := range uniqueStrings(words) {
		if ftsStopwords[word] {
			continue
		}
		r, n := utf8.DecodeRuneInString(word)
		if n == len(word) && lexical.IsCJK(r) {
			single = append(single, word)
		} else {
			informative = append(informative, word)
		}
	}
	terms, fallbackTerms := sampleFTSTerms(informative), sampleFTSTerms(single)
	if len(terms) == 0 && len(exact) == 0 {
		terms, fallbackTerms = fallbackTerms, nil
	}
	exact = uniqueStrings(exact)
	exact = exact[:min(64, len(exact))]
	return CompiledFTSQuery{
		Match:              ftsMatch("exact_tokens", "fts_tokens", exact, terms),
		ChunkMatch:         ftsMatch("{exact_tokens phrase_exact_tokens}", "{fts_tokens phrase_fts_tokens}", exact, terms),
		Terms:              terms,
		ExactTerms:         exact,
		FallbackMatch:      ftsMatch("", "fts_tokens", nil, fallbackTerms),
		ChunkFallbackMatch: ftsMatch("", "{fts_tokens phrase_fts_tokens}", nil, fallbackTerms),
		FallbackTerms:      fallbackTerms,
	}
}

func ftsMatch(exactColumn, wordColumn string, exact, words []string) string {
	clauses := make([]string, 0, len(exact)+len(words))
	for _, term := range exact {
		clauses = append(clauses, exactColumn+":"+ftsLiteral(term))
	}
	for _, term := range words {
		clauses = append(clauses, wordColumn+":"+ftsLiteral(term))
	}
	return strings.Join(clauses, " OR ")
}

func sampleFTSTerms(terms []string) []string {
	if len(terms) <= 12 {
		return terms
	}
	// Keep coverage across the query, including terms near the end.
	sampled := make([]string, 12)
	for i := range sampled {
		sampled[i] = terms[i*(len(terms)-1)/(len(sampled)-1)]
	}
	return sampled
}

func uniqueStrings(values []string) []string {
	seen := make(map[string]bool, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		if !seen[value] {
			seen[value] = true
			out = append(out, value)
		}
	}
	return out
}

func NormalizeText(text string) string { return lexical.NormalizeText(text) }

func TokenizeForIndex(text, title, headingPath string) (string, string) {
	return lexical.TokenizeForIndex(text, title, headingPath)
}
