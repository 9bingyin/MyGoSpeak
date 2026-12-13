package desktop

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/netimage"
	ts "github.com/honeybbq/teamspeak-go"
	"github.com/honeybbq/teamspeak-go/identity"

	"teamspeak-client/internal/myteamspeak"
	"teamspeak-client/internal/storage"
	"teamspeak-client/internal/teamspeak"
)

type accountState struct {
	user          *ui.Signal[*myteamspeak.Account]
	busy, dirty   *ui.Signal[bool]
	status        *ui.Signal[string]
	base          *ui.Signal[*myteamspeak.Snapshot]
	stop          context.CancelFunc
	signingOut    bool
	retryUpload   bool
	selected      *ui.Signal[string]
	upgrading     *ui.Signal[bool]
	cancelUpgrade context.CancelFunc
}

func newAccountState() accountState {
	return accountState{
		user:      ui.NewSignal[*myteamspeak.Account](nil),
		busy:      ui.NewSignal(false),
		dirty:     ui.NewSignal(false),
		status:    ui.NewSignal(""),
		base:      ui.NewSignal[*myteamspeak.Snapshot](nil),
		selected:  ui.NewSignal(""),
		upgrading: ui.NewSignal(false),
	}
}

func (w *Window) defaultNickname() string {
	if i, ok := w.profile.Peek().Identity(""); ok && i.Nickname != "" {
		return i.Nickname
	}
	return w.displayNicknamePeek()
}

func (w *Window) showProfile(p storage.Profile, reset bool) {
	old, _ := w.profile.Peek().Identity("")
	current, _ := p.Identity("")
	icons := make(map[string]ui.ImageSource, len(p.Bookmarks))
	for _, bm := range p.Bookmarks {
		icons[bm.Address] = w.bookmarkIcons[bm.Address]
	}
	w.bookmarkIcons = icons
	w.profile.Set(p)
	if _, ok := p.Identity(w.account.selected.Peek()); reset || !ok || w.account.selected.Peek() == "" {
		w.account.selected.Set(current.ID)
	}
	if reset || old.Nickname != current.Nickname || old.ID != current.ID {
		nick := current.Nickname
		if (nick == "" || nick == "TeamSpeakUser") && len(p.Bookmarks) > 0 {
			nick = p.Bookmarks[0].Nickname
		}
		if nick == "" {
			nick = "TeamSpeakUser"
		}
		w.quickNickname.Set(nick)
	}
}

func (w *Window) saveProfile(next storage.Profile) bool {
	if w.account.signingOut {
		return false
	}
	user := w.account.user.Peek()
	if user == nil {
		if w.store != nil {
			if err := w.store.Save(next); err != nil {
				w.notifyError("保存本地资料失败", err)
				return false
			}
		}
		w.showProfile(next, false)
		return true
	}
	if err := user.Stage(w.store, w.account.base.Peek(), next); err != nil {
		w.notifyError("保存待同步资料失败", err)
		return false
	}
	w.showProfile(next, false)
	w.account.dirty.Set(true)
	w.syncAccount()
	return true
}

const accountSecret = "myteamspeak-session"

// RestoreAccount runs after the window is ready to receive background updates.
func (w *Window) RestoreAccount() {
	a := &w.account
	a.busy.Set(true)
	a.status.Set("正在恢复登录…")
	go func() {
		data, err := mygo.Secrets.Get(accountSecret)
		if errors.Is(err, mygo.ErrSecretNotFound) || errors.Is(err, errors.ErrUnsupported) {
			w.dispatch(func() { a.busy.Set(false); a.status.Set("") })
			return
		}
		var user *myteamspeak.Account
		if err == nil {
			user, err = myteamspeak.Resume(data)
		}
		w.loadAccount(user, err, false)
	}()
}

func (w *Window) login(email, password string) {
	a := &w.account
	if w.store == nil || a.busy.Peek() || a.upgrading.Peek() || password == "" || strings.TrimSpace(email) == "" {
		return
	}
	if a.stop != nil {
		a.stop()
		a.stop = nil
	}
	a.busy.Set(true)
	a.status.Set("正在登录…")
	go func() {
		user, err := myteamspeak.Login(w.ctx, email, password)
		w.loadAccount(user, err, true)
	}()
}

func (w *Window) loadAccount(user *myteamspeak.Account, err error, fresh bool) {
	var base *myteamspeak.Snapshot
	var profile storage.Profile
	var dirty bool
	if err == nil {
		base, profile, err = user.Restore(w.store)
		dirty = base != nil
	}
	if err == nil && (!dirty || !fresh) {
		// Validate a restored session before exposing pending edits or retrying an upload.
		var remote *myteamspeak.Snapshot
		remote, err = user.Pull(w.ctx)
		if err == nil {
			if dirty {
				base.DisplayedBadges = remote.DisplayedBadges
				base.ChatUserID = remote.ChatUserID
			} else {
				base, profile = remote, remote.Profile
			}
		}
	}
	if err != nil {
		if user != nil && errors.Is(err, myteamspeak.ErrUnavailable) {
			if !fresh || mygo.Secrets.Set(accountSecret, user.SessionData()) == nil {
				w.dispatch(func() {
					a := &w.account
					a.busy.Set(false)
					a.status.Set("网络暂不可用，稍后自动恢复登录")
					a.stop = ui.Current().After(time.Minute, w.RestoreAccount)
				})
				return
			}
		}
		if fresh && user != nil {
			_ = user.Logout(w.ctx)
		}
		if !fresh && errors.Is(err, myteamspeak.ErrSessionExpired) {
			w.notifyError("清除过期登录信息失败", mygo.Secrets.Delete(accountSecret))
		}
		w.dispatch(func() { w.account.busy.Set(false); w.account.status.Set(err.Error()) })
		return
	}
	if fresh {
		w.notifyError("已登录，但系统密钥库无法保存会话", mygo.Secrets.Set(accountSecret, user.SessionData()))
	}
	w.dispatch(func() {
		a := &w.account
		a.busy.Set(false)
		w.closeProfileDialogs()
		a.base.Set(base)
		a.user.Set(user)
		w.showProfile(profile, true)
		a.status.Set("已同步")
		a.retryUpload = false
		a.dirty.Set(dirty)
		if dirty {
			w.syncAccount()
		}
		ctx, cancel := context.WithCancel(w.ctx)
		a.stop = cancel
		go w.pollAccount(ctx)
	})
}

func (w *Window) pollAccount(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.dispatch(func() {
				if ctx.Err() == nil && (!w.account.dirty.Peek() || w.account.retryUpload) && !w.connectForm.open.Peek() && !w.account.upgrading.Peek() {
					w.syncAccount()
				}
			})
		}
	}
}

func (w *Window) syncAccount() {
	a := &w.account
	user, base := a.user.Peek(), a.base.Peek()
	if user == nil || a.busy.Peek() {
		return
	}
	next := w.profile.Peek()
	save := a.dirty.Peek()
	a.retryUpload = false
	a.busy.Set(true)
	a.status.Set("正在同步…")
	go func() {
		var updated *myteamspeak.Snapshot
		var err error
		if save {
			updated, err = user.Save(w.ctx, base, next)
		} else {
			updated, err = user.Pull(w.ctx)
		}
		w.dispatch(func() {
			a.busy.Set(false)
			if err != nil {
				if errors.Is(err, myteamspeak.ErrUnavailable) {
					a.retryUpload = a.dirty.Peek()
					if a.retryUpload {
						a.status.Set("修改已加密保存在本机，网络恢复后自动同步")
					} else {
						a.status.Set("网络暂不可用，稍后自动同步")
					}
					return
				}
				a.status.Set(err.Error())
				if a.dirty.Peek() {
					w.notifyError("同步失败，修改已加密保存在本机", err)
				}
				return
			}
			current := w.profile.Peek()
			if save {
				a.base.Set(updated)
				if !next.Equal(current) {
					if err := user.Stage(w.store, updated, current); err != nil {
						a.status.Set(err.Error())
						return
					}
				} else {
					if err := user.ClearPending(w.store); err != nil {
						a.status.Set(err.Error())
						return
					}
					a.dirty.Set(false)
				}
				w.syncAccount()
				return
			}
			if a.dirty.Peek() {
				w.syncAccount()
				return
			}
			a.base.Set(updated)
			a.status.Set("已同步 · " + time.Now().Format("15:04"))
			if !updated.Profile.Equal(current) {
				w.showProfile(updated.Profile, false)
			}
		})
	}()
}

func (w *Window) closeProfileDialogs() {
	clear(w.bookmarkIcons)
	w.connectForm.open.Set(false)
	w.connectForm.serverPassword.Set("")
	w.quickAddress.Set("")
	w.deleteConfirm.open.Set(false)
	w.sidebarSearch.Set("")
}

func (w *Window) logout() {
	a := &w.account
	user := a.user.Peek()
	if user == nil || a.busy.Peek() || a.upgrading.Peek() {
		return
	}
	local, err := w.store.Load()
	if err != nil {
		w.notifyError("无法打开本地资料", err)
	}
	a.stop()
	a.busy.Set(true)
	a.signingOut = true
	a.status.Set("正在退出…")
	go func() {
		if err := mygo.Secrets.Delete(accountSecret); err != nil && !errors.Is(err, errors.ErrUnsupported) {
			w.notifyError("清除本机登录信息失败", err)
		}
		if session, ok := w.service.(interface{ ForgetConnection(context.Context) error }); ok {
			if err := session.ForgetConnection(w.ctx); err != nil {
				w.notifyError("断开连接失败", err)
			}
		}
		w.dispatch(func() {
			a.user.Set(nil)
			a.base.Set(nil)
			a.status.Set("")
			a.dirty.Set(false)
			a.busy.Set(false)
			a.signingOut = false
			w.closeProfileDialogs()
			w.showProfile(local, true)
		})
		if err := user.Logout(w.ctx); err != nil {
			w.notifyError("本机已退出，服务器会话注销失败", err)
		}
	}()
}

func (w *Window) renderAccountTab() {
	a := &w.account
	settingsCard("myTeamSpeak", func() {
		ui.DynamicOn(a.user.Get, func(user *myteamspeak.Account) {
			if user == nil {
				email, password := ui.NewSignal(""), ui.NewSignal("")
				login := func() { w.login(email.Peek(), password.Peek()); password.Set("") }
				ui.TextInput(email).Placeholder("电子邮件").Label("电子邮件").Style(s.Width(s.Fill))
				ui.TextInput(password).Password(true).Placeholder("密码").OnSubmit(login).Label("账户密码").Style(s.Width(s.Fill))
				ui.PrimaryButton("登录").Disabled(func() bool {
					return a.busy.Get() || a.upgrading.Get() || strings.TrimSpace(email.Get()) == "" || password.Get() == ""
				}).OnClick(login)
			} else {
				ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(12)).Children(func() {
					w.renderAvatar(44, func() avatarSource { return avatarSource{url: user.Avatar} })
					ui.Column().Style(s.Grow(1), s.Gap(4)).Children(func() {
						ui.Text(user.Name).Style(s.FontWeight(s.Semibold))
						ui.Text(user.Email).Selectable().Style(s.TextColor(s.Palette.TextMuted))
					})
					ui.Button("退出登录").Disabled(func() bool { return a.busy.Get() || a.upgrading.Get() }).OnClick(w.logout)
				})
			}
		})
		ui.Show(func() bool { return a.status.Get() != "" }, func() { ui.Text(a.status.Get).Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted)) })
		ui.Button("管理账户与双重验证").OnClick(func() {
			if err := mygo.Shell.OpenExternal("https://www.myteamspeak.com/login"); err != nil {
				w.notifyError("打开账户页面失败", err)
			}
		})
	})
	settingsCard("书签与身份", func() {
		ui.Text(func() string {
			p := w.profile.Get()
			source := "本机"
			if a.user.Get() != nil {
				source = "myTeamSpeak"
			}
			return fmt.Sprintf("%s · %d 个书签 · %d 个身份", source, len(p.Bookmarks), len(p.Identities))
		})
		ui.Show(func() bool { return a.user.Get() == nil }, func() {
			ui.Text("登录后使用云端书签和身份。退出后返回本机资料。").Style(s.FontSize(13), s.TextColor(s.Palette.TextMuted))
		}, func() {
			ui.Row().Style(s.Gap(8)).Children(func() {
				ui.PrimaryButton("立即同步").Disabled(a.busy.Get).OnClick(w.syncAccount)
				ui.Show(a.dirty.Get, func() {
					ui.Button("放弃未同步的修改").Disabled(a.busy.Get).OnClick(func() {
						if err := a.user.Peek().ClearPending(w.store); err != nil {
							w.notifyError("清除待同步资料失败", err)
							return
						}
						w.showProfile(a.base.Peek().Profile, true)
						a.dirty.Set(false)
						w.syncAccount()
					})
				})
			})
		})
	})
	ui.DynamicOn(a.user.Get, func(user *myteamspeak.Account) {
		if user != nil {
			w.renderServerProfile(user)
			settingsCard("徽章", func() { w.renderAccountBadges(user) })
		}
	})
}

func (w *Window) renderServerProfile(user *myteamspeak.Account) {
	ui.DynamicOn(func() teamspeak.MemberTarget {
		snap := w.snapshot.Get()
		if self := snap.View.Self; snap.Status == ts.StatusConnected && self != nil && self.UID != nil {
			return teamspeak.MemberTarget{Generation: snap.SessionGen, Session: snap.ConnectionID, ID: snap.SelfID, UID: *self.UID}
		}
		return teamspeak.MemberTarget{}
	}, func(target teamspeak.MemberTarget) {
		if target.UID == "" {
			return
		}
		ctx, cancel := context.WithCancel(w.mediaCtx)
		ui.OnCleanup(cancel)
		busy := ui.NewSignal(false)
		status := ui.NewSignal("")
		run := func(upload bool) {
			if busy.Peek() {
				return
			}
			selected := w.account.base.Peek().DisplayedBadges
			busy.Set(true)
			status.Set("正在发送…")
			go func() {
				var err error
				if upload {
					var data []byte
					data, err = user.AvatarImage(ctx)
					if err == nil {
						err = w.service.UploadAvatar(ctx, target, data)
					}
				} else {
					var profile myteamspeak.VoiceProfile
					profile, err = user.VoiceProfile(ctx, selected)
					if err == nil {
						err = w.service.PublishProfile(ctx, target, profile)
					}
				}
				w.dispatch(func() {
					if ctx.Err() != nil {
						return
					}
					busy.Set(false)
					if err != nil {
						status.Set(err.Error())
						return
					}
					status.Set("已发送")
				})
			}()
		}
		settingsCard("当前服务器", func() {
			ui.Text(func() string {
				self := w.serverView.Get().Self
				if self == nil {
					return ""
				}
				avatar := "未收到头像"
				if memberAvatar(*self) != (avatarSource{}) {
					avatar = "已收到头像"
				}
				return fmt.Sprintf("服务器回传 · %s · %d 枚徽章", avatar, len(displayedBadgeIDs(memberBadges(*self))))
			}).Style(s.FontSize(13), s.TextColor(s.Palette.TextMuted))
			ui.Row().Style(s.Width(s.Fill), s.Wrap(true), s.Gap(8)).Children(func() {
				ui.Button("发布账户头像和佩戴的徽章").Disabled(busy.Get).OnClick(func() { run(false) })
				ui.Show(func() bool {
					self := w.serverView.Get().Self
					return user.Avatar != "" && self != nil && memberAvatar(*self) == (avatarSource{})
				}, func() {
					ui.Button("上传账户头像作为服务器头像").Disabled(busy.Get).OnClick(func() { run(true) })
				})
			})
			ui.Show(func() bool { return status.Get() != "" }, func() { ui.Text(status).Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted)) })
		})
	})
}

func (w *Window) renderAccountBadges(user *myteamspeak.Account) {
	catalog := w.badgeCatalog()
	ids := ui.NewAsync(nil, func(ctx context.Context, _ struct{}) ([]string, error) { return user.BadgeIDs(ctx) })
	ui.Errored(func(err error, retry func()) {
		ui.Text(err.Error())
		ui.Button("重试").OnClick(retry)
	}, func() {
		ui.Loading(func() { ui.Spinner() }, func() {
			ui.Row().Style(s.Width(s.Fill), s.Wrap(true), s.Gap(10)).Children(func() {
				ui.Dynamic(func() {
					badges := ids.Get()
					if len(badges) == 0 {
						ui.Text("暂无徽章").Style(s.TextColor(s.Palette.TextMuted))
						return
					}
					icons := catalog.Get()
					if len(icons) == 0 {
						ui.Textf("已获得 %d 枚徽章", len(badges))
						return
					}
					selected := displayedBadgeIDs(w.account.base.Get().DisplayedBadges)
					for _, id := range badges {
						if b, ok := icons[id]; ok {
							name := b.Name
							worn := slices.Contains(selected, id)
							if worn {
								name += " · 已佩戴"
							}
							netimage.Image(b.URL).Tooltip(name).Style(s.Width(36), s.Height(36), s.When(worn, s.BorderWidth(1), s.BorderColor(s.Palette.Accent), s.Radius(6)))
						}
					}
				})
			})
		})
	})
	code, busy := ui.NewSignal(""), ui.NewSignal(false)
	ctx, cancel := context.WithCancel(w.ctx)
	ui.OnCleanup(cancel)
	ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(10)).Children(func() {
		ui.TextInput(code).Placeholder("徽章兑换码").Label("徽章兑换码").Style(s.Grow(1))
		ui.Button("兑换徽章").Disabled(func() bool { return busy.Get() || strings.TrimSpace(code.Get()) == "" }).OnClick(func() {
			value := strings.TrimSpace(code.Peek())
			busy.Set(true)
			go func() {
				err := user.RedeemBadge(ctx, value)
				w.dispatch(func() {
					if ctx.Err() != nil {
						return
					}
					busy.Set(false)
					if err != nil {
						w.notifyError("兑换失败", err)
						return
					}
					code.Set("")
					ui.Refresh(ids)
				})
			}()
		})
	})
}

func (w *Window) identitySelect(selected *ui.Signal[string], followDefault bool) {
	sel := ui.SelectBase(selected)
	sel.Trigger.Label("选择身份").Style(s.Grow(1), s.MinWidth(0), s.Height(34), s.Align(s.Center), s.Gap(8), s.Padding(0, 10), s.Radius(6), s.Background(colorComposerBg), s.BorderWidth(1), s.BorderColor(colorHairline)).Children(func() {
		ui.Icon(iconIdentity).Style(s.FontSize(16))
		ui.Text(func() string {
			if followDefault && selected.Get() == "" {
				return "使用默认身份"
			}
			i, ok := w.profile.Get().Identity(selected.Get())
			if !ok {
				return "未选择身份"
			}
			if i.Default {
				return i.Name + "（默认）"
			}
			return i.Name
		}).Style(s.Grow(1), s.SingleLine(true)).TooltipTruncated()
		ui.Icon(iconChevronDown).Style(s.FontSize(12))
	})
	sel.Popup(func(panel ui.Element) {
		panel.Style(s.Background(colorUserDockBg), s.Radius(8), s.Padding(5), s.BorderWidth(1), s.BorderColor(colorHairline))
		ui.ScrollView().Style(s.Width(s.Fill), s.MaxHeight(240)).Children(func() {
			option := func(id, name string) {
				sel.Item(id).Label(name).Style(s.Width(s.Fill), s.Padding(8), s.Radius(6), s.Hover(s.Background(colorElevatedHover)), s.Checked(s.Background(colorActiveChannelFill))).Children(func() { ui.Text(name).Style(s.SingleLine(true)) })
			}
			if followDefault {
				option("", "使用默认身份")
			}
			ui.Dynamic(func() {
				for _, i := range w.profile.Get().Identities {
					option(i.ID, i.Name)
				}
			})
		})
	})
}

func (w *Window) addIdentity(item storage.Identity, err error) {
	if err != nil {
		w.notifyError("添加身份失败", err)
		return
	}
	p := w.profile.Peek().Clone()
	key, err := item.Parse()
	if err != nil {
		w.notifyError("读取身份失败", err)
		return
	}
	for _, i := range p.Identities {
		if other, err := i.Parse(); err == nil && key.PublicKey() == other.PublicKey() {
			w.account.selected.Set(i.ID)
			w.notifyError("导入失败", errors.New("该身份已存在"))
			return
		}
	}
	item.Default = len(p.Identities) == 0
	p.Identities = append(p.Identities, item)
	if w.saveProfile(p) {
		w.account.selected.Set(item.ID)
	}
}

func (w *Window) editIdentity(id string, edit func(*storage.Identity), makeDefault bool) {
	p := w.profile.Peek().Clone()
	if _, ok := p.Identity(id); !ok {
		return
	}
	for n := range p.Identities {
		i := &p.Identities[n]
		if makeDefault {
			i.Default = i.ID == id
		}
		if i.ID == id {
			edit(i)
		}
	}
	w.saveProfile(p)
}

func (w *Window) upgradeIdentity(item storage.Identity, target int) {
	a := &w.account
	if a.upgrading.Peek() {
		return
	}
	key, err := item.Parse()
	if err != nil {
		w.notifyError("读取身份失败", err)
		return
	}
	ctx, cancel := context.WithCancel(w.ctx)
	a.cancelUpgrade = cancel
	a.upgrading.Set(true)
	go func() {
		defer cancel()
		next, err := key.UpgradeToLevel(ctx, target)
		w.dispatch(func() {
			a.upgrading.Set(false)
			a.cancelUpgrade = nil
			if errors.Is(err, context.Canceled) {
				return
			}
			if err != nil {
				w.notifyError("提升安全级别失败", err)
				return
			}
			w.editIdentity(item.ID, func(i *storage.Identity) {
				if i.Key == item.Key {
					i.Key = next.Export()
				}
			}, false)
		})
	}()
}

func (w *Window) renderIdentityTab() {
	a := &w.account
	settingsCard("身份管理", func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
			w.identitySelect(a.selected, false)
			ui.Button("新建身份").Disabled(a.busy.Get).OnClick(func() {
				w.addIdentity(storage.NewIdentity(w.ctx, fmt.Sprintf("身份 %d", len(w.profile.Peek().Identities)+1), w.defaultNickname()))
			})
		})
		ui.Row().Style(s.Gap(8)).Children(func() {
			ui.Button("从文件导入身份").Disabled(a.busy.Get).OnClick(func() {
				files, err := mygo.Dialog.Open(mygo.OpenDialogOptions{Title: "导入 TeamSpeak 身份", Filters: []mygo.FileFilter{{Name: "TeamSpeak 身份", Extensions: []string{"ini", "txt"}}}})
				if err != nil {
					w.notifyError("导入失败", err)
					return
				}
				if len(files) > 0 {
					w.addIdentity(storage.ImportIdentity(files[0]))
				}
			})
			ui.Show(func() bool { return a.selected.Get() != "" }, func() {
				ui.Button("导出身份").OnClick(func() {
					i, ok := w.profile.Peek().Identity(a.selected.Peek())
					if !ok {
						return
					}
					path, err := mygo.Dialog.Save(mygo.SaveDialogOptions{Title: "导出身份（包含私钥）", DefaultPath: "identity.ini"})
					if err == nil && path != "" {
						err = i.Export(path)
					}
					if err != nil {
						w.notifyError("导出失败", err)
					}
				})
			})
		})
	})
	ui.DynamicOn(func() storage.Identity { i, _ := w.profile.Get().Identity(a.selected.Get()); return i }, func(item storage.Identity) {
		if item.ID == "" {
			ui.Text("新建或导入身份后即可连接服务器。").Style(s.TextColor(s.Palette.TextMuted))
			return
		}
		key, err := item.Parse()
		if err != nil {
			ui.Text("无法读取所选身份")
			return
		}
		name, nick := ui.NewSignal(item.Name), ui.NewSignal(item.Nickname)
		settingsCard("详细信息", func() {
			ui.Form(func() {
				ui.Field("身份名称", func() { ui.TextInput(name).Style(s.Width(s.Fill)) })
				ui.Field("昵称", func() { ui.TextInput(nick).Placeholder("服务器上显示的名称").Style(s.Width(s.Fill)) })
			})
			ui.Row().Style(s.Gap(8)).Children(func() {
				ui.PrimaryButton("保存").Disabled(func() bool {
					return strings.TrimSpace(name.Get()) == "" || name.Get() == item.Name && nick.Get() == item.Nickname
				}).OnClick(func() {
					w.editIdentity(item.ID, func(i *storage.Identity) {
						i.Name = strings.TrimSpace(name.Peek())
						i.Nickname = strings.TrimSpace(nick.Peek())
					}, false)
				})
				if !item.Default {
					ui.Button("设为默认").OnClick(func() { w.editIdentity(item.ID, func(*storage.Identity) {}, true) })
				}
			})
			ui.Divider()
			level := key.SecurityLevel()
			target := ui.NewSignal(float64(level))
			ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(10)).Children(func() {
				ui.Textf("安全级别  %d", level).Style(s.Grow(1))
				ui.Show(a.upgrading.Get, func() {
					ui.Spinner()
					ui.Button("取消提升").OnClick(func() {
						if a.cancelUpgrade != nil {
							a.cancelUpgrade()
						}
					})
				}, func() {
					ui.NumberInput(target, float64(level), identity.MaxSecurityLevel, 1).Label("目标安全级别").Style(s.Width(108))
					ui.PrimaryButton("提升").Disabled(func() bool { return int(target.Get()) <= level }).OnClick(func() { w.upgradeIdentity(item, int(target.Peek())) })
				})
			})
			ui.ProgressBar(func() float64 { return float64(level) / max(1, target.Get()) }).Style(s.Width(s.Fill))
			ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
				ui.Text("唯一标识符").Style(s.Grow(1))
				ui.Text(string(key.UID(identity.UIDSHA1))).Selectable().Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
			})
		})
		settingsCard("关联书签", func() {
			ui.Dynamic(func() {
				count := 0
				p := w.profile.Get()
				for _, b := range p.Bookmarks {
					i, ok := p.Identity(b.IdentityID)
					if ok && i.ID == item.ID {
						ui.Text(bookmarkDisplayName(b)).Style(s.SingleLine(true)).TooltipTruncated()
						count++
					}
				}
				if count == 0 {
					ui.Text("暂无关联书签").Style(s.TextColor(s.Palette.TextMuted))
				}
			})
		})
	})
}
