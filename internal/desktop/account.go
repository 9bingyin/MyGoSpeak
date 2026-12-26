package desktop

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/netimage"
	ts "github.com/honeybbq/teamspeak-go"
	"github.com/honeybbq/teamspeak-go/identity"

	"mygospeak/internal/myteamspeak"
	"mygospeak/internal/storage"
	"mygospeak/internal/teamspeak"
	"mygospeak/locales"
)

func (w *Window) defaultNickname() string {
	if i, ok := w.profile.Peek().Identity(""); ok && i.Nickname != "" {
		return i.Nickname
	}
	return w.displayNicknamePeek()
}

// Quick connections have no bookmark ID. Respect any opt-out for this address.
func myTeamSpeakDisabled(bookmarks []storage.Bookmark, address string) bool {
	address = strings.TrimSuffix(address, ":9987")
	return slices.ContainsFunc(bookmarks, func(b storage.Bookmark) bool {
		return b.DisableMyTeamSpeak && strings.EqualFold(strings.TrimSuffix(b.Address, ":9987"), address)
	})
}

type accountProfile struct{ *myteamspeak.Account }

func (a accountProfile) VoiceProfile(ctx context.Context, badges string) (teamspeak.VoiceProfile, error) {
	profile, err := a.Account.VoiceProfile(ctx, badges)
	return teamspeak.VoiceProfile(profile), err
}

func (w *Window) showProfile(p storage.Profile, reset bool) {
	old, _ := w.profile.Peek().Identity("")
	current, _ := p.Identity("")
	icons := make(map[string]ui.ImageSource, len(p.Bookmarks))
	for _, bm := range p.Bookmarks {
		icons[bm.Address] = w.bookmarkIcons[bm.Address]
	}
	w.bookmarkIcons = icons
	w.service.SetAccount(w.account.voiceProfile, func(id, address string) (bool, bool) {
		if id != "" {
			if bm := w.findBookmark(p.Bookmarks, id); bm != nil {
				return bm.DisableMyTeamSpeak, true
			}
			return false, false
		}
		disabled := myTeamSpeakDisabled(p.Bookmarks, address)
		return disabled, disabled
	})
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

func (w *Window) closeProfileDialogs() {
	clear(w.bookmarkIcons)
	w.connectForm.open.Set(false)
	w.connectForm.serverPassword.Set("")
	w.quickAddress.Set("")
	w.deleteConfirm.open.Set(false)
	w.sidebarSearch.Set("")
}

func (w *Window) renderAccountTab() {
	a := &w.account
	settingsCard("myTeamSpeak", func() {
		ui.DynamicOn(a.user.Get, func(user *myteamspeak.Account) {
			if user == nil {
				email, password := ui.NewSignal(""), ui.NewSignal("")
				login := func() { w.account.login(email.Peek(), password.Peek()); password.Set("") }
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
					ui.Button(locales.SignOut()).Disabled(func() bool { return a.busy.Get() || a.upgrading.Get() }).OnClick(w.account.logout)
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
				ui.PrimaryButton(locales.SyncNow()).Disabled(a.busy.Get).OnClick(w.account.syncAccount)
				ui.Show(a.dirty.Get, func() {
					ui.Button(locales.DiscardChanges()).Disabled(a.busy.Get).OnClick(func() {
						if err := a.user.Peek().ClearPending(w.store); err != nil {
							w.notifyError(locales.ClearPendingFailed(), err)
							return
						}
						w.showProfile(a.base.Peek().Profile, true)
						a.dirty.Set(false)
						w.account.syncAccount()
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
			if ctx.Err() == nil && !w.account.handleSessionExpiry(user, err) {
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
			w.account.saveProfile(next)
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
				netimage.Image(b.URL, badgeImageOptions).Style(s.Width(34), s.Height(34))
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

func renderBadgeSkeleton() {
	ui.Row().Style(s.Gap(10)).Children(func() {
		for range 3 {
			skeleton(s.Width(48), s.Height(48), s.Radius(9))
		}
	})
	skeleton(s.Width(s.Fill), s.Height(60), s.Radius(9))
}

func (w *Window) renderAccountBadges(user *myteamspeak.Account) {
	catalog := w.badgeCatalog()
	ui.Current().Post(func() {
		if w.account.user.Peek() == user {
			w.account.badgeUser.Set(user)
		}
	})
	ui.Errored(func(err error, retry func()) {
		ui.Text(err.Error())
		ui.Button(locales.Retry()).OnClick(retry)
	}, func() {
		ui.Loading(renderBadgeSkeleton, func() {
			ui.Dynamic(func() {
				owned := w.account.badgeIDs.Get()
				if owned.user != user {
					renderBadgeSkeleton()
					return
				}
				badges := owned.ids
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
				if w.account.handleSessionExpiry(user, err) {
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
						ui.Current().AddToast(ui.Toast{Type: "error", Title: err.Error()})
					case myteamspeak.IsUnavailable(ctx, err):
						w.notifyError(locales.Unconfirmed(), err)
					default:
						w.notifyError(locales.RedeemFailed(), err)
						return
					}
					ui.Refresh(w.account.badgeIDs)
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
		ui.Icon(iconChevronDown).Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted), s.NoShrink(true), chevronMotion, s.When(sel.Open, s.Rotate(180)))
	})
	sel.Popup(func(panel ui.Element) {
		panel.MaterialFunc(w.panelGlass).Style(dropdownMotion, popoverSurface, s.Radius(8), s.Padding(5), s.MaxHeight(250))
		menu := ui.NewMemoFunc(func() menuOptions {
			identities := w.profile.Get().Identities
			items := menuOptions{ids: make([]string, 0, len(identities)+1), labels: make(map[string]string, len(identities)+1)}
			if followDefault {
				items.ids = append(items.ids, "")
				items.labels[""] = locales.UseDefaultIdentity()
			}
			for _, i := range identities {
				if _, exists := items.labels[i.ID]; !exists {
					items.ids = append(items.ids, i.ID)
					items.labels[i.ID] = i.Name
				}
			}
			return items
		}, nil)
		name := func(id string) string { return menu.Get().labels[id] }
		sel.Items(func() []string { return menu.Get().ids }, func(id string, item ui.Element) {
			item.Style(s.Width(s.Fill), s.Padding(8), s.Radius(6), s.Hover(s.Background(colorElevatedHover)), s.Checked(s.Background(colorActiveChannelFill))).Children(func() {
				ui.Text(func() string { return name(id) }).Style(s.SingleLine(true))
			})
		}).ItemLabel(name)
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
	if w.account.saveProfile(p) {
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
	w.account.saveProfile(p)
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
			if ctx.Err() != nil {
				return
			}
			a.stopUpgrade()
			if errors.Is(err, context.Canceled) {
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
	settingsGroup(func() {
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
					w.addIdentity(storage.ImportIdentity(files[0], locales.ImportedIdentity()))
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
					ui.Button(locales.CancelUpgrade()).OnClick(a.stopUpgrade)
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
