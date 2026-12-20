package hotkey

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xproto"
)

func TestX11Setup(t *testing.T) {
	packet := xproto.SetupInfo{
		Status: 1, VendorLen: 3, Vendor: "X11",
		PixmapFormatsLen: 1, PixmapFormats: []xproto.Format{{Depth: 24}},
		RootsLen: 1, Roots: []xproto.ScreenInfo{{Root: 1234}},
		BitmapFormatScanlineUnit: 32, BitmapFormatScanlinePad: 32,
		MinKeycode: 8, MaxKeycode: 255,
	}.Bytes()
	xgb.Put16(packet[6:], uint16((len(packet)-8)/4))
	got, err := readX11Setup(bytes.NewReader(packet))
	if err != nil || *got != (x11Setup{root: 1234, first: 8, count: 248}) {
		t.Fatalf("setup: %+v, %v", got, err)
	}
}

func TestX11SetupFailure(t *testing.T) {
	const reason = "Access denied"
	packet := append([]byte{0, byte(len(reason)), 11, 0, 0, 0, 4, 0}, reason+"\x00\x00\x00"...)
	if _, err := readX11Setup(bytes.NewReader(packet)); err == nil || !strings.Contains(err.Error(), reason) {
		t.Fatalf("missing server reason: %v", err)
	}
	if _, err := readX11Setup(bytes.NewReader(packet[:len(packet)-1])); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated reply: %v", err)
	}
	packet[1] = 255
	if _, err := readX11Setup(bytes.NewReader(packet)); err == nil {
		t.Fatal("accepted a reason longer than the packet")
	}
}
