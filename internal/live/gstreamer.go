// Package live connects TeamSpeak's P2P signalling to WebRTC and native media pipelines.
package live

import (
	"context"
	"errors"
	"fmt"
	"image"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
)

// Load the desktop runtime on first use. No video libraries or devices are
// initialized by a voice-only session.
var gst struct {
	hasCaps      func(uintptr) int32
	currentCaps  func(uintptr) uintptr
	capsText     func(uintptr) *byte
	capsUnref    func(uintptr)
	newEOS       func() uintptr
	sendEvent    func(uintptr, uintptr) int32
	forceKeyUnit func(uint64, int32, uint32) uintptr
	pushEvent    func(uintptr, uintptr) int32
	preroll      func(uintptr, uint64) uintptr
	staticPad    func(uintptr, string) uintptr
	addProbe     func(uintptr, uint32, uintptr, uintptr, uintptr) uintptr
	probeEvent   func(uintptr) uintptr
	probeQuery   func(uintptr) uintptr
	queryStruct  func(uintptr) uintptr
	hasName      func(uintptr, string) int32
	parseLatency func(uintptr, *int32, *uint64, *uint64)
	setLatency   func(uintptr, int32, uint64, uint64)
	eventNamed   func(uintptr, string) int32
	eventCaps    func(uintptr, *uintptr)
	initCheck    func(uintptr, uintptr, **gError) int32
	parse        func(string, **gError) uintptr
	freeError    func(*gError)
	parseError   func(uintptr, **gError, **byte)
	free         func(*byte)
	find         func(string) uintptr
	lookup       func(uintptr, string) uintptr
	state        func(uintptr, int32) int32
	set          func(uintptr, string, string)
	unref        func(uintptr)
	sampleUnref  func(uintptr)
	sampleBuffer func(uintptr) uintptr
	sampleCaps   func(uintptr) uintptr
	structure    func(uintptr, uint32) uintptr
	getInt       func(uintptr, string, *int32) int32
	size         func(uintptr) uintptr
	extract      func(uintptr, uintptr, []byte, uintptr) uintptr
	alloc        func(uintptr, uintptr, uintptr) uintptr
	fill         func(uintptr, uintptr, []byte, uintptr) uintptr
	push         func(uintptr, uintptr) int32
	pushSample   func(uintptr, uintptr) int32
	pull         func(uintptr, uint64) uintptr
	eos          func(uintptr) int32
	bus          func(uintptr) uintptr
	pop          func(uintptr, uint64, uint32) uintptr
	msgUnref     func(uintptr)
}

var load = sync.OnceValue(func() error {
	for _, lib := range []struct {
		name    string
		symbols map[string]any
	}{
		{"glib-2.0", map[string]any{"g_error_free": &gst.freeError, "g_free": &gst.free}},
		{"gstreamer-1.0", map[string]any{
			"gst_pad_has_current_caps": &gst.hasCaps, "gst_pad_get_current_caps": &gst.currentCaps,
			"gst_caps_to_string": &gst.capsText, "gst_caps_unref": &gst.capsUnref,
			"gst_event_new_eos": &gst.newEOS, "gst_element_send_event": &gst.sendEvent,
			"gst_pad_push_event":         &gst.pushEvent,
			"gst_element_get_static_pad": &gst.staticPad, "gst_pad_add_probe": &gst.addProbe,
			"gst_pad_probe_info_get_query": &gst.probeQuery, "gst_query_get_structure": &gst.queryStruct, "gst_structure_has_name": &gst.hasName,
			"gst_query_parse_latency": &gst.parseLatency, "gst_query_set_latency": &gst.setLatency,
			"gst_pad_probe_info_get_event": &gst.probeEvent, "gst_event_has_name": &gst.eventNamed, "gst_event_parse_caps": &gst.eventCaps,
			"gst_init_check": &gst.initCheck, "gst_parse_launch": &gst.parse, "gst_element_factory_find": &gst.find,
			"gst_bin_get_by_name": &gst.lookup, "gst_element_set_state": &gst.state, "gst_util_set_object_arg": &gst.set,
			"gst_object_unref": &gst.unref, "gst_sample_unref": &gst.sampleUnref, "gst_sample_get_buffer": &gst.sampleBuffer,
			"gst_sample_get_caps": &gst.sampleCaps, "gst_caps_get_structure": &gst.structure, "gst_structure_get_int": &gst.getInt,
			"gst_buffer_get_size": &gst.size, "gst_buffer_extract": &gst.extract, "gst_buffer_new_allocate": &gst.alloc, "gst_buffer_fill": &gst.fill,
			"gst_element_get_bus": &gst.bus, "gst_bus_timed_pop_filtered": &gst.pop, "gst_message_unref": &gst.msgUnref, "gst_message_parse_error": &gst.parseError,
		}},
		{"gstvideo-1.0", map[string]any{"gst_video_event_new_upstream_force_key_unit": &gst.forceKeyUnit}},
		{"gstapp-1.0", map[string]any{"gst_app_sink_try_pull_preroll": &gst.preroll, "gst_app_src_push_buffer": &gst.push, "gst_app_src_push_sample": &gst.pushSample, "gst_app_sink_try_pull_sample": &gst.pull, "gst_app_sink_is_eos": &gst.eos}},
	} {
		handle, err := openLibrary(lib.name)
		if err != nil {
			return fmt.Errorf("无法加载 GStreamer，请安装完整的 64 位运行库 (%s)：%w", lib.name, err)
		}
		for name, fn := range lib.symbols {
			addr, err := findSymbol(handle, name)
			if err != nil {
				return fmt.Errorf("GStreamer 缺少 %s：%w", name, err)
			}
			purego.RegisterFunc(fn, addr)
		}
	}
	var failure *gError
	if gst.initCheck(0, 0, &failure) == 0 {
		return failure.take("GStreamer 初始化失败")
	}
	return nil
})

// GLib owns both the message and its terminating NUL until g_error_free.
type gError struct {
	domain  uint32
	code    int32
	message *byte
}

func nativeText(p *byte) string {
	if p == nil {
		return ""
	}
	n := 0
	for *(*byte)(unsafe.Add(unsafe.Pointer(p), n)) != 0 {
		n++
	}
	return string(unsafe.Slice(p, n))
}

func (e *gError) take(stage string) error {
	if e == nil {
		return errors.New(stage)
	}
	defer gst.freeError(e)
	return fmt.Errorf("%s (domain=%d code=%d): %s", stage, e.domain, e.code, nativeText(e.message))
}

func available(name string) bool {
	f := gst.find(name)
	if f == 0 {
		return false
	}
	gst.unref(f)
	return true
}

type pipeline struct {
	root, bus, frames, gate, packets, input, raw uintptr
	capture                                      context.Context
	stopCapture                                  func()
}

// PipeWire publishes caps before it reports a live stream. VA encoders query
// latency during caps negotiation and otherwise buffer four extra frames.
var portalLatency = purego.NewCallback(func(_ uintptr, info uintptr, _ uintptr) uintptr {
	const probeOK = 1
	query := gst.probeQuery(info)
	if st := gst.queryStruct(query); st != 0 && gst.hasName(st, "GstQueryLatency") != 0 {
		var live int32
		var minLatency, maxLatency uint64
		gst.parseLatency(query, &live, &minLatency, &maxLatency)
		if live == 0 {
			gst.setLatency(query, 1, minLatency, maxLatency)
		}
	}
	return probeOK
})

// The 4:2:0 encoder needs even dimensions. Adjust only the border on caps
// changes, including when a shared window is resized during a broadcast.
var padVideo = purego.NewCallback(func(_ uintptr, info uintptr, box uintptr) uintptr {
	const probeOK = 1
	event := gst.probeEvent(info)
	if event == 0 || gst.eventNamed(event, "GstEventCaps") == 0 {
		return probeOK
	}
	var caps uintptr
	gst.eventCaps(event, &caps)
	st := gst.structure(caps, 0)
	var width, height int32
	gst.getInt(st, "width", &width)
	gst.getInt(st, "height", &height)
	gst.set(box, "right", fmt.Sprint(-(width % 2)))
	gst.set(box, "bottom", fmt.Sprint(-(height % 2)))
	return probeOK
})

func startPipeline(spec string) (*pipeline, error) {
	if err := load(); err != nil {
		return nil, err
	}
	var failure *gError
	root := gst.parse(spec, &failure)
	if failure != nil || root == 0 {
		if root != 0 {
			gst.unref(root)
		}
		return nil, failure.take("无法创建媒体管线，请检查采集和编解码插件")
	}
	p := &pipeline{root: root, bus: gst.bus(root), frames: gst.lookup(root, "frames"), gate: gst.lookup(root, "preview"), packets: gst.lookup(root, "packets"), input: gst.lookup(root, "input"), raw: gst.lookup(root, "raw")}
	if portal := gst.lookup(root, "portal"); portal != 0 {
		// Keep the pipeline clock running when the compositor stops sending frames.
		// Older PipeWire plugins ignore this optional property.
		gst.set(portal, "provide-clock", "false")
		// Recycle PipeWire buffers on the capture thread. Returning them from
		// downstream queues can deadlock keepalive in PipeWire 1.6 (issue #5507).
		gst.set(portal, "use-bufferpool", "false")
		const queryUpstream, pull = 1 << 10, 1 << 13
		pad := gst.staticPad(portal, "src")
		gst.addProbe(pad, queryUpstream|pull, portalLatency, 0, 0)
		gst.unref(pad)
		gst.unref(portal)
	}
	if box := gst.lookup(root, "alignment"); box != 0 {
		const downstreamEvent = 1 << 6
		pad := gst.staticPad(box, "sink")
		gst.addProbe(pad, downstreamEvent, padVideo, box, 0)
		gst.unref(pad)
		gst.unref(box)
	}
	if gst.state(root, 4) == 0 {
		err := p.failure()
		p.close()
		if err == nil {
			err = errors.New("无法启动媒体设备或编解码器")
		}
		return nil, err
	}
	return p, nil
}

func (p *pipeline) logCapture(log DebugLog) {
	if log == nil {
		return
	}
	split := gst.lookup(p.root, "split")
	defer gst.unref(split)
	pad := gst.staticPad(split, "sink")
	defer gst.unref(pad)
	if caps := gst.currentCaps(pad); caps != 0 {
		defer gst.capsUnref(caps)
		text := gst.capsText(caps)
		defer gst.free(text)
		log.printf("capture negotiated %s", nativeText(text))
	}
}

func (p *pipeline) close() {
	if p.stopCapture != nil {
		p.stopCapture()
	}
	if svt := gst.lookup(p.root, "svt"); svt != 0 {
		// SVT needs EOS to drain, but sending it after failed initialization can crash.
		pad := gst.staticPad(svt, "src")
		if gst.hasCaps(pad) != 0 {
			gst.set(p.packets, "drop", "true")
			gst.sendEvent(svt, gst.newEOS())
		}
		gst.unref(pad)
		gst.unref(svt)
	}
	gst.state(p.root, 1)
	for _, handle := range []uintptr{p.raw, p.input, p.packets, p.frames, p.gate, p.bus, p.root} {
		if handle != 0 {
			gst.unref(handle)
		}
	}
}

func (p *pipeline) failure() error {
	if p.capture != nil && p.capture.Err() != nil {
		return context.Cause(p.capture)
	}
	const messageError = 1 << 1
	msg := gst.pop(p.bus, 0, messageError)
	if msg == 0 {
		return nil
	}
	defer gst.msgUnref(msg)
	var problem *gError
	var detail *byte
	gst.parseError(msg, &problem, &detail)
	err := problem.take("GStreamer")
	if detail != nil {
		defer gst.free(detail)
		return fmt.Errorf("%w\n%s", err, nativeText(detail))
	}
	return err
}

func (p *pipeline) send(data []byte) error {
	n := uintptr(len(data))
	buf := gst.alloc(0, n, 0)
	if buf == 0 {
		return errors.New("分配视频缓冲区失败")
	}
	gst.fill(buf, 0, data, n)
	if result := gst.push(p.input, buf); result != 0 {
		if err := p.failure(); err != nil {
			return err
		}
		return fmt.Errorf("gst_app_src_push_buffer: %d", result)
	}
	return nil
}

func readSample(sample uintptr, dst []byte) int {
	buf := gst.sampleBuffer(sample)
	n := gst.size(buf)
	if n == 0 || n > uintptr(len(dst)) || gst.extract(buf, 0, dst, n) != n {
		return 0
	}
	return int(n)
}

func (p *pipeline) frame(timeout time.Duration, spare *atomic.Pointer[image.RGBA]) (*image.RGBA, error) {
	sample := gst.pull(p.frames, uint64(timeout))
	if sample == 0 {
		if err := p.failure(); err != nil {
			return nil, err
		}
		if gst.eos(p.frames) != 0 {
			return nil, errors.New("视频源已关闭或无法解码")
		}
		return nil, nil
	}
	defer gst.sampleUnref(sample)
	st := gst.structure(gst.sampleCaps(sample), 0)
	var w, h int32
	gst.getInt(st, "width", &w)
	gst.getInt(st, "height", &h)
	if w <= 0 || h <= 0 || int64(w)*int64(h) > 4096*2304 {
		return nil, errors.New("视频尺寸超出限制")
	}
	var img *image.RGBA
	if spare != nil {
		img = spare.Swap(nil)
	}
	bounds := image.Rect(0, 0, int(w), int(h))
	if img == nil || img.Rect != bounds {
		img = image.NewRGBA(bounds)
	}
	if readSample(sample, img.Pix) != len(img.Pix) {
		return nil, errors.New("无效的视频帧")
	}
	return img, nil
}

const frameSink = " ! videoconvert ! video/x-raw,format=RGBA ! appsink name=frames sync=false async=false max-buffers=1 drop=true wait-on-eos=false"
const packetSink = " ! appsink name=packets sync=false async=false max-buffers=256 wait-on-eos=false"

func (p *pipeline) forceKeyframe(allHeaders bool) bool {
	pad := gst.staticPad(p.packets, "sink")
	defer gst.unref(pad)
	var headers int32
	if allHeaders {
		headers = 1
	}
	return gst.pushEvent(pad, gst.forceKeyUnit(^uint64(0), headers, 0)) != 0
}

func (p *pipeline) readPackets(ctx context.Context, write func([]byte) error) error {
	packet := make([]byte, 2048)
	for ctx.Err() == nil {
		sample := gst.pull(p.packets, uint64(100*time.Millisecond))
		if sample == 0 {
			if err := p.failure(); err != nil {
				return err
			}
			if gst.eos(p.packets) != 0 {
				return errors.New("直播采集已停止")
			}
			continue
		}
		n := readSample(sample, packet)
		gst.sampleUnref(sample)
		if n == 0 {
			return errors.New("无效的 RTP 数据")
		}
		if err := write(packet[:n]); err != nil {
			return err
		}
	}
	return ctx.Err()
}
