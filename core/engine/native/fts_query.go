package native

import (
	"strings"
	"unicode/utf8"
)

type CompiledFTSQuery struct {
	Match              string
	FallbackMatch      string
	ChunkMatch         string
	ChunkFallbackMatch string
	FallbackTerms      []string
	aliasTerms         []string
	Terms              []string
	ExactTerms         []string
	HasInformative     bool
	Phrase             string
	Proximity          [][2]string
}

func ftsLiteral(term string) string { return `"` + strings.ReplaceAll(term, `"`, `""`) + `"` }

var ftsStopwords = map[string]bool{
	// Chinese high-frequency stopwords.
	"我们": true, "你们": true, "这个": true, "那个": true, "的是": true,
	"可以": true, "一个": true, "什么": true, "如何": true, "进行": true,
	"以及": true, "时候": true, "今天": true, "明天": true, "中午": true,
	"晚上": true, "怎么": true, "为什么": true, "请问": true, "帮我": true,
	"一下": true, "有没有": true, "是不是": true, "需要": true, "应该": true,
	"已经": true, "还是": true, "或者": true, "因为": true, "所以": true,
	"但是": true, "如果": true, "问题": true, "方法": true, "东西": true,
	"吃什么": true, "好吗": true, "你好": true, "谢谢": true,
	// English high-frequency stopwords.
	"the": true, "is": true, "are": true, "was": true, "were": true,
	"what": true, "how": true, "why": true, "when": true, "where": true,
	"who": true, "can": true, "could": true, "should": true, "would": true,
	"please": true, "help": true, "me": true, "with": true, "this": true,
	"that": true, "for": true, "from": true, "have": true, "has": true,
	"had": true, "about": true, "just": true, "need": true, "want": true,
	"check": true, "works": true, "work": true, "you": true, "your": true,
	"and": true, "but": true, "not": true, "all": true, "any": true,
	"some": true, "there": true, "here": true,
}

func CompileFTSQuery(rawQuery string) CompiledFTSQuery {
	exact, words := tokenize(rawQuery)
	var single, informative []string
	seen := map[string]bool{}
	for _, word := range words {
		if seen[word] {
			continue
		}
		seen[word] = true
		if ftsStopwords[word] {
			continue
		}
		r, n := utf8.DecodeRuneInString(word)
		if n == len(word) && isCJK(r) {
			single = append(single, word)
		} else {
			informative = append(informative, word)
		}
	}
	hasInformative := len(informative) > 0 || len(exact) > 0
	terms := sampleFTSTerms(informative)
	var fallbackTerms, aliasTerms []string
	if !hasInformative {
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
	chunkClauses := make([]string, 0, len(terms)+len(exact))
	for _, term := range exact {
		lit := ftsLiteral(term)
		clauses = append(clauses, "exact_tokens:"+lit)
		chunkClauses = append(chunkClauses, "{exact_tokens phrase_exact_tokens}:"+lit)
	}
	clauses = appendFTSTerms(clauses, terms)
	chunkClauses = appendChunkFTSTerms(chunkClauses, terms)
	var proximity [][2]string
	for i := 1; i < len(terms); i++ {
		proximity = append(proximity, [2]string{terms[i-1], terms[i]})
	}
	return CompiledFTSQuery{
		Match:              strings.Join(clauses, " OR "),
		ChunkMatch:         strings.Join(chunkClauses, " OR "),
		Terms:              terms,
		ExactTerms:         exact,
		HasInformative:     hasInformative,
		Phrase:             NormalizeText(rawQuery),
		Proximity:          proximity,
		FallbackMatch:      strings.Join(appendFTSTerms(nil, fallbackTerms), " OR "),
		ChunkFallbackMatch: strings.Join(appendChunkFTSTerms(nil, fallbackTerms), " OR "),
		FallbackTerms:      fallbackTerms,
		aliasTerms:         aliasTerms,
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

func appendChunkFTSTerms(clauses, terms []string) []string {
	for _, term := range terms {
		clauses = append(clauses, "{fts_tokens phrase_fts_tokens}:"+ftsLiteral(term))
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
