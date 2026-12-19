package desktop

import (
	"context"
	"sync"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	ts "github.com/honeybbq/teamspeak-go"

	"mygospeak/internal/storage"
	"mygospeak/locales"
)

type updatePhase int

const (
	updateIdle updatePhase = iota
	updateChecking
	updateUpToDate
	updateAvailable
	updateDownloading
	updateInstalling
	updateReady
	updateFailed
)

type updateSettings struct {
	channel            *ui.Signal[string]
	channelIndex       *ui.Signal[int]
	automaticChecks    *ui.Signal[bool]
	automaticDownloads *ui.Signal[bool]
	enabled, readOnly  *ui.Signal[bool]
	phase              *ui.Signal[updatePhase]
	release            *ui.Signal[*mygo.Update]
	percent            *ui.Signal[int]
	dismissed          *ui.Signal[bool]
	confirmRestart     *ui.Signal[bool]
	rolledBackVersion  *ui.Signal[string]
	lastCheck          *ui.Signal[time.Time]
	checkErr           error
	installErr         error
	skipped            string
	cancelCheck        func()
	pendingSave        chan storage.UpdateState
	saveWG             sync.WaitGroup
	check              func(context.Context) (*mygo.Update, error)
	install            func(*mygo.Update, context.Context, func(int64, int64)) error
}

func newUpdateSettings() updateSettings {
	return updateSettings{
		channel:            ui.NewSignal(storage.UpdateStable),
		channelIndex:       ui.NewSignal(0),
		automaticChecks:    ui.NewSignal(false),
		automaticDownloads: ui.NewSignal(false),
		enabled:            ui.NewSignal(false),
		readOnly:           ui.NewSignal(false),
		phase:              ui.NewSignal(updateIdle),
		release:            ui.NewSignal[*mygo.Update](nil),
		percent:            ui.NewSignal(-1),
		dismissed:          ui.NewSignal(false),
		confirmRestart:     ui.NewSignal(false),
		rolledBackVersion:  ui.NewSignal(""),
		lastCheck:          ui.NewSignal(time.Time{}),
		check:              mygo.Updater.Check,
		install:            (*mygo.Update).Install,
	}
}

func (u *updateSettings) close() {
	u.stopAutomaticCheck()
	if u.pendingSave != nil {
		close(u.pendingSave)
		u.saveWG.Wait()
		u.pendingSave = nil
	}
}

func (u *updateSettings) stopAutomaticCheck() {
	if u.cancelCheck != nil {
		u.cancelCheck()
		u.cancelCheck = nil
	}
}

func (u *updateSettings) ready() bool { return u.phase.Get() == updateReady }

func (u *updateSettings) version() string {
	if up := u.release.Get(); up != nil {
		return up.Version
	}
	return ""
}

func (p updatePhase) busy() bool {
	return p == updateChecking || p == updateDownloading || p == updateInstalling
}

func (w *Window) StartUpdates() {
	go func() {
		if w.stateStore == nil || !mygo.Updater.Enabled() {
			return
		}
		state, err := w.stateStore.LoadUpdates()
		rolledBack := mygo.Updater.RolledBack()
		w.dispatch(func() {
			u := &w.updates
			u.readOnly.Set(err != nil)
			if err != nil {
				w.showToast(ui.Toast{Title: locales.ReadPrefsFailed(errorText(err)), Type: "error"})
			}
			u.automaticChecks.Set(state.AutomaticChecks)
			u.automaticDownloads.Set(state.AutomaticDownloads)
			u.lastCheck.Set(state.LastCheck)
			u.skipped = state.SkippedVersion
			if rolledBack != "" {
				u.rolledBackVersion.Set(rolledBack)
				w.showToast(ui.Toast{Title: locales.UpdatesRolledBack(formatVersion(rolledBack)), Type: "warning"})
			}
			u.enabled.Set(true)
			w.scheduleUpdateCheck(10 * time.Second)
		})
	}()
}

func (w *Window) saveUpdatePreferences() {
	u := &w.updates
	if u.readOnly.Peek() || w.stateStore == nil {
		return
	}
	state := storage.UpdateState{
		AutomaticChecks:    u.automaticChecks.Peek(),
		AutomaticDownloads: u.automaticDownloads.Peek(),
		LastCheck:          u.lastCheck.Peek(),
		SkippedVersion:     u.skipped,
	}
	if u.pendingSave == nil {
		u.pendingSave = make(chan storage.UpdateState, 1)
		u.saveWG.Go(func() {
			for next := range u.pendingSave {
				if err := w.stateStore.SaveUpdates(next); err != nil {
					w.notifyError(locales.SavePrefsFailed(), err)
				}
			}
		})
	}
	// Only the UI enqueues snapshots. Replace any write that hasn't started.
	select {
	case <-u.pendingSave:
	default:
	}
	u.pendingSave <- state
}

func (w *Window) scheduleUpdateCheck(delay time.Duration) {
	u := &w.updates
	u.stopAutomaticCheck()
	if w.mounted == nil || !u.enabled.Peek() || !u.automaticChecks.Peek() || u.phase.Peek().busy() || u.phase.Peek() == updateReady {
		return
	}
	u.cancelCheck = ui.Current().After(delay, func() {
		u.cancelCheck = nil
		w.checkUpdate(false)
	})
}

func (w *Window) checkUpdate(manual bool) {
	u := &w.updates
	if !u.enabled.Peek() || u.phase.Peek().busy() || u.phase.Peek() == updateReady {
		return
	}
	u.stopAutomaticCheck()
	previous := u.phase.Peek()
	ctx, cancel := context.WithCancel(w.ctx)
	if !manual {
		u.cancelCheck = func() {
			cancel()
			u.phase.Set(previous)
		}
	}
	u.phase.Set(updateChecking)
	go func() {
		up, err := u.check(ctx)
		w.dispatch(func() {
			defer cancel()
			if ctx.Err() != nil {
				return
			}
			u.cancelCheck = nil
			u.checkErr = err
			if err != nil {
				if u.release.Peek() == nil {
					u.dismissed.Set(!manual)
					u.phase.Set(updateFailed)
				} else {
					u.phase.Set(previous)
				}
				w.scheduleUpdateCheck(time.Hour)
				return
			}
			u.installErr = nil
			u.lastCheck.Set(time.Now())
			w.saveUpdatePreferences()
			old := u.release.Peek()
			switch {
			case up == nil:
				u.release.Set(nil)
				u.phase.Set(updateUpToDate)
			case !manual && up.Version == u.skipped:
				u.release.Set(nil)
				u.phase.Set(updateIdle)
			default:
				u.release.Set(up)
				if manual || old == nil || old.Version != up.Version {
					u.dismissed.Set(false)
				}
				u.phase.Set(updateAvailable)
				if u.canAutoInstall() {
					w.installUpdate()
					return
				}
			}
			w.scheduleUpdateCheck(24 * time.Hour)
		})
	}()
}

func (u *updateSettings) canAutoInstall() bool {
	up := u.release.Peek()
	return up != nil && up.Version != u.skipped && u.phase.Peek() == updateAvailable &&
		u.automaticChecks.Peek() && u.automaticDownloads.Peek()
}

func (w *Window) installUpdate() {
	u := &w.updates
	up := u.release.Peek()
	if up == nil || (u.phase.Peek() != updateAvailable && u.phase.Peek() != updateFailed) {
		return
	}
	u.stopAutomaticCheck()
	u.dismissed.Set(false)
	u.checkErr, u.installErr = nil, nil
	u.percent.Set(-1)
	u.phase.Set(updateDownloading)
	go func() {
		last := -1
		err := u.install(up, w.ctx, func(n, total int64) {
			percent := -1
			if total > 0 {
				percent = min(100, int(float64(n)*100/float64(total)))
			}
			if percent == last {
				return
			}
			last = percent
			w.dispatch(func() {
				u.percent.Set(percent)
				// A failed delta can restart the download with the full package.
				if percent == 100 {
					u.phase.Set(updateInstalling)
				} else {
					u.phase.Set(updateDownloading)
				}
			})
		})
		w.dispatch(func() {
			u.dismissed.Set(false)
			u.installErr = err
			if err != nil {
				u.phase.Set(updateFailed)
				w.scheduleUpdateCheck(time.Hour)
				return
			}
			u.phase.Set(updateReady)
		})
	}()
}

func (w *Window) updateAction() {
	u := &w.updates
	switch u.phase.Peek() {
	case updateReady:
		if w.snapshot.Peek().Status == ts.StatusConnected {
			u.confirmRestart.Set(true)
		} else {
			mygo.App.Relaunch()
		}
	case updateAvailable, updateFailed:
		if u.release.Peek() != nil {
			w.installUpdate()
			return
		}
		w.checkUpdate(true)
	case updateIdle, updateUpToDate:
		w.checkUpdate(true)
	}
}
