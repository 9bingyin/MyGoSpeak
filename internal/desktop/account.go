package desktop

import (
	"context"
	"errors"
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
	"teamspeak-client/locales"
)

type accountState struct {
	user          *ui.Signal[*myteamspeak.Account]
	busy, dirty   *ui.Signal[bool]
	status        *ui.Signal[func() string]
	base          *ui.Signal[*myteamspeak.Snapshot]
	stop          context.CancelFunc
	stopSync      func()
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
		status:    ui.NewSignalFunc[func() string](nil, nil),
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
	w.service.SetAccount(w.account.user.Peek(), p.Bookmarks)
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
				w.notifyError(locales.SaveProfileFailed(), err)
				return false
			}
		}
		w.showProfile(next, false)
		return true
	}
	if err := user.Stage(w.store, w.account.base.Peek(), next); err != nil {
		w.notifyError(locales.SavePendingFailed(), err)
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
	a.status.Set(nil)
	go func() {
		data, err := mygo.Secrets.Get(accountSecret)
		if errors.Is(err, mygo.ErrSecretNotFound) || errors.Is(err, errors.ErrUnsupported) {
			w.dispatch(func() { a.busy.Set(false) })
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
	a.status.Set(nil)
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
		user.SetSessionSaver(func(data []byte) {
			w.notifyError(locales.SaveSessionFailed(), mygo.Secrets.Set(accountSecret, data))
		})
		base, profile, err = user.Restore(w.store)
		dirty = base != nil
	}
	if err == nil && !dirty {
		var cacheErr error
		base, cacheErr = user.Cached(w.store)
		w.notifyError(locales.ReadCacheFailed(), cacheErr)
	}
	refresh := base != nil
	if err == nil && !refresh {
		base, err = user.Pull(w.ctx)
		if err == nil {
			w.notifyError(locales.UpdateCacheFailed(), user.Cache(w.store, base))
		}
	}
	if err == nil && !dirty {
		profile = base.Profile
	}
	if err != nil {
		var saveErr, cleanupErr error
		if user != nil && myteamspeak.IsUnavailable(w.ctx, err) {
			if fresh {
				saveErr = mygo.Secrets.Set(accountSecret, user.SessionData())
			}
			if saveErr == nil {
				w.dispatch(func() {
					a := &w.account
					a.busy.Set(false)
					a.status.Set(locales.OfflineRetry)
					a.stop = ui.Current().After(time.Minute, w.RestoreAccount)
				})
				return
			}
		}
		if fresh && user != nil {
			cleanupErr = user.Logout(w.ctx)
		}
		if saveErr != nil || cleanupErr != nil {
			err = errors.Join(err, saveErr, cleanupErr)
		}
		if !fresh && errors.Is(err, myteamspeak.ErrSessionExpired) {
			w.notifyError(locales.ClearCacheFailed(), user.Cache(w.store, nil))
			w.notifyError(locales.ClearExpiredFailed(), mygo.Secrets.Delete(accountSecret))
		}
		w.dispatch(func() { w.account.busy.Set(false); w.account.status.Set(err.Error) })
		return
	}
	if fresh {
		w.notifyError(locales.SessionNotSaved(), mygo.Secrets.Set(accountSecret, user.SessionData()))
	}
	w.dispatch(func() {
		a := &w.account
		a.busy.Set(false)
		w.closeProfileDialogs()
		a.base.Set(base)
		a.user.Set(user)
		w.showProfile(profile, true)
		a.retryUpload = false
		a.dirty.Set(dirty)
		if refresh {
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
	ctx, cancel := context.WithCancel(w.ctx)
	done := make(chan struct{})
	a.stopSync = func() { cancel(); <-done }
	go func() {
		defer close(done)
		defer cancel()
		var updated *myteamspeak.Snapshot
		var err, cacheErr error
		if save {
			updated, err = user.Save(ctx, base, next)
		} else {
			updated, err = user.Refresh(ctx, base)
		}
		if ctx.Err() != nil || w.handleSessionExpiry(user, err) {
			return
		}
		if err == nil && updated != base {
			cacheErr = user.Cache(w.store, updated)
		}
		w.dispatch(func() {
			if a.signingOut || a.user.Peek() != user {
				return
			}
			a.stopSync = nil
			a.busy.Set(false)
			if err != nil {
				if myteamspeak.IsUnavailable(w.ctx, err) {
					a.retryUpload = a.dirty.Peek()
					if a.retryUpload {
						a.status.Set(locales.PendingOffline)
					} else {
						a.status.Set(locales.OfflineSync)
					}
					return
				}
				inAccount := w.settings.open.Peek() && w.settings.activeTab.Peek() == settingsTabAccount
				if a.dirty.Peek() && !inAccount {
					a.status.Set(nil)
					w.notifyError(locales.PendingFailed(), err)
				} else {
					a.status.Set(err.Error)
				}
				return
			}
			current := w.profile.Peek()
			w.notifyError(locales.UpdateCacheFailed(), cacheErr)
			if save {
				a.base.Set(updated)
				if !next.Equal(current) {
					if err := user.Stage(w.store, updated, current); err != nil {
						a.status.Set(err.Error)
						return
					}
				} else if cacheErr != nil {
					// The pending file is the only durable copy of the new profile.
					a.retryUpload = true
					return
				} else {
					if err := user.ClearPending(w.store); err != nil {
						a.status.Set(err.Error)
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
			a.status.Set(nil)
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
	if a.user.Peek() == nil || a.busy.Peek() || a.upgrading.Peek() {
		return
	}
	w.endAccount(nil)
}

func (w *Window) handleSessionExpiry(user *myteamspeak.Account, err error) bool {
	if !errors.Is(err, myteamspeak.ErrSessionExpired) {
		return false
	}
	w.dispatch(func() {
		if user != nil && w.account.user.Peek() == user && !w.account.signingOut {
			w.endAccount(err)
		}
	})
	return true
}

func (w *Window) endAccount(reason error) {
	a := &w.account
	user := a.user.Peek()
	if a.cancelUpgrade != nil {
		a.cancelUpgrade()
	}
	a.stop()
	stopSync := a.stopSync
	a.stopSync = nil
	a.busy.Set(true)
	a.signingOut = true
	w.service.SetAccount(nil, nil)
	go func() {
		if stopSync != nil {
			stopSync()
		}
		user.SetSessionSaver(nil)
		w.notifyError(locales.ClearCacheFailed(), user.Cache(w.store, nil))
		if err := mygo.Secrets.Delete(accountSecret); err != nil && !errors.Is(err, errors.ErrUnsupported) && !errors.Is(err, mygo.ErrSecretNotFound) {
			w.notifyError(locales.ClearLoginFailed(), err)
		}
		if session, ok := w.service.(interface{ ForgetConnection(context.Context) error }); ok {
			if err := session.ForgetConnection(w.ctx); err != nil {
				w.notifyError(locales.DisconnectFailed(), err)
			}
		}
		local, err := w.store.Load()
		w.notifyError(locales.OpenProfileFailed(), err)
		w.dispatch(func() {
			a.user.Set(nil)
			a.base.Set(nil)
			if reason != nil {
				a.status.Set(reason.Error)
			} else {
				a.status.Set(nil)
			}
			a.dirty.Set(false)
			a.busy.Set(false)
			a.signingOut = false
			w.closeProfileDialogs()
			w.showProfile(local, true)
		})
		if reason != nil {
			return
		}
		if err := user.Logout(w.ctx); err != nil {
			w.notifyError(locales.LogoutFailed(), err)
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
				ui.TextInput(email).Placeholder(locales.Email()).Label(locales.Email()).Style(s.Width(s.Fill))
				ui.TextInput(password).Password(true).Placeholder(locales.Password()).OnSubmit(login).Label(locales.AccountPassword()).Style(s.Width(s.Fill))
				ui.PrimaryButton(locales.SignIn()).Disabled(func() bool {
					return a.busy.Get() || a.upgrading.Get() || strings.TrimSpace(email.Get()) == "" || password.Get() == ""
				}).OnClick(login)
			} else {
				ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(12)).Children(func() {
					w.renderAvatar(44, func() avatarSource { return avatarSource{url: user.Avatar} })
					ui.Column().Style(s.Grow(1), s.Gap(4)).Children(func() {
						ui.Text(user.Name).Style(s.FontWeight(s.Semibold))
						ui.Text(user.Email).Selectable().Style(s.TextColor(s.Palette.TextMuted))
						if !user.HasVoiceIdentity() {
							ui.Text(locales.VoiceAuth()).Style(s.FontSize(12), s.TextColor(s.Palette.Warning))
						}
					})
					ui.Button(locales.SignOut()).Disabled(func() bool { return a.busy.Get() || a.upgrading.Get() }).OnClick(w.logout)
				})
			}
		})
		ui.Dynamic(func() {
			if status := a.status.Get(); status != nil {
				ui.Text(status).Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
			}
		})
		ui.Button(locales.ManageAccount()).OnClick(func() {
			if err := mygo.Shell.OpenExternal("https://www.myteamspeak.com/login"); err != nil {
				w.notifyError(locales.OpenAccountFailed(), err)
			}
		})
	})
	settingsCard(locales.BookmarksIdentities(), func() {
		ui.Text(func() string {
			p := w.profile.Get()
			source := locales.Local()
			if a.user.Get() != nil {
				source = "myTeamSpeak"
			}
			return locales.ProfileSummary(source, len(p.Bookmarks), len(p.Identities))
		})
		ui.Show(func() bool { return a.user.Get() == nil }, func() {
			ui.Text(locales.ProfileScope()).Style(s.FontSize(13), s.TextColor(s.Palette.TextMuted))
		}, func() {
			ui.Row().Style(s.Gap(8)).Children(func() {
				ui.PrimaryButton(locales.SyncNow()).Disabled(a.busy.Get).OnClick(w.syncAccount)
				ui.Show(a.dirty.Get, func() {
					ui.Button(locales.DiscardChanges()).Disabled(a.busy.Get).OnClick(func() {
						if err := a.user.Peek().ClearPending(w.store); err != nil {
							w.notifyError(locales.ClearPendingFailed(), err)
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
			settingsCard(locales.Badges(), func() { w.renderAccountBadges(user) })
		}
	})
}

// Bind publication to the connection, not to the lifetime of the settings tab.
func (w *Window) watchVoiceProfile() {
	type publication struct {
		gen, connection uint64
		badges, matrix  string
	}
	ui.Watch(func() publication {
		snap := w.snapshot.Get()
		base := w.account.base.Get()
		if snap.Status != ts.StatusConnected || snap.Reconnecting || !snap.ShareAccount || base == nil {
			return publication{}
		}
		return publication{snap.SessionGen, snap.ConnectionID, base.DisplayedBadges, base.ChatUserID}
	}, func(p, _ publication) {
		if p.connection == 0 {
			return
		}
		user := w.account.user.Peek()
		ctx, cancel := context.WithCancel(w.mediaCtx)
		ui.OnCleanup(cancel)
		go func() {
			err := w.service.PublishProfile(ctx, p.gen, p.connection, p.badges, p.matrix)
			if ctx.Err() == nil && !w.handleSessionExpiry(user, err) {
				w.notifyError(locales.SyncProfileFailed(), err)
			}
		}()
	})
}

func (w *Window) renderBadgeSlots(user *myteamspeak.Account, owned []string, catalog map[string]myteamspeak.Badge) {
	type badgeID string
	selected := displayedBadgeIDs(w.profile.Get().DisplayedBadges)
	move := func(id string, slot int) {
		if w.account.user.Peek() != user {
			return
		}
		next := w.profile.Peek()
		ids := displayedBadgeIDs(next.DisplayedBadges)
		from := slices.Index(ids, id)
		if from >= 0 {
			ids = slices.Delete(ids, from, from+1)
		} else if slot < 0 || !slices.Contains(owned, id) {
			return
		}
		if slot >= 0 {
			if from < 0 && slot < len(ids) {
				ids[slot] = id
			} else {
				ids = slices.Insert(ids, min(slot, len(ids)), id)
			}
		}
		if len(ids) > 3 {
			return
		}
		value := strings.Join(ids, ",")
		if value != next.DisplayedBadges {
			next.DisplayedBadges = value
			w.saveProfile(next)
		}
	}
	target := func(el ui.Element, slot int) ui.Element {
		over := ui.NewSignal(false)
		return el.OnDragOver(func(_ badgeID, in bool) { over.Set(in) }).
			OnDrop(func(id badgeID, _ ui.Point) { move(string(id), slot) }).
			Style(s.Radius(9), s.BorderWidth(1), s.BorderColor(colorHairline), s.When(over.Get, s.BorderColor(s.Palette.Accent), s.Background(colorActiveChannelFill)))
	}
	badge := func(id string, slot int) {
		b := catalog[id]
		name := b.Name
		if name == "" {
			name = id
		}
		label := locales.WearBadge(name)
		tip := label
		click := func() { move(id, len(selected)) }
		el := ui.ButtonBase()
		if slot >= 0 {
			label = locales.RemoveBadge(name)
			tip = label
			click = func() { move(id, -1) }
			el = target(el, slot)
		} else if len(selected) >= 3 {
			tip = locales.ReplaceBadge(name)
		}
		el.Label(label).Tooltip(tip).Drag(badgeID(id)).OnClick(click).Style(
			s.Width(48), s.Height(48), s.Radius(9), s.Align(s.Center), s.Justify(s.Center), s.Hover(s.Background(colorRowSelectFill)),
		).Children(func() {
			if b.URL != "" {
				netimage.Image(b.URL).Style(s.Width(34), s.Height(34))
			} else {
				ui.Text(name).Style(s.FontSize(11), s.SingleLine(true))
			}
		})
	}
	ui.Row().Style(s.Gap(10)).Children(func() {
		for slot := range 3 {
			if slot < len(selected) {
				badge(selected[slot], slot)
				continue
			}
			target(ui.Box(), slot).Label(locales.BadgeSlot(slot+1)).Tooltip(locales.DropToWear()).Style(s.Width(48), s.Height(48), s.Align(s.Center), s.Justify(s.Center)).Children(func() {
				ui.Icon(iconPlus).Style(s.FontSize(16), s.TextColor(s.Palette.TextMuted))
			})
		}
	})
	target(ui.Row(), -1).Label(locales.AvailableBadges()).Style(s.Width(s.Fill), s.Wrap(true), s.Gap(6), s.Padding(6), s.MinHeight(60), s.Align(s.Center)).Children(func() {
		available := false
		for _, id := range owned {
			if !slices.Contains(selected, id) {
				available = true
				badge(id, -1)
			}
		}
		if !available {
			ui.Text(locales.DropToRemove()).Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
		}
	})
}

func (w *Window) renderAccountBadges(user *myteamspeak.Account) {
	catalog := w.badgeCatalog()
	ids := ui.NewAsync(nil, func(ctx context.Context, _ struct{}) ([]string, error) {
		owned, err := user.BadgeIDs(ctx)
		if w.handleSessionExpiry(user, err) {
			return nil, nil
		}
		return owned, err
	})
	ui.Errored(func(err error, retry func()) {
		ui.Text(err.Error())
		ui.Button(locales.Retry()).OnClick(retry)
	}, func() {
		ui.Loading(func() { ui.Spinner() }, func() {
			ui.Dynamic(func() {
				badges := ids.Get()
				if len(badges) == 0 {
					ui.Text(locales.NoBadges()).Style(s.TextColor(s.Palette.TextMuted))
					return
				}
				w.renderBadgeSlots(user, badges, catalog.Get())
			})
		})
	})
	code, busy := ui.NewSignal(""), ui.NewSignal(false)
	ctx, cancel := context.WithCancel(w.ctx)
	ui.OnCleanup(cancel)
	ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(10)).Children(func() {
		ui.TextInput(code).Placeholder(locales.BadgeCode()).Label(locales.BadgeCode()).Style(s.Grow(1))
		ui.Button(locales.RedeemBadge()).Disabled(func() bool { return busy.Get() || strings.TrimSpace(code.Get()) == "" }).OnClick(func() {
			value := strings.TrimSpace(code.Peek())
			busy.Set(true)
			go func() {
				err := user.RedeemBadge(ctx, value)
				if w.handleSessionExpiry(user, err) {
					return
				}
				w.dispatch(func() {
					if ctx.Err() != nil {
						return
					}
					busy.Set(false)
					switch {
					case err == nil:
						code.Set("")
					case errors.Is(err, myteamspeak.ErrBadgeUnconfirmed):
						ui.Current().Toast(err.Error())
					case myteamspeak.IsUnavailable(ctx, err):
						w.notifyError(locales.Unconfirmed(), err)
					default:
						w.notifyError(locales.RedeemFailed(), err)
						return
					}
					ui.Refresh(ids)
				})
			}()
		})
	})
}

func (w *Window) identitySelect(selected *ui.Signal[string], followDefault bool) {
	sel := ui.SelectBase(selected)
	sel.Trigger.Label(locales.SelectIdentity()).Style(s.Grow(1), s.MinWidth(0), s.Height(34), s.Align(s.Center), s.Gap(8), s.Padding(0, 10), s.Radius(6), s.Background(colorComposerBg), s.BorderWidth(1), s.BorderColor(colorHairline)).Children(func() {
		ui.Icon(iconIdentity).Style(s.FontSize(16))
		ui.Text(func() string {
			if followDefault && selected.Get() == "" {
				return locales.UseDefaultIdentity()
			}
			i, ok := w.profile.Get().Identity(selected.Get())
			if !ok {
				return locales.NoIdentity()
			}
			if i.Default {
				return locales.DefaultIdentity(i.Name)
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
				option("", locales.UseDefaultIdentity())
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
		w.notifyError(locales.AddIdentityFailed(), err)
		return
	}
	p := w.profile.Peek().Clone()
	key, err := item.Parse()
	if err != nil {
		w.notifyError(locales.ReadIdentityFailed(), err)
		return
	}
	for _, i := range p.Identities {
		if other, err := i.Parse(); err == nil && key.PublicKey() == other.PublicKey() {
			w.account.selected.Set(i.ID)
			w.notifyError(locales.ImportFailed(), errors.New(locales.IdentityExists()))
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
		w.notifyError(locales.ReadIdentityFailed(), err)
		return
	}
	ctx, cancel := context.WithCancel(w.ctx)
	a.cancelUpgrade = cancel
	a.upgrading.Set(true)
	go func() {
		next, err := key.UpgradeToLevel(ctx, target)
		w.dispatch(func() {
			defer cancel()
			a.upgrading.Set(false)
			a.cancelUpgrade = nil
			if errors.Is(err, context.Canceled) || ctx.Err() != nil {
				return
			}
			if err != nil {
				w.notifyError(locales.UpgradeFailed(), err)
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
	settingsCard(locales.ManageIdentities(), func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
			w.identitySelect(a.selected, false)
			ui.Button(locales.NewIdentity()).Disabled(a.busy.Get).OnClick(func() {
				w.addIdentity(storage.NewIdentity(w.ctx, locales.IdentityNameDefault(len(w.profile.Peek().Identities)+1), w.defaultNickname()))
			})
		})
		ui.Row().Style(s.Gap(8)).Children(func() {
			ui.Button(locales.ImportIdentity()).Disabled(a.busy.Get).OnClick(func() {
				files, err := mygo.Dialog.Open(mygo.OpenDialogOptions{Title: locales.ImportTeamSpeakIdentity(), Filters: []mygo.FileFilter{{Name: locales.TeamSpeakIdentity(), Extensions: []string{"ini", "txt"}}}})
				if err != nil {
					w.notifyError(locales.ImportFailed(), err)
					return
				}
				if len(files) > 0 {
					w.addIdentity(storage.ImportIdentity(files[0]))
				}
			})
			ui.Show(func() bool { return a.selected.Get() != "" }, func() {
				ui.Button(locales.ExportIdentity()).OnClick(func() {
					i, ok := w.profile.Peek().Identity(a.selected.Peek())
					if !ok {
						return
					}
					path, err := mygo.Dialog.Save(mygo.SaveDialogOptions{Title: locales.ExportPrivateKey(), DefaultPath: "identity.ini"})
					if err == nil && path != "" {
						err = i.Export(path)
					}
					if err != nil {
						w.notifyError(locales.ExportFailed(), err)
					}
				})
			})
		})
	})
	ui.DynamicOn(func() storage.Identity { i, _ := w.profile.Get().Identity(a.selected.Get()); return i }, func(item storage.Identity) {
		if item.ID == "" {
			ui.Text(locales.IdentityRequired()).Style(s.TextColor(s.Palette.TextMuted))
			return
		}
		key, err := item.Parse()
		if err != nil {
			ui.Text(locales.IdentityUnreadable())
			return
		}
		name, nick := ui.NewSignal(item.Name), ui.NewSignal(item.Nickname)
		settingsCard(locales.Details(), func() {
			ui.Form(func() {
				ui.Field(locales.IdentityName(), func() { ui.TextInput(name).Style(s.Width(s.Fill)) })
				ui.Field(locales.Nickname(), func() { ui.TextInput(nick).Style(s.Width(s.Fill)) })
			})
			ui.Row().Style(s.Gap(8)).Children(func() {
				ui.PrimaryButton(locales.Save()).Disabled(func() bool {
					return strings.TrimSpace(name.Get()) == "" || name.Get() == item.Name && nick.Get() == item.Nickname
				}).OnClick(func() {
					w.editIdentity(item.ID, func(i *storage.Identity) {
						i.Name = strings.TrimSpace(name.Peek())
						i.Nickname = strings.TrimSpace(nick.Peek())
					}, false)
				})
				if !item.Default {
					ui.Button(locales.MakeDefault()).OnClick(func() { w.editIdentity(item.ID, func(*storage.Identity) {}, true) })
				}
			})
			ui.Divider()
			level := key.SecurityLevel()
			target := ui.NewSignal(float64(level))
			ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(10)).Children(func() {
				ui.Text(locales.SecurityLevel(level)).Style(s.Grow(1))
				ui.Show(a.upgrading.Get, func() {
					ui.Spinner()
					ui.Button(locales.CancelUpgrade()).OnClick(func() {
						if a.cancelUpgrade != nil {
							a.cancelUpgrade()
						}
					})
				}, func() {
					ui.NumberInput(target, float64(level), identity.MaxSecurityLevel, 1).Label(locales.TargetLevel()).Style(s.Width(108))
					ui.PrimaryButton(locales.Upgrade()).Disabled(func() bool { return int(target.Get()) <= level }).OnClick(func() { w.upgradeIdentity(item, int(target.Peek())) })
				})
			})
			ui.ProgressBar(func() float64 { return float64(level) / max(1, target.Get()) }).Style(s.Width(s.Fill))
			ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
				ui.Text(locales.UniqueId()).Style(s.Grow(1))
				ui.Text(string(key.UID(identity.UIDSHA1))).Selectable().Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
			})
		})
		settingsCard(locales.LinkedBookmarks(), func() {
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
					ui.Text(locales.NoLinkedBookmarks()).Style(s.TextColor(s.Palette.TextMuted))
				}
			})
		})
	})
}
