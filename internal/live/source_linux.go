package live

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/honeybbq/teamspeak-go/stream"
	"github.com/jezek/xgb"
	"github.com/jezek/xgb/randr"
	"github.com/jezek/xgb/xproto"

	"mygospeak/locales"
)

func platformSources(kind stream.Source) ([]Source, error) {
	var out []Source
	if kind == stream.SourceCamera {
		devices, _ := filepath.Glob("/dev/video[0-9]*")
		for _, dev := range devices {
			name, _ := os.ReadFile("/sys/class/video4linux/" + filepath.Base(dev) + "/name")
			out = append(out, Source{
				Kind:    kind,
				Name:    strings.TrimSpace(string(name)) + " · " + filepath.Base(dev),
				CapKind: "v4l2",
				Target:  dev,
			})
		}
		return out, nil
	}
	if os.Getenv("WAYLAND_DISPLAY") != "" {
		return []Source{{Kind: kind, Name: locales.SystemPicker(), Pick: pickPortal}}, nil
	}
	conn, err := xgb.NewConn()
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	root := xproto.Setup(conn).DefaultScreen(conn).Root
	if kind == stream.SourceScreen {
		if randr.Init(conn) == nil {
			if result, err := randr.GetMonitors(conn, root, true).Reply(); err == nil {
				for i, m := range result.Monitors {
					out = append(out, Source{
						Kind:    kind,
						Name:    locales.ScreenNumber(i + 1),
						CapKind: "x11_screen",
						Target:  fmt.Sprintf("%d,%d,%d,%d", int(m.X), int(m.Y), int(m.Width), int(m.Height)),
					})
				}
			}
		}
		if len(out) == 0 {
			out = append(out, Source{Kind: kind, Name: locales.Screen(), CapKind: "x11_screen", Target: ""})
		}
		return out, nil
	}
	property := func(w xproto.Window, key string) []byte {
		a, err := xproto.InternAtom(conn, true, uint16(len(key)), key).Reply()
		if err != nil || a.Atom == 0 {
			return nil
		}
		v, err := xproto.GetProperty(conn, false, w, a.Atom, xproto.AtomAny, 0, 4096).Reply()
		if err != nil {
			return nil
		}
		return v.Value
	}
	var windows []xproto.Window
	for entries := property(root, "_NET_CLIENT_LIST"); len(entries) >= 4; entries = entries[4:] {
		windows = append(windows, xproto.Window(xgb.Get32(entries)))
	}
	if len(windows) == 0 {
		tree, err := xproto.QueryTree(conn, root).Reply()
		if err != nil {
			return nil, err
		}
		windows = tree.Children
	}
	for _, id := range windows {
		var pid uint32
		if data := property(id, "_NET_WM_PID"); len(data) >= 4 {
			pid = xgb.Get32(data)
		}
		name := property(id, "_NET_WM_NAME")
		if len(name) == 0 {
			name = property(id, "WM_NAME")
		}
		if pid == uint32(os.Getpid()) || len(name) == 0 {
			continue
		}
		attr, err := xproto.GetWindowAttributes(conn, id).Reply()
		if err != nil || attr.OverrideRedirect || attr.Class == xproto.WindowClassInputOnly {
			continue
		}
		out = append(out, Source{
			Kind:      kind,
			Name:      strings.ToValidUTF8(strings.TrimRight(string(name), "\x00"), ""),
			PID:       pid,
			CapKind:   "x11_window",
			Target:    fmt.Sprintf("%d", id),
			Minimized: attr.MapState != xproto.MapStateViewable,
		})
	}
	return out, nil
}
