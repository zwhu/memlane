package lexical

import (
	"encoding/hex"
	"regexp"
	"strings"
	"unicode"
)

func NormalizeText(text string) string {
	return strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if r >= '！' && r <= '～' {
			r -= '！' - '!'
		}
		return unicode.ToLower(r)
	}, text)), " ")
}

var asciiIdentifier = regexp.MustCompile(`\$?_*[A-Za-z0-9]+(?:[_.\-/]+[A-Za-z0-9]+)*`)
var acronymBoundary = regexp.MustCompile(`([A-Z])([A-Z][a-z])`)
var camelBoundary = regexp.MustCompile(`([a-z0-9])([A-Z])`)

func Tokenize(text string) (exact, words []string) {
	// Preserve case until the camelCase boundaries have been located.
	text = strings.Map(func(r rune) rune {
		if r >= '！' && r <= '～' {
			return r - ('！' - '!')
		}
		return r
	}, text)
	for _, identifier := range asciiIdentifier.FindAllString(text, -1) {
		normalized := NormalizeText(identifier)
		split := acronymBoundary.ReplaceAllString(identifier, "${1} ${2}")
		subwords := strings.FieldsFunc(camelBoundary.ReplaceAllString(split, "${1} ${2}"), func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r)
		})
		if len(subwords) > 1 || strings.ContainsAny(identifier, "$_.-/") ||
			strings.ContainsAny(normalized, "0123456789") && strings.ContainsAny(normalized, "abcdefghijklmnopqrstuvwxyz") {
			exact = append(exact, "mlid"+hex.EncodeToString([]byte(normalized)))
		}
		for _, word := range subwords {
			words = append(words, NormalizeText(word))
		}
	}
	for _, run := range strings.FieldsFunc(text, func(r rune) bool { return !IsCJK(r) }) {
		chars := []rune(run)
		for i, r := range chars {
			if i+1 < len(chars) {
				words = append(words, string(chars[i:i+2]))
			}
			words = append(words, string(r))
		}
	}
	return exact, words
}
func IsCJK(r rune) bool {
	return unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul)
}
func TokenizeForIndex(text, title, headingPath string) (exactTokens, ftsTokens string) {
	exact, words := Tokenize(strings.Join([]string{title, headingPath, text}, " "))
	return strings.Join(exact, " "), strings.Join(words, " ")
}
