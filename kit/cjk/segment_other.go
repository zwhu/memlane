//go:build !darwin

package cjk

// SegmentWords provides a pure-Go fallback on non-Darwin platforms.
func SegmentWords(text string) []string {
	return segmentFallback(text)
}
