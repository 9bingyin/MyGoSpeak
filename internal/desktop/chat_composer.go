package desktop

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/transfer"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/richtext"
	ts "github.com/honeybbq/teamspeak-go"
	_ "golang.org/x/image/webp"

	"mygospeak/internal/myteamspeak"
	"mygospeak/internal/teamspeak"
	"mygospeak/locales"
)

type draftImage struct {
	upload  teamspeak.ImageUpload
	preview *ui.Bitmap
}

func (w *Window) chooseImage() {
	files, err := mygo.Dialog.Open(mygo.OpenDialogOptions{Title: locales.ChooseImage(), Filters: []mygo.FileFilter{{Name: locales.Image(), Extensions: []string{"png", "jpg", "jpeg", "gif", "webp"}}}})
	if err != nil {
		w.notifyError(locales.ChooseImageFailed(), err)
		return
	}
	if len(files) > 0 {
		w.prepareImage(files[0], nil)
	}
}

func (w *Window) pasteImage(text string) bool {
	if text != "" {
		return false
	}
	clip := ui.Current().Clipboard().Data(transfer.PNG)
	data, err := clip.Read(transfer.PNG)
	if err != nil || len(data) == 0 {
		return false
	}
	w.prepareImage("", data)
	return true
}

func (w *Window) prepareImage(path string, data []byte) {
	if w.imageBusy.Peek() {
		return
	}
	w.imageBusy.Set(true)
	ctx, cancel := context.WithCancel(w.mediaCtx)
	w.cancelImage = cancel
	go func() {
		var err error
		if path != "" {
			var file *os.File
			file, err = os.Open(path)
			if err == nil {
				defer func() { _ = file.Close() }()
				data, err = io.ReadAll(io.LimitReader(file, myteamspeak.MaxImageBytes+1))
			}
		}
		var draft draftImage
		if err == nil && ctx.Err() == nil {
			var format string
			draft.preview, format, _, err = decodeThumbnail(data, 280)
			draft.upload.Data = data
			draft.upload.Name = fmt.Sprintf("image_%d.%s", time.Now().UnixMilli(), format)
		}
		w.dispatch(func() {
			if ctx.Err() != nil {
				return
			}
			cancel()
			w.cancelImage = nil
			w.imageBusy.Set(false)
			if err != nil {
				w.notifyError(locales.ReadImageFailed(), err)
				return
			}
			w.draftImage.Set(&draft)
		})
	}()
}

func (w *Window) clearImage() {
	if w.cancelImage != nil {
		w.cancelImage()
		w.cancelImage = nil
	}
	w.imageBusy.Set(false)
	w.draftImage.Set(nil)
}

func (w *Window) sendImage(snap teamspeak.ServerSnapshot, draft *draftImage) {
	draftVersion := w.composer.Version()
	image := draft.upload
	if user := w.account.user.Peek(); user != nil {
		image.Account = user
	}
	image.Caption = chatMarkdown(w.composer.Text())
	if base := w.account.base.Peek(); base != nil {
		image.ChatUserID = base.ChatUserID
	}
	w.imageBusy.Set(true)
	ctx, cancel := context.WithTimeout(w.mediaCtx, 90*time.Second)
	w.cancelImage = cancel
	go func() {
		err := w.service.SendImage(ctx, snap.SessionGen, snap.SelfChannelID, &image)
		w.dispatch(func() {
			if w.draftImage.Peek() != draft {
				return
			}
			cancel()
			w.cancelImage = nil
			w.imageBusy.Set(false)
			if err != nil {
				image.Account = nil
				draft.upload = image
				w.notifyError(locales.SendImageFailed(), err)
				return
			}
			w.draftImage.Set(nil)
			if w.composer.Version() == draftVersion {
				w.composer.SetText(richtext.Text{})
			}
		})
	}()
}

func (w *Window) renderComposer() {
	canSend := func() bool { return w.snapshot.Get().Status == ts.StatusConnected && !w.imageBusy.Get() }
	hasContent := func() bool { return w.draftImage.Get() != nil || strings.TrimSpace(w.composer.Text().String()) != "" }
	box := ui.Box().Style(s.Width(s.Fill), s.NoShrink(true), s.Padding(6, 12, 10, 12))
	ui.AfterFrame(func() { w.composerHeight.Set(box.Bounds().H) })
	box.Children(func() {
		ui.Column().MaterialFunc(w.barGlass).Style(
			s.Width(s.Fill), s.Radius(10), s.Background(colorComposerBg),
			s.BorderWidth(1), s.BorderColor(colorUserDockBorder),
			s.Shadow(s.BoxShadow{Y: 2, Blur: 10, Color: s.RGBA(0, 0, 0, 0.16)}),
			s.When(w.glassEnabled, s.Radius(20), s.BorderColor(s.Transparent)),
			s.FocusWithin(s.BorderColor(s.Palette.Accent.Alpha(0.7))),
		).Children(func() {
			ui.DynamicOn(w.draftImage.Get, func(draft *draftImage) {
				if draft == nil {
					return
				}
				ui.Box().Style(s.Width(132), s.Height(120), s.Margin(10, 0, 0, 12), s.Radius(8), s.Overflow(s.Clip), s.Background(colorRowSelectFill)).Children(func() {
					ui.Image(draft.preview).Fit(ui.Contain).Style(s.Width(s.Fill), s.Height(s.Fill))
					ui.ButtonBase().Label(locales.RemoveImage()).OnClick(w.clearImage).Style(
						s.Position(s.Absolute), s.Top(4), s.Right(4),
						s.Width(24), s.Height(24), s.Radius(12),
						s.Align(s.Center), s.Justify(s.Center), s.Background(s.RGBA(0, 0, 0, 0.65)),
					).Children(func() { ui.Icon(iconClose).Style(s.FontSize(15), s.TextColor(s.Hex("#ffffff"))) })
				})
			})
			var editor ui.Element
			openLink := w.renderFormatToolbar(func() { editor.Focus() })
			ui.Row().Style(s.Width(s.Fill), s.MinHeight(44), s.Padding(6, 10, 7, 16), s.Align(s.Center), s.Gap(4)).Children(func() {
				editor = w.renderChatEditor(openLink)
				ui.Show(w.imageBusy.Get, func() {
					ui.Box().Style(s.Width(32), s.Height(32), s.Align(s.Center), s.Justify(s.Center), s.NoShrink(true)).Children(func() {
						ui.Spinner().Style(s.Width(16), s.Height(16))
					})
				}, func() {
					ui.ButtonBase().Label(locales.ChooseImage()).Tooltip(locales.ChooseImage()).
						Disabled(func() bool { return !canSend() }).OnClick(w.chooseImage).
						Style(chatButtonStyle...).Children(func() {
						ui.Icon(iconImage).Style(s.FontSize(18), s.TextColor(s.Palette.TextMuted))
					})
				})
				ui.ButtonBase().Label(locales.Send()).Tooltip(locales.SendEnter()).
					Disabled(func() bool { return !canSend() || !hasContent() }).
					OnClick(w.sendCurrentMessage).Style(chatButtonStyle...).Children(func() {
					ui.Icon(iconSend).Style(s.FontSize(18), s.TextColor(func() s.Color {
						if canSend() && hasContent() {
							return s.Palette.Accent
						}
						return s.Palette.Accent.Alpha(0.45)
					}))
				})
			})
		})
	})
}

var chatButtonStyle = []s.Attr{s.Width(32), s.Height(32), s.Radius(7), s.Align(s.Center), s.Justify(s.Center), s.NoShrink(true), s.Hover(s.Background(colorRowSelectFill)), s.Pressed(s.Background(colorRowSelectFill))}
