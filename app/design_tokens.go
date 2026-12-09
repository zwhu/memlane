package app

import (
	_ "embed"
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"
	kitui "github.com/zwhu/memlane/kit/ui"
)

type palette struct {
	kitui.Tokens
	SidebarOverview, SidebarCommon, SidebarProfile, SidebarFolder, SidebarSettings *ui.SVG
	SolidOverview, SolidCommon, SolidProfile, SolidFolder, SolidSettings           *ui.SVG
	BrandMark                                                                      ui.ImageSource
}

// sidebarAlignedPath applies a +0.65 viewBox unit (~0.52pt at 16px) optical
// downward shift so sidebar icons align vertically with CoreText SF Pro /
// PingFang SC glyphs inside 32px SidebarItem rows.
func sidebarAlignedPath(paths string) string {
	return `<g transform="translate(0 0.65)">` + paths + `</g>`
}

//go:embed brand_icons/sidebar_brand.png
var sidebarBrandPNG []byte

//go:embed mark.svg
var markBytes []byte

var (
	sidebarBrandMark ui.ImageSource = mustDecodeBrandBitmap(sidebarBrandPNG)
	mark                            = ui.MustParseSVG(markBytes)
	folder                          = kitui.MonoIcon(`<path d="M3 7h6l2-3h4l2 3h4v14H3z"/>`)
)

func mustDecodeBrandBitmap(data []byte) *ui.Bitmap {
	bmp, err := ui.DecodeBitmap(data)
	if err != nil {
		panic(fmt.Sprintf("app: decode embedded brand bitmap: %v", err))
	}
	return bmp
}

func makePalette(p palette) palette {
	p.SidebarOverview = kitui.IconSVG(sidebarAlignedPath(kitui.PathOverview))
	p.SidebarCommon = kitui.IconSVG(sidebarAlignedPath(kitui.PathCommon))
	p.SidebarProfile = kitui.IconSVG(sidebarAlignedPath(kitui.PathProfile))
	p.SidebarFolder = kitui.IconSVG(sidebarAlignedPath(kitui.PathFolder))
	p.SidebarSettings = kitui.IconSVG(sidebarAlignedPath(kitui.PathSettings))
	p.SolidOverview = kitui.SolidSVG(p.AccentHex, sidebarAlignedPath(kitui.PathOverview))
	p.SolidCommon = kitui.SolidSVG(p.AccentHex, sidebarAlignedPath(kitui.PathCommon))
	p.SolidProfile = kitui.SolidSVG(p.AccentHex, sidebarAlignedPath(kitui.PathProfile))
	p.SolidFolder = kitui.SolidSVG(p.AccentHex, sidebarAlignedPath(kitui.PathFolder))
	p.SolidSettings = kitui.EvenOddSolidSVG(p.AccentHex, sidebarAlignedPath(kitui.PathSettingsSolid))
	p.BrandMark = sidebarBrandMark
	return p
}

var (
	lightPalette = makePalette(palette{Tokens: *kitui.LightTokens()})
	darkPalette  = makePalette(palette{Tokens: *kitui.DarkTokens()})
	tok          = &lightPalette
	appliedDark  *bool
)

const (
	fontUI, fontMono                    = kitui.FontUI, kitui.FontMono
	fsCaption, fsFootnote, fsBody       = kitui.FSCaption, kitui.FSFootnote, kitui.FSBody
	fsReading, fsHeading, fsTitle       = kitui.FSReading, kitui.FSHeading, kitui.FSTitle
	sp1, sp2, sp3, sp4, sp5, sp6        = kitui.Sp1, kitui.Sp2, kitui.Sp3, kitui.Sp4, kitui.Sp5, kitui.Sp6
	sp8, sp10                           = kitui.Sp8, kitui.Sp10
	radius, radiusSmall                 = kitui.Radius, kitui.RadiusSmall
	radiusMenu, radiusPopover           = kitui.RadiusMenu, kitui.RadiusPopover
	rowHeight1, rowHeight2              = kitui.RowHeight1, kitui.RowHeight2
	titlebarH, sidebarW                 = kitui.TitlebarH, kitui.SidebarW
	listPaneW, listHeaderH, readerMaxW  = kitui.ListPaneW, kitui.ListHeaderH, kitui.ReaderMaxW
	pageInset, pageTopInset, paneInset  = kitui.PageInset, kitui.PageTopInset, kitui.PaneInset
	moduleInset, sectionGap, controlGap = kitui.ModuleInset, kitui.SectionGap, kitui.ControlGap
	listItemInset                       = kitui.ListItemInset

	homeBody, homeBrand, homeStatValue = kitui.RoleBody, kitui.RoleBrand, kitui.RoleStatValue
	homeStatUnit, homeStatLabel        = kitui.RoleStatUnit, kitui.RoleStatLabel
	homeHeading, homeMeta, homeAction  = kitui.RoleHeading, kitui.RoleMeta, kitui.RoleAction
	homeActivityTitle, homeTopTitle    = kitui.RoleActivityTitle, kitui.RoleTopTitle
	homeReadableMeta                   = kitui.RoleReadableMeta
)

type (
	homeTextRole     = kitui.TextRole
	poseEnterTracker = kitui.PoseTracker
)

var (
	homeTheme            = buildHomeTheme(false)
	sidebarTheme         = kitui.SidebarTheme(&tok.Tokens)
	sidebarSelectedTheme = kitui.SidebarSelectedTheme(&tok.Tokens)
	listTheme            = kitui.ListTheme(&tok.Tokens)
	homeType             = kitui.BuildTypography(&tok.Tokens)
)

func applyAppearance(dark bool) {
	if appliedDark != nil && *appliedDark == dark {
		return
	}
	appliedDark = &dark
	tok = &lightPalette
	if dark {
		tok = &darkPalette
	}
	ink, muted, border, blue = tok.Text1, tok.Text3, tok.Border, tok.Fill1
	homeTheme = buildHomeTheme(dark)
	sidebarTheme = kitui.SidebarTheme(&tok.Tokens)
	sidebarSelectedTheme = kitui.SidebarSelectedTheme(&tok.Tokens)
	listTheme = kitui.ListTheme(&tok.Tokens)
	homeType = kitui.BuildTypography(&tok.Tokens)
}

func buildHomeTheme(dark bool) *ui.Theme {
	tokens := tok.Tokens
	tokens.Dark = dark
	return kitui.HomeTheme(&tokens)
}

func (a *App) v4MarkdownOptions(size float32) *markdown.Options {
	if size <= 0 {
		size = fsReading
	}
	key := v4MDKey{dark: tok.Dark, size: size}
	if a.v4MD == nil {
		a.v4MD = map[v4MDKey]*markdown.Options{}
	}
	if opts, ok := a.v4MD[key]; ok {
		return opts
	}
	opts := kitui.MarkdownOptions(&tok.Tokens, size, a.md.CodeBlock)
	// Wide tables wrap earlier (14em columns) so common 2–3 column tables fit the
	// 680px reader instead of being cut at the right edge; wider ones still scroll.
	opts.Theme.TableMaxColumn = 14
	a.v4MD[key] = opts
	return opts
}

func v4NeutralChip(c *ui.Context, label, tooltip string) ui.Element {
	return kitui.CategoryChip(c, &tok.Tokens, label, orDefault(tooltip, label))
}

func isKnowledgeCategoryLabel(label string) bool {
	for _, cat := range v4KnowledgeCategories {
		if label == cat {
			return true
		}
	}
	return label == "未记录" || label == "直接保存" || strings.HasPrefix(label, "未识别分类")
}

func v4CategoryChip(c *ui.Context, label string) ui.Element {
	tip := label
	if isKnowledgeCategoryLabel(label) {
		tip = "记忆点分类：" + label
	}
	return kitui.CategoryChip(c, &tok.Tokens, label, tip)
}
func hoverCopyAction(c *ui.Context, row ui.Element, label string, fn func()) ui.Element {
	return kitui.HoverCopyAction(c, &tok.Tokens, row, readingCopy, label, fn)
}
func homeText(c *ui.Context, text string, role homeTextRole) ui.Element {
	return homeType[role].Render(c, text, role)
}
func sidebarSelection(item ui.Element, selected, indicatorActive bool) ui.Element {
	return kitui.SidebarSelection(item, &tok.Tokens, selected, indicatorActive)
}

func v4RecallChip(c *ui.Context, i Item) ui.Element {
	label, tip := knowledgeCardRecall(i)
	count := 0
	if i.RecallStats != nil {
		count = int(i.RecallStats.Count)
	}
	return kitui.RecallChip(c, &tok.Tokens, label, tip, count)
}

func v4ListRecallChip(c *ui.Context, i Item) {
	if i.RecallStats == nil || i.RecallStats.Count <= 0 {
		return
	}
	v4RecallChip(c, i)
}
