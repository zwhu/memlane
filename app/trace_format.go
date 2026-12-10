package app

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"

	kitui "github.com/zwhu/memlane/kit/ui"
)

const (
	traceInputLabel  = "输入参数"
	traceOutputLabel = "返回结果"
	traceErrorLabel  = "错误信息"
	traceNoInput     = "无输入参数"
	traceNoOutput    = "未记录返回内容"
)

// formatTraceJSON turns a stored tool-trace payload into readable text: JSON is
// re-indented with two spaces and HTML-safe escapes (\u0026, \u003c, \u003e) are
// not re-introduced; a JSON string that itself contains JSON is unwrapped.
// ok is false for payloads that carry nothing (empty, null, "", {} or []).
func formatTraceJSON(raw []byte) (text, lang string, ok bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "", "", false
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil || dec.More() {
		return unescapeHTMLEntities(string(trimmed)), "text", true
	}
	if s, isString := v.(string); isString {
		inner := strings.TrimSpace(s)
		if inner == "" {
			return "", "", false
		}
		if strings.HasPrefix(inner, "{") || strings.HasPrefix(inner, "[") {
			if pretty, _, innerOK := formatTraceJSON([]byte(inner)); innerOK && json.Valid([]byte(inner)) {
				return pretty, "json", true
			}
		}
		return s, "text", true
	}
	switch x := v.(type) {
	case nil:
		return "", "", false
	case map[string]any:
		if len(x) == 0 {
			return "", "", false
		}
	case []any:
		if len(x) == 0 {
			return "", "", false
		}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return unescapeHTMLEntities(string(trimmed)), "json", true
	}
	return strings.TrimRight(buf.String(), "\n"), "json", true
}

var htmlEscapeReplacer = strings.NewReplacer(`\u0026`, "&", `\u003c`, "<", `\u003e`, ">", `\u003C`, "<", `\u003E`, ">")

func unescapeHTMLEntities(s string) string { return htmlEscapeReplacer.Replace(s) }

// encodeTraceChunks builds one cached slice per trace so the chunk cache keeps
// a single atomic entry per tool call (each element carries a tiny header tag:
// "label\x00" for code/markdown or "empty\x00label\x00" for an empty section).
func encodeTraceChunks(params, result []byte, errText string) []string {
	var out []string
	appendCodeSection := func(label, lang, text string) {
		var chunks []string
		kitui.AppendCodeFenceChunks(&chunks, lang, text)
		for idx, ch := range chunks {
			head := ""
			if idx == 0 {
				head = label
			}
			out = append(out, head+"\x00"+ch)
		}
	}
	if paramText, paramLang, ok := formatTraceJSON(params); !ok {
		out = append(out, "empty\x00"+traceInputLabel+"\x00"+traceNoInput)
	} else {
		appendCodeSection(traceInputLabel, paramLang, paramText)
	}
	trimmedErr := strings.TrimSpace(errText)
	resultText, resultLang, resultOK := formatTraceJSON(result)
	omitOutput := trimmedErr != "" && (!resultOK || (resultLang == "text" && strings.TrimSpace(resultText) == trimmedErr))
	if !omitOutput {
		if !resultOK {
			out = append(out, "empty\x00"+traceOutputLabel+"\x00"+traceNoOutput)
		} else {
			appendCodeSection(traceOutputLabel, resultLang, resultText)
		}
	}
	if trimmedErr != "" {
		for idx, ch := range kitui.SplitMarkdownChunks(trimmedErr) {
			head := ""
			if idx == 0 {
				head = traceErrorLabel
			}
			out = append(out, head+"\x00"+ch)
		}
	}
	return out
}

// appendTraceBodyRows lays an expanded tool trace out as labelled sections
// (输入参数 / 返回结果 / 错误信息) of pretty-printed code, never as bare JSON blocks.
func (a *App) appendTraceBodyRows(rows []detailRow, i Item, headKey string, t Trace) []detailRow {
	encoded := a.detailChunks.GetOrSplit(i.Dataset, i.ID, "tr:"+headKey, kitui.TraceContentKey(t.Params, t.Result, t.Error), func() []string {
		return encodeTraceChunks(t.Params, t.Result, t.Error)
	})
	start := len(rows)
	for idx, entry := range encoded {
		row := detailRow{kind: detailRowTraceBody, key: headKey + ":b:" + strconv.Itoa(idx)}
		if rest, isEmpty := strings.CutPrefix(entry, "empty\x00"); isEmpty {
			label, text, _ := strings.Cut(rest, "\x00")
			row.roleLabel, row.text, row.empty = label, text, true
		} else if label, text, ok := strings.Cut(entry, "\x00"); ok {
			row.roleLabel, row.text = label, text
		} else {
			row.text = entry
		}
		rows = append(rows, row)
	}
	if len(rows) > start {
		rows[start].first = true
		rows[len(rows)-1].last = true
	}
	return rows
}
