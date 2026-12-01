package native

import (
	"strings"
	"unicode/utf8"
)

type CompiledFTSQuery struct {
	Match         string
	FallbackMatch string
	FallbackTerms []string
	aliasTerms    []string
	Terms         []string
	ExactTerms    []string
	Phrase        string
	Proximity     [][2]string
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
	terms := sampleFTSTerms(informative)
	var fallbackTerms, aliasTerms []string
	if len(informative) == 0 && len(exact) == 0 {
		terms = sampleFTSTerms(single)
	} else {
		fallbackTerms = sampleFTSTerms(single)
		if len(single) > 0 {
			// Keep graph alias sampling independent of the lexical fallback.
			aliasTerms = sampleFTSTerms(append(informative, single...))
		}
	}
	exact = uniqueStrings(exact)
	exact = exact[:min(64, len(exact))]
	clauses := make([]string, 0, len(terms)+len(exact))
	for _, term := range exact {
		clauses = append(clauses, "exact_tokens:"+ftsLiteral(term))
	}
	clauses = appendFTSTerms(clauses, terms)
	var proximity [][2]string
	for i := 1; i < len(terms); i++ {
		proximity = append(proximity, [2]string{terms[i-1], terms[i]})
	}
	return CompiledFTSQuery{
		Match: strings.Join(clauses, " OR "), Terms: terms, ExactTerms: exact,
		Phrase: NormalizeText(rawQuery), Proximity: proximity,
		FallbackMatch: strings.Join(appendFTSTerms(nil, fallbackTerms), " OR "), FallbackTerms: fallbackTerms, aliasTerms: aliasTerms,
	}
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

func appendFTSTerms(clauses, terms []string) []string {
	for _, term := range terms {
		clauses = append(clauses, "fts_tokens:"+ftsLiteral(term))
	}
	return clauses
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
