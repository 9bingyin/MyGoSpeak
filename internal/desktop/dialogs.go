package desktop

import (
	"slices"
	"strings"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"

	"teamspeak-client/internal/storage"
	"teamspeak-client/internal/teamspeak"
)

func (w *Window) renderConnectModal() {
	ui.Dialog(w.connectForm.open, func(panel ui.Element) {
		panel.Label("连接服务器").Style(dialogMotion)
		canSubmit := func() bool {
			return strings.TrimSpace(w.connectForm.address.Get()) != ""
		}
		submitIfReady := func() {
			if strings.TrimSpace(w.connectForm.address.Peek()) != "" {
				w.submitConnectForm()
			}
		}

		ui.Column().Style(s.Width(420), s.Padding(22), s.Gap(16)).Children(func() {
			ui.Text(func() string {
				if w.connectForm.editingID.Get() != "" {
					return "编辑书签"
				}
				return "连接服务器"
			}).Style(s.FontSize(17), s.FontWeight(s.Bold))

			ui.Form(func() {
				ui.Field("服务器地址", func() {
					ui.TextInput(w.connectForm.address).
						Placeholder("例如 127.0.0.1 或 ts.example.com:9987").
						OnSubmit(submitIfReady).
						AutoFocus().
						Style(s.Width(s.Fill))
				})

				ui.Field("身份", func() {
					ui.Row().Style(s.Width(s.Fill)).Children(func() { w.identitySelect(w.connectForm.identityID, true) })
				})
				ui.Field("昵称", func() {
					ui.TextInput(w.connectForm.nickname).
						Placeholder("留空使用身份昵称").
						OnSubmit(submitIfReady).
						Style(s.Width(s.Fill))
				})

				ui.Field("书签名称", func() {
					ui.TextInput(w.connectForm.name).
						Placeholder("可选，留空则使用服务器地址").
						OnSubmit(submitIfReady).
						Style(s.Width(s.Fill))
				})

				ui.Field("服务器密码", func() {
					ui.TextInput(w.connectForm.serverPassword).
						Password(true).
						Placeholder("可选，无密码可留空").
						OnSubmit(submitIfReady).
						Style(s.Width(s.Fill))
				})

				ui.Field("默认频道", func() {
					ui.TextInput(w.connectForm.defaultChannel).
						Placeholder("可选，例如 Lobby").
						OnSubmit(submitIfReady).
						Style(s.Width(s.Fill))
				})

				ui.Show(func() bool { return w.connectForm.editingID.Get() == "" }, func() {
					ui.Field("", func() {
						ui.Checkbox(w.connectForm.saveBookmark, "保存为服务器书签")
					})
				})
			})

			ui.Show(func() bool {
				return w.snapshot.Get().LastError != "" && w.connectForm.editingID.Get() == ""
			}, func() {
				ui.Text(func() string { return "上次错误：" + w.snapshot.Get().LastError }).
					Style(s.FontSize(12), s.TextColor(s.Palette.Danger))
			})

			ui.Row().Style(s.Width(s.Fill), s.Gap(8)).Children(func() {
				ui.Spacer()
				ui.Button("取消").OnClick(func() {
					w.connectForm.open.Set(false)
				})
				ui.PrimaryButton(func() string {
					if w.connectForm.editingID.Get() != "" {
						return "保存"
					}
					return "连接"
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

	identityID := w.connectForm.identityID.Peek()
	bookmarkID := w.connectForm.editingID.Peek()
	serverPassword := w.connectForm.serverPassword.Peek()
	defaultChannel := strings.TrimSpace(w.connectForm.defaultChannel.Peek())

	if w.connectForm.saveBookmark.Peek() || bookmarkID != "" {
		next := slices.Clone(w.profile.Peek().Bookmarks)
		if bookmarkID == "" {
			bookmarkID = storage.NewID()
			next = append(next, storage.Bookmark{
				ID:             bookmarkID,
				IdentityID:     identityID,
				Name:           name,
				Address:        address,
				Nickname:       nickname,
				ServerPassword: serverPassword,
				DefaultChannel: defaultChannel,
			})
		} else {
			if bm := w.findBookmark(next, bookmarkID); bm != nil {
				if bm.Address != address || bm.DefaultChannel != defaultChannel {
					bm.ChannelPassword = ""
				}
				bm.IdentityID = identityID
				bm.Name = name
				bm.Address = address
				bm.Nickname = nickname
				bm.ServerPassword = serverPassword
				bm.DefaultChannel = defaultChannel
			}
		}
		if !w.saveBookmarks(next) {
			return
		}
	}

	shouldConnect := w.connectForm.connectNow
	params := teamspeak.ConnectParams{
		BookmarkID:     bookmarkID,
		Address:        address,
		Nickname:       nickname,
		ServerPassword: serverPassword,
		DefaultChannel: defaultChannel,
	}
	w.connectForm.open.Set(false)

	if shouldConnect {
		w.connectWithParams(params, identityID)
	}
}

func (w *Window) renderChannelPasswordModal() {
	ui.Dialog(w.passwordPrompt.open, func(panel ui.Element) {
		panel.Label("加入受密码保护的频道").Style(dialogMotion)
		ui.Column().Style(s.Width(360), s.Padding(22), s.Gap(14)).Children(func() {
			ui.Column().Style(s.Gap(4)).Children(func() {
				ui.Text("加入受密码保护的频道").Style(s.FontSize(17), s.FontWeight(s.Bold))
				ui.Text(func() string {
					return "请输入“" + w.passwordPrompt.channelName.Get() + "”的频道密码。"
				}).Style(s.FontSize(13), s.TextColor(s.Palette.TextMuted))
			})

			ui.TextInput(w.passwordPrompt.password).
				Password(true).
				Placeholder("频道密码").
				OnSubmit(w.confirmChannelPassword).
				AutoFocus().
				Style(s.Width(s.Fill))

			ui.Row().Style(s.Width(s.Fill), s.Gap(8)).Children(func() {
				ui.Spacer()
				ui.Button("取消").OnClick(func() {
					w.passwordPrompt.open.Set(false)
				})
				ui.PrimaryButton("加入").OnClick(w.confirmChannelPassword)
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
		func() string { return "删除书签“" + w.deleteConfirm.bookmarkName.Get() + "”？" },
		"此操作无法撤销，但不会影响当前已建立的连接。",
		ui.AlertButton{Label: "取消"},
		ui.AlertButton{
			Label:       "删除",
			Destructive: true,
			OnClick: func() {
				w.deleteBookmark(w.deleteConfirm.bookmarkID)
				w.deleteConfirm.bookmarkID = ""
				w.deleteConfirm.bookmarkName.Set("")
			},
		},
	)
}
