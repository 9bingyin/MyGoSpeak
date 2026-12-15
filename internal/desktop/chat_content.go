package desktop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"net/url"
	"os"
	"path"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	ts "github.com/honeybbq/teamspeak-go"

	"mygospeak/internal/myteamspeak"
	"mygospeak/locales"
)

var chatLink = regexp.MustCompile(`(?i)\[url(?:=([^\]\s]+))?\]([^\[]+)\[/url\]|(?:https?://|www\.)[^\s<>"\[\]，。！？、；：”’]+`)

func renderChatText(text string) {
	if text == "" {
		return
	}
	matches := chatLink.FindAllStringSubmatchIndex(text, -1)
	if len(matches) == 0 {
		ui.Text(text).Selectable().Style(s.FontSize(13), s.LineHeight(1.45))
		return
	}
	ui.RichText(func() {
		cursor := 0
		for _, m := range matches {
			label := text[m[0]:m[1]]
			end := m[1]
			if m[4] >= 0 {
				label = text[m[4]:m[5]]
			} else {
				label = strings.TrimRight(label, ".,;!?。）》】")
				for strings.HasSuffix(label, ")") && strings.Count(label, ")") > strings.Count(label, "(") {
					label = strings.TrimSuffix(label, ")")
				}
				end = m[0] + len(label)
			}
			target := label
			if m[2] >= 0 {
				target = text[m[2]:m[3]]
			}
			if strings.HasPrefix(strings.ToLower(target), "www.") {
				target = "https://" + target
			}
			u, err := url.Parse(target)
			if err != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") {
				continue
			}
			if cursor < m[0] {
				ui.Text(text[cursor:m[0]])
			}
			ui.Link(label, u.String()).Tooltip(u.String())
			cursor = end
		}
		if cursor < len(text) {
			ui.Text(text[cursor:])
		}
	}).Selectable().Style(s.FontSize(13), s.LineHeight(1.45))
}

var channelPicture = regexp.MustCompile(`(?i)\[img\]\s*ts3image://([^?\[\]]+)\?([^\[\]]+)\s*\[/img\]`)

func channelImagePath(name, query string, channel ts.ChannelID) string {
	params, err := url.ParseQuery(query)
	if err != nil || channel == 0 || params.Get("channel") != strconv.FormatUint(uint64(channel), 10) {
		return ""
	}
	name, err = url.PathUnescape(name)
	folder := params.Get("path")
	if err != nil || name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\\x00\r\n") || strings.ContainsAny(folder, "\\\x00\r\n") {
		return ""
	}
	for part := range strings.SplitSeq(folder, "/") {
		if part == ".." {
			return ""
		}
	}
	return path.Join("/", folder, name)
}

func (w *Window) renderChatBody(text string, channel ts.ChannelID) {
	var file myteamspeak.ChatFile
	if strings.HasPrefix(strings.TrimSpace(text), "{") && json.Unmarshal([]byte(text), &file) == nil && file.Type == "ts.file.myts" && file.Name != "" {
		switch strings.ToLower(path.Ext(file.Name)) {
		case ".png", ".jpg", ".jpeg", ".webp", ".gif":
			serverUID := w.snapshot.Peek().ServerUID
			ui.DynamicOn(w.account.user.Get, func(user *myteamspeak.Account) {
				if user == nil {
					ui.Text(locales.SignInForImage(file.Name)).Style(s.TextColor(s.Palette.TextMuted))
					return
				}
				w.renderChatImage(file.Name, func(ctx context.Context) ([]byte, error) { return user.DownloadImage(ctx, serverUID, file) })
			})
		default:
			ui.Text(file.Name).Selectable()
		}
		if file.Body != file.Name {
			renderChatText(file.Body)
		}
		return
	}
	for _, m := range channelPicture.FindAllStringSubmatchIndex(text, -1) {
		name := channelImagePath(text[m[2]:m[3]], text[m[4]:m[5]], channel)
		if name == "" {
			continue
		}
		gen := w.snapshot.Peek().SessionGen
		renderChatText(strings.TrimSpace(text[:m[0]]))
		w.renderChatImage(path.Base(name), func(ctx context.Context) ([]byte, error) {
			return w.service.DownloadChannelImage(ctx, gen, channel, name)
		})
		text = text[m[1]:]
		break
	}
	renderChatText(strings.TrimSpace(text))
}

func decodeThumbnail(data []byte, side int) (*ui.Bitmap, string, image.Point, error) {
	if len(data) > myteamspeak.MaxImageBytes {
		return nil, "", image.Point{}, errors.New(locales.ImageTooLarge())
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, "", image.Point{}, err
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > (16<<20)/cfg.Height {
		return nil, "", image.Point{}, errors.New(locales.ImageDimensions())
	}
	bitmap, err := ui.DecodeBitmapScaled(data, side)
	size := image.Pt(cfg.Width, cfg.Height)
	if err == nil {
		// MyGo applies EXIF orientation when decoding JPEGs.
		if w, h := bitmap.Size(); (w > h && size.X < size.Y) || (h > w && size.Y < size.X) {
			size.X, size.Y = size.Y, size.X
		}
	}
	return bitmap, format, size, err
}

type chatImage struct {
	name         string
	size         image.Point
	thumbnail    *ui.Bitmap
	original     []byte
	originalPath string
}

func (img *chatImage) hasOriginal() bool {
	return len(img.original) > 0 || img.originalPath != ""
}

func (img *chatImage) readOriginal() ([]byte, error) {
	if len(img.original) > 0 {
		return img.original, nil
	}
	if img.originalPath != "" {
		defer runtime.KeepAlive(img)
		return os.ReadFile(img.originalPath)
	}
	return nil, os.ErrNotExist
}

func spillOriginalImage(dir string, data []byte) string {
	if dir == "" {
		return ""
	}
	f, err := os.CreateTemp(dir, "img-*")
	if err != nil {
		return ""
	}
	p := f.Name()
	_, writeErr := f.Write(data)
	if closeErr := f.Close(); writeErr != nil || closeErr != nil {
		_ = os.Remove(p)
		return ""
	}
	return p
}

func (w *Window) renderChatImage(name string, download func(context.Context) ([]byte, error)) {
	source := ui.NewAsync(nil, func(ctx context.Context, _ struct{}) (*chatImage, error) {
		ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
		defer cancel()
		select {
		case w.downloadSlots <- struct{}{}:
			defer func() { <-w.downloadSlots }()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		data, err := download(ctx)
		if err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		const previewSide = 600
		bitmap, _, size, err := decodeThumbnail(data, previewSide)
		if err != nil {
			return nil, err
		}
		photo := &chatImage{name: name, size: size, thumbnail: bitmap}
		if max(size.X, size.Y) > previewSide {
			if p := spillOriginalImage(w.chatImageDir, data); p != "" {
				photo.originalPath = p
				runtime.AddCleanup(photo, func(file string) { _ = os.Remove(file) }, p)
			} else {
				photo.original = data
			}
		}
		return photo, nil
	})
	ui.Errored(func(err error, retry func()) {
		ui.Row().Style(s.Align(s.Center), s.Gap(8)).Children(func() {
			ui.Column().Style(s.MinWidth(0), s.Gap(2)).Children(func() {
				ui.Text(name).Style(s.SingleLine(true), s.MinWidth(0))
				ui.Text(err.Error()).Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
			})
			ui.Button(locales.Reload()).OnClick(retry)
		})
	}, func() {
		ui.Loading(func() { ui.Spinner() }, func() {
			ui.Dynamic(func() {
				photo := source.Get()
				if photo == nil {
					return
				}
				width, height := ui.ImageSize(photo.thumbnail)
				pixels, file := int(width*height)*4, cap(photo.original)
				w.chatThumbBytes += pixels
				w.chatFileBytes += file
				ui.OnCleanup(func() {
					w.chatThumbBytes -= pixels
					w.chatFileBytes -= file
				})
				scale := min(1, 300/width, 200/height)
				ui.ButtonBase().Label(locales.ViewImage(name)).OnClick(func() { w.zoomImage.Set(photo) }).Style(s.Radius(8), s.Overflow(s.Clip), s.Width(width*scale), s.Height(height*scale)).Children(func() {
					ui.Image(photo.thumbnail).Fit(ui.Contain).Style(s.Width(s.Fill), s.Height(s.Fill))
				})
			})
		})
	})
}
