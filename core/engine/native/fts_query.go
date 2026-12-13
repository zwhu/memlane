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
	BoostPhrases       []string
}

func ftsLiteral(term string) string { return `"` + strings.ReplaceAll(term, `"`, `""`) + `"` }

var ftsStopwords = wordSet(`我们 你们 这个 那个 的是 可以 一个 什么 如何 进行
以及 时候 今天 明天 中午 晚上 怎么 为什么 请问 帮我
一下 有没有 是不是 怎么样 怎样 什么样 哪些 几个 看看 多少
需要 应该 已经 还是 或者 因为 所以
但是 如果 问题 方法 东西 吃什么 好吗 你好 谢谢

the is are was were what how why when where
who can could should would please help me with this
that for from have has had about just need want
check works work you your and but not all any
some there here`)

// queryColloquialStripper strips ONLY unambiguous multi-char colloquial
// question/request phrases before CJK segmentation. Single-char modal particles
// (的/了/吗/呢/...) are intentionally NOT stripped before segmentation so words
// like 了解, 目的, 的确 stay intact and particles are filtered post-segmentation.
var queryColloquialStripper = strings.NewReplacer(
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

// cjkModifierPrefixes are single-char negation/modifier prefixes that, when
// leading a >=3-char run of OOV single CJK characters (e.g. 不+防+抖), boost
// adjacency via BoostPhrases without inflating primary L1 required Terms.
var cjkModifierPrefixes = wordSet(`不 去 无 非 未 零`)

// cjkFallbackNouns are generic nouns excluded from primary Terms (so they never
// inflate L1 required coverage on queries like "防抖问题") but retained in
// FallbackTerms so non-strict fallback / compact_restore still recalls them.
var cjkFallbackNouns = wordSet(`问题 方法`)

func CompileFTSQuery(rawQuery string) CompiledFTSQuery {
	folded := lexical.FoldFullwidthASCII(rawQuery)
	exact, asciiWords := lexical.ExtractQueryASCII(folded)
	informative := append([]string{}, asciiWords...)
	var single []string
	var fallbackNouns []string
	var boostPhrases []string

	cleaned := queryColloquialStripper.Replace(folded)
	for _, run := range strings.FieldsFunc(cleaned, func(r rune) bool { return !lexical.IsCJK(r) }) {
		rawSegs := lexical.SegmentCJKWords(run)
		var subClauses [][]string
		var cur []string
		for _, seg := range rawSegs {
			seg = strings.TrimSpace(seg)
			if seg == "" || lexical.IsPureCJKParticle(seg) || ftsStopwords[seg] {
				if cjkFallbackNouns[seg] {
					fallbackNouns = append(fallbackNouns, seg)
				}
				if len(cur) > 0 {
					subClauses = append(subClauses, cur)
					cur = nil
				}
				continue
			}
			cur = append(cur, seg)
		}
		if len(cur) > 0 {
			subClauses = append(subClauses, cur)
		}

		for _, clause := range subClauses {
			n := len(clause)
			isSingle := make([]bool, n)
			for i, tok := range clause {
				isSingle[i] = utf8.RuneCountInString(tok) == 1
			}
			// 1. Multi-char primary terms & consecutive OOV single-char positional phrases.
			for i := 0; i < n; {
				if !isSingle[i] {
					informative = append(informative, clause[i])
					i++
					continue
				}
				j := i
				for j < n && isSingle[j] {
					j++
				}
				switch j - i {
				case 1:
					single = append(single, clause[i])
					if i > 0 && !isSingle[i-1] {
						boostPhrases = append(boostPhrases, clause[i-1]+" "+clause[i])
					}
					if i+1 < n && !isSingle[i+1] {
						boostPhrases = append(boostPhrases, clause[i]+" "+clause[i+1])
					}
				case 2:
					informative = append(informative, clause[i]+" "+clause[i+1])
				default:
					start := i
					if cjkModifierPrefixes[clause[i]] {
						boostPhrases = append(boostPhrases, clause[i]+" "+clause[i+1])
						start = i + 1
					}
					for k := start; k+1 < j; k++ {
						informative = append(informative, clause[k]+" "+clause[k+1])
					}
				}
				i = j
			}
			// 2. Full clause phrase boost when 2 <= |T| <= 6.
			if n >= 2 && n <= 6 {
				boostPhrases = append(boostPhrases, strings.Join(clause, " "))
			}
		}
	}

	var filteredInf, filteredSingle []string
	for _, word := range uniqueStrings(informative) {
		if !strings.ContainsRune(word, ' ') && ftsStopwords[word] {
			continue
		}
		filteredInf = append(filteredInf, word)
	}
	for _, s := range uniqueStrings(single) {
		if ftsStopwords[s] {
			continue
		}
		filteredSingle = append(filteredSingle, s)
	}
	for _, noun := range uniqueStrings(fallbackNouns) {
		filteredSingle = append(filteredSingle, noun)
	}
	filteredSingle = uniqueStrings(filteredSingle)
	boostPhrases = sampleFTSTerms(uniqueStrings(boostPhrases))

	terms, fallbackTerms := sampleFTSTerms(filteredInf), sampleFTSTerms(filteredSingle)
	if len(terms) == 0 && len(exact) == 0 && len(boostPhrases) == 0 {
		terms, fallbackTerms = fallbackTerms, nil
	}
	exact = uniqueStrings(exact)
	exact = exact[:min(64, len(exact))]
	return CompiledFTSQuery{
		Match:              ftsMatch("exact_tokens", "fts_tokens", exact, terms),
		ChunkMatch:         ftsMatch("{exact_tokens phrase_exact_tokens}", "{fts_tokens phrase_fts_tokens}", exact, terms),
		Terms:              terms,
		ExactTerms:         exact,
		BoostPhrases:       boostPhrases,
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
