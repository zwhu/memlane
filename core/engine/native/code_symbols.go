package native

import (
	"path/filepath"
	"regexp"
	"strings"
)

type codeSymbol struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
	Line int    `json:"line"`
}

func excludedCodeDirectory(name string) bool {
	switch name {
	case ".idea", ".vscode", "coverage", ".turbo":
		return true
	}
	return false
}

func codeFile(name string) bool {
	if textFile(name) || name == "go.mod" {
		return true
	}
	switch strings.ToLower(filepath.Ext(name)) {
	case ".kts", ".cc", ".cxx", ".hh", ".cs", ".php", ".scala", ".lua", ".zig", ".proto", ".graphql", ".tf":
		return true
	}
	return false
}

func codeLanguage(name string) string {
	ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(name)), ".")
	switch ext {
	case "ts", "tsx":
		return "typescript"
	case "js", "jsx", "mjs", "cjs":
		return "javascript"
	case "py":
		return "python"
	case "rs":
		return "rust"
	case "kt", "kts":
		return "kotlin"
	case "cs":
		return "csharp"
	case "cc", "cpp", "cxx", "hpp", "hh":
		return "cpp"
	case "h":
		return "c"
	case "yml":
		return "yaml"
	case "mod":
		return "go"
	case "":
		return strings.ToLower(name)
	default:
		return ext
	}
}

type symbolPattern struct {
	re   *regexp.Regexp
	kind string
}

// Patterns capture either a name or a declaration keyword followed by a name.
func symbolRule(expr, kind string) symbolPattern {
	return symbolPattern{regexp.MustCompile("^" + expr), kind}
}

const codeIdentifier = `[\p{L}_$][\p{L}\p{N}_$]*`

var scriptSymbols = []symbolPattern{
	symbolRule(`(?:(?:export|default|declare|abstract|async)\s+)*function(?:\s*\*\s*|\s+)(`+codeIdentifier+`)`, "function"),
	symbolRule(`(?:(?:export|default|declare|abstract|const)\s+)*(class|interface|type|enum)\s+(`+codeIdentifier+`)`, ""),
	symbolRule(`export\s+(?:const|let|var)\s+(`+codeIdentifier+`)(?:\s*:\s*.*?)?\s*=\s*(?:async\s+)?(?:<[^>]+>\s*)?(?:\([^;]*\)|`+codeIdentifier+`)(?:\s*:\s*[^=]+)?\s*=>`, "function"),
}

const objectModifiers = `(?:(?:public|private|protected|internal|open|final|abstract|static|sealed|partial|data|value|inline|override|suspend|async|mutating|nonmutating|virtual|export|extern|unsafe|new|required|nonisolated|distributed|extension)\s+)*`

var objectSymbols = []symbolPattern{
	symbolRule(objectModifiers+`(class|interface|enum(?:\s+class)?|struct|record(?:\s+(?:class|struct))?|protocol|actor|object)\s+(`+codeIdentifier+`)`, ""),
	symbolRule(objectModifiers+`(?:fun|func)\s+(?:<[^>]+>\s+)?(?:`+codeIdentifier+`\.)?(`+codeIdentifier+`)\s*(?:<[^>]+>\s*)?\(`, "method"),
	symbolRule(objectModifiers+`(?:<[^>]+>\s+)?[\p{L}_][\p{L}\p{N}_.]*(?:<[^;{}()]+>)?(?:\[\]|\?)?\s+(`+codeIdentifier+`)\s*(?:<[^>]+>\s*)?\(`, "method"),
}

var cSymbols = []symbolPattern{
	symbolRule(`(?:(?:inline|typedef)\s+)*(struct|class|enum(?:\s+class)?|union|namespace)\s+(`+codeIdentifier+`)`, ""),
	symbolRule(`(?:[\w:<>*&]+\s+)+[*&\s]*(?:`+codeIdentifier+`::)*(`+codeIdentifier+`)\s*\([^;{}]*\)\s*(?:(?:const|noexcept|override|final)\s*)*\{`, "function"),
}

const sqlIdentifier = `(?:` + codeIdentifier + `|"[^"]+"|\x60[^\x60]+\x60|\[[^\]]+\])`

var codeSymbolPatterns = map[string][]symbolPattern{
	"go": {
		symbolRule(`func\s+\([^)]*\)\s*(`+codeIdentifier+`)\s*\(`, "method"),
		symbolRule(`func\s+(`+codeIdentifier+`)\s*(?:\[[^]]+\]\s*)?\(`, "function"),
		symbolRule(`type\s+(`+codeIdentifier+`)(?:\s*\[[^]]+\])?\s+struct\b`, "struct"),
		symbolRule(`type\s+(`+codeIdentifier+`)(?:\s*\[[^]]+\])?\s+interface\b`, "interface"),
		symbolRule(`type\s+(`+codeIdentifier+`)`, "type"),
	},
	"typescript": scriptSymbols, "javascript": scriptSymbols,
	"python": {
		symbolRule(`(?:async\s+)?(def|class)\s+(`+codeIdentifier+`)`, ""),
	},
	"rust": {
		symbolRule(`(?:pub(?:\([^)]*\))?\s+)?(?:(?:async|unsafe|const|extern(?:\s+"[^"]*")?)\s+)*(fn|struct|enum|trait|type|mod)\s+(`+codeIdentifier+`)`, ""),
		symbolRule(`(?:unsafe\s+)?impl(?:<[^>]*>)?\s+(?:[\w:]+(?:<[^>]*>)?\s+for\s+)?(?:`+codeIdentifier+`::)*(`+codeIdentifier+`)`, "impl"),
	},
	"java": objectSymbols, "kotlin": objectSymbols, "swift": objectSymbols, "csharp": objectSymbols,
	"c": cSymbols, "cpp": cSymbols,
	"sql": {
		symbolRule(`(?i)CREATE\s+(?:OR\s+REPLACE\s+)?(?:(?:TEMP(?:ORARY)?|VIRTUAL|UNIQUE)\s+)?(TABLE|VIEW|INDEX|TRIGGER|FUNCTION|PROCEDURE)\s+(?:IF\s+NOT\s+EXISTS\s+)?(?:`+sqlIdentifier+`\.)?(`+sqlIdentifier+`)`, ""),
	},
}

func extractCodeSymbols(language, body string) []codeSymbol {
	symbols := []codeSymbol{}
	patterns := codeSymbolPatterns[language]
	if len(patterns) == 0 {
		return symbols
	}
	lines := strings.Split(body, "\n")
	for i, line := range lines {
		line = strings.TrimSpace(line)
		word := line
		if end := strings.IndexAny(line, " \t"); end >= 0 {
			word = line[:end]
		}
		switch word {
		case "return", "throw", "yield", "case", "new":
			continue
		}
		if (language == "c" || language == "cpp") && i+1 < len(lines) &&
			strings.HasPrefix(strings.TrimSpace(lines[i+1]), "{") {
			line += " {"
		}
		for _, pattern := range patterns {
			match := pattern.re.FindStringSubmatch(line)
			if match == nil {
				continue
			}
			name, kind := match[len(match)-1], pattern.kind
			if kind == "" {
				kind = strings.ToLower(strings.Fields(match[1])[0])
			}
			if language == "sql" {
				name = strings.Trim(name, "\"\x60[]")
			}
			switch name {
			case "", "if", "for", "while", "switch", "return", "catch", "sizeof":
			default:
				if len(name) <= 160 {
					symbols = append(symbols, codeSymbol{Name: name, Kind: kind, Line: i + 1})
				}
			}
			break
		}
	}
	return symbols
}

func splitCodeChunks(path, body string, symbols []codeSymbol) []ChunkRecord {
	var chunks []ChunkRecord
	startLine, symbolStart := 1, 0
	for rest := []rune(body); len(rest) > 0; {
		end := min(len(rest), maxChunkRunes)
		if end < len(rest) {
			for i := end - 1; i >= end/2; i-- {
				if rest[i] == '\n' {
					end = i + 1
					break
				}
			}
		}
		text := string(rest[:end])
		nextLine := startLine + strings.Count(text, "\n")
		endLine := nextLine
		if rest[end-1] == '\n' {
			endLine--
		}
		for symbolStart < len(symbols) && symbols[symbolStart].Line < startLine {
			symbolStart++
		}
		if strings.TrimSpace(text) != "" {
			heading := codeChunkHeading(path, symbols[symbolStart:], endLine)
			chunks = append(chunks, ChunkRecord{ChunkIndex: len(chunks), HeadingPath: heading, Text: text})
		}
		startLine = nextLine
		rest = rest[end:]
	}
	return chunks
}

func codeChunkHeading(path string, symbols []codeSymbol, endLine int) string {
	var names []string
	seen := make(map[string]bool)
	remaining := 256
	for _, symbol := range symbols {
		if symbol.Line > endLine {
			break
		}
		if !seen[symbol.Name] && len(symbol.Name)+1 <= remaining {
			seen[symbol.Name] = true
			names = append(names, symbol.Name)
			remaining -= len(symbol.Name) + 1
		}
	}
	if len(names) == 0 {
		return path
	}
	return path + " > " + strings.Join(names, " ")
}
