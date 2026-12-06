package ui

import mygoui "github.com/egoist/mygo/ui"

func keyedCtx(c *mygoui.Context, key string) *mygoui.Context {
	if key != "" {
		return c.Key(key)
	}
	return c
}

// PaneHeader renders a V4 36px pane top bar with a 1px bottom hairline divider.
func PaneHeader(c *mygoui.Context, tok *Tokens, label, title string, actions func()) mygoui.Element {
	row := mygoui.Row(c).Height(ListHeaderH).Shrink(0).Padding(0, Sp3, 0, Sp4).
		BorderWidth(0, 0, 1, 0).BorderColor(tok.Border).AlignItems(mygoui.Center).Gap(Sp2)
	if label != "" {
		row.Label(label)
	}
	return row.Children(func() {
		if title != "" {
			mygoui.Text(c, title).Font(FontUI).FontSize(FSBody).FontWeight(550).TextColor(tok.Text1).SingleLine()
		}
		mygoui.Spacer(c)
		if actions != nil {
			actions()
		}
	})
}

// PaneFooter renders a V4 48px pane bottom bar with a 1px top hairline divider.
func PaneFooter(c *mygoui.Context, tok *Tokens, label string, content func()) mygoui.Element {
	row := mygoui.Row(c).Height(ListFooterH).Shrink(0).Padding(0, Sp4).Gap(Sp2).
		BorderWidth(1, 0, 0, 0).BorderColor(tok.Border).AlignItems(mygoui.Center)
	if label != "" {
		row.Label(label)
	}
	if content != nil {
		row.Children(content)
	}
	return row
}

// ReadingPaneOptions configures SplitReadingShell: V4 two-column list+detail shell
// (ListPaneW=360, 36px top bar, 1px hairline divider, 680px max reading width, 24px top inset).
type ReadingPaneOptions struct {
	Key       string
	ListWidth *float32 // defaults to ListPaneW (360) when nil or <= 0

	ListPaneKey, ListHeaderLabel, ListTitle, ListFooterLabel string
	ListHeader, ListActions, ListToolbar                     func()
	ListLoading, ListEmpty                                   bool
	ListLoadingView, ListErrorAction, ListBody, ListFooter   func()
	ListError, ListEmptyTitle, ListEmptyHint                 string

	DetailPaneKey, DetailHeaderKey, DetailScrollKey, DetailFooterLabel string
	DetailPane, DetailHeader, DetailBody, DetailFooter                 func()
	DetailHeaderBorder, DetailLoading, DetailEmpty                     bool
	DetailLoadingView, DetailErrorAction                               func()
	DetailError, DetailEmptyTitle, DetailEmptyHint                     string
	DetailScroll                                                       *mygoui.ScrollState
}

// SplitReadingShell renders the V4 two-column list+detail shell shared by reading pages.
func SplitReadingShell(c *mygoui.Context, tok *Tokens, opts ReadingPaneOptions) mygoui.Element {
	w := opts.ListWidth
	if w == nil {
		v := ListPaneW
		w = &v
	} else if *w <= 0 {
		*w = ListPaneW
	}
	return mygoui.Split(keyedCtx(c, opts.Key), w, func() {
		mygoui.Column(keyedCtx(c, opts.ListPaneKey)).Fill().Background(tok.Bg).Children(func() {
			if opts.ListHeader != nil {
				opts.ListHeader()
			} else if opts.ListTitle != "" || opts.ListActions != nil {
				PaneHeader(c, tok, opts.ListHeaderLabel, opts.ListTitle, opts.ListActions)
			}
			if opts.ListToolbar != nil {
				opts.ListToolbar()
			}
			mygoui.Column(c).Grow(1).MinHeight(0).FillWidth().Clip().Children(func() {
				switch {
				case opts.ListLoading:
					if opts.ListLoadingView != nil {
						opts.ListLoadingView()
					} else {
						mygoui.Column(c).Grow(1).MinHeight(0).Padding(Sp2).Children(func() { SkeletonGroup(c, tok, 4, 2, false, false) })
					}
				case opts.ListError != "" && opts.ListBody == nil:
					mygoui.Column(c).Grow(1).MinHeight(0).FillWidth().Padding(Sp4).Children(func() {
						AlertBanner(c, tok, opts.Key+"-list-err", "danger", opts.ListError, "", opts.ListErrorAction)
					})
				case opts.ListEmpty:
					EmptyState(c, tok, opts.Key+"-list-empty", opts.ListEmptyTitle, opts.ListEmptyHint)
				default:
					if opts.ListError != "" {
						mygoui.Column(c).FillWidth().Padding(Sp1, Sp4).Shrink(0).Children(func() {
							AlertBanner(c, tok, opts.Key+"-list-err", "danger", opts.ListError, "", opts.ListErrorAction)
						})
					}
					if opts.ListBody != nil {
						opts.ListBody()
					}
				}
			})
			if opts.ListFooter != nil {
				PaneFooter(c, tok, opts.ListFooterLabel, opts.ListFooter)
			}
		})
	}, func() {
		if opts.DetailPane != nil {
			opts.DetailPane()
			return
		}
		mygoui.Column(keyedCtx(c, opts.DetailPaneKey)).Grow(1).MinWidth(0).MinHeight(0).Background(tok.Bg).Children(func() {
			if opts.DetailHeader != nil {
				border := mygoui.Transparent
				if opts.DetailHeaderBorder {
					border = tok.Border
				}
				mygoui.Column(keyedCtx(c, opts.DetailHeaderKey)).FillWidth().Shrink(0).
					Padding(PageTopInset, Sp10, Sp2, Sp10).BorderWidth(0, 0, 1, 0).BorderColor(border).Children(func() {
					mygoui.Column(c).FillWidth().MaxWidth(ReaderMaxW).Gap(Sp3).Children(opts.DetailHeader)
				})
			}
			mygoui.Column(c).Grow(1).MinHeight(0).FillWidth().Children(func() {
				switch {
				case opts.DetailLoading:
					if opts.DetailLoadingView != nil {
						opts.DetailLoadingView()
					} else {
						mygoui.Column(c).Grow(1).FillWidth().Padding(Sp3, Sp10, Sp8, Sp10).Children(func() {
							mygoui.Column(c).FillWidth().MaxWidth(ReaderMaxW).Children(func() { SkeletonGroup(c, tok, 3, 2, false, false) })
						})
					}
				case opts.DetailError != "" && opts.DetailBody == nil:
					mygoui.Column(c).Grow(1).FillWidth().Padding(PageTopInset, Sp10, Sp8, Sp10).Children(func() {
						mygoui.Column(c).FillWidth().MaxWidth(ReaderMaxW).Children(func() {
							AlertBanner(c, tok, opts.Key+"-detail-err", "danger", opts.DetailError, "", opts.DetailErrorAction)
						})
					})
				case opts.DetailEmpty:
					EmptyState(c, tok, opts.Key+"-detail-empty", opts.DetailEmptyTitle, opts.DetailEmptyHint)
				case opts.DetailBody != nil:
					topPad := PageTopInset
					if opts.DetailHeader != nil {
						topPad = Sp3
					}
					wrap := func() { mygoui.Column(c).FillWidth().MaxWidth(ReaderMaxW).Gap(Sp4).Children(opts.DetailBody) }
					if opts.DetailScroll != nil {
						mygoui.Scroll(keyedCtx(c, opts.DetailScrollKey)).Grow(1).MinHeight(0).FillWidth().
							TrackScroll(opts.DetailScroll).Padding(topPad, Sp10, Sp8, Sp10).Children(wrap)
					} else {
						mygoui.Column(c).Grow(1).MinHeight(0).FillWidth().Padding(topPad, Sp10, Sp8, Sp10).Children(wrap)
					}
				}
			})
			if opts.DetailFooter != nil {
				PaneFooter(c, tok, opts.DetailFooterLabel, opts.DetailFooter).Padding(0, Sp6)
			}
		})
	}).Grow(1).MinHeight(0).FillWidth()
}
