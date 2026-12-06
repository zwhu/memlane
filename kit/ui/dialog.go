package ui

import mygoui "github.com/egoist/mygo/ui"

const (
	DialogSmall float32 = 480
	DialogLarge float32 = 640
)

// DialogOptions configures a V4 modal dialog built on top of mygoui.Modal.
type DialogOptions struct {
	Key, Title, Label, Hint                     string
	Width                                       float32
	Leading, Body, ExtraFooter                  func()
	ScrollBody, HideCancel, HideConfirm, Danger bool
	CancelText, ConfirmText, ConfirmLabel       string
	CloseLabel                                  string
	CancelDisabled, ConfirmDisabled             bool
	Closable                                    *bool
	OnCancel, OnConfirm                         func()
}

func strOr(v, fallback string) string {
	if v != "" {
		return v
	}
	return fallback
}

// Dialog renders a unified V4 modal dialog backed by mygoui.Modal.
func Dialog(c *mygoui.Context, tok *Tokens, open *bool, opts DialogOptions) mygoui.Element {
	if open == nil || !*open {
		return mygoui.Element{}
	}
	key, label := strOr(opts.Key, "v4-dialog-"+opts.Title), strOr(opts.Label, opts.Title)
	cancelText, confirmText := strOr(opts.CancelText, "取消"), strOr(opts.ConfirmText, "确定")
	width := opts.Width
	if width <= 0 {
		width = DialogSmall
	}
	closable := opts.Closable == nil || *opts.Closable
	handleCancel := func() {
		if !closable || opts.CancelDisabled {
			return
		}
		*open = false
		if opts.OnCancel != nil {
			opts.OnCancel()
		}
	}
	handleConfirm := func() {
		if !opts.ConfirmDisabled && opts.OnConfirm != nil {
			opts.OnConfirm()
		}
	}
	_, winH := c.Size()
	maxBodyH := max(float32(180), winH-220)

	modal := mygoui.Modal(c.Key(key), open, func() {
		if opts.Title != "" || opts.Leading != nil || closable {
			mygoui.Row(c).FillWidth().Padding(Sp4, Sp5, Sp3, Sp5).Gap(Sp2).AlignItems(mygoui.Center).
				BorderWidth(0, 0, 1, 0).BorderColor(tok.Border).Children(func() {
				if opts.Leading != nil {
					mygoui.Row(c).Shrink(0).AlignItems(mygoui.Center).Justify(mygoui.Center).Children(opts.Leading)
				}
				if opts.Title != "" {
					mygoui.Text(c, opts.Title).Font(FontUI).FontSize(FSHeading).FontWeight(600).TextColor(tok.Text1).Grow(1).MinWidth(0)
				} else {
					mygoui.Spacer(c)
				}
				if closable {
					closeBtn := mygoui.ButtonBase(c.Key(key+"-close")).Role(mygoui.RoleButton).Label(strOr(opts.CloseLabel, "关闭"+opts.Title)).
						Cursor(mygoui.CursorPointer).Size(28, 28).Radius(Radius).BorderWidth(0).
						AlignItems(mygoui.Center).Justify(mygoui.Center).Shrink(0).Disabled(opts.CancelDisabled)
					closeBtn.Background(HoverColor(closeBtn, "dlg-close-bg", mygoui.Transparent, tok.Hover))
					ButtonPress(closeBtn, 0.92)
					icoCol := tok.Text3
					if closeBtn.Hovered() {
						icoCol = tok.Text1
					}
					closeBtn.Children(func() { mygoui.Icon(c, IconClose).FontSize(14).TextColor(icoCol) }).OnClick(handleCancel)
				}
			})
		}
		if opts.Body != nil {
			body := func() { mygoui.Column(c).FillWidth().Padding(Sp4, Sp5).Gap(Sp3).Children(opts.Body) }
			if opts.ScrollBody {
				mygoui.Scroll(c.Key(key + "-scroll")).FillWidth().MaxHeight(maxBodyH).Children(body)
			} else {
				body()
			}
		}
		if !opts.HideCancel || !opts.HideConfirm || opts.Hint != "" || opts.ExtraFooter != nil {
			mygoui.Row(c).FillWidth().Padding(Sp3, Sp5).Gap(Sp2).AlignItems(mygoui.Center).
				BorderWidth(1, 0, 0, 0).BorderColor(tok.Border).Children(func() {
				if opts.Hint != "" {
					mygoui.Text(c, opts.Hint).Font(FontUI).FontSize(FSCaption).FontWeight(400).TextColor(tok.Text3).Grow(1).MinWidth(0)
				} else {
					mygoui.Spacer(c)
				}
				if !opts.HideCancel {
					OutlineButton(c, tok, cancelText, nil, handleCancel).Disabled(opts.CancelDisabled)
				}
				if opts.ExtraFooter != nil {
					opts.ExtraFooter()
				}
				if !opts.HideConfirm {
					var btn mygoui.Element
					if opts.Danger {
						btn = DangerButton(c, tok, confirmText, handleConfirm)
					} else {
						btn = PrimaryButton(c, tok, confirmText, handleConfirm)
					}
					if opts.ConfirmLabel != "" {
						btn.Label(opts.ConfirmLabel)
					}
					btn.Disabled(opts.ConfirmDisabled)
				}
			})
		}
	}).Width(width).Padding(0).Gap(0).Radius(RadiusDialog).Background(tok.BgElevated).
		Border(1, tok.Border).Shadow(0, 12, 32, 0, tok.ShadowLift).Transition(DialogTransition())
	if label != "" {
		modal.Label(label)
	}
	if modal.Dismissed() {
		if !closable || opts.CancelDisabled {
			*open = true
		} else if opts.OnCancel != nil {
			opts.OnCancel()
		}
	} else if opts.Danger {
		_ = modal.Shortcut(0, mygoui.KeyEnter)
	} else if !opts.HideConfirm && !opts.ConfirmDisabled && opts.OnConfirm != nil && modal.Shortcut(0, mygoui.KeyEnter) {
		handleConfirm()
	}
	return modal
}
