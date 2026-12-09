package app

import (
	"fmt"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"
	kitui "github.com/zwhu/memlane/kit/ui"
)

const profileMarkdownVirtualizeThreshold = 4096

// splitProfileMarkdownChunks delegates fence-safe Markdown chunking to kit/ui.
func splitProfileMarkdownChunks(md string) []string {
	if md == "" {
		return nil
	}
	return kitui.SplitMarkdownChunks(md)
}

type ProfileMarkdown struct {
	original, normalized string
	key                  string
	chunks               []string
	cache                kitui.ChunkCache
}

func (m *ProfileMarkdown) Clear() {
	m.original, m.normalized, m.key, m.chunks = "", "", "", nil
	m.cache.Invalidate("")
}

func (m *ProfileMarkdown) Resolve(key, body string) (string, []string) {
	if key == m.key && body == m.original {
		return m.normalized, m.chunks
	}
	m.Clear()
	m.key, m.original, m.normalized = key, body, profileReadingMarkdown(body)
	if len(m.normalized) > profileMarkdownVirtualizeThreshold {
		m.chunks = m.cache.GetOrSplit("profiles", key, "body", kitui.MarkdownContentKey(m.normalized), func() []string {
			return kitui.SplitMarkdownChunks(m.normalized)
		})
	}
	return m.normalized, m.chunks
}

func (m *ProfileMarkdown) Render(c *ui.Context, key, body string, list *ui.ListState, scroll *ui.ScrollState, opts kitui.VirtualizedMarkdownOptions) ui.Element {
	opts.Cache = &m.cache
	return kitui.RenderVirtualizedMarkdownList(c, key, list, scroll, profileReadingMarkdown(body), opts)
}

func RenderProfileWithHeader(c *ui.Context, id, key string, chunks []string, list *ui.ListState, scroll *ui.ScrollState, width float32, md *markdown.Options, header func()) ui.Element {
	list.KeepOffset = true
	list.Selected = nil
	hasHeader := header != nil
	offset := 0
	if hasHeader {
		offset = 1
	}
	list.Key = func(row int) any {
		if hasHeader && row == 0 {
			return "header/" + id + "/" + key
		}
		return fmt.Sprintf("chunk/%s/%s/%d", id, key, row-offset)
	}
	return ui.List(c.Key("user-profile-list-"+id+"-"+key), list, offset+len(chunks), func(row int) {
		ui.Column(c.Key(fmt.Sprintf("profile-vrow-%s-%d", key, row))).FillWidth().MaxWidth(width).Padding(0, kitui.Sp10).Gap(kitui.Sp4).Children(func() {
			if hasHeader && row == 0 {
				ui.Column(c).FillWidth().Padding(kitui.Sp6, 0, kitui.Sp2, 0).Gap(kitui.Sp4).Children(header)
				return
			}
			idx := row - offset
			padTop := float32(0)
			if !hasHeader && idx == 0 {
				padTop = kitui.Sp4
			}
			padBottom := float32(kitui.Sp2)
			if idx == len(chunks)-1 {
				padBottom = kitui.Sp8
			}
			if padTop > 0 {
				ui.Column(c).FillWidth().Padding(padTop, 0, 0, 0).Children(func() {
					kitui.MarkdownChunkRow(c, fmt.Sprintf("user-profile-markdown-%s-%d", key, idx), chunks[idx], md, width, padBottom)
				})
				return
			}
			kitui.MarkdownChunkRow(c, fmt.Sprintf("user-profile-markdown-%s-%d", key, idx), chunks[idx], md, width, padBottom)
		})
	}).Label("用户画像内容").Grow(1).MinHeight(0).TrackScroll(scroll)
}
