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
)

func Sources(kind stream.Source) ([]Source, error) {
	if err := load(); err != nil {
		return nil, err
	}
	var out []Source
	if kind == stream.SourceCamera {
		devices, _ := filepath.Glob("/dev/video[0-9]*")
		for _, dev := range devices {
			name, _ := os.ReadFile("/sys/class/video4linux/" + filepath.Base(dev) + "/name")
			out = append(out, Source{Kind: kind, Name: strings.TrimSpace(string(name)) + " · " + filepath.Base(dev), input: "v4l2src device=" + dev + " ! decodebin"})
		}
		return out, nil
	}
	if os.Getenv("WAYLAND_DISPLAY") != "" {
		return []Source{{Kind: kind, Name: "使用系统选择器", Portal: true, Pick: pickPortal}}, nil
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
					x, y := int(m.X), int(m.Y)
					out = append(out, Source{Kind: kind, Name: fmt.Sprintf("屏幕 %d", i+1), input: fmt.Sprintf("ximagesrc use-damage=false startx=%d starty=%d endx=%d endy=%d", x, y, x+int(m.Width)-1, y+int(m.Height)-1)})
				}
			}
		}
		if len(out) == 0 {
			out = append(out, Source{Kind: kind, Name: "屏幕", input: "ximagesrc use-damage=false"})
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
	for entries := property(root, "_NET_CLIENT_LIST"); len(entries) >= 4; entries = entries[4:] {
		id := xproto.Window(xgb.Get32(entries))
		pid := property(id, "_NET_WM_PID")
		name := property(id, "_NET_WM_NAME")
		if len(name) == 0 {
			name = property(id, "WM_NAME")
		}
		if len(pid) < 4 || xgb.Get32(pid) == uint32(os.Getpid()) || len(name) == 0 {
			continue
		}
		attr, err := xproto.GetWindowAttributes(conn, id).Reply()
		if err != nil {
			continue
		}
		out = append(out, Source{Kind: kind, Name: strings.ToValidUTF8(strings.TrimRight(string(name), "\x00"), ""), PID: xgb.Get32(pid), Minimized: attr.MapState != xproto.MapStateViewable, input: fmt.Sprintf("ximagesrc use-damage=false xid=%d", id)})
	}
	return out, nil
}
