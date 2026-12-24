package live

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/honeybbq/teamspeak-go/stream"

	"mygospeak/locales"
)

func pickPortal(ctx context.Context, src Source) (selected Source, release func(), err error) {
	conn, err := dbus.ConnectSessionBus()
	if err != nil {
		return src, nil, err
	}
	defer func() {
		if release == nil {
			_ = conn.Close()
		}
	}()
	const desktop = "org.freedesktop.portal.Desktop"
	const iface = "org.freedesktop.portal.ScreenCast."
	obj := conn.Object(desktop, "/org/freedesktop/portal/desktop")
	if err = conn.AddMatchSignal(dbus.WithMatchInterface("org.freedesktop.portal.Request"), dbus.WithMatchMember("Response")); err != nil {
		return src, nil, err
	}
	signals := make(chan *dbus.Signal, 8)
	conn.Signal(signals)
	var sessionPath dbus.ObjectPath
	request := func(method string, args ...any) (map[string]dbus.Variant, error) {
		var path dbus.ObjectPath
		if err := obj.CallWithContext(ctx, iface+method, 0, args...).Store(&path); err != nil {
			return nil, err
		}
		for {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case msg := <-signals:
				if msg == nil {
					return nil, ErrPickerClosed
				}
				if msg.Path == sessionPath && msg.Name == "org.freedesktop.portal.Session.Closed" {
					return nil, ErrPortalClosed
				}
				if msg.Path != path {
					continue
				}
				var status uint32
				var data map[string]dbus.Variant
				if err := dbus.Store(msg.Body, &status, &data); err != nil {
					return nil, err
				}
				switch status {
				case 0:
					return data, nil
				case 1:
					return nil, context.Canceled
				default:
					return nil, fmt.Errorf("ScreenCast.%s: portal response %d", method, status)
				}
			}
		}
	}
	session, err := request("CreateSession", map[string]dbus.Variant{"session_handle_token": dbus.MakeVariant(fmt.Sprintf("mgs%d", time.Now().UnixNano()))})
	if err != nil {
		return src, nil, err
	}
	path := dbus.ObjectPath(session["session_handle"].String())
	if handle, ok := session["session_handle"].Value().(string); ok {
		path = dbus.ObjectPath(handle)
	}
	sessionPath = path
	if err = conn.AddMatchSignalContext(ctx, dbus.WithMatchSender(desktop), dbus.WithMatchObjectPath(path), dbus.WithMatchInterface("org.freedesktop.portal.Session"), dbus.WithMatchMember("Closed")); err != nil {
		return src, nil, err
	}
	kind := uint32(1)
	if src.Kind == stream.SourceWindow {
		kind = 2
	}
	options := map[string]dbus.Variant{"types": dbus.MakeVariant(kind)}
	var modes uint32
	const embeddedCursor uint32 = 2
	if obj.StoreProperty(iface+"AvailableCursorModes", &modes) == nil && modes&embeddedCursor != 0 {
		options["cursor_mode"] = dbus.MakeVariant(embeddedCursor)
	}
	if _, err = request("SelectSources", path, options); err != nil {
		return src, nil, err
	}
	result, err := request("Start", path, "", map[string]dbus.Variant{})
	if err != nil {
		return src, nil, err
	}
	var nodes []struct {
		ID         uint32
		Properties map[string]dbus.Variant
	}
	if err = dbus.Store([]any{result["streams"].Value()}, &nodes); err != nil {
		return src, nil, err
	}
	if len(nodes) == 0 {
		return src, nil, ErrNoShareSource
	}
	if actual, ok := nodes[0].Properties["source_type"].Value().(uint32); ok && actual != kind {
		if actual == 1 {
			return src, nil, ErrScreenInstead
		}
		return src, nil, ErrWrongSource
	}
	nodeID := fmt.Sprintf("%d", nodes[0].ID)
	src.CapKind = "pipewire"
	src.Target = nodeID
	src.openFD = func(ctx context.Context) (*os.File, string, error) {
		var fd dbus.UnixFD
		if err := obj.CallWithContext(ctx, iface+"OpenPipeWireRemote", 0, path, map[string]dbus.Variant{}).Store(&fd); err != nil {
			return nil, "", err
		}
		return os.NewFile(uintptr(fd), "pipewire-remote"), nodeID, nil
	}
	src.Name = locales.ScreenShare()
	if src.Kind == stream.SourceWindow {
		src.Name = locales.WindowShare()
	}
	src.Pick = nil
	closed := make(chan struct{})
	src.closed = closed
	go func() {
		defer close(closed)
		for msg := range signals {
			if msg.Path == path && msg.Name == "org.freedesktop.portal.Session.Closed" {
				return
			}
		}
	}()
	return src, func() { _ = conn.Close() }, nil
}
