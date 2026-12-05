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
	fontUI        = kitui.FontUI
	fontMono      = kitui.FontMono
	fsCaption     = kitui.FSCaption
	fsFootnote    = kitui.FSFootnote
	fsBody        = kitui.FSBody
	fsReading     = kitui.FSReading
	fsHeading     = kitui.FSHeading
	fsTitle       = kitui.FSTitle
	sp1           = kitui.Sp1
	sp2           = kitui.Sp2
	sp3           = kitui.Sp3
	sp4           = kitui.Sp4
	sp5           = kitui.Sp5
	sp6           = kitui.Sp6
	sp8           = kitui.Sp8
	sp10          = kitui.Sp10
	radius        = kitui.Radius
	radiusSmall   = kitui.RadiusSmall
	radiusMenu    = kitui.RadiusMenu
	radiusPopover = kitui.RadiusPopover
	rowHeight1    = kitui.RowHeight1
	rowHeight2    = kitui.RowHeight2
	titlebarH     = kitui.TitlebarH
	sidebarW      = kitui.SidebarW
	listPaneW     = kitui.ListPaneW
	listHeaderH   = kitui.ListHeaderH
	readerMaxW    = kitui.ReaderMaxW
	pageInset     = kitui.PageInset
	pageTopInset  = kitui.PageTopInset
	paneInset     = kitui.PaneInset
	moduleInset   = kitui.ModuleInset
	sectionGap    = kitui.SectionGap
	controlGap    = kitui.ControlGap
	listItemInset = kitui.ListItemInset
	v4DialogSmall = kitui.DialogSmall
	v4DialogLarge = kitui.DialogLarge
)

type (
	homeTextRole     = kitui.TextRole
	v4DialogOptions  = kitui.DialogOptions
	v4RowOptions     = kitui.RowOptions
	v4MenuItem       = kitui.MenuItem
	v4SelectOption   = kitui.SelectOption
	poseEnterTracker struct{ kitui.PoseTracker }
)

const (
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

var (
	homeTheme            = buildHomeTheme(false)
	sidebarTheme         = kitui.SidebarTheme(&tok.Tokens)
	sidebarSelectedTheme = kitui.SidebarSelectedTheme(&tok.Tokens)
	listTheme            = kitui.ListTheme(&tok.Tokens)
	homeType             = kitui.BuildTypography(&tok.Tokens)

	v4Smooth = kitui.Smooth
	v4Snappy = kitui.Snappy

	v4IconOverview = kitui.IconOverview
	v4IconCommon   = kitui.IconCommon
	v4IconProfile  = kitui.IconProfile
	v4IconFolder   = kitui.IconFolder
	v4IconSettings = kitui.IconSettings
	v4IconSearch   = kitui.IconSearch
	v4IconChev     = kitui.IconChev
	v4IconDown     = kitui.IconDown
	v4IconDoc      = kitui.IconDoc
	v4IconCopy     = kitui.IconCopy
	v4IconClose    = kitui.IconClose
	v4IconRecall   = kitui.IconRecall
	v4IconInfo     = kitui.IconInfo
	v4IconCheck    = kitui.IconCheck
	v4IconRefresh  = kitui.IconRefresh
	v4IconPlus     = kitui.IconPlus
	homeDocument   = kitui.IconDoc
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

func (a *App) v4PageEnter(c *ui.Context, el ui.Element, key string, run uint64) ui.Element {
	return a.poseEnter.PageEnter(c, el, key, run)
}
func (a *App) v4ColdStartPageEnter(c *ui.Context, el ui.Element, key string, run uint64) ui.Element {
	return a.poseEnter.ColdStartPageEnter(c, el, key, run)
}
func (a *App) v4StaggerEnter(c *ui.Context, el ui.Element, key string, index int, run uint64, interactive bool) ui.Element {
	return a.poseEnter.StaggerEnter(c, el, key, index, run, interactive)
}
func (a *App) v4ColdStartStaggerEnter(c *ui.Context, el ui.Element, key string, index int, run uint64, interactive bool) ui.Element {
	return a.poseEnter.ColdStartStaggerEnter(c, el, key, index, run, interactive)
}
func (a *App) v4ContentFade(c *ui.Context, el ui.Element, key string, run uint64) ui.Element {
	return a.poseEnter.ContentFade(c, el, key, run)
}

func v4ModalTransition() ui.ElementTransition  { return kitui.ModalTransition() }
func v4DialogTransition() ui.ElementTransition { return kitui.DialogTransition() }
func v4Spinner(c *ui.Context) ui.Element       { return kitui.Spinner(c, &tok.Tokens) }
func v4StageBlocks(c *ui.Context) ui.Element   { return kitui.StageBlocks(c, &tok.Tokens) }
func v4ButtonPress(el ui.Element, s float32) ui.Element {
	return kitui.ButtonPress(el, s)
}
func v4EmptyState(c *ui.Context, key, message, hint string) {
	kitui.EmptyState(c, &tok.Tokens, key, message, hint)
}
func v4IconSVG(paths string) *ui.SVG       { return kitui.IconSVG(paths) }
func monoIcon(paths string) *ui.SVG        { return kitui.MonoIcon(paths) }
func homeSVG(paths string) *ui.SVG         { return kitui.HomeSVG(paths) }
func stripInlineBackticks(s string) string { return kitui.StripInlineBackticks(s) }
func v4BuildMenu(m *ui.Menu, items []v4MenuItem) {
	kitui.BuildMenu(m, items)
}
func v4CategoryChip(c *ui.Context, label string) ui.Element {
	return kitui.CategoryChip(c, &tok.Tokens, label, "记忆点分类："+label)
}
func v4SubagentChip(c *ui.Context, label, tip string) ui.Element {
	return kitui.AccentChip(c, &tok.Tokens, label, tip)
}
func v4Switch(c *ui.Context, key string, on *bool, label string, onChange func()) ui.Element {
	return kitui.Switch(c, &tok.Tokens, key, on, label, onChange)
}
func v4DropdownButton(c *ui.Context, key, label, prefix, value string, active bool) ui.Element {
	return kitui.DropdownButton(c, &tok.Tokens, key, label, prefix, value, active)
}
func v4OutlineButton(c *ui.Context, label string, icon *ui.SVG, fn func()) ui.Element {
	return kitui.OutlineButton(c, &tok.Tokens, label, icon, fn)
}
func v4PrimaryButton(c *ui.Context, label string, fn func()) ui.Element {
	return kitui.PrimaryButton(c, &tok.Tokens, label, fn)
}
func v4UnderlineTabs(c *ui.Context, key, label string, selected *int, labels []string, onChange func()) ui.Element {
	return kitui.UnderlineTabs(c, &tok.Tokens, key, label, selected, labels, onChange)
}
func v4Segmented(c *ui.Context, key, label string, selected *int, labels []string, onChange func()) ui.Element {
	return kitui.Segmented(c, &tok.Tokens, key, label, selected, labels, onChange)
}
func v4SmallButton(c *ui.Context, label string, icon *ui.SVG, fn func()) ui.Element {
	return kitui.SmallButton(c, &tok.Tokens, label, icon, fn)
}
func v4SmallPrimaryButton(c *ui.Context, label string, fn func()) ui.Element {
	return kitui.SmallPrimaryButton(c, &tok.Tokens, label, fn)
}
func v4DangerOutlineButton(c *ui.Context, label string, small bool, fn func()) ui.Element {
	return kitui.DangerOutlineButton(c, &tok.Tokens, label, small, fn)
}
func v4GhostButton(c *ui.Context, label string, icon *ui.SVG, fn func()) ui.Element {
	return kitui.GhostButton(c, &tok.Tokens, label, icon, fn)
}
func v4StatusDot(c *ui.Context, state string) ui.Element {
	return kitui.StatusDot(c, &tok.Tokens, state)
}
func v4Badge(c *ui.Context, label, tone string) ui.Element {
	return kitui.Badge(c, &tok.Tokens, label, tone)
}
func v4Select(c *ui.Context, key, label, value string, options []v4SelectOption, disabled, errState bool, onSelect func(value string)) ui.Element {
	return kitui.Select(c, &tok.Tokens, key, label, value, options, disabled, errState, onSelect)
}
func v4SkeletonGroup(c *ui.Context, count, lines int, avatar, rightPill bool) ui.Element {
	return kitui.SkeletonGroup(c, &tok.Tokens, count, lines, avatar, rightPill)
}
func v4Dialog(c *ui.Context, open *bool, opts v4DialogOptions) ui.Element {
	return kitui.Dialog(c, &tok.Tokens, open, opts)
}
func v4Group(c *ui.Context, title, desc string, actions func(), rows func()) ui.Element {
	return kitui.Group(c, &tok.Tokens, title, desc, actions, rows)
}
func v4Row(c *ui.Context, opts v4RowOptions) ui.Element {
	return kitui.Row(c, &tok.Tokens, opts)
}
func v4InlineMarkdown(c *ui.Context, raw string, size float32, weight int, lineHeight float32, color ui.Color) ui.Element {
	return kitui.InlineMarkdown(c, &tok.Tokens, raw, size, weight, lineHeight, color)
}
func textButton(c *ui.Context, label string, fn func()) ui.Element {
	return kitui.TextButton(c, &tok.Tokens, label, fn)
}
func homeLink(c *ui.Context, title string, fn func()) ui.Element {
	return kitui.TextButton(c, &tok.Tokens, title, fn)
}
func hoverCopyAction(c *ui.Context, row ui.Element, label string, fn func()) ui.Element {
	return kitui.HoverCopyAction(c, &tok.Tokens, row, readingCopy, label, fn)
}
func refreshAction(c *ui.Context, label string, fn func()) ui.Element {
	return kitui.RefreshAction(c, &tok.Tokens, label, fn)
}
func homeText(c *ui.Context, text string, role homeTextRole) ui.Element {
	return homeType[role].Render(c, text, role)
}
func sidebarSelection(item ui.Element, selected bool, indicatorActive bool) ui.Element {
	return kitui.SidebarSelection(item, &tok.Tokens, selected, indicatorActive)
}
func homeHoverColor(b ui.Element, key string, normal, hover ui.Color) ui.Color {
	return kitui.HoverColor(b, key, normal, hover)
}
func v4RecallChip(c *ui.Context, i Item) ui.Element {
	label, tip := knowledgeCardRecall(i)
	count := 0
	if i.RecallStats != nil {
		count = int(i.RecallStats.Count)
	}
	return kitui.RecallChip(c, &tok.Tokens, label, tip, count)
}
