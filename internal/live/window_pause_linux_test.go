package live

import (
	"os"
	"strconv"
	"testing"

	"github.com/egoist/mygo/native"
	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xproto"

	"mygospeak/internal/liveengine"
)

func TestX11RejectsReusedWindowID(t *testing.T) {
	if os.Getenv("DISPLAY") == "" {
		t.Skip("requires an X server (run under xvfb-run)")
	}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	conn, err := xgb.NewConn()
	check(err)
	defer conn.Close()
	screen := xproto.Setup(conn).DefaultScreen(conn)
	id, err := xproto.NewWindowId(conn)
	check(err)
	create := func() {
		check(xproto.CreateWindowChecked(conn, screen.RootDepth, id, screen.Root, 0, 0, 32, 32, 0,
			xproto.WindowClassInputOutput, screen.RootVisual, 0, nil).Check())
	}
	create()
	eng, err := liveengine.NewEngine()
	check(err)
	defer func() { check(eng.Close()) }()
	cap, err := openCapture(eng, "x11_window", strconv.Itoa(int(id)), false, 30, 360)
	check(err)
	defer func() { check(cap.Close()) }()
	var buf *native.Buffer
	frame, err := captureNextInto(cap, 1, &buf)
	check(err)
	if frame.PauseReason != "unavailable" {
		t.Fatalf("unmapped window: %+v", frame)
	}
	check(xproto.DestroyWindowChecked(conn, id).Check())
	create()
	for range 2 {
		if _, err := captureNextInto(cap, 1, &buf); err == nil {
			t.Fatal("capture followed a replacement window with the same XID")
		}
	}
}
