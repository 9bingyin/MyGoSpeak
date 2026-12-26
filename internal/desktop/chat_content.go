package desktop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

func chatURL(target string) string {
	target = strings.TrimSpace(target)
	if strings.HasPrefix(strings.ToLower(target), "www.") {
		target = "https://" + target
	}
	u, err := url.Parse(target)
	if err != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return ""
	}
	return u.String()
}

func openChatLink(target string) {
	if link := chatURL(target); link != "" {
		ui.Current().OpenURL(link)
	}
}

var channelPicture = regexp.MustCompile(`(?i)\[img\]\s*ts3image://([^?\[\]]+)\?([^\[\]]+)\s*\[/img\]`)

func channelImagePath(name string, params url.Values, channel ts.ChannelID) string {
	if channel == 0 || params.Get("channel") != strconv.FormatUint(uint64(channel), 10) {
		return ""
	}
	name, err := url.PathUnescape(name)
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
				cacheKey := "myts:" + serverUID + ":" + file.User + ":" + file.ID
				w.renderChatImage(cacheKey, file.Name, func(ctx context.Context) ([]byte, error) { return user.DownloadImage(ctx, serverUID, file) })
			})
		default:
			ui.Text(file.Name).Selectable()
		}
		if file.Body != file.Name {
			renderChatText(file.Body)
		}
		return
	}
	if oversizedChatText(text) || !channelPicture.MatchString(text) {
		renderChatText(strings.TrimSpace(text))
		return
	}
	// Only bare channel attachments trigger downloads, never examples in code.
	text, restore := protectChatLiterals(text)
	for _, m := range channelPicture.FindAllStringSubmatchIndex(text, -1) {
		params, err := url.ParseQuery(text[m[4]:m[5]])
		if err != nil {
			continue
		}
		name := channelImagePath(text[m[2]:m[3]], params, channel)
		if name == "" {
			continue
		}
		gen := w.snapshot.Peek().SessionGen
		renderMessageMarkdown(strings.TrimSpace(text[:m[0]]), restore, openChatLink)
		cacheKey := fmt.Sprintf("ch:%d:%d:%s", gen, channel, name)
		w.renderChatImage(cacheKey, path.Base(name), func(ctx context.Context) ([]byte, error) {
			return w.service.DownloadChannelImage(ctx, gen, channel, name)
		})
		text = text[m[1]:]
		break
	}
	renderMessageMarkdown(strings.TrimSpace(text), restore, openChatLink)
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

const maxCachedChatImages = 48

type chatImage struct {
	name         string
	size         image.Point
	thumbnail    *ui.Bitmap
	original     []byte
	originalPath string
}

type cachedChatImage struct {
	photo    *chatImage
	cancel   context.CancelFunc
	waiters  map[*ui.AsyncSource[*chatImage]]struct{}
	users    int
	lastUsed uint64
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

func (w *Window) evictIdleChatImages(limit int) {
	zoomed := w.zoomImage.Peek()
	evictIdle(w.chatImages, limit, func(entry *cachedChatImage) (uint64, bool) {
		return entry.lastUsed, entry.users == 0 && entry.photo != nil && entry.photo != zoomed
	})
}

func (w *Window) clearIdleChatImages() {
	w.evictIdleChatImages(0)
}

func (w *Window) renderChatImage(cacheKey, name string, download func(context.Context) ([]byte, error)) {
	entry := w.chatImages[cacheKey]
	if entry == nil {
		entry = &cachedChatImage{}
		w.chatImages[cacheKey] = entry
	}
	w.chatImageTick++
	entry.lastUsed = w.chatImageTick
	entry.users++
	ui.OnCleanup(func() {
		entry.users--
		if entry.users != 0 {
			return
		}
		if entry.photo == nil {
			if entry.cancel != nil {
				entry.cancel()
			}
			if w.chatImages[cacheKey] == entry {
				delete(w.chatImages, cacheKey)
			}
		}
		w.evictIdleChatImages(maxCachedChatImages)
	})
	if entry.photo != nil {
		w.renderChatImageThumbnail(entry.photo)
		return
	}
	source, receiver := ui.NewAsyncSource[*chatImage]()
	if entry.waiters == nil {
		entry.waiters = make(map[*ui.AsyncSource[*chatImage]]struct{})
	}
	entry.waiters[receiver] = struct{}{}
	ui.OnCleanup(func() { delete(entry.waiters, receiver) })
	start := func() {
		if entry.cancel != nil {
			return
		}
		ctx, cancel := context.WithCancel(w.ctx)
		entry.cancel = cancel
		go func() {
			photo, err := w.downloadChatImage(ctx, name, download)
			w.dispatch(func() {
				defer cancel()
				if ctx.Err() != nil {
					return
				}
				entry.cancel = nil
				entry.photo = photo
				for waiter := range entry.waiters {
					if err != nil {
						waiter.Reject(err)
					} else {
						waiter.OnRetry(nil)
						waiter.Resolve(photo)
					}
				}
				if err == nil {
					entry.waiters = nil
				}
			})
		}()
	}
	receiver.OnRetry(func() {
		for waiter := range entry.waiters {
			waiter.SetPending()
		}
		start()
	})
	start()
	ui.Errored(func(err error, retry func()) {
		ui.Row().Style(s.Align(s.Center), s.Gap(8)).Children(func() {
			ui.Column().Style(s.MinWidth(0), s.Gap(2)).Children(func() {
				ui.Text(name).Style(s.SingleLine(true), s.MinWidth(0))
				ui.Text(err.Error()).Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
			})
			ui.Button(locales.Reload()).OnClick(retry)
		})
	}, func() {
		imageSkeleton := func() { skeleton(s.Width(240), s.Height(160), s.Radius(8)) }
		ui.Loading(imageSkeleton, func() {
			ui.Dynamic(func() {
				photo := source.Get()
				if photo == nil {
					imageSkeleton()
					return
				}
				w.renderChatImageThumbnail(photo)
			})
		})
	})
}

func (w *Window) renderChatImageThumbnail(photo *chatImage) {
	width, height := ui.ImageSize(photo.thumbnail)
	scale := min(1, 300/width, 200/height)
	ui.ButtonBase().Label(locales.ViewImage(photo.name)).OnClick(func() {
		w.closeDialogs()
		w.zoomImage.Set(photo)
	}).Style(s.Radius(8), s.Overflow(s.Clip), s.Width(width*scale), s.Height(height*scale)).Children(func() {
		ui.Image(photo.thumbnail).Fit(ui.Contain).Style(s.Width(s.Fill), s.Height(s.Fill))
	})
}

func (w *Window) downloadChatImage(ctx context.Context, name string, download func(context.Context) ([]byte, error)) (*chatImage, error) {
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
}
