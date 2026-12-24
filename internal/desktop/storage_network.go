package desktop

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/netimage"

	"mygospeak/locales"
)

var (
	colorSegmentAccent  = s.Palette.Accent
	colorSegmentMauve   = s.LightDark(s.Hex("#8839ef"), s.Hex("#cba6f7"))
	colorSegmentTeal    = s.LightDark(s.Hex("#179299"), s.Hex("#94e2d5"))
	colorSegmentPeach   = s.LightDark(s.Hex("#fe640b"), s.Hex("#fab387"))
	colorSegmentFree    = s.Palette.BorderStrong
	colorSegmentMuted   = s.Palette.TextMuted
	barSegmentAnimation = ui.Animate(&ui.Transition{Animation: ui.Animation{Duration: 240 * time.Millisecond}, Size: true, Position: true})
)

type barSegment struct {
	label func() string
	bytes func() uint64
	color s.Color
}

func renderSegmentedBar(label func() string, total func() uint64, segments []barSegment) {
	ui.Row().Label(label).Style(
		s.Width(s.Fill),
		s.Height(7),
		s.Radius(3.5),
		s.Gap(2),
		s.Overflow(s.Clip),
		s.Background(colorRowSelectFill),
	).Children(func() {
		for _, seg := range segments {
			ui.Show(func() bool { return total() > 0 && seg.bytes() > 0 }, func() {
				ui.Box().
					Tooltip(func() string { return seg.label() + " · " + bufferSize(seg.bytes()) }).
					Style(
						s.Height(s.Fill),
						s.Basis(0),
						s.MinWidth(3),
						s.Background(seg.color),
						barSegmentAnimation,
						s.Grow(func() float32 {
							t := total()
							v := seg.bytes()
							if t == 0 || v == 0 {
								return 0
							}
							return float32(float64(v) / float64(t) * 1000)
						}),
					)
			})
		}
	})
}

type storageBucket struct {
	bytes uint64
	files int
}

type storageKindKey string

const (
	storageKindAvatars    storageKindKey = "avatars"
	storageKindChatImages storageKindKey = "chat-images"
	storageKindCloudCache storageKindKey = "cloud-cache"
	storageKindLogs       storageKindKey = "logs"
	storageClearAllKey    storageKindKey = "all"
)

type storageBreakdown struct {
	chatFiles []string
	buckets   map[storageKindKey]storageBucket
	total     storageBucket
}

type storageKindSpec struct {
	key   storageKindKey
	label func() string
	color s.Color
}

var storageKindSpecs = []storageKindSpec{
	{storageKindAvatars, locales.StorageKindAvatars, colorSegmentAccent},
	{storageKindChatImages, locales.StorageKindChatImages, colorSegmentMauve},
	{storageKindCloudCache, locales.StorageKindCloudCache, colorSegmentTeal},
	{storageKindLogs, locales.StorageKindLogs, colorSegmentPeach},
}

func netimageCacheDir() string {
	dir, err := os.UserCacheDir()
	if err != nil || dir == "" {
		return ""
	}
	return filepath.Join(dir, "mygo-netimage")
}

func measureDirectory(dir string) storageBucket {
	if dir == "" {
		return storageBucket{}
	}
	var out storageBucket
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil || !info.Mode().IsRegular() {
			return nil
		}
		out.bytes += uint64(max(info.Size(), 0))
		out.files++
		return nil
	})
	return out
}

func measureFiles(dir, pattern string) (storageBucket, []string) {
	var total storageBucket
	var paths []string
	if dir == "" {
		return total, nil
	}
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		if ok, _ := filepath.Match(pattern, entry.Name()); !ok {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		total.bytes += uint64(info.Size())
		total.files++
		paths = append(paths, filepath.Join(dir, entry.Name()))
	}
	return total, paths
}

func clearDirectoryFiles(dir string) (uint64, error) {
	if dir == "" {
		return 0, nil
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var freed uint64
	var firstErr error
	for _, entry := range entries {
		p := filepath.Join(dir, entry.Name())
		if entry.IsDir() {
			sub := measureDirectory(p)
			if err := os.RemoveAll(p); err != nil {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			freed += sub.bytes
			continue
		}
		var size uint64
		if info, err := entry.Info(); err == nil {
			size = uint64(max(info.Size(), 0))
		}
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		freed += size
	}
	return freed, firstErr
}

func clearFiles(matches []string) (uint64, error) {
	var freed uint64
	var firstErr error
	for _, path := range matches {
		var size uint64
		if info, err := os.Stat(path); err == nil {
			size = uint64(max(info.Size(), 0))
		}
		if err := os.Remove(path); err != nil {
			if !errors.Is(err, os.ErrNotExist) && firstErr == nil {
				firstErr = err
			}
			continue
		}
		freed += size
	}
	return freed, firstErr
}

func (w *Window) resolvedLogsDir() string {
	if w.logsDir != "" {
		return w.logsDir
	}
	if w.dirs.State != "" {
		return filepath.Join(w.dirs.State, "logs")
	}
	return ""
}

func (w *Window) measureStorage() storageBreakdown {
	chat, files := measureFiles(w.chatImageDir, "img-*")
	cloud, _ := measureFiles(w.dirs.Cache, "cloud-*.dat")
	buckets := map[storageKindKey]storageBucket{
		storageKindAvatars:    measureDirectory(netimageCacheDir()),
		storageKindChatImages: chat,
		storageKindCloudCache: cloud,
		storageKindLogs:       measureDirectory(w.resolvedLogsDir()),
	}
	var total storageBucket
	for _, b := range buckets {
		total.bytes += b.bytes
		total.files += b.files
	}
	return storageBreakdown{
		chatFiles: files,
		buckets:   buckets,
		total:     total,
	}
}

// A pending download may already have spilled its original but not yet
// published the path. Only delete files seen by the last scan.
func (w *Window) idleChatFiles(scanned []string) []string {
	protected := make(map[string]bool)
	idle := make(map[string]bool)
	pending := false
	if zoomed := w.zoomImage.Peek(); zoomed != nil {
		protected[zoomed.originalPath] = true
	}
	for _, entry := range w.chatImages {
		switch {
		case entry.photo == nil:
			pending = pending || entry.cancel != nil
		case entry.users > 0:
			protected[entry.photo.originalPath] = true
		default:
			idle[entry.photo.originalPath] = true
		}
	}
	var paths []string
	for _, p := range scanned {
		if !protected[p] && (!pending || idle[p]) {
			paths = append(paths, p)
		}
	}
	w.clearIdleChatImages()
	return paths
}

func (w *Window) clearStorageKind(kind storageKindKey, chatFiles []string) (uint64, error) {
	switch kind {
	case storageKindAvatars:
		before := measureDirectory(netimageCacheDir()).bytes
		netimage.Clear()
		return before, nil
	case storageKindChatImages:
		return clearFiles(chatFiles)
	case storageKindCloudCache:
		_, files := measureFiles(w.dirs.Cache, "cloud-*.dat")
		return clearFiles(files)
	case storageKindLogs:
		return clearDirectoryFiles(w.resolvedLogsDir())
	case storageClearAllKey:
		var freed uint64
		var errs []error
		for _, spec := range storageKindSpecs {
			n, err := w.clearStorageKind(spec.key, chatFiles)
			freed += n
			if err != nil {
				errs = append(errs, err)
			}
		}
		return freed, errors.Join(errs...)
	default:
		return 0, nil
	}
}

func (w *Window) openDirectory(dir, failTitle string) {
	if dir == "" {
		return
	}
	go func() {
		if err := mygo.Shell.OpenPath(dir); err != nil {
			w.notifyError(failTitle, err)
		}
	}()
}

func settingsIconButton(label string, icon *ui.SVG, click func()) ui.Element {
	return ui.ButtonBase().Label(label).Tooltip(label).OnClick(click).Style(
		s.Width(30), s.Height(30), s.Radius(6), s.Align(s.Center), s.Justify(s.Center), s.NoShrink(true),
		s.Hover(s.Background(colorRowSelectFill)), s.Disabled(s.Opacity(.4)),
	).Children(func() { ui.Icon(icon).Style(s.FontSize(15), s.TextColor(s.Palette.TextMuted)) })
}

func (w *Window) renderStorageNetworkTab() {
	w.renderStorageSection()
	w.renderNetworkProxySection()
}

func (w *Window) renderStorageSection() {
	clearing := w.storageClearing
	usage := ui.NewSignalFunc(storageBreakdown{}, nil)
	scan := ui.NewAsync(func() bool { return clearing.Get() == "" }, func(_ context.Context, ready bool) (storageBreakdown, error) {
		if !ready {
			return storageBreakdown{}, nil
		}
		return w.measureStorage(), nil
	})
	ui.WatchFunc(scan.Get, func(b, _ storageBreakdown) {
		if b.buckets != nil {
			usage.Set(b)
		}
	}, nil)
	refresh := func() { ui.Refresh(scan) }

	runClear := func(key storageKindKey) {
		if clearing.Peek() != "" {
			return
		}
		var files []string
		if key == storageKindChatImages || key == storageClearAllKey {
			files = w.idleChatFiles(usage.Peek().chatFiles)
		}
		if key == storageKindAvatars || key == storageClearAllKey {
			w.clearIdleArtwork()
		}
		clearing.Set(key)
		go func() {
			freed, err := w.clearStorageKind(key, files)
			w.dispatch(func() {
				clearing.Set("")
				switch {
				case err != nil:
					w.notifyError(locales.StorageClearFailed(), err)
				case key == storageClearAllKey:
					w.showToast(ui.Toast{Title: locales.StorageCacheCleared()})
				default:
					w.showToast(ui.Toast{Title: locales.StorageFreed(bufferSize(freed))})
				}
			})
		}()
	}

	formatBucketLine := func(b storageBucket) string {
		if usage.Get().buckets == nil {
			return locales.StorageCalculating()
		}
		if b.files == 0 && b.bytes == 0 {
			return locales.StorageNoItems()
		}
		return locales.StorageUsageSummary(bufferSize(b.bytes), b.files)
	}

	segments := make([]barSegment, 0, len(storageKindSpecs))
	for _, spec := range storageKindSpecs {
		segments = append(segments, barSegment{
			label: spec.label,
			bytes: func() uint64 { return usage.Get().buckets[spec.key].bytes },
			color: spec.color,
		})
	}

	ui.Column().Style(settingsCardStyle).Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(12)).Children(func() {
			ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(2)).Children(func() {
				ui.Text(locales.StorageCacheGroup()).Style(s.FontSize(14), s.FontWeight(s.Semibold))
				ui.Text(func() string {
					return formatBucketLine(usage.Get().total)
				}).Style(s.FontSize(12), s.FontFeatures("tnum"), s.TextColor(s.Palette.TextMuted))
			})

			clearingAll := func() bool { return clearing.Get() == storageClearAllKey }
			ui.Button("").
				Label(locales.StorageClearAll()).
				Disabled(func() bool {
					u := usage.Get()
					busy := clearing.Get()
					return busy != "" || u.total.files == 0
				}).
				OnClick(func() { runClear(storageClearAllKey) }).
				Style(s.NoShrink(true), s.TextColor(s.Palette.Danger)).
				Children(func() {
					ui.ZStack().Style(s.Align(s.Center), s.Justify(s.Center)).Children(func() {
						ui.Text(locales.StorageClearAll()).Style(s.NoWrap(true), s.When(clearingAll, s.Opacity(0)))
						ui.Show(clearingAll, func() {
							ui.Spinner().Style(s.Width(13), s.Height(13))
						})
					})
				})
		})

		renderSegmentedBar(locales.StorageLocalCache, func() uint64 { return usage.Get().total.bytes }, segments)

		ui.Column().Style(s.Width(s.Fill), s.Gap(0)).Children(func() {
			for i, spec := range storageKindSpecs {
				if i > 0 {
					ui.Divider()
				}
				ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(12), s.Padding(10, 0)).Children(func() {
					ui.Box().Style(s.Width(10), s.Height(10), s.Radius(5), s.NoShrink(true), s.Background(spec.color))
					ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(2)).Children(func() {
						ui.Text(spec.label()).Style(s.FontSize(13.5), s.FontWeight(s.Medium))
						ui.Text(func() string {
							return formatBucketLine(usage.Get().buckets[spec.key])
						}).Style(s.FontSize(12), s.FontFeatures("tnum"), s.TextColor(s.Palette.TextMuted))
					})
					ui.Show(func() bool { return clearing.Get() == spec.key }, func() {
						ui.Box().Style(s.Width(30), s.Height(30), s.Align(s.Center), s.Justify(s.Center), s.NoShrink(true)).Children(func() {
							ui.Spinner().Style(s.Width(14), s.Height(14))
						})
					}, func() {
						settingsIconButton(locales.StorageClearItem(spec.label()), iconTrash, func() { runClear(spec.key) }).Disabled(func() bool {
							u := usage.Get()
							return clearing.Get() != "" || u.buckets[spec.key].files == 0
						})
					})
				})
			}
		})

		ui.Divider()

		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Wrap(true), s.Gap(10)).Children(func() {
			if w.dirs.Cache != "" {
				ui.Button("").
					Label(locales.StorageOpenCacheDir()).
					OnClick(func() { w.openDirectory(w.dirs.Cache, locales.StorageOpenDirFailed()) }).
					Style(s.Gap(6)).
					Children(func() {
						ui.Icon(iconFolder).Style(s.FontSize(14))
						ui.Text(locales.StorageOpenCacheDir()).Style(s.NoWrap(true))
					})
			}
			ui.Button("").
				Label(locales.AboutOpenLogs()).
				OnClick(w.openLogsFolder).
				Style(s.Gap(6)).
				Children(func() {
					ui.Icon(iconFolder).Style(s.FontSize(14))
					ui.Text(locales.AboutOpenLogs()).Style(s.NoWrap(true))
				})
			ui.Spacer()
			ui.Button("").
				Label(locales.Refresh()).
				OnClick(refresh).
				Style(s.Gap(6)).
				Children(func() {
					ui.Icon(iconRefresh).Style(s.FontSize(14))
					ui.Text(locales.Refresh()).Style(s.NoWrap(true))
				})
		})
	})
}
