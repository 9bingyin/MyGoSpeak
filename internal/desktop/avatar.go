package desktop

import (
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/netimage"
	ts "github.com/honeybbq/teamspeak-go"

	"teamspeak-client/internal/myteamspeak"
	"teamspeak-client/internal/storage"
	"teamspeak-client/internal/teamspeak"
)

type avatarSource struct {
	server teamspeak.Artwork
	url    string
}

func (w *Window) memberAvatar(member ts.ClientEntry, self bool) avatarSource {
	var src avatarSource
	if member.UID != nil && member.Avatar != nil && *member.Avatar != "" {
		src.server = teamspeak.Artwork{UID: *member.UID, Avatar: *member.Avatar}
	}
	if member.MyTeamSpeakAvatar != nil {
		src.url = myteamspeak.AvatarURL(*member.MyTeamSpeakAvatar)
	}
	if self && src.url == "" {
		if account := w.account.user.Get(); account != nil {
			src.url = account.Avatar
		}
	}
	return src
}

func (w *Window) selfAvatar() avatarSource {
	if m := w.snapshot.Get().View.Self; m != nil {
		return w.memberAvatar(*m, true)
	}
	return w.memberAvatar(ts.ClientEntry{}, true)
}

func (w *Window) renderAvatar(size float32, source func() avatarSource, attrs ...s.Attr) {
	ui.Box().Style(
		s.Width(size), s.Height(size), s.Radius(size/2),
		s.NoShrink(true), s.Overflow(s.Clip), s.Align(s.Center), s.Justify(s.Center),
		s.Background(s.LightDark(s.Hex("#e0e7ef"), s.Hex("#202b33"))),
	).Style(attrs...).Children(func() {
		ui.DynamicOn(source, func(src avatarSource) {
			var local, remote ui.Reader[ui.ImageSource]
			if src.server.UID != "" {
				local = w.artworkFor(src.server)
			}
			if src.url != "" {
				remote = netimage.Load(src.url, netimage.Options{MaxSide: 144})
			}
			ui.Dynamic(func() {
				var picture ui.ImageSource
				if local != nil {
					picture = local.Get()
				}
				if picture == nil && remote != nil {
					picture = remote.Get()
				}
				if picture == nil {
					ui.Icon(iconDefaultAvatar).Style(s.FontSize(size), s.TextColor(s.LightDark(s.Hex("#7f93a9"), s.Hex("#95a5ac"))))
					return
				}
				ui.Image(func() ui.ImageSource { return picture }).Fit(ui.Cover).Style(s.Width(s.Fill), s.Height(s.Fill))
			})
		})
	})
}

func (w *Window) renderBookmarkIcon(bm storage.Bookmark, size float32) {
	if image := w.serverIcons[bm.Address]; image != nil {
		ui.Image(func() ui.ImageSource { return image }).Style(s.Width(size), s.Height(size), s.NoShrink(true))
		return
	}
	ui.Image(iconDefaultServer).Style(s.Width(size), s.Height(size), s.NoShrink(true))
}
