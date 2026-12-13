package cjk

import (
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

func TestSegmentWordsBasicAndSurrogates(t *testing.T) {
	if got := SegmentWords(""); len(got) != 0 {
		t.Fatalf("SegmentWords(\"\") = %v, want empty", got)
	}

	// Surrogate-pair CJK Extension B characters (> U+FFFF) and Emoji must survive intact without corruption or drop.
	surrogateInput := "测试😀𠀀检索𠮷完成"
	got := SegmentWords(surrogateInput)
	joined := strings.Join(got, "")
	for _, wantRune := range []rune(surrogateInput) {
		if IsCJK(wantRune) && (!utf8.ValidString(joined) || !strings.ContainsRune(joined, wantRune)) {
			t.Fatalf("SegmentWords(%q) = %v lost or corrupted CJK rune %q", surrogateInput, got, wantRune)
		}
	}

	// Standard Chinese phrase segmentation on darwin.
	if runtime.GOOS == "darwin" {
		words := SegmentWords("全文检索实现")
		if !slices.Contains(words, "全文") && !slices.Contains(words, "全文检索") {
			t.Fatalf("expected darwin segmentation of 全文检索实现 to keep word boundaries, got %v", words)
		}
		if !slices.Contains(words, "实现") {
			t.Fatalf("expected 实现 in %v", words)
		}

		// Punctuation gaps with CJK characters must not drop any CJK rune.
		gapped := "去·图谱，默认不快查！"
		gappedWords := SegmentWords(gapped)
		gappedJoined := strings.Join(gappedWords, "")
		for _, r := range gapped {
			if IsCJK(r) && !strings.ContainsRune(gappedJoined, r) {
				t.Fatalf("SegmentWords(%q) = %v dropped CJK rune %q", gapped, gappedWords, r)
			}
		}
	}
}

func TestSegmentWordsConcurrent(t *testing.T) {
	inputs := []string{
		"有没有去图谱",
		"默认不快查",
		"工具轨迹开关",
		"测试𠀀检索",
		"历史对话导入",
	}
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 50 {
				in := inputs[(id+i)%len(inputs)]
				words := SegmentWords(in)
				joined := strings.Join(words, "")
				for _, r := range in {
					if IsCJK(r) && !strings.ContainsRune(joined, r) {
						t.Errorf("concurrent SegmentWords(%q) = %v dropped %q", in, words, r)
						return
					}
				}
			}
		}(g)
	}
	wg.Wait()
}
