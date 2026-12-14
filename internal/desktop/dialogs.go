package desktop

import (
	"slices"
	"strings"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"

	"teamspeak-client/internal/storage"
	"teamspeak-client/locales"
)

func (w *Window) renderConnectModal() {
	ui.Dialog(w.connectForm.open, func(panel ui.Element) {
		panel.Label(locales.ConnectServer()).MaterialFunc(w.panelGlass)
		canSubmit := func() bool {
			return strings.TrimSpace(w.connectForm.address.Get()) != ""
		}
		submitIfReady := func() {
			if strings.TrimSpace(w.connectForm.address.Peek()) != "" {
				w.submitConnectForm()
			}
		}

		ui.Column().Style(dialogSlide, s.Width(420), s.Padding(22), s.Gap(16)).Children(func() {
			ui.Text(func() string {
				if w.connectForm.editingID.Get() != "" {
					return locales.EditBookmark()
				}
				return locales.ConnectServer()
			}).Style(s.FontSize(17), s.FontWeight(s.Bold))

			ui.Form(func() {
				ui.Field(locales.ServerAddress(), func() {
					ui.TextInput(w.connectForm.address).
						Placeholder("ts.example.com:9987").
						OnSubmit(submitIfReady).
						AutoFocus().
						Style(s.Width(s.Fill))
				})

				ui.Field(locales.Identity(), func() {
					ui.Row().Style(s.Width(s.Fill)).Children(func() { w.identitySelect(w.connectForm.identityID, true) })
				})
				ui.Field(locales.Nickname(), func() {
					ui.TextInput(w.connectForm.nickname).
						Placeholder(locales.UseNickname()).
						OnSubmit(submitIfReady).
						Style(s.Width(s.Fill))
				})

				ui.Field(locales.BookmarkName(), func() {
					ui.TextInput(w.connectForm.name).
						Placeholder(locales.UseAddress()).
						OnSubmit(submitIfReady).
						Style(s.Width(s.Fill))
				})

				ui.Field(locales.ServerPassword(), func() {
					ui.TextInput(w.connectForm.serverPassword).
						Password(true).
						Placeholder(locales.Optional()).
						OnSubmit(submitIfReady).
						Style(s.Width(s.Fill))
				})

				ui.Field(locales.DefaultChannel(), func() {
					ui.TextInput(w.connectForm.defaultChannel).
						Placeholder(locales.Optional()).
						OnSubmit(submitIfReady).
						Style(s.Width(s.Fill))
				})

				ui.Show(func() bool { return w.account.user.Get() != nil }, func() {
					ui.Field("", func() {
						ui.Checkbox(w.connectForm.shareAccount, locales.UseAccount())
					})
				})
				ui.Show(func() bool { return w.connectForm.editingID.Get() == "" }, func() {
					ui.Field("", func() {
						ui.Checkbox(w.connectForm.saveBookmark, locales.SaveBookmark())
					})
				})
			})

			ui.Show(func() bool {
				return w.snapshot.Get().LastError != "" && w.connectForm.editingID.Get() == ""
			}, func() {
				ui.Text(func() string { return locales.LastError(w.snapshot.Get().LastError) }).
					Style(s.FontSize(12), s.TextColor(s.Palette.Danger))
			})

			ui.Row().Style(s.Width(s.Fill), s.Gap(8)).Children(func() {
				ui.Spacer()
				ui.Button(locales.Cancel()).OnClick(func() {
					w.connectForm.open.Set(false)
				})
				ui.PrimaryButton(func() string {
					if w.connectForm.editingID.Get() != "" {
						return locales.Save()
					}
					return locales.Connect()
				}).Disabled(func() bool { return !canSubmit() }).OnClick(submitIfReady)
			})
		})
	})
}

func (w *Window) submitConnectForm() {
	address := strings.TrimSpace(w.connectForm.address.Peek())
	nickname := strings.TrimSpace(w.connectForm.nickname.Peek())
	if address == "" {
		return
	}

	name := strings.TrimSpace(w.connectForm.name.Peek())
	if name == "" {
		name = address
	}

	bm := storage.Bookmark{
		ID:                 w.connectForm.editingID.Peek(),
		IdentityID:         w.connectForm.identityID.Peek(),
		Name:               name,
		Address:            address,
		Nickname:           nickname,
		ServerPassword:     w.connectForm.serverPassword.Peek(),
		DefaultChannel:     strings.TrimSpace(w.connectForm.defaultChannel.Peek()),
		DisableMyTeamSpeak: !w.connectForm.shareAccount.Peek(),
	}
	if w.connectForm.saveBookmark.Peek() || bm.ID != "" {
		next := slices.Clone(w.profile.Peek().Bookmarks)
		if bm.ID == "" {
			bm.ID = storage.NewID()
			next = append(next, bm)
		} else if saved := w.findBookmark(next, bm.ID); saved != nil {
			bm.Folder = saved.Folder
			if saved.Address == bm.Address && saved.DefaultChannel == bm.DefaultChannel {
				bm.ChannelPassword = saved.ChannelPassword
			}
			*saved = bm
		}
		if !w.saveBookmarks(next) {
			return
		}
	}
	shouldConnect := w.connectForm.connectNow
	w.connectForm.open.Set(false)
	if shouldConnect {
		w.connectBookmark(bm)
	}
}

func (w *Window) renderChannelPasswordModal() {
	ui.Dialog(w.passwordPrompt.open, func(panel ui.Element) {
		panel.Label(locales.JoinProtected()).MaterialFunc(w.panelGlass)
		ui.Column().Style(dialogSlide, s.Width(360), s.Padding(22), s.Gap(14)).Children(func() {
			ui.Text(func() string {
				return locales.JoinNamed(w.passwordPrompt.channelName.Get())
			}).Style(s.FontSize(17), s.FontWeight(s.Bold))

			ui.TextInput(w.passwordPrompt.password).
				Password(true).
				Placeholder(locales.ChannelPassword()).
				OnSubmit(w.confirmChannelPassword).
				AutoFocus().
				Style(s.Width(s.Fill))

			ui.Row().Style(s.Width(s.Fill), s.Gap(8)).Children(func() {
				ui.Spacer()
				ui.Button(locales.Cancel()).OnClick(func() {
					w.passwordPrompt.open.Set(false)
				})
				ui.PrimaryButton(locales.Join()).OnClick(w.confirmChannelPassword)
			})
		})
	})
}

func (w *Window) confirmChannelPassword() {
	gen := w.passwordPrompt.sessionGen
	cid := w.passwordPrompt.channelID
	pwd := w.passwordPrompt.password.Peek()
	w.passwordPrompt.open.Set(false)
	w.passwordPrompt.password.Set("")
	w.joinChannel(gen, cid, pwd)
}

func (w *Window) renderDeleteBookmarkAlert() {
	ui.AlertDialog(
		w.deleteConfirm.open,
		func() string { return locales.DeleteNamed(w.deleteConfirm.bookmarkName.Get()) },
		locales.DeleteWarning(),
		ui.AlertButton{Label: locales.Cancel()},
		ui.AlertButton{
			Label:       locales.Delete(),
			Destructive: true,
			OnClick: func() {
				w.deleteBookmark(w.deleteConfirm.bookmarkID)
				w.deleteConfirm.bookmarkID = ""
				w.deleteConfirm.bookmarkName.Set("")
			},
		},
	)
}
