package hotkey

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xproto"

	"mygospeak/internal/errutil"
)

const (
	x11Reply              = 1
	x11QueryExtension     = 98
	x11GetKeyboardMapping = 101
	x11HeaderSize         = 32
	x11MaxPacketWords     = 65535
	x11KeyCount           = 256

	xiSelectEvents     = 46
	xiQueryVersion     = 47
	xiAllDevices       = 0
	xiAllMasterDevices = 1
	xiHierarchyChanged = 11
	xiRawKeyPress      = 13
	xiRawKeyRelease    = 14
	xiRawButtonPress   = 15
	xiRawButtonRelease = 16
	xiKeyRepeat        = 1 << 16
)

func listenX11(ctx context.Context, emit func(Key, bool), ready func()) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	display, _, _ := strings.Cut(strings.TrimPrefix(os.Getenv("DISPLAY"), "unix"), ".")
	number, ok := strings.CutPrefix(display, ":")
	if _, err := strconv.ParseUint(number, 10, 16); !ok || err != nil {
		return errors.New("expected a local X11 display")
	}
	path := "/tmp/.X11-unix/X" + number

	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", "@"+path)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		conn, err = dialer.DialContext(ctx, "unix", path)
		if err != nil {
			return err
		}
	}
	closed := make(chan error, 1)
	stop := context.AfterFunc(ctx, func() { closed <- conn.Close() })
	defer func() {
		if stop() {
			err = errutil.Join(err, conn.Close())
			return
		}
		if errors.Is(err, net.ErrClosed) {
			err = ctx.Err()
		}
		err = errutil.Join(err, <-closed)
	}()

	reader := bufio.NewReader(conn)
	opcode, keys, err := startXI2(conn, reader, number)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	ready()
	var packet [x11HeaderSize]byte
	var held [2 * x11KeyCount]bool
	for ctx.Err() == nil {
		size, err := readX11Header(reader, &packet)
		if err != nil {
			return err
		}
		if _, err := reader.Discard(size); err != nil {
			return err
		}
		if packet[0] != xproto.GeGeneric || packet[1] != opcode || ctx.Err() != nil {
			continue
		}
		kind := xgb.Get16(packet[8:])
		detail := xgb.Get32(packet[16:])
		var key Key
		switch kind {
		case xiHierarchyChanged:
			clear(held[:])
			emit(Key{}, false)
			continue
		case xiRawKeyPress, xiRawKeyRelease:
			if detail >= x11KeyCount || xgb.Get32(packet[24:])&xiKeyRepeat != 0 {
				continue
			}
			key = keys[detail]
		case xiRawButtonPress, xiRawButtonRelease:
			button := uint32(3)
			if detail >= 8 && detail < x11KeyCount {
				button = detail - 4
			} else if detail != xproto.ButtonIndex2 {
				continue
			}
			key = Key{Code: x11KeyCount + detail, Name: fmt.Sprintf("Mouse%d", button)}
		default:
			continue
		}
		down := kind == xiRawKeyPress || kind == xiRawButtonPress
		if key.Code != 0 && held[key.Code] != down {
			held[key.Code] = down
			emit(key, down)
		}
	}
	return ctx.Err()
}

// xgb reads only the fixed header of GenericEvents. XI2 needs a dedicated stream.
func readX11Header(r io.Reader, packet *[x11HeaderSize]byte) (int, error) {
	if _, err := io.ReadFull(r, packet[:]); err != nil {
		return 0, err
	}
	switch packet[0] & 0x7f {
	case 0:
		return 0, fmt.Errorf("X11 error %d (request %d.%d)", packet[1], packet[10], xgb.Get16(packet[8:]))
	case x11Reply, xproto.GeGeneric:
		words := xgb.Get32(packet[4:])
		if words > x11MaxPacketWords {
			return 0, errors.New("oversized X11 packet")
		}
		return 4 * int(words), nil
	}
	return 0, nil
}

func readX11Reply(r *bufio.Reader, sequence uint16) ([]byte, error) {
	var packet [x11HeaderSize]byte
	for {
		size, err := readX11Header(r, &packet)
		if err != nil {
			return nil, err
		}
		if packet[0] != x11Reply {
			if _, err := r.Discard(size); err != nil {
				return nil, err
			}
			continue
		}
		if xgb.Get16(packet[2:]) != sequence {
			return nil, errors.New("unexpected X11 reply sequence")
		}
		reply := append(packet[:], make([]byte, size)...)
		_, err = io.ReadFull(r, reply[len(packet):])
		return reply, err
	}
}

type x11Setup struct {
	root         uint32
	first, count byte
}

func readX11Setup(r io.Reader) (*x11Setup, error) {
	var header [8]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return nil, err
	}
	size := 4 * int(xgb.Get16(header[6:]))
	packet := append(header[:], make([]byte, size)...)
	if _, err := io.ReadFull(r, packet[len(header):]); err != nil {
		return nil, err
	}
	switch header[0] {
	case 0:
		if xgb.Pad(int(header[1])) != size {
			return nil, errors.New("invalid X11 setup failure length")
		}
		var failed xproto.SetupFailed
		xproto.SetupFailedRead(packet, &failed)
		return nil, fmt.Errorf("X11 setup failed: %s", failed.Reason)
	case 2:
		var auth xproto.SetupAuthenticate
		xproto.SetupAuthenticateRead(packet, &auth)
		return nil, fmt.Errorf("X11 authentication required: %s", strings.TrimRight(auth.Reason, "\x00"))
	case 1:
		if len(packet) < 40 || packet[28] == 0 {
			return nil, errors.New("invalid X11 setup")
		}
		// Skip the padded vendor string and pixmap formats to reach the first root.
		root := 40 + xgb.Pad(int(xgb.Get16(packet[24:]))) + 8*int(packet[29])
		first, last := packet[34], packet[35]
		if root+4 > len(packet) || first < 8 || first > last {
			return nil, errors.New("invalid X11 root or keycode range")
		}
		return &x11Setup{root: xgb.Get32(packet[root:]), first: first, count: last - first + 1}, nil
	default:
		return nil, fmt.Errorf("unknown X11 setup status %d", header[0])
	}
}

func startXI2(w io.Writer, r *bufio.Reader, number string) (byte, *[x11KeyCount]Key, error) {
	setup := xproto.SetupRequest{ByteOrder: 'l', ProtocolMajorVersion: 11}
	if err := x11Authority(number, &setup); err != nil {
		return 0, nil, err
	}
	if _, err := w.Write(setup.Bytes()); err != nil {
		return 0, nil, err
	}
	info, err := readX11Setup(r)
	if err != nil {
		return 0, nil, err
	}
	const extension = "XInputExtension"
	query := make([]byte, 8+xgb.Pad(len(extension)))
	query[0] = x11QueryExtension
	xgb.Put16(query[2:], uint16(len(query)/4))
	xgb.Put16(query[4:], uint16(len(extension)))
	copy(query[8:], extension)
	if _, err := w.Write(query); err != nil {
		return 0, nil, err
	}
	reply, err := readX11Reply(r, 1)
	if err != nil {
		return 0, nil, err
	}
	if reply[8] == 0 {
		return 0, nil, errors.New("XInput extension unavailable")
	}
	op := reply[9]
	first, count := info.first, info.count
	// Select raw events on master devices only to avoid duplicates.
	// GetKeyboardMapping acts as a barrier for the void selection request.
	requests := []byte{
		op, xiQueryVersion, 2, 0, 2, 0, 1, 0,
		op, xiSelectEvents, 7, 0, 0, 0, 0, 0, 2, 0, 0, 0,
		xiAllMasterDevices, 0, 1, 0, 0, 0, 0, 0,
		xiAllDevices, 0, 1, 0, 0, 0, 0, 0,
		x11GetKeyboardMapping, 0, 2, 0, first, count, 0, 0,
	}
	xgb.Put32(requests[12:], info.root)
	xgb.Put32(requests[24:], 1<<xiRawKeyPress|1<<xiRawKeyRelease|1<<xiRawButtonPress|1<<xiRawButtonRelease)
	xgb.Put32(requests[32:], 1<<xiHierarchyChanged)
	if _, err := w.Write(requests); err != nil {
		return 0, nil, err
	}
	version, err := readX11Reply(r, 2)
	if err != nil {
		return 0, nil, err
	}
	if xgb.Get16(version[8:]) != 2 || xgb.Get16(version[10:]) < 1 {
		return 0, nil, errors.New("XInput 2.1 required for raw events during grabs")
	}
	mapping, err := readX11Reply(r, 4)
	if err != nil {
		return 0, nil, err
	}
	stride := 4 * int(mapping[1])
	symbols := mapping[x11HeaderSize:]
	if stride == 0 || len(symbols) != stride*int(count) {
		return 0, nil, errors.New("invalid X11 keyboard mapping")
	}
	keys := new([x11KeyCount]Key)
	for i := range int(count) {
		code := int(first) + i
		keys[code] = x11Key(uint32(code), xgb.Get32(symbols[i*stride:]))
	}
	return op, keys, nil
}

func x11Authority(number string, setup *xproto.SetupRequest) error {
	path := os.Getenv("XAUTHORITY")
	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		path = filepath.Join(home, ".Xauthority")
	}
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	host, err := os.Hostname()
	if err != nil {
		return err
	}
	r := bufio.NewReader(file)
	for {
		var family uint16
		if err := binary.Read(r, binary.BigEndian, &family); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		var fields [4]string
		for i := range fields {
			var size uint16
			if err := binary.Read(r, binary.BigEndian, &size); err != nil {
				return err
			}
			data := make([]byte, size)
			if _, err := io.ReadFull(r, data); err != nil {
				return err
			}
			fields[i] = string(data)
		}
		const familyWild, familyLocal = 65535, 256
		if (family == familyWild || family == familyLocal && fields[0] == host) &&
			(fields[1] == "" || fields[1] == number) && fields[2] == "MIT-MAGIC-COOKIE-1" {
			setup.AuthorizationProtocolName = fields[2]
			setup.AuthorizationProtocolNameLen = uint16(len(fields[2]))
			setup.AuthorizationProtocolData = fields[3]
			setup.AuthorizationProtocolDataLen = uint16(len(fields[3]))
			return nil
		}
	}
}

func x11Key(code, sym uint32) Key {
	key := Key{Code: code}
	switch sym {
	case 0xffe1, 0xffe2:
		key.Name, key.Mod = "Shift", ModShift
	case 0xffe3, 0xffe4:
		key.Name, key.Mod = "Ctrl", ModCtrl
	case 0xffe9, 0xffea, 0xfe03:
		key.Name, key.Mod = "Alt", ModAlt
	case 0xffe7, 0xffe8, 0xffeb, 0xffec:
		key.Name, key.Mod = "Super", ModSuper
	}
	switch {
	case key.Mod != 0:
		if sym%2 == 0 || sym == 0xfe03 {
			key.Name = "Right " + key.Name
		} else {
			key.Name = "Left " + key.Name
		}
	case sym >= '!' && sym <= '~':
		key.Name = strings.ToUpper(string(rune(sym)))
	case sym >= 0xffbe && sym <= 0xffe0:
		key.Name = fmt.Sprintf("F%d", sym-0xffbd)
	default:
		key.Name = x11Names[sym]
		if key.Name == "" {
			key.Name = fmt.Sprintf("Key%d", code)
		}
	}
	return key
}

var x11Names = map[uint32]string{
	0x20: "Space", 0xff08: "Backspace", 0xff09: "Tab", 0xff0d: "Enter", 0xff13: "Pause",
	0xff14: "Scroll Lock", 0xff1b: "Esc", 0xff50: "Home", 0xff51: "Left", 0xff52: "Up",
	0xff53: "Right", 0xff54: "Down", 0xff55: "Page Up", 0xff56: "Page Down", 0xff57: "End",
	0xff61: "Print Screen", 0xff63: "Insert", 0xff67: "Menu", 0xff7f: "Num Lock",
	0xff8d: "Num Enter", 0xffe5: "Caps Lock", 0xffff: "Delete",
}
