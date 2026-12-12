package lexical

import "github.com/zwhu/memlane/core/engine"

func NormalizeText(text string) string {
	return engine.NormalizeLexicalText(text)
}

func Tokenize(text string) (exact, words []string) {
	return engine.TokenizeLexical(text)
}

func IsCJK(r rune) bool {
	return engine.IsCJK(r)
}

func TokenizeForIndex(text, title, headingPath string) (exactTokens, ftsTokens string) {
	return engine.TokenizeForSearchIndex(text, title, headingPath)
}
