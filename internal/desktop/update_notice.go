package desktop

import (
	"strconv"

	"github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"

	"mygospeak/locales"
)

var iconUpdateReady = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M5 12l4 4L19 6"/></svg>`))

func (u *updateSettings) status() string {
	switch u.phase.Get() {
	case updateChecking:
		return locales.UpdatesChecking()
	case updateAvailable:
		return locales.UpdatesFound()
	case updateDownloading:
		return locales.UpdatesDownloading()
	case updateInstalling:
		return locales.UpdatesInstalling()
	case updateReady:
		return locales.UpdatesInstalled()
	case updateFailed:
		if u.release.Get() == nil {
			return locales.UpdatesCheckFailed()
		}
		return locales.UpdatesFailed()
	}
	return ""
}

func (u *updateSettings) actionLabel() string {
	switch u.phase.Get() {
	case updateAvailable:
		return locales.UpdatesDownload()
	case updateReady:
		return locales.UpdatesRestart()
	case updateFailed:
		return locales.Retry()
	default:
		return locales.UpdatesCheckNow()
	}
}

func (w *Window) showUpdateNotice() bool {
	p := w.updates.phase.Get()
	switch p {
	case updateAvailable, updateDownloading, updateInstalling, updateReady, updateFailed:
		return !w.updates.dismissed.Get() && !w.settings.open.Get() && w.live.current.Get() == nil
	default:
		return false
	}
}

func (w *Window) updateNoticeBottom() float32 {
	if w.workspaceMode() == workspaceConnected {
		return 72 // Clear the chat composer and its send button.
	}
	return 16
}

func (w *Window) renderUpdateNotice() {
	u := &w.updates
	ui.Show(w.showUpdateNotice, func() {
		ui.Overlay(func() {
			ui.Row().Role(ui.RoleStatus).Label(u.status).Style(
				s.Position(s.Absolute), s.Right(16), s.Bottom(w.updateNoticeBottom), s.Height(40),
				s.Align(s.Center), s.Gap(8), s.Padding(0, 6, 0, 12), s.Radius(8),
				s.Background(s.Palette.Surface), s.BorderWidth(1), s.BorderColor(s.Palette.Border),
				s.Shadow(s.BoxShadow{Y: 4, Blur: 16, Color: s.RGBA(0, 0, 0, 0.2)}),
			).Children(func() {
				ui.DynamicOn(u.phase.Get, func(p updatePhase) {
					switch p {
					case updateDownloading, updateInstalling:
						u.renderProgress()
					case updateReady:
						ui.Icon(iconUpdateReady).Style(s.FontSize(18), s.TextColor(colorOnlineGreen))
					case updateFailed:
						ui.Icon(iconInfo).Style(s.FontSize(18), s.TextColor(s.Palette.Danger))
					default:
						ui.Icon(iconArrowDown).Style(s.FontSize(18), s.TextColor(s.Palette.Accent))
					}
				})
				ui.Text(u.status).Style(s.FontSize(13), s.FontWeight(s.Medium))
				ui.Show(func() bool { return !u.phase.Get().busy() }, func() {
					ui.ButtonBase().Label(u.actionLabel).OnClick(w.updateAction).Style(
						s.Padding(4, 6), s.Radius(5), s.Hover(s.Background(colorRowSelectFill)),
					).Children(func() {
						ui.Text(u.actionLabel).Style(s.FontSize(13), s.FontWeight(s.Semibold), s.TextColor(s.Palette.Accent))
					})
				})
				ui.ButtonBase().Label(locales.UpdatesDismiss()).OnClick(func() { u.dismissed.Set(true) }).Style(
					s.Width(26), s.Height(26), s.Align(s.Center), s.Justify(s.Center), s.Radius(5), s.Hover(s.Background(colorRowSelectFill)),
				).Children(func() { ui.Icon(iconClose).Style(s.FontSize(15), s.TextColor(s.Palette.TextMuted)) })
			})
		})
	})
	ui.AlertDialog(u.confirmRestart, locales.UpdatesRestartNow(), locales.UpdatesRestartHint(),
		ui.AlertButton{Label: locales.Cancel()},
		ui.AlertButton{Label: locales.UpdatesRestart(), OnClick: func() { mygo.App.Relaunch() }},
	)
}

func (u *updateSettings) renderProgress() {
	ui.Show(func() bool { return u.phase.Get() == updateDownloading && u.percent.Get() >= 0 }, func() {
		ui.Row().Style(s.Align(s.Center), s.Gap(5)).Children(func() {
			el := ui.Box().Style(s.Width(18), s.Height(18)).Role(ui.RoleProgress).Label(locales.UpdatesDownloading()).Range(0, 100, func() float64 { return float64(u.percent.Get()) })
			el.Draw(func(p *ui.Painter, r ui.Rect) {
				var ring ui.Path
				ring.Circle(0, 0, min(r.W, r.H)/2-1.25)
				p.Transform(ui.Matrix{B: -1, C: 1, X: r.X + r.W/2, Y: r.Y + r.H/2}, func() {
					p.StrokePath(&ring, 2.5, s.Palette.Border)
					p.StrokePath(ring.Trim(0, float32(u.percent.Peek())/100), 2.5, s.Palette.Accent)
				})
			})
			ui.Effect(func() { u.percent.Get(); el.Repaint() })
			ui.Text(func() string { return strconv.Itoa(u.percent.Get()) + "%" }).Style(s.FontSize(13), s.FontFeatures("tnum"), s.TextColor(s.Palette.Accent))
		})
	}, func() { ui.Spinner().Style(s.Width(18), s.Height(18)) })
}
