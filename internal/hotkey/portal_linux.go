package hotkey

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/godbus/dbus/v5"

	"mygospeak/internal/errutil"
)

const (
	desktop     = "org.freedesktop.portal.Desktop"
	desktopPath = "/org/freedesktop/portal/desktop"
	shortcuts   = "org.freedesktop.portal.GlobalShortcuts"
	shortcutID  = "push-to-talk"
	bus         = "org.freedesktop.DBus"
)

type shortcut struct {
	ID         string
	Properties map[string]dbus.Variant
}

type shortcutPortal struct {
	obj     dbus.BusObject
	signals <-chan *dbus.Signal
	owner   string
	session dbus.ObjectPath
}

func (l *Listener) run(ctx context.Context) (err error) {
	if !Wayland() {
		return l.physical(ctx, listenX11)
	}
	// A private bus connection owns the session. Closing it also cancels
	// outstanding portal dialogs. Preserve the order of press/release pairs.
	conn, err := dbus.ConnectSessionBus(dbus.WithSignalHandler(dbus.NewSequentialSignalHandler()))
	if err != nil {
		return err
	}
	defer func() { err = errutil.Join(err, conn.Close()) }()
	obj := conn.Object(desktop, desktopPath)
	var version uint32
	if err := obj.CallWithContext(ctx, "org.freedesktop.DBus.Properties.Get", 0, shortcuts, "version").Store(&version); err != nil {
		return portalSetupError(err)
	}
	if version == 0 {
		return ErrUnsupported
	}
	signals := make(chan *dbus.Signal, 16)
	conn.Signal(signals)
	defer conn.RemoveSignal(signals)
	if err := conn.AddMatchSignalContext(ctx, dbus.WithMatchSender(desktop), dbus.WithMatchPathNamespace(desktopPath)); err != nil {
		return err
	}
	if err := conn.AddMatchSignalContext(ctx, dbus.WithMatchSender(bus), dbus.WithMatchMember("NameOwnerChanged"), dbus.WithMatchArg(0, desktop)); err != nil {
		return err
	}
	p := shortcutPortal{obj: obj, signals: signals}
	if err := conn.BusObject().CallWithContext(ctx, bus+".GetNameOwner", 0, desktop).Store(&p.owner); err != nil {
		return portalSetupError(err)
	}
	return p.bind(ctx, l, version >= 2)
}

func portalSetupError(err error) error {
	if e, ok := errors.AsType[dbus.Error](err); ok {
		switch e.Name {
		case bus + ".Error.ServiceUnknown", bus + ".Error.NameHasNoOwner",
			bus + ".Error.UnknownInterface", bus + ".Error.UnknownProperty", bus + ".Error.InvalidArgs":
			return ErrUnsupported
		}
	}
	return err
}

func (p *shortcutPortal) check(sig *dbus.Signal) error {
	if sig == nil {
		return dbus.ErrClosed
	}
	if sig.Sender == bus && sig.Name == bus+".NameOwnerChanged" {
		return ErrSessionClosed
	}
	if sig.Sender == p.owner && sig.Path == p.session && sig.Name == "org.freedesktop.portal.Session.Closed" {
		return ErrSessionClosed
	}
	return nil
}

func (p *shortcutPortal) request(ctx context.Context, method string, args ...any) (map[string]dbus.Variant, error) {
	var path dbus.ObjectPath
	if err := p.obj.CallWithContext(ctx, shortcuts+"."+method, 0, args...).Store(&path); err != nil {
		return nil, err
	}
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case sig := <-p.signals:
			if err := p.check(sig); err != nil {
				return nil, err
			}
			if sig.Sender != p.owner || sig.Name != "org.freedesktop.portal.Request.Response" || sig.Path != path {
				continue
			}
			var status uint32
			var result map[string]dbus.Variant
			if err := dbus.Store(sig.Body, &status, &result); err != nil {
				return nil, err
			}
			switch status {
			case 0:
				return result, nil
			case 1:
				return nil, ErrCanceled
			default:
				return nil, fmt.Errorf("GlobalShortcuts.%s: portal response %d", method, status)
			}
		}
	}
}

func (p *shortcutPortal) bind(ctx context.Context, l *Listener, configurable bool) error {
	result, err := p.request(ctx, "CreateSession", map[string]dbus.Variant{
		"session_handle_token": dbus.MakeVariant(fmt.Sprintf("ptt%d", time.Now().UnixNano())),
	})
	if err != nil {
		return err
	}
	handle, ok := result["session_handle"]
	if !ok {
		return errors.New("missing shortcut session handle")
	}
	if err := handle.Store(&p.session); err != nil {
		return err
	}
	if !p.session.IsValid() {
		return errors.New("invalid shortcut session handle")
	}
	items := []shortcut{{shortcutID, map[string]dbus.Variant{"description": dbus.MakeVariant(l.Description)}}}
	bound, err := p.request(ctx, "BindShortcuts", p.session, items, "", map[string]dbus.Variant{})
	if err != nil {
		return err
	}
	return p.listen(ctx, l, configurable, bound["shortcuts"].Value())
}

func (p *shortcutPortal) listen(ctx context.Context, l *Listener, configurable bool, initial any) error {
	var assigned bool
	update := func(data any) error {
		if data == nil {
			return ErrUnbound
		}
		var list []shortcut
		if err := dbus.Store([]any{data}, &list); err != nil {
			return err
		}
		assigned = false
		var label string
		for _, item := range list {
			if item.ID == shortcutID {
				assigned = true
				label, _ = item.Properties["trigger_description"].Value().(string)
			}
		}
		if !assigned && !configurable {
			return ErrUnbound
		}
		l.Ready(label, configurable)
		return nil
	}
	if err := update(initial); err != nil {
		return err
	}
	var configure <-chan struct{}
	if configurable {
		configure = l.Configure
	}
	var active bool
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-configure:
			active = false
			l.Reset()
			if err := p.obj.CallWithContext(ctx, shortcuts+".ConfigureShortcuts", 0, p.session, "", map[string]dbus.Variant{}).Err; err != nil {
				return err
			}
		case sig := <-p.signals:
			if err := p.check(sig); err != nil {
				return err
			}
			if sig.Sender != p.owner || sig.Path != desktopPath || len(sig.Body) < 2 || sig.Body[0] != p.session {
				continue
			}
			switch sig.Name {
			case shortcuts + ".ShortcutsChanged":
				active = false
				l.Reset()
				if err := update(sig.Body[1]); err != nil {
					return err
				}
			case shortcuts + ".Activated":
				if assigned && sig.Body[1] == shortcutID && !active {
					active = true
					l.Press()
				}
			case shortcuts + ".Deactivated":
				if sig.Body[1] == shortcutID && active {
					active = false
					l.Release()
				}
			}
		}
	}
}
