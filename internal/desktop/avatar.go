package desktop

import (
	"bytes"
	"context"
	"errors"
	"net"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/netimage"
	ts "github.com/honeybbq/teamspeak-go"

	"mygospeak/internal/myteamspeak"
	"mygospeak/internal/storage"
	"mygospeak/internal/teamspeak"
	"mygospeak/locales"
)

type avatarSource struct {
	server teamspeak.Artwork
	url    string
}

func memberAvatar(member ts.ClientEntry) avatarSource {
	var src avatarSource
	if member.UID != nil && member.Avatar != nil && *member.Avatar != "" {
		src.server = teamspeak.Artwork{UID: *member.UID, Avatar: *member.Avatar}
	}
	if member.MyTeamSpeakAvatar != nil {
		src.url = myteamspeak.AvatarURL(*member.MyTeamSpeakAvatar)
	}
	return src
}

func (w *Window) selfAvatar() avatarSource {
	var src avatarSource
	if m := w.serverView.Get().Self; m != nil {
		src = memberAvatar(*m)
	}
	if account := w.account.user.Get(); account != nil && src.url == "" {
		src.url = account.Avatar
	}
	return src
}

func (w *Window) renderAvatar(size float32, source func() avatarSource, attrs ...s.Attr) {
	ui.Box().Style(
		s.Width(size), s.Height(size), s.Radius(size/2),
		s.NoShrink(true), s.Overflow(s.Clip), s.Align(s.Center), s.Justify(s.Center),
		s.Background(s.Palette.SurfacePressed),
	).Style(attrs...).Children(func() {
		ui.DynamicOn(source, func(src avatarSource) {
			var local *ui.Signal[artworkResult]
			if src.server.UID != "" {
				local = w.artworkFor(src.server)
			}
			ui.Dynamic(func() {
				if local != nil && !local.Get().failed {
					renderAvatarImage(local.Get().image, size)
					return
				}
				if src.url == "" {
					renderAvatarImage(nil, size)
					return
				}
				remote := netimage.Load(src.url, netimage.Options{MaxSide: 144})
				ui.Dynamic(func() { renderAvatarImage(remote.Get(), size) })
			})
		})
	})
}

func renderAvatarImage(picture ui.ImageSource, size float32) {
	if picture == nil {
		ui.Icon(iconDefaultAvatar).Style(s.FontSize(size), s.TextColor(s.Palette.TextMuted))
		return
	}
	ui.Image(func() ui.ImageSource { return picture }).Fit(ui.Cover).Style(s.Width(s.Fill), s.Height(s.Fill))
}

func (w *Window) renderBookmarkIcon(bm storage.Bookmark, size float32) {
	if image := w.bookmarkIcons[bm.Address]; image != nil {
		ui.Image(func() ui.ImageSource { return image }).Style(s.Width(size), s.Height(size), s.NoShrink(true))
		return
	}
	ui.Image(iconDefaultServer).Style(s.Width(size), s.Height(size), s.NoShrink(true))
}

func (w *Window) renderIcon(id ts.IconID, fallback *ui.SVG, label string, size float32) {
	var src *ui.Signal[artworkResult]
	if id != 0 {
		src = w.artworkFor(teamspeak.Artwork{Icon: id})
	}
	ui.Dynamic(func() {
		if src != nil {
			if src.Get().image != nil {
				ui.Image(func() ui.ImageSource { return src.Get().image }).Tooltip(label).Style(s.Width(size), s.Height(size), s.NoShrink(true))
				return
			}
		}
		if fallback == iconGroup {
			ui.Icon(fallback).Tooltip(label).Style(s.FontSize(size), s.NoShrink(true), s.TextColor(s.Palette.TextMuted))
			return
		}
		ui.Image(fallback).Tooltip(label).Style(s.Width(size), s.Height(size), s.NoShrink(true))
	})
}

var badgeImageOptions = netimage.Options{
	MaxSide:     96,
	NoFade:      true,
	Placeholder: s.Transparent,
}

const maxCachedArtwork = 256

type artworkResult struct {
	image  ui.ImageSource
	failed bool
}

type artworkLoad struct {
	result   *ui.Signal[artworkResult]
	users    int
	done     bool
	lastUsed uint64
	cancel   context.CancelFunc
}

func (w *Window) artworkFor(key teamspeak.Artwork) *ui.Signal[artworkResult] {
	load := w.artwork[key]
	if load == nil {
		ctx, cancel := context.WithCancel(w.mediaCtx)
		load = &artworkLoad{result: ui.NewSignal(artworkResult{}), cancel: cancel}
		w.artwork[key] = load
		w.loadArtwork(ctx, key, load)
	}
	w.artworkTick++
	load.lastUsed = w.artworkTick
	load.users++
	ui.OnCleanup(func() {
		load.users--
		if load.users > 0 {
			return
		}
		if !load.done || load.result.Peek().failed {
			load.cancel()
			if w.artwork[key] == load {
				delete(w.artwork, key)
			}
			return
		}
		w.evictIdleArtwork(maxCachedArtwork)
	})
	return load.result
}

func evictIdle[K comparable, V any](entries map[K]V, limit int, idle func(V) (uint64, bool)) {
	if limit == 0 {
		for key, v := range entries {
			if _, ok := idle(v); ok {
				delete(entries, key)
			}
		}
		return
	}
	for len(entries) > limit {
		var oldest K
		var tick uint64
		found := false
		for k, v := range entries {
			if last, ok := idle(v); ok && (!found || last < tick) {
				oldest, tick, found = k, last, true
			}
		}
		if !found {
			return
		}
		delete(entries, oldest)
	}
}

func (w *Window) evictIdleArtwork(limit int) {
	evictIdle(w.artwork, limit, func(load *artworkLoad) (uint64, bool) {
		return load.lastUsed, load.users == 0 && load.done
	})
}

func (w *Window) clearIdleArtwork() { w.evictIdleArtwork(0) }

func (w *Window) loadArtwork(ctx context.Context, key teamspeak.Artwork, load *artworkLoad) {
	gen := w.snapshot.Peek().SessionGen
	go func() {
		select {
		case w.downloadSlots <- struct{}{}:
			defer func() { <-w.downloadSlots }()
		case <-ctx.Done():
			return
		}
		data, err := w.service.DownloadArtwork(ctx, gen, key)
		if _, transient := errors.AsType[net.Error](err); transient || errors.Is(err, ts.ErrNotConnected) {
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Second):
				data, err = w.service.DownloadArtwork(ctx, gen, key)
			}
		}
		if ctx.Err() != nil {
			return
		}
		var source ui.ImageSource
		if err == nil && len(data) > 0 {
			if bitmap, _, _, err := decodeThumbnail(data, 96); err == nil {
				source = bitmap
			} else if key.Icon != 0 && bytes.Contains(data, []byte("<svg")) {
				if svg, err := ui.ParseSVG(data); err == nil {
					source = svg
				}
			}
		}
		w.dispatch(func() {
			if ctx.Err() != nil {
				return
			}
			load.cancel()
			load.done = true
			if snap := w.snapshot.Peek(); source != nil && key.Icon != 0 && snap.View.Server.IconID == key.Icon {
				if _, bookmarked := w.bookmarkIcons[snap.Address]; bookmarked {
					w.bookmarkIcons[snap.Address] = source
				}
			}
			load.result.Set(artworkResult{image: source, failed: source == nil})

		})
	}()
}

func (w *Window) badgeCatalog() *ui.Signal[map[string]myteamspeak.Badge] {
	if w.badges == nil {
		w.badges = ui.NewSignalFunc(map[string]myteamspeak.Badge(nil), nil)
	}
	if w.badges.Peek() == nil && !w.loadingBadges {
		w.loadingBadges = true
		go func() {
			catalog, err := myteamspeak.Badges(w.ctx)
			w.dispatch(func() {
				w.loadingBadges = false
				if err != nil {
					ui.Current().AddToast(ui.Toast{
						ID: "badge-catalog", Type: "error", Title: locales.BadgeIconsFailed(err.Error()),
						Action: locales.Retry(), OnAction: func() { w.badgeCatalog() },
					})
					return
				}
				ui.Current().CloseToast("badge-catalog")
				w.badges.Set(catalog)
			})
		}()
	}
	return w.badges
}
