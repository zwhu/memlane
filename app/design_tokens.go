package app

import (
	_ "embed"
	"fmt"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"
	kitui "github.com/zwhu/memlane/kit/ui"
)

type palette struct {
	kitui.Tokens
	SolidOverview, SolidCommon, SolidProfile, SolidFolder *ui.SVG
	BrandMark                                             ui.ImageSource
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
	p.SolidOverview = kitui.SolidSVG(p.AccentHex, kitui.PathOverview)
	p.SolidCommon = kitui.SolidSVG(p.AccentHex, kitui.PathCommon)
	p.SolidProfile = kitui.SolidSVG(p.AccentHex, kitui.PathProfile)
	p.SolidFolder = kitui.SolidSVG(p.AccentHex, kitui.PathFolder)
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
	fontUI, fontMono = kitui.FontUI, kitui.FontMono
	fsCaption        = kitui.FSCaption
	fsFootnote       = kitui.FSFootnote
	fsBody           = kitui.FSBody
	fsReading        = kitui.FSReading
	fsHeading        = kitui.FSHeading
	fsTitle          = kitui.FSTitle
	sp1, sp2, sp3    = kitui.Sp1, kitui.Sp2, kitui.Sp3
	sp4, sp5, sp6    = kitui.Sp4, kitui.Sp5, kitui.Sp6
	sp8, sp10        = kitui.Sp8, kitui.Sp10
	radius           = kitui.Radius
	radiusSmall      = kitui.RadiusSmall
	radiusMenu       = kitui.RadiusMenu
	radiusPopover    = kitui.RadiusPopover
	rowHeight1       = kitui.RowHeight1
	rowHeight2       = kitui.RowHeight2
	titlebarH        = kitui.TitlebarH
	sidebarW         = kitui.SidebarW
	listPaneW        = kitui.ListPaneW
	listHeaderH      = kitui.ListHeaderH
	readerMaxW       = kitui.ReaderMaxW
	pageInset        = kitui.PageInset
	pageTopInset     = kitui.PageTopInset
	paneInset        = kitui.PaneInset
	moduleInset      = kitui.ModuleInset
	sectionGap       = kitui.SectionGap
	controlGap       = kitui.ControlGap
	listItemInset    = kitui.ListItemInset

	homeBody          = kitui.RoleBody
	homeBrand         = kitui.RoleBrand
	homeStatValue     = kitui.RoleStatValue
	homeStatUnit      = kitui.RoleStatUnit
	homeStatLabel     = kitui.RoleStatLabel
	homeHeading       = kitui.RoleHeading
	homeMeta          = kitui.RoleMeta
	homeAction        = kitui.RoleAction
	homeActivityTitle = kitui.RoleActivityTitle
	homeTopTitle      = kitui.RoleTopTitle
	homeReadableMeta  = kitui.RoleReadableMeta
)

type (
	homeTextRole     = kitui.TextRole
	poseEnterTracker struct{ kitui.PoseTracker }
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
	a.v4MD[key] = opts
	return opts
}

func (t *poseEnterTracker) apply(c *ui.Context, el ui.Element, key string, run uint64, start, rest ui.Pose, delay time.Duration, restAnim ui.Animation) ui.Element {
	return t.Apply(c, el, key, run, start, rest, delay, restAnim)
}

func v4CategoryChip(c *ui.Context, label string) ui.Element {
	return kitui.CategoryChip(c, &tok.Tokens, label, "记忆点分类："+label)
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
