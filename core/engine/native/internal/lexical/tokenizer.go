package lexical

import "github.com/zwhu/memlane/core/engine"

func NormalizeText(text string) string {
	return engine.NormalizeLexicalText(text)
}

func FoldFullwidthASCII(text string) string {
	return engine.FoldFullwidthASCII(text)
}

func Tokenize(text string) (exact, words []string) {
	return engine.TokenizeLexical(text)
}

func ExtractQueryASCII(folded string) (exact, words []string) {
	return engine.ExtractASCIIIdentifiers(folded, true)
}

func SegmentCJKWords(text string) []string {
	return engine.SegmentCJKWords(text)
}

func IsPureCJKParticle(word string) bool {
	return engine.IsPureCJKParticle(word)
}

func IsCJK(r rune) bool {
	return engine.IsCJK(r)
}

func TokenizeForIndex(text, title, headingPath string) (exactTokens, ftsTokens string) {
	return engine.TokenizeForSearchIndex(text, title, headingPath)
}
