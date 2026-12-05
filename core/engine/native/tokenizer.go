package native

import "github.com/zwhu/memlane/core/engine/native/internal/lexical"

func NormalizeText(text string) string { return lexical.NormalizeText(text) }

func tokenize(text string) ([]string, []string) { return lexical.Tokenize(text) }

func isCJK(r rune) bool { return lexical.IsCJK(r) }

func TokenizeForIndex(text, title, headingPath string) (string, string) {
	return lexical.TokenizeForIndex(text, title, headingPath)
}
