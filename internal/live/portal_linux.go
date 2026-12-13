package live

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/honeybbq/teamspeak-go/stream"
)

func pickPortal(ctx context.Context, src Source) (selected Source, release func(), err error) {
	conn, err := dbus.ConnectSessionBus()
	if err != nil {
		return src, nil, err
	}
	defer func() {
		if release == nil {
			conn.Close()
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
	defer conn.RemoveSignal(signals)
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
					return nil, errors.New("系统选择器已关闭")
				}
				if msg.Path != path {
					continue
				}
				var status uint32
				var data map[string]dbus.Variant
				if err := dbus.Store(msg.Body, &status, &data); err != nil {
					return nil, err
				}
				if status != 0 {
					return nil, context.Canceled
				}
				return data, nil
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
	if err = dbus.Store([]any{result["streams"].Value()}, &nodes); err != nil || len(nodes) == 0 {
		return src, nil, errors.New("系统未返回共享来源")
	}
	if actual, ok := nodes[0].Properties["source_type"].Value().(uint32); ok && actual != kind {
		if actual == 1 {
			return src, nil, errors.New("系统选择器返回了整个屏幕，请改用支持窗口选择的系统选择器，或在“屏幕”中共享")
		}
		return src, nil, errors.New("系统返回的共享来源与选择的类型不符")
	}
	src.open = func(ctx context.Context) (string, func(), error) {
		var fd dbus.UnixFD
		if err := obj.CallWithContext(ctx, iface+"OpenPipeWireRemote", 0, path, map[string]dbus.Variant{}).Store(&fd); err != nil {
			return "", nil, err
		}
		file := os.NewFile(uintptr(fd), "screen share")
		// Without a fixed pixel aspect ratio PipeWire can negotiate 1/INT_MAX with videoscale.
		return fmt.Sprintf("pipewiresrc name=portal fd=%d path=%d do-timestamp=true keepalive-time=33 min-buffers=3 max-buffers=4 ! video/x-raw,pixel-aspect-ratio=1/1 ! videoconvert", fd, nodes[0].ID), func() { file.Close() }, nil
	}
	src.Name = "屏幕共享"
	if src.Kind == stream.SourceWindow {
		src.Name = "窗口共享"
	}
	src.Pick = nil
	return src, func() { conn.Close() }, nil
}
