package native

import (
	"strings"
	"unicode/utf8"
)

type CompiledFTSQuery struct {
	Match      string
	Terms      []string
	ExactTerms []string
	Phrase     string
	Proximity  [][2]string
}

func ftsLiteral(term string) string { return `"` + strings.ReplaceAll(term, `"`, `""`) + `"` }

func CompileFTSQuery(rawQuery string) CompiledFTSQuery {
	exact, words := tokenize(rawQuery)
	var single, informative []string
	seen := map[string]bool{}
	for _, word := range words {
		if seen[word] {
			continue
		}
		seen[word] = true
		switch word {
		case "我们", "你们", "这个", "那个", "的是", "可以", "一个", "什么", "如何", "进行", "以及", "时候":
			continue
		}
		r, n := utf8.DecodeRuneInString(word)
		if n == len(word) && isCJK(r) {
			single = append(single, word)
		} else {
			informative = append(informative, word)
		}
	}
	informative = append(informative, single...)
	terms := informative
	if len(terms) > 12 {
		// Keep coverage across the query, including terms near the end of a long prompt.
		terms = make([]string, 12)
		for i := range terms {
			terms[i] = informative[i*(len(informative)-1)/(len(terms)-1)]
		}
	}
	exact = uniqueStrings(exact)
	exact = exact[:min(64, len(exact))]
	clauses := make([]string, 0, len(terms)+len(exact))
	for _, term := range exact {
		clauses = append(clauses, "exact_tokens:"+ftsLiteral(term))
	}
	for _, term := range terms {
		clauses = append(clauses, "fts_tokens:"+ftsLiteral(term))
	}
	var proximity [][2]string
	for i := 1; i < len(terms); i++ {
		proximity = append(proximity, [2]string{terms[i-1], terms[i]})
	}
	return CompiledFTSQuery{Match: strings.Join(clauses, " OR "), Terms: terms, ExactTerms: exact, Phrase: NormalizeText(rawQuery), Proximity: proximity}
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
