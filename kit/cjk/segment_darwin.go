//go:build darwin

package cjk

import (
	"runtime"
	"strings"
	"sync"
	"unicode/utf16"

	"github.com/ebitengine/purego"
)

type cfRange struct {
	Location int64
	Length   int64
}

type darwinTokenizer struct {
	once   sync.Once
	initOK bool

	fnCFStringCreateWithCharacters      func(alloc uintptr, chars *uint16, numChars int64) uintptr
	fnCFLocaleCreate                    func(alloc uintptr, localeID uintptr) uintptr
	fnCFStringTokenizerCreate           func(alloc uintptr, str uintptr, rng cfRange, options uint64, locale uintptr) uintptr
	fnCFStringTokenizerSetString        func(tok uintptr, str uintptr, rng cfRange)
	fnCFStringTokenizerAdvanceToNextTok func(tok uintptr) uint64
	fnCFStringTokenizerGetCurrentTokRng func(tok uintptr) cfRange
	fnCFRelease                         func(cf uintptr)

	locale   uintptr
	emptyStr uintptr
	pool     chan uintptr
}

var defaultDarwinTokenizer darwinTokenizer

func (d *darwinTokenizer) init() {
	d.once.Do(func() {
		lib, err := purego.Dlopen("/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation", purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			return
		}
		reg := func(fptr any, name string) bool {
			sym, symErr := purego.Dlsym(lib, name)
			if symErr != nil {
				return false
			}
			purego.RegisterFunc(fptr, sym)
			return true
		}
		if !reg(&d.fnCFStringCreateWithCharacters, "CFStringCreateWithCharacters") ||
			!reg(&d.fnCFLocaleCreate, "CFLocaleCreate") ||
			!reg(&d.fnCFStringTokenizerCreate, "CFStringTokenizerCreate") ||
			!reg(&d.fnCFStringTokenizerSetString, "CFStringTokenizerSetString") ||
			!reg(&d.fnCFStringTokenizerAdvanceToNextTok, "CFStringTokenizerAdvanceToNextToken") ||
			!reg(&d.fnCFStringTokenizerGetCurrentTokRng, "CFStringTokenizerGetCurrentTokenRange") ||
			!reg(&d.fnCFRelease, "CFRelease") {
			return
		}

		locU16 := utf16.Encode([]rune("zh-Hans"))
		locStr := d.fnCFStringCreateWithCharacters(0, &locU16[0], int64(len(locU16)))
		runtime.KeepAlive(locU16)
		if locStr == 0 {
			return
		}
		d.locale = d.fnCFLocaleCreate(0, locStr)
		d.fnCFRelease(locStr)
		if d.locale == 0 {
			return
		}

		d.emptyStr = d.fnCFStringCreateWithCharacters(0, nil, 0)
		if d.emptyStr == 0 {
			d.fnCFRelease(d.locale)
			d.locale = 0
			return
		}

		// Probe tokenizer creation once to confirm CoreFoundation works.
		probe := d.fnCFStringTokenizerCreate(0, d.emptyStr, cfRange{0, 0}, 0, d.locale)
		if probe == 0 {
			d.fnCFRelease(d.emptyStr)
			d.fnCFRelease(d.locale)
			d.emptyStr, d.locale = 0, 0
			return
		}
		capPool := min(4, max(1, runtime.GOMAXPROCS(0)))
		d.pool = make(chan uintptr, capPool)
		d.pool <- probe
		d.initOK = true
	})
}

func (d *darwinTokenizer) acquire() uintptr {
	select {
	case tok := <-d.pool:
		return tok
	default:
		return d.fnCFStringTokenizerCreate(0, d.emptyStr, cfRange{0, 0}, 0, d.locale)
	}
}

func (d *darwinTokenizer) release(tok uintptr) {
	if tok == 0 {
		return
	}
	d.fnCFStringTokenizerSetString(tok, d.emptyStr, cfRange{0, 0})
	select {
	case d.pool <- tok:
	default:
		d.fnCFRelease(tok)
	}
}

func appendGapCJK(out []string, u16 []uint16) []string {
	if len(u16) == 0 {
		return out
	}
	for _, r := range utf16.Decode(u16) {
		if IsCJK(r) {
			out = append(out, string(r))
		}
	}
	return out
}

// SegmentWords segments text into word tokens using macOS CoreFoundation
// CFStringTokenizer ("zh-Hans"). Any CJK characters skipped in gaps between
// tokenizer ranges are emitted individually to guarantee zero dropped CJK runes.
func SegmentWords(text string) []string {
	if text == "" {
		return nil
	}
	u16 := utf16.Encode([]rune(text))
	if len(u16) == 0 {
		return nil
	}
	d := &defaultDarwinTokenizer
	d.init()
	if !d.initOK {
		return segmentFallback(text)
	}

	cfStr := d.fnCFStringCreateWithCharacters(0, &u16[0], int64(len(u16)))
	runtime.KeepAlive(u16)
	if cfStr == 0 {
		return segmentFallback(text)
	}
	defer d.fnCFRelease(cfStr)

	tok := d.acquire()
	if tok == 0 {
		return segmentFallback(text)
	}
	defer d.release(tok)

	n := int64(len(u16))
	d.fnCFStringTokenizerSetString(tok, cfStr, cfRange{0, n})

	var out []string
	var cursor int64
	for d.fnCFStringTokenizerAdvanceToNextTok(tok) != 0 {
		rng := d.fnCFStringTokenizerGetCurrentTokRng(tok)
		if rng.Location < 0 || rng.Length <= 0 || rng.Location+rng.Length > n {
			continue
		}
		if rng.Location < cursor {
			continue
		}
		if rng.Location > cursor {
			out = appendGapCJK(out, u16[cursor:rng.Location])
		}
		word := strings.TrimSpace(string(utf16.Decode(u16[rng.Location : rng.Location+rng.Length])))
		if word != "" {
			out = append(out, word)
		}
		cursor = rng.Location + rng.Length
	}
	if cursor < n {
		out = appendGapCJK(out, u16[cursor:])
	}
	return out
}
