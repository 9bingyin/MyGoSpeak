package desktop

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"mygospeak/internal/myteamspeak"
	"mygospeak/internal/storage"
	"mygospeak/internal/teamspeak"
	"mygospeak/locales"
)

// SessionSecrets persists account session credentials in the OS keychain.
type SessionSecrets interface {
	storage.SecretStore
	Delete(string) error
}

type accountController struct {
	ctx                 context.Context
	store               *storage.ProfileStore
	secrets             SessionSecrets
	dispatch            func(func())
	notifyError         func(string, error)
	service             SessionService
	profile             *ui.Signal[storage.Profile]
	showProfile         func(storage.Profile, bool)
	closeProfileDialogs func()
	connectOpen         func() bool
	settingsOpen        func() bool
	user                *ui.Signal[*myteamspeak.Account]
	voiceProfile        *teamspeak.AccountProfile
	busy, dirty         *ui.Signal[bool]
	status              *ui.Signal[func() string]
	base                *ui.Signal[*myteamspeak.Snapshot]
	stop                context.CancelFunc
	stopSync            func()
	signingOut          bool
	retryUpload         bool
	selected            *ui.Signal[string]
	upgrading           *ui.Signal[bool]
	cancelUpgrade       context.CancelFunc
	badgeUser           *ui.Signal[*myteamspeak.Account]
	badgeIDs            *ui.Async[ownedBadges]
}

func newAccountController(w *Window, secrets SessionSecrets) accountController {
	return accountController{
		ctx: w.ctx, store: w.store, secrets: secrets, service: w.service, dispatch: w.dispatch, notifyError: w.notifyError,
		profile: w.profile, showProfile: w.showProfile, closeProfileDialogs: w.closeProfileDialogs, connectOpen: w.connectForm.open.Peek,
		settingsOpen: func() bool { return w.settings.open.Peek() && w.settings.activeTab.Peek() == settingsTabAccount },
		user:         ui.NewSignal[*myteamspeak.Account](nil),
		busy:         ui.NewSignal(false),
		dirty:        ui.NewSignal(false),
		status:       ui.NewSignalFunc[func() string](nil, nil),
		base:         ui.NewSignal[*myteamspeak.Snapshot](nil),
		selected:     ui.NewSignal(""),
		upgrading:    ui.NewSignal(false),
		badgeUser:    ui.NewSignal[*myteamspeak.Account](nil),
	}
}

type ownedBadges struct {
	user *myteamspeak.Account
	ids  []string
}

func (a *accountController) watchBadges() {
	a.badgeIDs = ui.NewAsync(a.badgeUser.Get, func(ctx context.Context, user *myteamspeak.Account) (ownedBadges, error) {
		if user == nil {
			return ownedBadges{}, nil
		}
		ids, err := user.BadgeIDs(ctx)
		if ctx.Err() == nil && a.handleSessionExpiry(user, err) {
			return ownedBadges{}, nil
		}
		return ownedBadges{user, ids}, err
	})
}

func (a *accountController) saveProfile(next storage.Profile) bool {
	if a.signingOut {
		return false
	}
	user := a.user.Peek()
	if user == nil {
		if a.store != nil {
			if err := a.store.Save(next); err != nil {
				a.notifyError(locales.SaveProfileFailed(), err)
				return false
			}
		}
		a.showProfile(next, false)
		return true
	}
	if err := user.Stage(a.store, a.base.Peek(), next); err != nil {
		a.notifyError(locales.SavePendingFailed(), err)
		return false
	}
	a.showProfile(next, false)
	a.dirty.Set(true)
	a.syncAccount()
	return true
}

const accountSecret = "myteamspeak-session"

func (a *accountController) restore() {
	if a.secrets == nil || a.store == nil {
		return
	}

	a.busy.Set(true)
	a.status.Set(nil)
	go func() {
		data, err := a.secrets.Get(accountSecret)
		if errors.Is(err, mygo.ErrSecretNotFound) || errors.Is(err, errors.ErrUnsupported) {
			a.dispatch(func() { a.busy.Set(false) })
			return
		}
		var user *myteamspeak.Account
		if err == nil {
			user, err = myteamspeak.Resume(data)
		}
		a.loadAccount(user, err, false)
	}()
}

func (a *accountController) login(email, password string) {
	if a.store == nil || a.secrets == nil || a.busy.Peek() || a.upgrading.Peek() || password == "" || strings.TrimSpace(email) == "" {
		return
	}
	if a.stop != nil {
		a.stop()
		a.stop = nil
	}
	a.busy.Set(true)
	a.status.Set(nil)
	go func() {
		user, err := myteamspeak.Login(a.ctx, email, password)
		a.loadAccount(user, err, true)
	}()
}

func (a *accountController) loadAccount(user *myteamspeak.Account, err error, fresh bool) {
	var base *myteamspeak.Snapshot
	var profile storage.Profile
	var dirty bool
	if err == nil {
		user.SetSessionSaver(func(data []byte) {
			a.notifyError(locales.SaveSessionFailed(), a.secrets.Set(accountSecret, data))
		})
		base, profile, err = user.Restore(a.store)
		dirty = base != nil
	}
	if err == nil && !dirty {
		var cacheErr error
		base, cacheErr = user.Cached(a.store)
		a.notifyError(locales.ReadCacheFailed(), cacheErr)
	}
	refresh := base != nil
	if err == nil && !refresh {
		base, err = user.Pull(a.ctx)
		if err == nil {
			a.notifyError(locales.UpdateCacheFailed(), user.Cache(a.store, base))
		}
	}
	if err == nil && !dirty {
		profile = base.Profile
	}
	if err != nil {
		var saveErr, cleanupErr error
		if user != nil && myteamspeak.IsUnavailable(a.ctx, err) {
			if fresh {
				saveErr = a.secrets.Set(accountSecret, user.SessionData())
			}
			if saveErr == nil {
				a.dispatch(func() {
					a.busy.Set(false)
					a.status.Set(locales.OfflineRetry)
					a.scheduleRetry()
				})
				return
			}
		}
		if fresh && user != nil {
			cleanupErr = user.Logout(a.ctx)
		}
		if saveErr != nil || cleanupErr != nil {
			err = errors.Join(err, saveErr, cleanupErr)
		}
		if !fresh && user != nil && errors.Is(err, myteamspeak.ErrSessionExpired) {
			a.notifyError(locales.ClearCacheFailed(), user.Cache(a.store, nil))
			a.notifyError(locales.ClearExpiredFailed(), a.secrets.Delete(accountSecret))
		}
		a.dispatch(func() { a.busy.Set(false); a.setError(err) })
		return
	}
	if fresh {
		a.notifyError(locales.SessionNotSaved(), a.secrets.Set(accountSecret, user.SessionData()))
	}
	a.dispatch(func() {
		a.busy.Set(false)
		a.closeProfileDialogs()
		a.badgeUser.Set(nil)
		a.base.Set(base)
		a.user.Set(user)
		a.voiceProfile = &teamspeak.AccountProfile{ProfileProvider: accountProfile{user}}
		a.showProfile(profile, true)
		a.retryUpload = false
		a.dirty.Set(dirty)
		if refresh {
			a.syncAccount()
		}
		ctx, cancel := context.WithCancel(a.ctx)
		a.stop = cancel
		go a.pollAccount(ctx)
	})
}

func (a *accountController) pollAccount(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.dispatch(func() {
				if ctx.Err() == nil && (!a.dirty.Peek() || a.retryUpload) && !a.connectOpen() && !a.upgrading.Peek() {
					a.syncAccount()
				}
			})
		}
	}
}

func (a *accountController) syncAccount() {
	user, base := a.user.Peek(), a.base.Peek()
	if user == nil || a.busy.Peek() {
		return
	}
	next := a.profile.Peek()
	save := a.dirty.Peek()
	a.retryUpload = false
	a.busy.Set(true)
	ctx, cancel := context.WithCancel(a.ctx)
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
		if ctx.Err() != nil || a.handleSessionExpiry(user, err) {
			return
		}
		if err == nil && updated != base {
			cacheErr = user.Cache(a.store, updated)
		}
		a.dispatch(func() {
			if a.signingOut || a.user.Peek() != user {
				return
			}
			a.stopSync = nil
			a.busy.Set(false)
			if err != nil {
				if myteamspeak.IsUnavailable(a.ctx, err) {
					a.retryUpload = a.dirty.Peek()
					if a.retryUpload {
						a.status.Set(locales.PendingOffline)
					} else {
						a.status.Set(locales.OfflineSync)
					}
					return
				}
				inAccount := a.settingsOpen()
				if a.dirty.Peek() && !inAccount {
					a.status.Set(nil)
					a.notifyError(locales.PendingFailed(), err)
				} else {
					a.setError(err)
				}
				return
			}
			current := a.profile.Peek()
			a.notifyError(locales.UpdateCacheFailed(), cacheErr)
			if save {
				a.base.Set(updated)
				if !next.Equal(current) {
					if err := user.Stage(a.store, updated, current); err != nil {
						a.setError(err)
						return
					}
				} else if cacheErr != nil {
					// The pending file is the only durable copy of the new profile.
					a.retryUpload = true
					return
				} else {
					if err := user.ClearPending(a.store); err != nil {
						a.setError(err)
						return
					}
					a.dirty.Set(false)
				}
				a.syncAccount()
				return
			}
			if a.dirty.Peek() {
				a.syncAccount()
				return
			}
			a.base.Set(updated)
			a.status.Set(nil)
			if !updated.Equal(current) {
				a.showProfile(updated.Profile, false)
			}
		})
	}()
}

func (a *accountController) logout() {
	if a.user.Peek() == nil || a.busy.Peek() || a.upgrading.Peek() {
		return
	}
	a.endAccount(nil)
}

func (a *accountController) handleSessionExpiry(user *myteamspeak.Account, err error) bool {
	if !errors.Is(err, myteamspeak.ErrSessionExpired) {
		return false
	}
	a.dispatch(func() {
		if user != nil && a.user.Peek() == user && !a.signingOut {
			a.endAccount(err)
		}
	})
	return true
}

func (a *accountController) endAccount(reason error) {
	user := a.user.Peek()
	a.close()
	stopSync := a.stopSync
	a.stopSync = nil
	a.busy.Set(true)
	a.signingOut = true
	a.voiceProfile = nil
	a.service.SetAccount(nil, nil)
	go func() {
		if stopSync != nil {
			stopSync()
		}
		user.SetSessionSaver(nil)
		a.notifyError(locales.ClearCacheFailed(), user.Cache(a.store, nil))
		if err := a.secrets.Delete(accountSecret); err != nil && !errors.Is(err, errors.ErrUnsupported) && !errors.Is(err, mygo.ErrSecretNotFound) {
			a.notifyError(locales.ClearLoginFailed(), err)
		}
		a.notifyError(locales.DisconnectFailed(), a.service.ForgetConnection(a.ctx))
		local, err := a.store.Load()
		a.notifyError(locales.OpenProfileFailed(), err)
		a.dispatch(func() {
			a.badgeUser.Set(nil)
			a.user.Set(nil)
			a.base.Set(nil)
			a.setError(reason)
			a.dirty.Set(false)
			a.busy.Set(false)
			a.signingOut = false
			a.closeProfileDialogs()
			a.showProfile(local, true)
		})
		if reason != nil {
			return
		}
		if err := user.Logout(a.ctx); err != nil {
			a.notifyError(locales.LogoutFailed(), err)
		}
	}()
}

func (a *accountController) scheduleRetry() {
	ctx, cancel := context.WithCancel(a.ctx)
	timer := time.AfterFunc(time.Minute, func() {
		a.dispatch(func() {
			if ctx.Err() == nil {
				a.stop = nil
				cancel()
				a.restore()
			}
		})
	})
	a.stop = func() { cancel(); timer.Stop() }
}

func (a *accountController) setError(err error) {
	if err == nil {
		a.status.Set(nil)
		return
	}
	a.status.Set(func() string { return errorText(err) })
}

func (a *accountController) stopUpgrade() {
	if a.cancelUpgrade != nil {
		a.cancelUpgrade()
		a.cancelUpgrade = nil
		a.upgrading.Set(false)
	}
}

func (a *accountController) close() {
	if a.stop != nil {
		a.stop()
		a.stop = nil
	}
	a.stopUpgrade()
}

// RestoreAccount runs after the window is ready to receive background updates.
func (w *Window) RestoreAccount() { w.account.restore() }
