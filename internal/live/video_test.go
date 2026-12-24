package live

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/egoist/mygo/native"
	"github.com/honeybbq/teamspeak-go/stream"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4"

	"mygospeak/internal/liveengine"
	"mygospeak/locales"
)

func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == MediaWorkerArg {
		if os.Getenv("MYGOSPEAK_TEST_PROBE_CRASH") == "1" {
			if _, _, err := newIPCReader(os.Stdin).recv(); err != nil {
				os.Exit(1)
			}
			_ = newIPCWriter(os.Stdout).send(msgProbeReady)
			_, _ = os.Stdout.Write([]byte{msgProbeResp, 3, 0, 0, 0, '{'})
			os.Exit(23)
		}
		RunMediaWorker()
		return
	}
	os.Exit(m.Run())
}

type cameraEngine struct {
	liveengine.Engine
	opened liveengine.CaptureConfig
}

func (e *cameraEngine) OpenCapture(cfg liveengine.CaptureConfig) (liveengine.VideoCapture, error) {
	e.opened = cfg
	return nil, ErrCameraPermission
}

func TestCameraSelectionKeepsDeviceID(t *testing.T) {
	devices := []liveengine.CameraDevice{
		{ID: "built-in", Name: "Camera"},
		{ID: `\\?\usb#vid_1234&pid_5678#2`, Name: "Camera"},
		{ID: "virtual", Name: "Camera (2)"},
		{ID: "external", Name: "Camera"},
	}
	sources := cameraSources(devices)
	for i, name := range []string{"Camera", "Camera (3)", "Camera (2)", "Camera (4)"} {
		if sources[i].Name != name || sources[i].Target != devices[i].ID {
			t.Fatalf("camera %d: got %+v, want %q on %q", i, sources[i], name, devices[i].ID)
		}
	}
	selected := sources[1]
	if selected.Kind != stream.SourceCamera || !isCamera(selected.CapKind) {
		t.Fatalf("not a camera: %+v", selected)
	}
	eng := new(cameraEngine)
	for _, size := range []struct{ fps, height int }{{15, 480}, {60, 1080}} {
		_, err := openCapture(eng, selected.CapKind, selected.Target, false, size.fps, size.height)
		want := liveengine.CaptureConfig{Kind: "camera", Target: devices[1].ID, FD: -1, FPS: size.fps, MaxHeight: size.height}
		if err != ErrCameraPermission || eng.opened != want {
			t.Fatalf("opened %+v, %v; want %+v and original error", eng.opened, err, want)
		}
	}
}

func TestUnnamedCameraUsesLocalLabel(t *testing.T) {
	name := locales.Camera()
	sources := cameraSources([]liveengine.CameraDevice{
		{ID: "one", Name: name},
		{ID: "two"},
	})
	if sources[1].Name != name+" (2)" || sources[1].Target != "two" {
		t.Fatalf("unnamed camera: %+v", sources[1])
	}
}

type exclusiveCamera struct {
	liveengine.Engine
	opened []int
	busy   bool
}

func (c *exclusiveCamera) OpenCapture(cfg liveengine.CaptureConfig) (liveengine.VideoCapture, error) {
	if c.busy {
		return nil, os.ErrExist
	}
	c.opened = append(c.opened, cfg.MaxHeight)
	if cfg.MaxHeight == 1440 {
		return nil, os.ErrInvalid
	}
	c.busy = true
	return cameraHandle{c}, nil
}

type cameraHandle struct{ owner *exclusiveCamera }

func (c cameraHandle) Close() error               { c.owner.busy = false; return nil }
func (cameraHandle) BackendInfo() (string, error) { return "camera", nil }
func (cameraHandle) NextFrame(int, *native.Buffer) (liveengine.CapturedFrameInfo, error) {
	return liveengine.CapturedFrameInfo{Image: liveengine.YUVFrameInfo{HasFrame: true, Width: 2, Height: 2}}, nil
}

func TestExclusiveCameraUpdate(t *testing.T) {
	cam := new(exclusiveCamera)
	var output bytes.Buffer
	var viewers atomic.Pointer[[2]int]
	viewers.Store(new([2]int))
	cfg := Config{Settings: Settings{}.Normalized(), Source: Source{CapKind: "camera", Target: "device"}}
	pub := workerPublisher{eng: cam, req: publishStartReq{Settings: cfg.Settings, CapKind: cfg.Source.CapKind, Target: cfg.Source.Target}, out: newIPCWriter(&output), log: t.Logf, viewers: &viewers, stop: t.Context().Done(), stopAll: func() {}}
	first, err := pub.openInput(cfg.Settings)
	if err != nil {
		t.Fatal(err)
	}
	defer pub.close()
	first.release()
	in := newIPCReader(&output)
	for _, height := range []int{1080, 1440, 720} {
		next := cfg
		next.Height = height
		next.Kbps = 4000
		if !cfg.canUpdate(next) {
			t.Fatal("started another camera worker")
		}
		if err := pub.update(publishUpdate{Settings: next.Settings}); err != nil {
			t.Fatal(err)
		}
		kind, msg, err := in.recv()
		if err != nil || kind != msgPublishUpdated {
			t.Fatalf("update reply: %d %s %v", kind, msg, err)
		}
		if height == 1440 {
			if string(msg) != os.ErrInvalid.Error() || pub.req.Settings != cfg.Settings {
				t.Fatalf("failed to restore camera: %q %+v", msg, pub.req.Settings)
			}
		} else {
			if len(msg) != 0 || pub.req.Settings != next.Settings {
				t.Fatalf("change failed: %q %+v", msg, pub.req.Settings)
			}
			cfg = next
		}
	}
	if !slices.Equal(cam.opened, []int{1080, 1440, 1080, 720}) {
		t.Fatalf("unexpected camera opens: %v", cam.opened)
	}
}

type testLiveAudio struct {
	liveengine.LiveAudio
	closes int
}

func (a *testLiveAudio) Close() error { a.closes++; return nil }

type testAudioEngine struct {
	liveengine.Engine
	audio testLiveAudio
}

func (e *testAudioEngine) OpenLiveAudio(liveengine.LiveAudioConfig) (liveengine.LiveAudio, error) {
	return &e.audio, nil
}

func TestStopDuringPublisherUpdate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var output bytes.Buffer
		eng := new(testAudioEngine)
		stop := make(chan struct{})
		p := workerPublisher{eng: eng, input: &publishInput{}, out: newIPCWriter(&output), stop: stop}
		p.req.Settings = Settings{}.Normalized()
		next := publishUpdate{Settings: p.req.Settings, Audio: AudioMix{System: true}}
		next.Settings.Kbps++
		done := make(chan error, 1)
		go func() { done <- p.update(next) }()
		synctest.Wait()
		close(stop)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if p.req.Settings == next.Settings || p.req.Audio.Enabled() || output.Len() != 0 || eng.audio.closes != 1 {
			t.Fatalf("stopped update: settings=%+v, response=%x, audio closes=%d", p.req.Settings, output.Bytes(), eng.audio.closes)
		}
	})
}

func TestClosePublisherAudioTwice(t *testing.T) {
	a := new(testLiveAudio)
	p := workerPublisher{audio: a, stopAudio: make(chan struct{}), audioDone: make(chan struct{})}
	close(p.audioDone)
	p.closeAudio()
	p.closeAudio()
	if a.closes != 1 || p.audio != nil || p.stopAudio != nil || p.audioDone != nil {
		t.Fatal("retained closed audio")
	}
}

func forwardTestCapture(t *testing.T, session *Session, control io.Writer) (chan<- captureChange, *ipcWriter, <-chan error) {
	t.Helper()
	preview, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	r, w := io.Pipe()
	wp := &workerProc{in: newIPCWriter(control), out: newIPCReader(r), stdin: w, stdout: r, done: make(chan struct{})}
	close(wp.done)
	active := &publishCapture{wp: wp, preview: preview, messages: make(chan captureMessage), done: make(chan struct{})}
	next := make(chan captureChange)
	done := make(chan error, 1)
	go func() { done <- session.forwardCapture(t.Context(), active, new(videoTrack), nil, next) }()
	return next, newIPCWriter(w), done
}

func TestPublisherAudioLossDoesNotStopCapture(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var lost bool
		session := &Session{OnAudioLost: func(value bool) { lost = value }}
		_, out, done := forwardTestCapture(t, session, io.Discard)
		for _, msg := range []string{"source closed", ""} {
			if err := out.send(msgAudioStatus, []byte(msg)); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			if lost != (msg != "") {
				t.Fatalf("audio status=%t after %q", lost, msg)
			}
		}
		out.sendError(ErrNoCapture)
		if err := <-done; err != ErrNoCapture {
			t.Fatal(err)
		}
	})
}

func TestFailedEncoderDisconnectsOnlyItsViewers(t *testing.T) {
	var counts [2]int
	track := &videoTrack{viewers: [2]int{1, 2}, control: func(req publishCtrlReq) { counts = *req.Viewers }}
	primary := &peerVideo{videoTrack: track, disconnect: func() { t.Fatal("primary viewer disconnected") }}
	track.bound = map[*peerVideo]struct{}{primary: {}}
	disconnected := 0
	for range 2 {
		fallback := &peerVideo{videoTrack: track, disconnect: func() { disconnected++ }}
		fallback.fallback.Store(true)
		track.bound[fallback] = struct{}{}
	}
	track.failTrack(1)
	if disconnected != 2 || counts != [2]int{1, 0} || len(track.bound) != 1 {
		t.Fatalf("disconnected=%d counts=%v remaining=%d", disconnected, counts, len(track.bound))
	}
}

func TestPublishedSizeWithoutPreview(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		session := new(Session)
		session.Paused.Store(true)
		_, out, done := forwardTestCapture(t, session, io.Discard)
		for _, size := range [][2]int{{1920, 1080}, {960, 720}} {
			if err := out.sendJSON(msgPublishStatus, publishStatus{Width: size[0], Height: size[1]}); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			session.ClearFrames()
			if w, h := session.FrameSize(); w != size[0] || h != size[1] {
				t.Fatalf("size without preview: %dx%d, want %v", w, h, size)
			}
		}
		out.sendError(ErrNoCapture)
		if err := <-done; !errors.Is(err, ErrNoCapture) {
			t.Fatal(err)
		}
	})
}

func TestUpdateControlFailureEndsStreamOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, w := io.Pipe()
		defer func() { _ = w.Close() }()
		next, _, done := forwardTestCapture(t, new(Session), w)
		if _, _, err := newIPCReader(r).recv(); err != nil {
			t.Fatal(err)
		}
		_ = r.Close()
		change := captureChange{update: &publishUpdate{}, result: make(chan captureResult, 1)}
		if err := change.apply(t.Context(), next, nil); err != context.Canceled {
			t.Fatalf("update reported stream failure: %v", err)
		}
		if err := <-done; err != io.ErrClosedPipe {
			t.Fatalf("lost stream failure: %v", err)
		}
	})
}

func TestUpdateWatchdogIgnoresInFlightMessages(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		next, out, done := forwardTestCapture(t, new(Session), io.Discard)
		change := captureChange{update: &publishUpdate{}, result: make(chan captureResult, 1)}
		next <- change
		if err := out.sendJSON(msgPublishStatus, publishStatus{}); err != nil {
			t.Fatal(err)
		}
		if err := out.sendVideoPacket(0, true, 1, []byte{1}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		select {
		case next <- change:
			t.Fatal("accepted a second update before acknowledgement")
		default:
		}
		time.Sleep(9 * time.Second)
		select {
		case err := <-done:
			t.Fatalf("update ended too early: %v", err)
		default:
		}
		if err := out.send(msgPublishUpdated); err != nil {
			t.Fatal(err)
		}
		if err := (<-change.result).err; err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != ErrNoCaptureStatus {
			t.Fatalf("missing normal watchdog after update: %v", err)
		}
	})
}

func TestCaptureKeepsOnlyLatestGOP(t *testing.T) {
	var output bytes.Buffer
	out := newIPCWriter(&output)
	for pts, key := range []bool{false, true, false, true, false} {
		if err := out.sendVideoPacket(0, key, int64(pts), []byte{1}); err != nil {
			t.Fatal(err)
		}
	}
	if err := out.sendVideoPacket(1, true, 5, []byte{1}); err != nil {
		t.Fatal(err)
	}
	p := publishCapture{wp: &workerProc{out: newIPCReader(&output)}}
	if err := p.waitKeyframes([2]int{1, 1}, nil); err != nil {
		t.Fatal(err)
	}
	if len(p.first[0]) != 2 || len(p.first[1]) != 1 {
		t.Fatalf("buffered frames: %d, %d", len(p.first[0]), len(p.first[1]))
	}
	_, key, pts, _, err := decodeVideoPayload(p.first[0][0].payload)
	if err != nil || !key || pts != 3 {
		t.Fatalf("first frame: key=%t pts=%d err=%v", key, pts, err)
	}
}

func TestCaptureRewarmRequiresFreshKeyframe(t *testing.T) {
	var output bytes.Buffer
	out := newIPCWriter(&output)
	for _, i := range []byte{0, 1, 1} {
		if err := out.sendVideoPacket(i, true, 0, []byte{1}); err != nil {
			t.Fatal(err)
		}
	}
	out.sendError(ErrNoVideoEncoder)
	p := publishCapture{wp: &workerProc{out: newIPCReader(&output)}}
	for _, viewers := range [][2]int{{1, 0}, {0, 1}} {
		if err := p.waitKeyframes(viewers, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.waitKeyframes([2]int{1, 1}, nil); !errors.Is(err, ErrNoVideoEncoder) {
		t.Fatalf("reused keyframe from retired encoder: %v", err)
	}
}

func TestCaptureChangeWaitsForBothEncoders(t *testing.T) {
	var output bytes.Buffer
	out := newIPCWriter(&output)
	if err := out.sendJSON(msgPublishReady, publishReadyResp{}); err != nil {
		t.Fatal(err)
	}
	if err := out.sendVideoPacket(0, true, 0, []byte{1}); err != nil {
		t.Fatal(err)
	}
	if err := out.sendJSON(msgPublishStatus, publishStatus{Viewers: [2]int{1, 1}}); err != nil {
		t.Fatal(err)
	}
	out.sendError(ErrNoVideoEncoder)
	p := publishCapture{wp: &workerProc{in: newIPCWriter(io.Discard), out: newIPCReader(&output)}}
	if err := p.waitKeyframes([2]int{1, 1}, nil); !errors.Is(err, ErrNoVideoEncoder) {
		t.Fatalf("switched before fallback encoder was ready: %v", err)
	}
}

func TestPublishOptionsHideCameraName(t *testing.T) {
	cfg := Config{Source: Source{Kind: stream.SourceCamera, Name: "Alice's iPhone"}}
	if got := cfg.publishOptions().Name; got != locales.Camera() {
		t.Fatalf("camera advertised as %q", got)
	}
	for _, kind := range []stream.Source{stream.SourceWindow, stream.SourceScreen} {
		cfg.Source = Source{Kind: kind, Name: "Presentation"}
		if got := cfg.publishOptions().Name; got != cfg.Source.Name {
			t.Fatalf("source %v advertised as %q", kind, got)
		}
	}
}

func TestBroadcastDefaults(t *testing.T) {
	for height, kbps := range map[int]int{480: 1500, 720: 3000, 1080: 3000, 1440: 8000} {
		got := Settings{Height: height}.Normalized()
		if got.Height != height || got.FPS != 30 || got.Kbps != kbps {
			t.Errorf("%dp: got %+v", height, got)
		}
	}
	if got := (Settings{}).Normalized(); got.Height != 1080 || got.Kbps != 3000 {
		t.Errorf("default: %+v", got)
	}
	custom := Settings{Height: 1080, FPS: 60, Kbps: 8700, Codec: HEVC, AudioKbps: 192}
	if got := custom.Normalized(); got != custom {
		t.Errorf("custom settings changed: %+v", got)
	}
}

func probeSoftware() (CodecOptions, error) {
	inv, err := probeDirect("", nil)
	return optionsFromInventory(inv), err
}

func TestSubprocessProbeAndWorkerCleanup(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	m := new(Manager)
	opts, err := m.ProbeContext(ctx, true)
	if err != nil {
		t.Fatalf("subprocess probe failed: %v", err)
	}
	if len(opts[0].Decoders) == 0 {
		t.Fatal("expected at least one H.264 decoder from worker probe")
	}
	active, _, lastCleanup := m.MediaStats()
	if active != 0 {
		t.Fatalf("expected 0 active workers after probe, got %d", active)
	}
	if lastCleanup.IsZero() {
		t.Fatal("expected lastCleanup timestamp to be recorded after worker exit")
	}
}

func TestDiscoveryWorkersDoNotRequestOrCancelMediaReclaim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var m Manager
		m.trackWorker(1, WorkerListSources)
		m.trackWorker(1, "")
		if m.reclaim != nil {
			t.Fatal("discovery alone requested memory reclamation")
		}

		m.trackWorker(2, "preview")
		m.trackWorker(3, WorkerListSources)
		m.trackWorker(2, "")
		if m.reclaim != nil {
			t.Fatal("scheduled reclamation while a worker was active")
		}
		m.trackWorker(3, "")
		if m.reclaim == nil {
			t.Fatal("overlapping discovery suppressed preview cleanup")
		}
		m.trackWorker(4, WorkerProbe)
		m.trackWorker(4, "")
		if m.reclaim == nil || !m.reclaim.Stop() {
			t.Fatal("codec probe lost pending preview cleanup")
		}
	})
}

func TestWorkerErrorPreservesMacCaptureSentinel(t *testing.T) {
	if got := workerError(ErrMacCapture.Error()); got != ErrMacCapture {
		t.Fatalf("worker error lost its identity: %v", got)
	}
}

func TestSoftwareVideoRoundTrip(t *testing.T) {
	forEachSoftwareCodec(t, testVideoRoundTrip)
}

func forEachSoftwareCodec(t *testing.T, test func(*testing.T, string, Options)) {
	t.Helper()
	opts, err := probeSoftware()
	if err != nil {
		t.Fatal(err)
	}
	for i, codec := range PublishCodecs {
		t.Run(codec, func(t *testing.T) {
			if len(opts[i].Encoders) == 0 {
				t.Skip("no software encoder")
			}
			if len(opts[i].Decoders) == 0 {
				t.Fatal("no software decoder")
			}
			test(t, codec, opts[i])
		})
	}
}

func testVideoRoundTrip(t *testing.T, codec string, opts Options) {
	eng, err := liveengine.NewEngine()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	// Exact light background color from earlier Windows sRGB->Linear regression test:
	// BGRA=(246, 249, 240, 255) -> RGB=(240, 249, 246). BT.709 limited-range Y should be ~225.
	bgraPixel := []byte{246, 249, 240, 255}
	w, h := 321, 181
	bgraBuf := native.NewBuffer(w * h * 4)
	copy(bgraBuf.Bytes(), bytes.Repeat(bgraPixel, w*h))

	yuvBuf := native.NewBuffer((w + 1) * (h + 1) * 3 / 2)
	yuv, err := eng.ConvertBGRAToI420(w, h, w*4, bgraBuf, w*h*4, 0, yuvBuf)
	if err != nil {
		t.Fatal(err)
	}
	if !yuv.HasFrame || yuv.Width%2 != 0 || yuv.Height%2 != 0 {
		t.Fatalf("ConvertBGRAToI420 returned odd/empty size %+v", yuv)
	}

	enc, err := eng.OpenVideoEncoder(liveengine.VideoEncoderConfig{
		Codec:   codec,
		Backend: opts.Encoders[0],
		Width:   yuv.Width,
		Height:  yuv.Height,
		FPS:     30,
		Kbps:    2000,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = enc.Close() }()

	dec, err := eng.OpenVideoDecoder(liveengine.VideoDecoderConfig{
		Codec:   codec,
		Backend: opts.Decoders[0],
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dec.Close() }()

	pktzr := newVideoPacketizer(codec)
	reasm := newVideoReassembler(codec)
	outEncBuf := native.NewBuffer(initialEncodedBufBytes)
	inDecBuf := native.NewBuffer(256 * 1024)
	outDecBuf := native.NewBuffer(yuvBuf.Len())
	var lastInfo liveengine.YUVFrameInfo
	var lastY []byte
	for i := range 5 {
		yuv.PTSUs = int64(i) * 33333
		batch, err := enc.EncodeI420(yuv.Width, yuv.Height, yuvBuf, yuv.PTSUs, i == 0, outEncBuf)
		if err != nil {
			t.Fatal(err)
		}
		rawPkts := outEncBuf.Bytes()
		for _, ep := range batch.Packets {
			pktData := rawPkts[ep.Offset : ep.Offset+ep.Size]
			for _, rp := range pktzr.packetize(pktData, ep.PTSUs) {
				frames, _ := reasm.push(rp, time.Now())
				for _, af := range frames {
					if inDecBuf.Len() < len(af.data) {
						inDecBuf = native.NewBuffer(len(af.data))
					}
					copy(inDecBuf.Bytes(), af.data)
					info, err := dec.Decode(inDecBuf, len(af.data), af.ptsUs, outDecBuf)
					if err != nil {
						t.Fatal(err)
					}
					for info.HasFrame {
						lastInfo = info
						lastY = append(lastY[:0], outDecBuf.Bytes()[:info.YLen]...)
						info, err = dec.Drain(outDecBuf)
						if err != nil {
							t.Fatal(err)
						}
					}
				}
			}
		}
	}
	if !lastInfo.HasFrame {
		t.Fatal("no decoded frames received after RTP round-trip")
	}
	if lastInfo.Width != yuv.Width || lastInfo.Height != yuv.Height {
		t.Fatalf("decoded size %dx%d, want %dx%d", lastInfo.Width, lastInfo.Height, yuv.Width, yuv.Height)
	}
	// Check center pixel Y luma (BT.709 limited range for RGB(240,249,246) is ~228; linear-darkened would be ~212).
	centerY := lastY[(lastInfo.Height/2)*lastInfo.YStride+(lastInfo.Width/2)]
	if centerY < 220 || centerY > 235 {
		t.Fatalf("unexpected decoded luma Y=%d for sRGB(240,249,246), want ~228", centerY)
	}
}

type testGPUFrames struct {
	liveengine.Engine
	reads, releases int
	shareErr        error
	shareHRESULT    uint32
}

func (g *testGPUFrames) ReadGPUFrame(id int64, dst *native.Buffer) (liveengine.YUVFrameInfo, error) {
	g.reads++
	if id == 1 {
		return liveengine.YUVFrameInfo{}, os.ErrInvalid
	}
	return liveengine.YUVFrameInfo{HasFrame: true, Format: "nv12", Width: 2, Height: 2,
		YStride: 2, UStride: 2, YLen: 4, ULen: 2}, nil
}

func (g *testGPUFrames) ReleaseGPUFrame(int64) error {
	g.releases++
	return nil
}

func (g *testGPUFrames) ShareGPUFrame(id int64) (liveengine.YUVFrameInfo, error) {
	if g.shareErr != nil || g.shareHRESULT != 0 {
		return liveengine.YUVFrameInfo{SharedError: g.shareHRESULT}, g.shareErr
	}
	return liveengine.YUVFrameInfo{HasFrame: true, Width: 2, Height: 2, SharedID: uint64(id), SharedHandle: uint64(os.Stderr.Fd())}, nil
}

func TestPreviewTextureFallsBackToSharedYUV(t *testing.T) {
	reader, err := createShmRing()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.unlink()
	reader.textures.Store(true)
	writer, err := openShmRing(reader.Name())
	if err != nil {
		t.Fatal(err)
	}
	var d Session
	d.attachShm(reader)
	gpu := &testGPUFrames{}
	slot := (&yuvSlotPool{}).get(6)
	defer slot.release()
	slot.engine, slot.gpuFrameID = gpu, 2
	slot.info = liveengine.YUVFrameInfo{HasFrame: true, Format: "nv12", YLen: 4, ULen: 2}
	preview := func(want byte) {
		t.Helper()
		var wire bytes.Buffer
		sender := newLatestSlotSender(newIPCWriter(&wire), writer, t.Logf)
		err := sender.preview(slot, time.Now())
		sender.close()
		if err != nil {
			t.Fatal(err)
		}
		kind, payload, err := newIPCReader(&wire).recv()
		if err != nil || kind != want {
			t.Fatalf("preview kind=%d want=%d err=%v", kind, want, err)
		}
		if kind == msgSharedTexture {
			if len(payload) != 32 || gpu.reads != 0 || slot.info.SharedHandle != 0 {
				t.Fatal("texture preview copied pixels or replaced the encoder input")
			}
			return
		}
		if err := d.receiveFrame(&workerProc{}, reader, kind, payload); err != nil {
			t.Fatal(err)
		}
	}
	preview(msgSharedTexture)
	d.DisableTextures()
	preview(msgYUVShmNotify)
	if gpu.reads != 1 || !d.ConsumeFrame(func(f *Frame) {
		if f.Format != "nv12" || f.seq != 2 {
			t.Fatalf("fallback format=%s seq=%d", f.Format, f.seq)
		}
	}) {
		t.Fatal("missing fallback frame")
	}
}

func TestPreviewShareFailurePreservesCauseAndFrame(t *testing.T) {
	for _, tc := range []struct {
		gpu  *testGPUFrames
		want string
	}{
		{&testGPUFrames{shareErr: os.ErrPermission}, os.ErrPermission.Error()},
		{&testGPUFrames{shareHRESULT: 0x887A0005}, "0x887A0005"},
	} {
		ring, err := createShmRing()
		if err != nil {
			t.Fatal(err)
		}
		defer ring.unlink()
		ring.textures.Store(true)
		var logs []string
		s := latestSlotSender{shm: ring, sharing: true, ch: make(chan *yuvSlot, 1), log: func(format string, args ...any) {
			logs = append(logs, fmt.Sprintf(format, args...))
		}}
		slot := (&yuvSlotPool{}).get(6)
		slot.engine, slot.gpuFrameID = tc.gpu, 2
		if err := s.preview(slot, time.Now()); err != nil {
			t.Fatal(err)
		}
		slot.release()
		got := <-s.ch
		if !got.cpuReady || got.info.Format != "nv12" || tc.gpu.reads != 1 {
			t.Fatal("failed share lost the current YUV preview")
		}
		got.release()
		if !s.sharingStopped() || s.sharingStopped() || len(logs) != 1 || !strings.Contains(logs[0], tc.want) {
			t.Fatalf("expected one permanent fallback with %q, got %v", tc.want, logs)
		}
	}
}

func TestPreviewThrottlesBeforeReadbackAndRetainsFrame(t *testing.T) {
	engine := &testGPUFrames{}
	pool := &yuvSlotPool{}
	sender := latestSlotSender{ch: make(chan *yuvSlot, 1)}
	start := time.Now()
	for i := range 4 {
		slot := pool.get(1)
		slot.engine, slot.gpuFrameID = engine, int64(i+2)
		slot.info = liveengine.YUVFrameInfo{HasFrame: true, YLen: 4, ULen: 2}
		if err := sender.preview(slot, start.Add(time.Duration(i)*time.Second/60)); err != nil {
			t.Fatal(err)
		}
		slot.release()
	}
	if engine.reads != 2 || engine.releases != 3 {
		t.Fatalf("60 fps input: reads=%d releases=%d", engine.reads, engine.releases)
	}
	slot := <-sender.ch
	defer slot.release()
	if slot.gpuFrameID != 4 || slot.buf.Len() < 6 {
		t.Fatalf("unexpected preview slot: id=%d bytes=%d", slot.gpuFrameID, slot.buf.Len())
	}
	if err := slot.ensureCPU(); err != nil || engine.reads != 2 {
		t.Fatalf("encoder didn't reuse preview readback: reads=%d err=%v", engine.reads, err)
	}
}

type testGPUFallback struct {
	liveengine.VideoEncoder
	gpuErr  error
	stalled bool
	forced  bool
}

func (e *testGPUFallback) EncodeGPU(_ int64, _ int64, force bool, _ *native.Buffer) (liveengine.EncodedBatch, error) {
	e.forced = force
	return liveengine.EncodedBatch{GPUFallback: e.gpuErr == nil && !e.stalled}, e.gpuErr
}

func (e *testGPUFallback) EncodeNV12(_, _ int, _ *native.Buffer, _ int64, force bool, dst *native.Buffer) (liveengine.EncodedBatch, error) {
	e.forced = force
	// An IDR without SPS/PPS must not inherit them from the old context.
	n := copy(dst.Bytes(), []byte{0, 0, 1, 0x65, 0x99})
	return liveengine.EncodedBatch{Packets: []liveengine.EncodedPacketInfo{{Size: n, Keyframe: true}}}, nil
}

func (e *testGPUFallback) EncodeI420(_, _ int, _ *native.Buffer, _ int64, force bool, _ *native.Buffer) (liveengine.EncodedBatch, error) {
	e.forced = force
	return liveengine.EncodedBatch{}, nil
}

func TestPauseKeepsHeadersInSameEncoder(t *testing.T) {
	enc := &testGPUFallback{}
	p := publishEncoder{enc: enc, settings: Settings{Codec: H264}, width: 2, height: 2, ready: true, log: t.Logf}
	p.headers.prepare(H264, []byte{0, 0, 1, 0x67, 1, 0, 0, 1, 0x68, 2})
	slot := &yuvSlot{buf: native.NewBuffer(6), info: liveengine.YUVFrameInfo{
		HasFrame: true, Format: "nv12", Width: 2, Height: 2, YStride: 2, UStride: 2, YLen: 4, ULen: 2,
	}}
	for i, reason := range []string{"unavailable", "minimized", ""} {
		slot.pauseReason = reason
		enc.forced = false
		out, err := p.encode(slot, int64(i+1)*33_333, false)
		if err != nil || !enc.forced || len(out) != 1 || !out[0].Keyframe {
			t.Fatalf("reason=%q: err=%v forced=%v packets=%v", reason, err, enc.forced, out)
		}
	}
}

func TestGPUInputRecovery(t *testing.T) {
	for name, enc := range map[string]*testGPUFallback{
		"unsupported":   {},
		"runtime error": {gpuErr: os.ErrInvalid},
		"no output":     {stalled: true},
	} {
		t.Run(name, func(t *testing.T) {
			engine := &testGPUFrames{}
			slot := (&yuvSlotPool{}).get(6)
			defer slot.release()
			slot.engine, slot.gpuFrameID, slot.gpuDeviceID = engine, 2, 1
			slot.info = liveengine.YUVFrameInfo{HasFrame: true, Format: "nv12", Width: 2, Height: 2, YLen: 4, ULen: 2}
			p := publishEncoder{enc: enc, candidates: []string{"test"}, settings: Settings{Codec: H264},
				width: 2, height: 2, gpuDeviceID: 1, ready: true, lastOutput: time.Now(), log: t.Logf}
			p.headers.prepare(H264, []byte{0, 0, 1, 0x67, 1, 0, 0, 1, 0x68, 2})
			if enc.stalled {
				p.lastOutput = p.lastOutput.Add(-3 * time.Second)
			}
			out, err := p.encode(slot, 33_333, false)
			if err != nil || len(out) != 0 || !enc.forced || engine.reads != 1 || !p.gpuDisabled || p.ready {
				t.Fatalf("fallback: err=%v packets=%d forced=%v reads=%d disabled=%v ready=%v", err, len(out), enc.forced, engine.reads, p.gpuDisabled, p.ready)
			}

			// Same dimensions, fresh device: try GPU input again with a clean stream.
			slot.gpuDeviceID++
			enc.gpuErr, enc.stalled, enc.forced = nil, true, false
			p.ready = true
			if _, err := p.encode(slot, 66_666, false); err != nil || p.gpuDisabled || p.ready || !enc.forced {
				t.Fatalf("device change: err=%v disabled=%v ready=%v forced=%v", err, p.gpuDisabled, p.ready, enc.forced)
			}
		})
	}
}

func TestCameraReadbackFailureStopsEncoding(t *testing.T) {
	for _, gpuErr := range []error{nil, os.ErrPermission} {
		enc := &testGPUFallback{gpuErr: gpuErr}
		publisher := publishEncoder{enc: enc, log: t.Logf}
		slot := &yuvSlot{engine: &testGPUFrames{}, gpuFrameID: 1,
			info: liveengine.YUVFrameInfo{HasFrame: true, Format: "nv12", Width: 2, Height: 2, YLen: 4, ULen: 2}}
		_, err := publisher.encode(slot, 0, false)
		if gpuErr == nil && err != os.ErrInvalid {
			t.Fatalf("expected original readback failure, got %v", err)
		}
		if gpuErr != nil && (!errors.Is(err, gpuErr) || !errors.Is(err, os.ErrInvalid)) {
			t.Fatalf("lost encoding or readback failure: %v", err)
		}
	}
}

func TestReadbackFailureKeepsEncoderForCPURecovery(t *testing.T) {
	engine := &testGPUFrames{}
	enc := &testGPUFallback{}
	publisher := publishEncoder{enc: enc, candidates: []string{"test"}, log: t.Logf}
	pool := &yuvSlotPool{}
	slot := pool.get(6)
	slot.engine, slot.gpuFrameID, slot.gpuDeviceID = engine, 1, 1
	slot.info = liveengine.YUVFrameInfo{HasFrame: true, Format: "nv12", Width: 2, Height: 2, YLen: 4, ULen: 2}
	for range 2 {
		if _, err := publisher.encode(slot, 0, false); err != nil {
			t.Fatal(err)
		}
	}
	slot.release()
	cpu := pool.get(6)
	defer cpu.release()
	cpu.info = liveengine.YUVFrameInfo{HasFrame: true, Format: "i420", Width: 2, Height: 2,
		YStride: 2, UStride: 1, VStride: 1, YLen: 4, ULen: 1, VLen: 1}
	if _, err := publisher.encode(cpu, 33_333, false); err != nil {
		t.Fatal(err)
	}
	if engine.reads != 1 || engine.releases != 1 || !enc.forced || publisher.enc != enc {
		t.Fatalf("CPU recovery: reads=%d releases=%d forced=%v", engine.reads, engine.releases, enc.forced)
	}
}

func TestPublishEncoderReopensAfterLastViewerLeaves(t *testing.T) {
	opts, err := probeSoftware()
	if err != nil || len(opts[0].Encoders) == 0 {
		t.Skipf("H.264 encoder unavailable: %v", err)
	}
	eng, err := liveengine.NewEngine()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	bgraBuf := native.NewBuffer(320 * 180 * 4)
	yuvBuf := native.NewBuffer(320 * 180 * 3 / 2)
	f, err := eng.ConvertBGRAToI420(320, 180, 320*4, bgraBuf, bgraBuf.Len(), 0, yuvBuf)
	if err != nil {
		t.Fatal(err)
	}
	enc := publishEncoder{
		engine: eng, settings: Settings{Codec: H264}.Normalized(), log: t.Logf,
		candidates: []string{"missing_encoder", opts[0].Encoders[0]},
	}
	defer enc.close()
	for range 2 {
		slot := &yuvSlot{info: f, buf: yuvBuf}
		packets, err := enc.encode(slot, f.PTSUs, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(packets) == 0 || !packets[0].Keyframe {
			t.Fatal("expected a decodable keyframe on join")
		}
		enc.close()
		if len(enc.candidates) != 1 || enc.candidates[0] != opts[0].Encoders[0] {
			t.Fatalf("unexpected candidates after close: %v", enc.candidates)
		}
	}
	// Verify packed NV12 slots encode cleanly through publishEncoder as well.
	nv12Buf := native.NewBuffer(320 * 180 * 3 / 2)
	nv12Bytes := nv12Buf.Bytes()
	for i := range 320 * 180 {
		nv12Bytes[i] = 200
	}
	for i := 320 * 180; i < len(nv12Bytes); i++ {
		nv12Bytes[i] = 128
	}
	nv12Slot := &yuvSlot{
		info: liveengine.YUVFrameInfo{
			HasFrame: true,
			Format:   "nv12",
			Width:    320,
			Height:   180,
			YStride:  320,
			UStride:  320,
			YLen:     320 * 180,
			ULen:     320 * 90,
			Matrix:   "bt709",
		},
		buf: nv12Buf,
	}
	packets, err := enc.encode(nv12Slot, 33_333, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(packets) == 0 || !packets[0].Keyframe {
		t.Fatal("expected a decodable keyframe for NV12 input")
	}
	for i, reason := range []string{"minimized", ""} {
		nv12Slot.pauseReason = reason
		packets, err = enc.encode(nv12Slot, int64(i+2)*33_333, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(packets) == 0 || !packets[0].Keyframe {
			t.Fatalf("missing keyframe on pause transition: reason=%q", reason)
		}
	}
}

func TestH264KeyframeOnRequest(t *testing.T) {
	opts, err := probeSoftware()
	if err != nil || len(opts[0].Encoders) == 0 {
		t.Skipf("H.264 encoder unavailable: %v", err)
	}
	eng, err := liveengine.NewEngine()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	enc, err := eng.OpenVideoEncoder(liveengine.VideoEncoderConfig{
		Codec:   H264,
		Backend: opts[0].Encoders[0],
		Width:   320,
		Height:  180,
		FPS:     30,
		Kbps:    1500,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = enc.Close() }()

	bgraBuf := native.NewBuffer(320 * 180 * 4)
	bgra := bgraBuf.Bytes()
	outBuf := native.NewBuffer(initialEncodedBufBytes)
	keyframes := 0
	for i := range 10 {
		// Vary frame brightness slightly so encoder produces non-empty slices.
		for j := 0; j < len(bgra); j += 4 {
			bgra[j] = byte((i * 23) & 0xff)
			bgra[j+1] = byte((i * 41) & 0xff)
			bgra[j+2] = byte((i * 17) & 0xff)
			bgra[j+3] = 255
		}
		force := i == 0 || i == 4
		batch, err := enc.EncodeBGRA(320, 180, 320*4, bgraBuf, len(bgra), int64(i)*33333, force, outBuf)
		if err != nil {
			t.Fatal(err)
		}
		raw := outBuf.Bytes()
		for _, p := range batch.Packets {
			var sps, pps, idr int
			for nal := range bytes.SplitSeq(raw[p.Offset:p.Offset+p.Size], []byte{0, 0, 1}) {
				if len(nal) == 0 {
					continue
				}
				switch nal[0] & 0x1f {
				case 7:
					sps++
				case 8:
					pps++
				case 5:
					idr++
				}
			}
			if idr > 0 {
				if sps == 0 || pps == 0 {
					t.Fatalf("frame %d IDR missing SPS/PPS (sps=%d pps=%d)", i, sps, pps)
				}
				keyframes++
			}
		}
	}
	if keyframes < 2 {
		t.Fatalf("got %d keyframes with forced request, want >= 2", keyframes)
	}
}

func TestVPReceive(t *testing.T) {
	opts, err := probeSoftware()
	if err != nil {
		t.Fatal(err)
	}
	eng, err := liveengine.NewEngine()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close() }()

	for i, codec := range ReceiveCodecs {
		if codec != VP8 && codec != VP9 {
			continue
		}
		t.Run(codec, func(t *testing.T) {
			if len(opts[i].Decoders) == 0 || len(opts[i].Encoders) != 0 || (Settings{Codec: codec}).Normalized().Codec == codec {
				t.Fatalf("expected receive-only codec: %+v", opts[i])
			}
			sample, err := os.ReadFile("../liveengine/rust/src/ffmpeg/probe." + strings.ToLower(codec))
			if err != nil {
				t.Fatal(err)
			}
			var pay rtp.Payloader = &codecs.VP8Payloader{EnablePictureID: true}
			delta := []byte{0x10, 1, 0, 0}
			if codec == VP9 {
				pay = &codecs.VP9Payloader{}
				delta = []byte{0x4c, 0x86}
			}
			r := newVideoReassembler(codec)
			now := time.Now()
			if frames, pli := r.push(&rtp.Packet{SequenceNumber: 1, Marker: true, Payload: delta}, now); len(frames) != 0 || !pli {
				t.Fatal("accepted predicted frame before keyframe")
			}
			parts := pay.Payload(16, sample)
			if len(parts) < 3 {
				t.Fatal("expected fragmented keyframe")
			}
			var frames []assembledFrame
			for j := range parts {
				seq := j
				if j < 2 {
					seq = 1 - j
				}
				got, pli := r.push(&rtp.Packet{SequenceNumber: uint16(seq + 2), Timestamp: 3000, Marker: seq == len(parts)-1, Payload: parts[seq]}, now)
				if pli {
					t.Fatal("requested keyframe despite complete RTP frame")
				}
				frames = append(frames, got...)
			}
			if len(frames) != 1 || !frames[0].keyframe || !bytes.Equal(frames[0].data, sample) {
				t.Fatalf("bad keyframe after RTP reassembly: %v", frames)
			}
			dec, err := eng.OpenVideoDecoder(liveengine.VideoDecoderConfig{Codec: codec, Backend: opts[i].Decoders[0]})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = dec.Close() }()
			in := native.NewBuffer(len(sample))
			copy(in.Bytes(), frames[0].data)
			out, err := dec.Decode(in, in.Len(), 0, native.NewBuffer(256*144*3/2))
			if err != nil || !out.HasFrame || out.Width != 256 || out.Height != 144 {
				t.Fatalf("decoded frame: %+v, %v", out, err)
			}
		})
	}
}

func TestVP9SpatialLayers(t *testing.T) {
	sample, err := os.ReadFile("../liveengine/rust/src/ffmpeg/probe.vp9")
	if err != nil {
		t.Fatal(err)
	}
	r := newVideoReassembler(VP9)
	now := time.Now()
	push := func(seq uint16, ts uint32, marker bool, payload []byte) ([]assembledFrame, bool) {
		return r.push(&rtp.Packet{SequenceNumber: seq, Timestamp: ts, Marker: marker, Payload: payload}, now)
	}
	// SID 1 with D=1 cannot be decoded without the lower layer.
	if got, pli := push(1, 1, true, append([]byte{0x2c, 3, 0}, sample...)); len(got) != 0 || !pli {
		t.Fatal("accepted a dependent layer alone")
	}
	// An independent SID 1 may be the only layer forwarded. Repeat the
	// scalability structure to check that Pion metadata stays packet-local.
	for i := range 2 {
		header := []byte{0x22, 2, 0, 0x28, 1, 0}
		if i == 0 {
			header[0] |= 0x08
		}
		if got, pli := push(uint16(2+i), 2, false, append(header, sample[i])); len(got) != 0 || pli {
			t.Fatal("dropped independent spatial layer")
		}
		vp := r.depacketizer.(*codecs.VP9Packet)
		if len(vp.PGTID) != 1 || len(vp.PGU) != 1 {
			t.Fatal("scalability metadata accumulated across packets")
		}
	}
	got, pli := push(4, 2, true, append([]byte{0x24, 2, 0}, sample[2:]...))
	if pli || len(got) != 1 || !bytes.Equal(got[0].data, sample) {
		t.Fatal("failed to reassemble independent SID 1")
	}
	push(5, 3, false, append([]byte{0x2c, 0, 0}, sample...))
	got, pli = push(6, 3, true, append([]byte{0x2c, 3, 0}, sample...))
	if pli || len(got) != 1 || !bytes.Equal(got[0].data, sample) {
		t.Fatal("concatenated spatial layers or lost the base layer")
	}
}

func TestVideoResyncAfterLostFragment(t *testing.T) {
	r := newVideoReassembler(H264)
	now := time.Now()
	push := func(seq uint16, ts uint32, marker bool, payload ...byte) []assembledFrame {
		frames, _ := r.push(&rtp.Packet{SequenceNumber: seq, Timestamp: ts, Marker: marker, Payload: payload}, now)
		return frames
	}
	push(1, 1, false, 0x7c, 0x85, 0xba, 0xad)
	push(3, 2, false, 0x67, 1)
	now = now.Add(time.Second)
	push(4, 2, false, 0x68, 2)
	push(5, 2, false, 0x7c, 0x85, 3)
	frames := push(6, 2, true, 0x7c, 0x45, 4)
	if len(frames) != 1 || !bytes.HasSuffix(frames[0].data, []byte{0x65, 3, 4}) {
		t.Fatalf("stale fragment after loss: %v", frames)
	}
}

func TestVideoReordersSplitHeadersAcrossWrap(t *testing.T) {
	r := newVideoReassembler(H264)
	const ts = 0xfffffff0
	push := func(seq uint16, timestamp uint32, nal, value byte) []assembledFrame {
		frames, _ := r.push(&rtp.Packet{SequenceNumber: seq, Timestamp: timestamp, Marker: true, Payload: []byte{nal, value}}, time.Now())
		return frames
	}
	push(65534, ts, 0x67, 1)
	if frames := push(0, ts, 0x65, 3); len(frames) != 0 {
		t.Fatal("released IDR before PPS")
	}
	frames := push(65535, ts, 0x68, 2)
	want := []byte{0, 0, 0, 1, 0x67, 1, 0, 0, 0, 1, 0x68, 2, 0, 0, 0, 1, 0x65, 3}
	if len(frames) != 1 || !frames[0].keyframe || !bytes.Equal(frames[0].data, want) {
		t.Fatalf("reassembled keyframe: %v", frames)
	}
	if frames := push(1, 8984, 0x41, 4); len(frames) != 1 || frames[0].ptsUs != 100000 {
		t.Fatalf("timestamp after wrap: %v", frames)
	}
}

func TestVideoDropsUnterminatedFrame(t *testing.T) {
	r := newVideoReassembler(H264)
	now := time.Now()
	r.push(&rtp.Packet{SequenceNumber: 1, Payload: []byte{0x7c, 0x85, 1}}, now)
	frames, pli := r.push(&rtp.Packet{SequenceNumber: 2, Payload: []byte{0x7c, 0x05, 2}}, now.Add(3*time.Second))
	if !pli || len(frames) != 0 || r.depacketizer != nil {
		t.Fatal("retained incomplete FU-A after timeout")
	}
}

func TestVideoDynamicResize(t *testing.T) {
	forEachSoftwareCodec(t, testVideoDynamicResize)
}

func testVideoDynamicResize(t *testing.T, codec string, opts Options) {
	eng, err := liveengine.NewEngine()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	enc, err := eng.OpenVideoEncoder(liveengine.VideoEncoderConfig{
		Codec:   codec,
		Backend: opts.Encoders[0],
		Width:   322, Height: 182,
		FPS:  30,
		Kbps: 1500,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = enc.Close() }()

	dec, err := eng.OpenVideoDecoder(liveengine.VideoDecoderConfig{
		Codec:   codec,
		Backend: opts.Decoders[0],
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dec.Close() }()

	sizes := [][2]int{{321, 181}, {322, 182}, {321, 182}, {320, 180}, {160, 160}, {240, 320}}
	outEncBuf := native.NewBuffer(1)
	inDecBuf := native.NewBuffer(256 * 1024)
	outDecBuf := native.NewBuffer(1)
	for idx, sz := range sizes {
		bgraBuf := native.NewBuffer(sz[0] * sz[1] * 4)
		copy(bgraBuf.Bytes(), bytes.Repeat([]byte{200, 180, 160, 255}, sz[0]*sz[1]))
		yuvBuf := native.NewBuffer(1)
		f, err := eng.ConvertBGRAToI420(sz[0], sz[1], sz[0]*4, bgraBuf, bgraBuf.Len(), 0, yuvBuf)
		if err != nil {
			t.Fatal(err)
		}
		if !f.HasFrame && f.RequiredBytes > 0 {
			yuvBuf = native.NewBuffer(f.RequiredBytes)
			f, err = eng.ConvertBGRAToI420(sz[0], sz[1], sz[0]*4, bgraBuf, bgraBuf.Len(), 0, yuvBuf)
			if err != nil {
				t.Fatal(err)
			}
		}
		f.PTSUs = int64(idx) * 33333
		batch, err := enc.EncodeI420(f.Width, f.Height, yuvBuf, f.PTSUs, true, outEncBuf)
		if err != nil {
			t.Fatalf("resize %v encode failed: %v", sz, err)
		}
		if batch.RequiredBytes > 0 {
			outEncBuf = growBuffer(outEncBuf, batch.RequiredBytes)
			batch, err = enc.Drain(outEncBuf)
			if err != nil {
				t.Fatal(err)
			}
		}
		if len(batch.Packets) == 0 {
			t.Fatalf("resize %v produced no packets", sz)
		}
		pkt0 := outEncBuf.Bytes()[batch.Packets[0].Offset : batch.Packets[0].Offset+batch.Packets[0].Size]
		if inDecBuf.Len() < len(pkt0) {
			inDecBuf = native.NewBuffer(len(pkt0))
		}
		copy(inDecBuf.Bytes(), pkt0)
		decoded, err := dec.Decode(inDecBuf, len(pkt0), batch.Packets[0].PTSUs, outDecBuf)
		if err != nil {
			t.Fatalf("resize %v decode failed: %v", sz, err)
		}
		if !decoded.HasFrame && decoded.RequiredBytes > 0 {
			outDecBuf = native.NewBuffer(decoded.RequiredBytes)
			decoded, err = dec.Drain(outDecBuf)
			if err != nil {
				t.Fatalf("resize %v drain failed: %v", sz, err)
			}
		}
		if !decoded.HasFrame {
			t.Fatalf("resize %v produced no decoded frame", sz)
		}
		if decoded.Width != f.Width || decoded.Height != f.Height || decoded.Width%2 != 0 || decoded.Height%2 != 0 {
			t.Fatalf("resize %v decoded incorrect frame %dx%d", sz, decoded.Width, decoded.Height)
		}
	}
}

func TestYUVBinaryRoundTrip(t *testing.T) {
	in := liveengine.YUVFrameInfo{
		HasFrame:  true,
		Format:    "nv12",
		Width:     4,
		Height:    2,
		YStride:   4,
		UStride:   4,
		YLen:      8,
		ULen:      4,
		Matrix:    "bt709",
		FullRange: false,
		PTSUs:     1234567,
	}
	y := []byte{10, 20, 30, 40, 50, 60, 70, 80}
	u := []byte{128, 129, 130, 131}
	pixels := append(append([]byte(nil), y...), u...)
	var buf bytes.Buffer
	if err := newIPCWriter(&buf).sendYUVInfo(in, pixels, 0); err != nil {
		t.Fatal(err)
	}
	kind, raw, err := newIPCReader(&buf).recv()
	if err != nil || kind != msgYUVFrame {
		t.Fatalf("YUV IPC: %d %v", kind, err)
	}
	out, err := decodeYUVPayload(raw)
	if err != nil {
		t.Fatal(err)
	}
	if out.Format != "nv12" || out.Matrix != "bt709" || out.FullRange || out.PTSUs != in.PTSUs {
		t.Fatalf("metadata mismatch: %+v pts=%d", out, out.PTSUs)
	}
	if !bytes.Equal(out.Planes[0], y) || !bytes.Equal(out.Planes[1], u) {
		t.Fatal("plane bytes mismatch")
	}
	in.UStride = 2
	if err := newIPCWriter(&buf).sendYUVInfo(in, pixels, 0); err != nil {
		t.Fatal(err)
	}
	_, raw, err = newIPCReader(&buf).recv()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = decodeYUVPayload(raw); err == nil {
		t.Fatal("accepted truncated NV12 chroma stride")
	}
}

func TestNV12RejectsOddChromaStride(t *testing.T) {
	var buf bytes.Buffer
	info := liveengine.YUVFrameInfo{HasFrame: true, Format: "nv12", Width: 2, Height: 2, YStride: 2, UStride: 3, YLen: 4, ULen: 3}
	if err := newIPCWriter(&buf).sendYUVInfo(info, make([]byte, 7), 0); err != nil {
		t.Fatal(err)
	}
	_, payload, err := newIPCReader(&buf).recv()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = decodeYUVPayload(payload); err == nil {
		t.Fatal("accepted odd NV12 chroma stride")
	}
}

func TestSlotGrowthDuringResize(t *testing.T) {
	var pool yuvSlotPool
	var changes, capacity int
	for w := 1280; w < 1480; w += 2 {
		slot := pool.get(w * 720 * 3 / 2)
		if slot.buf.Len() != capacity {
			changes++
			capacity = slot.buf.Len()
		}
		if capacity < w*720*3/2 {
			t.Fatal("undersized buffer")
		}
		slot.release()
	}
	if changes > 3 {
		t.Fatalf("100 small resizes allocated %d buffers", changes)
	}
}

func TestFrameNotificationsCoalesceAndExpire(t *testing.T) {
	var d Session
	var queue []func()
	post := func(fn func()) { queue = append(queue, fn) }
	var seen []int
	show := func() {
		d.ConsumeFrame(func(f *Frame) { seen = append(seen, f.Height) })
	}
	d.SetPreview(&Frame{Height: 1})
	stop := d.OnFrame(post, show)
	for i := range 20 {
		d.SetPreview(&Frame{Height: i + 2})
	}
	if len(queue) != 1 {
		t.Fatalf("queued %d updates for one burst", len(queue))
	}
	queue[0]()
	if len(seen) != 1 || seen[0] != 21 {
		t.Fatalf("expected newest frame, got %v", seen)
	}
	d.SetPreview(&Frame{Height: 22})
	stop()
	defer d.OnFrame(post, show)()
	if len(queue) != 3 {
		t.Fatalf("missing remount notification: %d", len(queue))
	}
	queue[1]()
	if len(seen) != 1 {
		t.Fatal("stale view consumed a frame")
	}
	queue[2]()
	if len(seen) != 2 || seen[1] != 22 {
		t.Fatalf("remounted view lost pending frame: %v", seen)
	}
}

func TestShmTripleBufferRoundTrip(t *testing.T) {
	reader, err := createShmRing()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.unlink()
	writer, err := openShmRing(reader.Name())
	if err != nil {
		t.Fatal(err)
	}
	var d Session
	d.attachShm(reader)
	info := liveengine.YUVFrameInfo{
		HasFrame: true, Format: "i420", Matrix: "bt709",
		Width: 4, Height: 2, YStride: 4, UStride: 2, VStride: 2, YLen: 8, ULen: 2, VLen: 2,
	}
	if reader.WriteInfo(info, make([]byte, 12)) || writer.sent.Load() != 0 {
		t.Fatal("reader must not publish frames or change the producer sequence")
	}
	for i := range 5 {
		pix := []byte{byte(i + 1), 2, 3, 4, 5, 6, 7, 8, 128, 128, 128, 128}
		if !writer.WriteInfo(info, pix) {
			t.Fatalf("frame %d write failed", i)
		}
		var got byte
		if !d.ConsumeFrame(func(f *Frame) { got = f.Planes[0][0] }) || got != byte(i+1) {
			t.Fatalf("frame %d got=%d, want %d", i, got, i+1)
		}
		if d.ConsumeFrame(func(*Frame) {}) {
			t.Fatalf("frame %d consumed twice", i)
		}
	}
	if d.FrameBytes() != 12*shmSlotCount {
		t.Fatalf("FrameBytes=%d, want %d", d.FrameBytes(), 12*shmSlotCount)
	}
	d.detachShm(reader)
	d.ClearFrames()
}

func TestSharedAndPipeFramesStayOrdered(t *testing.T) {
	reader, err := createShmRing()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.unlink()
	writer, err := openShmRing(reader.Name())
	if err != nil {
		t.Fatal(err)
	}
	var d Session
	d.attachShm(reader)
	info := liveengine.YUVFrameInfo{HasFrame: true, Width: 2, Height: 2, YStride: 2, UStride: 1, VStride: 1, YLen: 4, ULen: 1, VLen: 1}
	pixels := []byte{0, 0, 0, 0, 128, 128}
	shared := func(n byte) {
		pixels[0] = n
		if !writer.WriteInfo(info, pixels) {
			t.Fatal("shared write failed")
		}
	}
	pipe := func(n byte) []byte {
		var buf bytes.Buffer
		pixels[0] = n
		oversize := liveengine.YUVFrameInfo{HasFrame: true, YLen: shmSlotCap}
		if writer.WriteInfo(oversize, pixels) {
			t.Fatal("oversized frame did not fall back")
		}
		if err := newIPCWriter(&buf).sendYUVInfo(info, pixels, writer.sent.Load()); err != nil {
			t.Fatal(err)
		}
		_, payload, err := newIPCReader(&buf).recv()
		if err != nil {
			t.Fatal(err)
		}
		return payload
	}
	consume := func(want byte) {
		t.Helper()
		var got byte
		ok := d.ConsumeFrame(func(f *Frame) { got = f.Planes[0][0] })
		if ok != (want != 0) || got != want {
			t.Errorf("got %d (new=%t), want %d", got, ok, want)
		}
	}
	checkSpare := func(payload []byte) {
		t.Helper()
		spare := d.spare.Swap(nil)
		if spare == nil || len(spare.payload) == 0 || &spare.payload[0] != &payload[0] {
			t.Error("discarded pipe buffer was not recycled")
		}
	}
	first := pipe(1)
	if err := d.queueFrame(first); err != nil {
		t.Fatal(err)
	}
	shared(2)
	consume(2)
	checkSpare(first)
	consume(0)
	shared(3)
	if err := d.queueFrame(pipe(4)); err != nil {
		t.Fatal(err)
	}
	consume(4)
	consume(0)
	delayed := pipe(5)
	shared(6)
	consume(6)
	if err := d.queueFrame(delayed); err != nil {
		t.Fatal(err)
	}
	consume(0)
	checkSpare(delayed)
	shared(7)
	delayed = pipe(8)
	d.ClearFrames()
	consume(0)
	if err := d.queueFrame(delayed); err != nil {
		t.Fatal(err)
	}
	consume(0)
	shared(9)
	consume(9)
}

func TestDisplayReusesOnlyReplacedFrames(t *testing.T) {
	var wire bytes.Buffer
	w := newIPCWriter(&wire)
	for i := range 3 {
		info := liveengine.YUVFrameInfo{HasFrame: true, Width: 2, Height: 2, YStride: 2, UStride: 1, VStride: 1, YLen: 4, ULen: 1, VLen: 1}
		pix := []byte{byte(i), 0, 0, 0, 128, 128}
		if err := w.sendYUVInfo(info, pix, 0); err != nil {
			t.Fatal(err)
		}
	}
	reader := newIPCReader(&wire)
	var d Session
	var first []byte
	for i := range 3 {
		_, buf, err := reader.recvFor(&d)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			first = buf
		} else if (&buf[0] == &first[0]) != (i == 2) {
			t.Fatalf("unexpected buffer reuse at frame %d", i)
		}
		if err := d.queueFrame(buf); err != nil {
			t.Fatal(err)
		}
		if !d.ConsumeFrame(func(*Frame) {}) || d.shown.image.Planes[0][0] != byte(i) {
			t.Fatal("frame was lost")
		}
	}
	d.ClearFrames()
	if d.shown != nil || d.spare.Load() != nil || d.pending.Load() != nil {
		t.Fatal("display retained frame storage")
	}
}

func TestOpusPacketizerClockFollowsSamples(t *testing.T) {
	p := newOpusPacketizer()
	var prev uint32
	samples := []int{960, 480, 240, 960}
	for i, n := range samples {
		pkt := p.packetize([]byte{0xf8, 0xff, 0xfe}, n)
		if pkt == nil {
			t.Fatal("nil opus RTP packet")
		}
		if i > 0 && pkt.Timestamp-prev != uint32(samples[i-1]) {
			t.Fatalf("packet %d timestamp delta = %d, want %d", i, pkt.Timestamp-prev, samples[i-1])
		}
		prev = pkt.Timestamp
	}
}

func TestTS6AnswerMatchesOfferVersion(t *testing.T) {
	var log DebugLog
	sender, err := log.connection([]string{AV1, H264, VP9, VP8})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sender.Close() }()
	if _, err := sender.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendonly}); err != nil {
		t.Fatal(err)
	}
	offer, err := sender.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	request, err := offer.Unmarshal()
	if err != nil {
		t.Fatal(err)
	}
	viewer, err := log.connection(ReceiveCodecs[:])
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = viewer.Close() }()
	for _, version := range []uint64{2, 3} {
		request.Origin.SessionVersion = version
		wire, err := request.Marshal()
		if err != nil {
			t.Fatal(err)
		}
		answer, err := answerOffer(viewer, string(wire))
		if err != nil {
			t.Fatal(err)
		}
		reply, err := (&webrtc.SessionDescription{SDP: answer}).Unmarshal()
		if err != nil {
			t.Fatal(err)
		}
		local, err := viewer.LocalDescription().Unmarshal()
		if err != nil {
			t.Fatal(err)
		}
		if reply.Origin.SessionVersion != version || reply.Origin.SessionID != local.Origin.SessionID {
			t.Fatalf("invalid TS6 answer for offer version %d", version)
		}
		for _, want := range []string{"profile-level-id=640c1f", "AV1/90000", "VP8/90000", "VP9/90000", "profile-id=0", "profile-id=2"} {
			if !strings.Contains(answer, want) {
				t.Fatalf("missing %q in answer: %s", want, answer)
			}
		}
		if strings.Count(answer, " rtx/90000") != 5 {
			t.Fatal("missing RTX for negotiated video codecs")
		}
	}
}

// TS6 creates video and audio transceivers before receiving the offer.
func TestTS6PublisherNegotiatesConstrainedHighH264(t *testing.T) {
	for _, tc := range []struct {
		name, codec, profile string
	}{
		{"from_hevc", HEVC, "640c1f"},
		{"from_h264", H264, "640c1f"},
		{"level_4_1", H264, "640c29"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			settings := Settings{Codec: tc.codec}.Normalized()
			var h264Enc []string
			if tc.codec == HEVC {
				h264Enc = []string{"libx264"}
			}
			video, err := newVideoTrack(settings, h264Enc)
			if err != nil {
				t.Fatal(err)
			}
			audio, err := webrtc.NewTrackLocalStaticRTP(opus, "audio", mediaStreamID)
			if err != nil {
				t.Fatal(err)
			}
			var log DebugLog
			sender, err := log.connection(video.codecs)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := sender.GracefulClose(); err != nil {
					t.Error(err)
				}
				if video.viewers != [2]int{} {
					t.Errorf("viewers after close: %v", video.viewers)
				}
			}()
			if err := sender.SetConfiguration(webrtc.Configuration{}); err != nil {
				t.Fatal(err)
			}
			viewer := h264Viewer(t, tc.profile)
			defer func() { _ = viewer.Close() }()
			got := make(chan *webrtc.TrackRemote, 1)
			viewer.OnTrack(func(track *webrtc.TrackRemote, _ *webrtc.RTPReceiver) { got <- track })
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			bound := &peerVideo{videoTrack: video}
			offer, err := log.offer(sender, bound, audio)
			if err != nil {
				t.Fatal(err)
			}
			if err := sender.SetLocalDescription(offer); err != nil {
				t.Fatal(err)
			}
			gathered := func(pc *webrtc.PeerConnection) *webrtc.SessionDescription {
				select {
				case <-webrtc.GatheringCompletePromise(pc):
					return pc.LocalDescription()
				case <-ctx.Done():
					t.Fatal(ctx.Err())
					return nil
				}
			}
			answer, err := answerOffer(viewer, gathered(sender).SDP)
			if err != nil {
				t.Fatal(err)
			}
			if err := sender.SetRemoteDescription(*gathered(viewer)); err != nil {
				t.Fatal(err)
			}
			if strings.Count(offer.SDP, "profile-level-id=") != 1 || !strings.Contains(offer.SDP, "profile-level-id=640c1f") {
				t.Fatal("expected only Constrained High in the offer")
			}
			if !strings.Contains(answer, "opus/48000/2") || strings.Count(answer, "a=recvonly") != 2 {
				t.Fatal("expected video and Opus receive tracks")
			}
			for i, tr := range viewer.GetTransceivers() {
				track := tr.Receiver().Track()
				if track == nil || track.StreamID() != "stream-p2p-av" || track.ID() != []string{"video", "audio"}[i] {
					t.Fatalf("unexpected remote track at index %d", i)
				}
			}
			out := video.TrackLocalStaticRTP
			want := [2]int{1, 0}
			if tc.codec == HEVC {
				want = [2]int{0, 1}
				out = video.h264
			}
			if video.viewers != want {
				t.Fatalf("negotiated viewers %v, want %v", video.viewers, want)
			}
			tick := time.NewTicker(20 * time.Millisecond)
			defer tick.Stop()
			pkt := rtp.Packet{Version: 2, Marker: true, Payload: []byte{0x65, 0x88, 0x84}}
			for {
				select {
				case <-ctx.Done():
					t.Fatalf("no video RTP, connection state %s", sender.ConnectionState())
				case <-tick.C:
					pkt.SequenceNumber++
					pkt.Timestamp += 1800
					if err := out.WriteRTP(&pkt); err != nil {
						t.Fatal(err)
					}
				case track := <-got:
					if track.Codec().MimeType != webrtc.MimeTypeH264 || !strings.Contains(track.Codec().SDPFmtpLine, "profile-level-id=640c1f") {
						t.Fatalf("got PT %d (%s), want H.264 640c1f", track.PayloadType(), track.Codec().SDPFmtpLine)
					}
					ssrc := uint32(track.SSRC())
					inbound := &inboundVideo{ssrc: track.SSRC(), codec: strings.ToUpper(strings.TrimPrefix(track.Codec().MimeType, "video/"))}
					receiver := &rtcPeer{pc: viewer}
					rr := &rtcp.ReceiverReport{Reports: []rtcp.ReceptionReport{{SSRC: ssrc}}}
					if err := viewer.WriteRTCP([]rtcp.Packet{rr, &rtcp.PictureLossIndication{MediaSSRC: ssrc}}); err != nil {
						t.Fatal(err)
					}
					for {
						sent := (&rtcPeer{pc: sender, video: bound}).sample(RTCStats{}, nil)
						received := receiver.sample(RTCStats{}, inbound)
						if sent.PLI > 0 && sent.HasVideo && received.HasVideo && sent.Connected && received.Connected {
							if sent.Codec != H264 || received.Codec != H264 || sent.Sent == 0 || received.Received == 0 || sent.Route == "" || received.Route == "" || sent.SRTP == "" || sent.Loss == nil {
								t.Fatalf("invalid RTC samples: send=%+v receive=%+v", sent, received)
							}
							if other := receiver.sample(received, &inboundVideo{ssrc: track.SSRC() + 1, codec: H264}); other.HasVideo || other.HasFPS || other.Loss != nil {
								t.Fatalf("sampled another SSRC: %+v", other)
							}
							return
						}
						select {
						case <-ctx.Done():
							t.Fatalf("missing RTC stats: send=%+v receive=%+v", sent, received)
						case <-tick.C:
						}
					}
				}
			}
		})
	}
}

func TestRTCFeedback(t *testing.T) {
	v := &peerVideo{videoTrack: &videoTrack{codecs: []string{H264}}}
	now := time.Now()
	v.report.Store(&videoReport{rtcp.ReceptionReport{FractionLost: 16, TotalLost: 2, Jitter: 900}, now})
	sample := RTCStats{at: now.Add(time.Second)}
	sample.sampleOutbound(v)
	if sample.Loss == nil || *sample.Loss != .0625 || sample.Lost != 2 || sample.Jitter != 10*time.Millisecond || sample.ReportAge != time.Second {
		t.Fatalf("invalid report: %+v", sample)
	}
	v.feedbackClosed.Store(true)
	var closed RTCStats
	closed.sampleOutbound(v)
	if closed.HasFeedback || closed.HasVideo || closed.Loss != nil || closed.Codec != H264 {
		t.Fatalf("stale feedback: %+v", closed)
	}
}

func TestRTCInterval(t *testing.T) {
	p := new(rtcPeer)
	video := &inboundVideo{ssrc: 1, codec: H264}
	prev := RTCStats{peer: p, inbound: video, Connected: true, at: time.Now(), Sent: 300, Received: 400, received: 100, Lost: 1, Codec: H264, frames: 5}
	next := RTCStats{peer: p, inbound: video, Connected: true, at: prev.at.Add(2 * time.Second), Sent: 5300, Received: 10400, received: 198, Lost: 3, Codec: H264, frames: 65}
	next.interval(prev)
	if !next.HasRate || next.UpBPS != 20000 || next.DownBPS != 40000 || !next.HasFPS || next.FPS != 30 || next.Loss == nil || *next.Loss != .02 {
		t.Fatalf("rates %+v", next)
	}
	changed := RTCStats{peer: p, inbound: &inboundVideo{ssrc: 2, codec: H264}, Connected: true, at: next.at.Add(time.Second), Sent: 6300, Received: 11400, received: 208, Codec: H264, frames: 95}
	replacement := changed
	replacement.peer = new(rtcPeer)
	changed.interval(next)
	if !changed.HasRate || changed.UpBPS != 8000 || changed.HasFPS || changed.Loss != nil {
		t.Fatalf("video change affected transport or reused counters: %+v", changed)
	}
	replacement.interval(next)
	if replacement.HasRate || replacement.HasFPS || replacement.Loss != nil {
		t.Fatal("replacement peer inherited previous counters")
	}
}

func h264Viewer(t *testing.T, profile string) *webrtc.PeerConnection {
	t.Helper()
	var engine webrtc.MediaEngine
	if err := engine.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: opus, PayloadType: 111}, webrtc.RTPCodecTypeAudio); err != nil {
		t.Fatal(err)
	}
	codec := webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000, SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=" + profile}
	if err := engine.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: codec, PayloadType: 102}, webrtc.RTPCodecTypeVideo); err != nil {
		t.Fatal(err)
	}
	pc, err := webrtc.NewAPI(webrtc.WithMediaEngine(&engine)).NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []webrtc.RTPCodecType{webrtc.RTPCodecTypeVideo, webrtc.RTPCodecTypeAudio} {
		if _, err := pc.AddTransceiverFromKind(kind, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}); err != nil {
			_ = pc.Close()
			t.Fatal(err)
		}
	}
	return pc
}
