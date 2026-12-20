package hotkey

import (
	"bufio"
	"context"
	"errors"
	"os/exec"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

func TestPortalSetupError(t *testing.T) {
	for _, name := range []string{"ServiceUnknown", "NameHasNoOwner", "UnknownInterface", "UnknownProperty", "InvalidArgs"} {
		if got := portalSetupError(dbus.Error{Name: bus + ".Error." + name}); got != ErrUnsupported {
			t.Errorf("%s: %v", name, got)
		}
	}
	denied := dbus.Error{Name: bus + ".Error.AccessDenied"}
	if got, ok := errors.AsType[dbus.Error](portalSetupError(denied)); !ok || got.Name != denied.Name {
		t.Fatal("lost portal access error")
	}
}

func TestPortalSession(t *testing.T) {
	t.Run("assigned", func(t *testing.T) { testPortal(t, 2, 0, nil) })
	t.Run("canceled", func(t *testing.T) { testPortal(t, 2, 1, ErrCanceled) })
	t.Run("unbound", func(t *testing.T) { testPortal(t, 1, 0, ErrUnbound) })
}

func testPortal(t *testing.T, version, bindStatus uint32, wantErr error) {
	path, err := exec.LookPath("dbus-daemon")
	if err != nil {
		t.Skip("dbus-daemon not installed")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	bus := exec.CommandContext(ctx, path, "--session", "--nofork", "--print-address=1")
	out, err := bus.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := bus.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); _ = bus.Wait() }()
	scan := bufio.NewScanner(out)
	if !scan.Scan() {
		t.Fatalf("no private bus: %v", scan.Err())
	}
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", scan.Text())
	t.Setenv("WAYLAND_DISPLAY", "test")
	server, err := dbus.ConnectSessionBus()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = server.Close() }()
	if _, err := server.RequestName(desktop, dbus.NameFlagDoNotQueue); err != nil {
		t.Fatal(err)
	}
	const session = dbus.ObjectPath(desktopPath + "/session/test")
	type props = map[string]dbus.Variant
	respond := func(name string, status uint32, result props) (dbus.ObjectPath, *dbus.Error) {
		p := dbus.ObjectPath(desktopPath + "/request/" + name)
		if err := server.Emit(p, "org.freedesktop.portal.Request.Response", status, result); err != nil {
			return "", dbus.MakeFailedError(err)
		}
		return p, nil
	}
	get := func(string, string) (dbus.Variant, *dbus.Error) { return dbus.MakeVariant(version), nil }
	if err := server.ExportMethodTable(map[string]any{"Get": get}, desktopPath, "org.freedesktop.DBus.Properties"); err != nil {
		t.Fatal(err)
	}
	var items []shortcut
	if wantErr == nil {
		items = []shortcut{{shortcutID, props{"trigger_description": dbus.MakeVariant("F9")}}}
	}
	if err := server.ExportMethodTable(map[string]any{
		"CreateSession": func(props) (dbus.ObjectPath, *dbus.Error) {
			return respond("create", 0, props{"session_handle": dbus.MakeVariant(string(session))})
		},
		"BindShortcuts": func(handle dbus.ObjectPath, requested []shortcut, _ string, _ props) (dbus.ObjectPath, *dbus.Error) {
			if handle != session || len(requested) != 1 || requested[0].ID != "push-to-talk" || requested[0].Properties["description"].Value() != "PTT" {
				return "", dbus.MakeFailedError(errors.New("invalid shortcut request"))
			}
			return respond("bind", bindStatus, props{"shortcuts": dbus.MakeVariant(items)})
		},
		"ConfigureShortcuts": func(dbus.ObjectPath, string, props) *dbus.Error {
			if err := server.Emit(desktopPath, shortcuts+".ShortcutsChanged", session, []shortcut{}); err != nil {
				return dbus.MakeFailedError(err)
			}
			return nil
		},
	}, desktopPath, shortcuts); err != nil {
		t.Fatal(err)
	}
	events := make(chan string, 16)
	configure := make(chan struct{}, 1)
	l := Listener{Description: "PTT", Configure: configure,
		Ready: func(label string, canConfigure bool) {
			if !canConfigure {
				label = "unexpected version"
			}
			events <- label
		},
		Press: func() { events <- "press" }, Release: func() { events <- "release" }, Reset: func() { events <- "reset" },
	}
	if wantErr != nil {
		if err := l.Run(ctx); !errors.Is(err, wantErr) {
			t.Fatalf("got %v, want %v", err, wantErr)
		}
		if len(events) != 1 || <-events != "reset" {
			t.Fatal("failed binding should only reset the microphone")
		}
		return
	}
	done := make(chan error, 1)
	go func() { done <- l.Run(ctx) }()
	want := func(s string) {
		t.Helper()
		select {
		case e := <-events:
			if e != s {
				t.Fatalf("want %q, got %q", s, e)
			}
		case err := <-done:
			t.Fatalf("listener stopped: %v", err)
		case <-ctx.Done():
			t.Fatalf("missing %q", s)
		}
	}
	want("F9")
	for _, name := range []string{"Activated", "Activated", "Deactivated", "Activated"} {
		if err := server.Emit(desktopPath, shortcuts+"."+name, session, shortcutID, uint64(0), props{}); err != nil {
			t.Fatal(err)
		}
	}
	want("press")
	want("release")
	want("press")
	configure <- struct{}{}
	want("reset")
	want("reset")
	want("")
	if err := server.Emit(desktopPath, shortcuts+".Activated", session, shortcutID, uint64(0), props{}); err != nil {
		t.Fatal(err)
	}
	if err := server.Emit(session, "org.freedesktop.portal.Session.Closed", props{}); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("close: %v", err)
	}
	if len(events) != 1 || <-events != "reset" {
		t.Fatal("missing reset on session loss")
	}
}
