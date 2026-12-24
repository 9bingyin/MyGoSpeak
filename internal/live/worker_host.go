package live

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo/native"

	"mygospeak/internal/liveengine"
)

const MediaWorkerArg = "--media-worker"
const PreviewFPS = 30

// RunMediaWorker is the entry point for the isolated `--media-worker` child process.
func RunMediaWorker() {
	initMediaWorkerOS()
	in := newIPCReader(os.Stdin)
	out := newIPCWriter(os.Stdout)

	kind, payload, err := in.recv()
	if err != nil {
		return
	}
	switch kind {
	case msgProbeReq:
		runWorkerProbe(payload, out)
	case msgListSourcesReq:
		runWorkerListSources(payload, out)
	case msgPreviewOpen:
		runWorkerPreviewLoop(payload, in, out)
	case msgPublishStart:
		runWorkerPublish(payload, in, out)
	case msgWatchStart:
		runWorkerWatch(payload, in, out)
	}
}

func runWorkerProbe(payload []byte, out *ipcWriter) {
	var req probeReq
	if err := json.Unmarshal(payload, &req); err != nil {
		_ = out.sendJSON(msgProbeResp, probeResp{Err: err.Error()})
		return
	}
	inv, err := probeDirect(req.Group, out)
	resp := probeResp{Options: optionsFromInventory(inv), Groups: inv.HardwareGroups}
	if err != nil {
		resp.Err = err.Error()
	}
	_ = out.sendJSON(msgProbeResp, resp)
}

func runWorkerListSources(payload []byte, out *ipcWriter) {
	var req listSourcesReq
	if err := json.Unmarshal(payload, &req); err != nil {
		_ = out.sendJSON(msgListSourcesResp, listSourcesResp{Err: err.Error()})
		return
	}
	eng, err := liveengine.NewEngine()
	if err != nil {
		_ = out.sendJSON(msgListSourcesResp, listSourcesResp{Err: err.Error()})
		return
	}
	defer func() { _ = eng.Close() }()
	if req.Cameras {
		devices, err := eng.Cameras()
		resp := listSourcesResp{Cameras: devices}
		if err != nil {
			resp.Err = err.Error()
		}
		_ = out.sendJSON(msgListSourcesResp, resp)
		return
	}
	raw, err := eng.AudioApps(req.ExcludePID)
	if err != nil {
		_ = out.sendJSON(msgListSourcesResp, listSourcesResp{Err: err.Error()})
		return
	}
	apps := make([]AudioApp, len(raw))
	for i, a := range raw {
		apps[i] = AudioApp{PID: a.PID, ID: a.ID, Name: a.Name, Active: a.Active}
	}
	_ = out.sendJSON(msgListSourcesResp, listSourcesResp{Apps: apps})
}

func runWorkerPreviewLoop(payload []byte, in *ipcReader, out *ipcWriter) {
	eng, err := liveengine.NewEngine()
	if err != nil {
		out.sendError(err)
		return
	}
	requests := make(chan []byte, 1)
	stop := make(chan struct{})
	go func() {
		defer close(stop)
		for {
			kind, body, err := in.recv()
			if err != nil || kind != msgPreviewOpen {
				return
			}
			requests <- body
		}
	}()
	for {
		var req previewOpenReq
		err = json.Unmarshal(payload, &req)
		if err == nil {
			err = renderPreview(eng, req, out, stop)
		}
		if err != nil {
			out.sendError(err)
		} else {
			_ = out.send(msgDone, nil)
		}
		select {
		case <-stop:
			return
		case payload = <-requests:
		}
	}
}

func isCamera(kind string) bool {
	return kind == "camera" || kind == "v4l2"
}

func captureNextInto(cap liveengine.VideoCapture, timeoutMs int, buf **native.Buffer) (liveengine.CapturedFrameInfo, error) {
	if *buf == nil {
		*buf = native.NewBuffer(1)
	}
	info, err := cap.NextFrame(timeoutMs, *buf)
	if err == nil && !info.Image.HasFrame && info.Image.RequiredBytes > 0 {
		*buf = growBuffer(*buf, info.Image.RequiredBytes)
		info, err = cap.NextFrame(0, *buf)
	}
	return info, err
}

func renderPreview(eng liveengine.Engine, req previewOpenReq, out *ipcWriter, stop <-chan struct{}) error {
	cap, err := openCapture(eng, req.CapKind, req.Target, req.HasExtraFD, req.FPS, req.MaxHeight)
	if err != nil {
		return err
	}
	defer func() { _ = cap.Close() }()
	deadline := time.Now().Add(4 * time.Second)
	ticker := time.NewTicker(time.Second / time.Duration(max(1, req.FPS)))
	defer ticker.Stop()
	var buf *native.Buffer
	var readbackErr error
	for {
		frame, err := captureNextInto(cap, 80, &buf)
		if err != nil {
			return err
		}
		if frame.GPUFrameID != 0 {
			slot := yuvSlot{engine: eng, gpuFrameID: frame.GPUFrameID, info: frame.Image, buf: buf}
			err = slot.ensureCPU()
			_ = eng.ReleaseGPUFrame(frame.GPUFrameID)
			if err != nil {
				if frame.GPUDeviceID == 0 || readbackErr != nil {
					return err
				}
				readbackErr = err
				deadline = time.Now().Add(4 * time.Second)
				continue
			}
			frame.Image, buf = slot.info, slot.buf
		}
		if frame.Image.HasFrame {
			if err = out.sendYUVInfo(frame.Image, buf.Bytes(), 0); err != nil || req.One {
				return err
			}
			deadline = time.Time{}
		} else if !deadline.IsZero() && time.Now().After(deadline) {
			if readbackErr != nil {
				return readbackErr
			}
			return ErrNoPreview
		}
		select {
		case <-stop:
			return nil
		case <-ticker.C:
		}
	}
}

func openCapture(eng liveengine.Engine, kind, target string, extra bool, fps, height int) (liveengine.VideoCapture, error) {
	fd := -1
	if extra {
		fd = 3
	}
	return platformCapture(eng, liveengine.CaptureConfig{Kind: kind, Target: target, FD: fd, FPS: fps, MaxHeight: height})
}

type latestSlotSender struct {
	lease       textureLease
	sharing     bool
	log         func(string, ...any)
	shm         *shmRing
	ch          chan *yuvSlot
	done        chan struct{}
	once        sync.Once
	nextPreview time.Time
}

// Throttle on the publisher thread before a synchronous GPU readback.
func (s *latestSlotSender) preview(slot *yuvSlot, now time.Time) error {
	if now.Before(s.nextPreview) {
		return nil
	}
	const interval = time.Second / PreviewFPS
	if now.Sub(s.nextPreview) >= interval {
		s.nextPreview = now
	}
	s.nextPreview = s.nextPreview.Add(interval)
	if slot.gpuFrameID != 0 && !slot.cpuReady && s.shm.shareTexture() {
		info, err := slot.engine.ShareGPUFrame(slot.gpuFrameID)
		if err != nil {
			s.disableTextures(err)
		} else if info.SharedError != 0 {
			s.disableTextures(fmt.Errorf("D3D11 HRESULT 0x%08X", info.SharedError))
		} else if info.SharedHandle != 0 && s.retainTexture(&info) {
			// Keep the encoder's NV12 metadata independent of the BGRA preview.
			pushLatestSlot(s.ch, &yuvSlot{info: info})
			return nil
		}
	}
	if err := slot.ensureCPU(); err != nil {
		return err
	}
	pushLatestSlot(s.ch, slot)
	return nil
}

func (s *latestSlotSender) retainTexture(info *liveengine.YUVFrameInfo) bool {
	if err := s.lease.retain(s.shm, info); err != nil {
		s.disableTextures(err)
		return false
	}
	return true
}

func (s *latestSlotSender) disableTextures(err error) {
	if s.shm.disableTextures() {
		s.log("shared texture: %v", err)
	}
}

func (s *latestSlotSender) releaseTexture() {
	if err := s.lease.release(s.shm); err != nil {
		s.log("release shared texture: %v", err)
	}
}

func (s *latestSlotSender) sharingStopped() bool {
	if !s.sharing || s.shm.shareTexture() {
		return false
	}
	s.sharing = false
	s.releaseTexture()
	return true
}

func newLatestSlotSender(out *ipcWriter, shm *shmRing, log func(string, ...any)) *latestSlotSender {
	s := &latestSlotSender{
		shm:     shm,
		sharing: shm.shareTexture(),
		log:     log,
		ch:      make(chan *yuvSlot, 1),
		done:    make(chan struct{}),
	}
	go func() {
		defer close(s.done)
		for slot := range s.ch {
			var err error
			switch {
			case shm != nil && slot.info.SharedHandle != 0:
				err = out.sendTexture(slot.info, shm.sent.Add(1))
			case shm == nil:
				err = out.sendYUVInfo(slot.info, slot.buf.Bytes(), 0)
			case !shm.WriteInfo(slot.info, slot.buf.Bytes()):
				err = out.sendYUVInfo(slot.info, slot.buf.Bytes(), shm.sent.Load())
			default:
				err = out.send(msgYUVShmNotify)
			}
			slot.release()
			if err != nil {
				for leftover := range s.ch {
					leftover.release()
				}
				return
			}
		}
	}()
	return s
}

// pushLatestSlot replaces any unconsumed queued slot, releasing it back to the pool.
func pushLatestSlot(ch chan *yuvSlot, slot *yuvSlot) {
	slot.refs.Add(1)
	select {
	case ch <- slot:
		return
	default:
	}
	select {
	case old := <-ch:
		old.release()
	default:
	}
	ch <- slot
}

func (s *latestSlotSender) close() {
	s.once.Do(func() {
		close(s.ch)
		<-s.done
		s.releaseTexture()
	})
}

func captureFrames(eng liveengine.Engine, req publishStartReq, pool *yuvSlotPool, frames chan *yuvSlot, stop <-chan struct{}, log func(string, ...any)) error {
	// WinRT capture and teardown must run in the apartment that opened it.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	cap, err := openCapture(eng, req.CapKind, req.Target, req.HasExtraFD, req.Settings.FPS, req.Settings.Height)
	if err != nil {
		return err
	}
	defer func() { _ = cap.Close() }()
	var backend string
	ticker := time.NewTicker(time.Second / time.Duration(max(1, req.Settings.FPS)))
	defer ticker.Stop()
	lastCapture := time.Now()
	lastReport := lastCapture
	count := 0
	var current *yuvSlot
	defer func() { current.release() }()
	expectedBytes := max(1, req.Settings.Height*16/9*req.Settings.Height*3/2)
	for {
		slot := pool.get(expectedBytes)
		f, err := captureNextInto(cap, 1, &slot.buf)
		if err != nil {
			slot.release()
			return err
		}
		now := time.Now()
		if f.Image.HasFrame {
			slot.engine = eng
			slot.info = f.Image
			slot.gpuFrameID = f.GPUFrameID
			slot.gpuDeviceID = f.GPUDeviceID
			slot.sourceWidth = f.SourceWidth
			slot.sourceHeight = f.SourceHeight
			if current == nil || current.gpuDeviceID != f.GPUDeviceID {
				backend, _ = cap.BackendInfo()
			}
			slot.backend, slot.colorInfo = backend, f.ColorInfo
			if f.GPUFrameID == 0 {
				expectedBytes = f.Image.YLen + f.Image.ULen + f.Image.VLen
			} else {
				expectedBytes = 1
			}
			current.release()
			current = slot
			lastCapture = now
			count++
		} else {
			slot.release()
			if now.Sub(lastCapture) > 5*time.Second {
				if current == nil {
					return ErrNoCapture
				}
				if isCamera(req.CapKind) {
					return ErrCameraTimeout
				}
			}
		}
		// A still desktop still needs a frame when a viewer requests an IDR.
		if current != nil {
			pushLatestSlot(frames, current)
		}
		if elapsed := now.Sub(lastReport); elapsed >= 5*time.Second {
			log("capture backend=%s fresh=%.1ffps target=%d", backend, float64(count)/elapsed.Seconds(), req.Settings.FPS)
			lastReport, count = now, 0
		}
		select {
		case <-stop:
			return nil
		case <-ticker.C:
		}
	}
}

func runWorkerPublish(payload []byte, in *ipcReader, out *ipcWriter) {
	sendLog := func(format string, args ...any) {
		_ = out.send(msgLog, fmt.Appendf(nil, format, args...))
	}

	var req publishStartReq
	if err := json.Unmarshal(payload, &req); err != nil {
		out.sendError(err)
		return
	}
	eng, err := liveengine.NewEngine()
	if err != nil {
		out.sendError(err)
		return
	}

	var previewShm *shmRing
	if req.PreviewShm != "" {
		if ring, err := openShmRing(req.PreviewShm); err != nil {
			sendLog("preview shm open failed: %v", err)
		} else {
			previewShm = ring
		}
	}

	var (
		viewers       atomic.Pointer[[2]int]
		previewPaused atomic.Bool
		keyframes     [2]atomic.Bool
	)
	viewers.Store(new([2]int))
	stopCh := make(chan struct{})
	var stopOnce sync.Once
	stopAll := func() { stopOnce.Do(func() { close(stopCh) }) }

	go func() {
		defer func() {
			stopAll()
			// Guard against wedged GPU drivers if parent closes stdin or dies.
			time.AfterFunc(1500*time.Millisecond, func() { os.Exit(0) })
		}()
		for {
			kind, body, err := in.recv()
			if err != nil {
				return
			}
			var ctrl publishCtrlReq
			if kind != msgPublishCtrl || json.Unmarshal(body, &ctrl) != nil {
				continue
			}
			if ctrl.Viewers != nil {
				viewers.Store(ctrl.Viewers)
			}
			if ctrl.PreviewPaused != nil {
				previewPaused.Store(*ctrl.PreviewPaused)
			}
			if track := ctrl.ForceKeyframe; track != nil && *track >= 0 && *track < len(keyframes) {
				keyframes[*track].Store(true)
			}
		}
	}()
	pool := &yuvSlotPool{}
	frames := make(chan *yuvSlot, 1)
	var captureWG sync.WaitGroup
	defer func() {
		captureWG.Wait()
		select {
		case stale := <-frames:
			stale.release()
		default:
		}
	}()
	defer stopAll()
	captureWG.Go(func() {
		if err := captureFrames(eng, req, pool, frames, stopCh, sendLog); err != nil {
			out.sendError(err)
			stopAll()
		}
	})
	var firstSlot *yuvSlot
	select {
	case <-stopCh:
		return
	case firstSlot = <-frames:
	}
	backendInfo := firstSlot.backend
	firstYUV := firstSlot.info
	sendLog("capture backend=%s color=%s src=%dx%d out=%dx%d fps=%d kbps=%d",
		backendInfo, firstSlot.colorInfo, firstSlot.sourceWidth, firstSlot.sourceHeight,
		firstYUV.Width, firstYUV.Height, req.Settings.FPS, req.Settings.Kbps)

	var liveAudio liveengine.LiveAudio
	if req.Audio.Enabled() {
		var excludePID, discoverPID uint32
		if req.Audio.Dynamic {
			discoverPID = req.ExcludePID
		}
		if req.Audio.System {
			excludePID = req.ExcludePID
		}
		la, err := eng.OpenLiveAudio(liveengine.LiveAudioConfig{
			SystemExcludePID: excludePID,
			DiscoverPID:      discoverPID,
			Apps:             req.Audio.IDs,
			Gains:            req.Audio.Gains,
			MasterGain:       req.Audio.Volume,
			BitrateKbps:      req.Settings.AudioKbps,
		})
		if err != nil {
			firstSlot.release()
			out.sendError(err)
			return
		}
		liveAudio = la
		defer func() { _ = liveAudio.Close() }()
		sendLog("live audio opened system=%t apps=%d bitrate=%dkbps", req.Audio.System, len(req.Audio.IDs), req.Settings.AudioKbps)
	}

	if err := out.sendJSON(msgPublishReady, publishReadyResp{
		BackendInfo: backendInfo,
		ColorInfo:   firstSlot.colorInfo,
		Width:       firstYUV.Width,
		Height:      firstYUV.Height,
	}); err != nil {
		firstSlot.release()
		return
	}

	preview := os.NewFile(req.PreviewFD, "live-preview")
	if preview == nil {
		firstSlot.release()
		out.sendError(errors.New("invalid preview pipe"))
		return
	}
	defer func() { _ = preview.Close() }()
	previewSender := newLatestSlotSender(newIPCWriter(preview), previewShm, sendLog)
	defer previewSender.close()

	sendPreview := func(slot *yuvSlot) {
		if !previewPaused.Load() {
			if err := previewSender.preview(slot, time.Now()); err != nil {
				sendLog("preview readback failed: %v", err)
			}
		}
		if previewSender.sharingStopped() {
			if err := eng.ResetGPUPreview(); err != nil {
				sendLog("reset GPU preview: %v", err)
			}
		}
	}
	sendPreview(firstSlot)
	firstSlot.release()

	var audioWG sync.WaitGroup
	if liveAudio != nil {
		audioWG.Go(func() {
			opusBuf := native.NewBuffer(audioRTPMTU)
			for {
				select {
				case <-stopCh:
					return
				default:
				}
				pkt, err := liveAudio.NextPacket(100, opusBuf)
				if err != nil {
					out.sendError(err)
					stopAll()
					return
				}
				if pkt.Size <= 0 {
					continue
				}
				if err := out.sendAudioPacket(pkt.Samples, opusBuf.Bytes()[:pkt.Size]); err != nil {
					return
				}
				runtime.KeepAlive(opusBuf)
			}
		})
	}
	defer audioWG.Wait()
	defer stopAll()
	// FFmpeg's Media Foundation backend pairs COM initialization and teardown.
	if runtime.GOOS == "windows" {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
	}
	encoders := [2]publishEncoder{
		{engine: eng, settings: req.Settings, candidates: req.Encoders, log: sendLog},
		{engine: eng, settings: req.Settings, candidates: req.FallbackEncoders, log: sendLog},
	}
	encoders[1].settings.Codec = H264
	for i := range encoders {
		defer encoders[i].close()
	}
	start := time.Now()
	var previous publishStatus
	var lastStatus time.Time
	for {
		var slot *yuvSlot
		select {
		case <-stopCh:
			return
		case slot = <-frames:
		}
		ptsUs := time.Since(start).Microseconds()
		status := publishStatus{Viewers: *viewers.Load()}
		// Release unused hardware sessions before opening another codec.
		for i, n := range status.Viewers {
			if n == 0 {
				encoders[i].close()
			}
		}
		for i, n := range status.Viewers {
			if n == 0 {
				continue
			}
			e := &encoders[i]
			packets, err := e.encode(slot, ptsUs, keyframes[i].Swap(false))
			if err != nil {
				slot.release()
				out.sendError(err)
				return
			}
			status.Encoders[i] = e.name
			for _, pkt := range packets {
				if err := out.sendVideoPacket(byte(i), pkt.Keyframe, pkt.PTSUs, pkt.Data); err != nil {
					slot.release()
					return
				}
			}
		}
		// With no video packets, progress through the capture loop feeds the watchdog.
		if status != previous || (status.Viewers == [2]int{} && time.Since(lastStatus) >= 2*time.Second) {
			if err := out.sendJSON(msgPublishStatus, status); err != nil {
				slot.release()
				return
			}
			previous, lastStatus = status, time.Now()
		}
		sendPreview(slot)
		slot.release()
	}
}

func runWorkerWatch(payload []byte, in *ipcReader, out *ipcWriter) {
	sendLog := func(format string, args ...any) {
		_ = out.send(msgLog, fmt.Appendf(nil, format, args...))
	}

	var req watchStartReq
	if err := json.Unmarshal(payload, &req); err != nil {
		out.sendError(err)
		return
	}
	eng, err := liveengine.NewEngine()
	if err != nil {
		out.sendError(err)
		return
	}

	var frameShm *shmRing
	if req.FrameShm != "" {
		if ring, err := openShmRing(req.FrameShm); err != nil {
			sendLog("watch shm open failed: %v", err)
		} else {
			frameShm = ring
		}
	}

	frameSender := newLatestSlotSender(out, frameShm, sendLog)
	defer frameSender.close()
	decIdx := 0
	var dec liveengine.VideoDecoder
	var lastOutput time.Time
	failStreak := 0

	openNext := func(cause error) error {
		if dec != nil {
			_ = dec.Close()
			dec = nil
		}
		for decIdx < len(req.Decoders) {
			name := req.Decoders[decIdx]
			decIdx++
			d, err := eng.OpenVideoDecoder(liveengine.VideoDecoderConfig{
				Codec:        req.Codec,
				Backend:      name,
				ShareTexture: frameSender.sharing,
			})
			if err != nil {
				cause = err
				sendLog("decoder=%s open failed: %v", name, err)
				continue
			}
			sendLog("decoder=%s codec=%s opened", name, req.Codec)
			dec = d
			lastOutput = time.Time{}
			failStreak = 0
			return nil
		}
		if cause != nil {
			return cause
		}
		return &CodecError{Codec: req.Codec, Decoder: true}
	}

	defer func() {
		if dec != nil {
			_ = dec.Close()
		}
	}()

	if err := openNext(nil); err != nil {
		out.sendError(err)
		return
	}

	pool := &yuvSlotPool{}

	inBuf := native.NewBuffer(256 * 1024)
	expectedOutBytes := 1280 * 720 * 3 / 2

	for {
		kind, body, err := in.recv()
		if err != nil {
			time.AfterFunc(1500*time.Millisecond, func() { os.Exit(0) })
			return
		}
		if kind != msgWatchPacket && kind != msgWatchHiddenPacket {
			continue
		}
		pkt, err := decodeWatchPacketPayload(body)
		if err != nil {
			continue
		}
		if frameSender.sharingStopped() {
			if err := dec.SetShareTexture(false); err != nil {
				out.sendError(err)
				return
			}
		}
		inBuf = growBuffer(inBuf, len(pkt.data))
		copy(inBuf.Bytes(), pkt.data)
		for {
			if lastOutput.IsZero() {
				if !pkt.keyframe {
					break
				}
				lastOutput = time.Now()
			}
			slot := pool.get(expectedOutBytes)
			info, err := dec.Decode(inBuf, len(pkt.data), pkt.ptsUs, slot.buf)
			for err == nil {
				if info.SharedError != 0 {
					frameSender.disableTextures(fmt.Errorf("D3D11 HRESULT 0x%08X", info.SharedError))
				}
				if !info.HasFrame {
					if info.RequiredBytes <= slot.buf.Len() {
						break
					}
					slot.ensureSize(info.RequiredBytes)
				} else {
					lastOutput = time.Now()
					expectedOutBytes = info.YLen + info.ULen + info.VLen
					if kind == msgWatchPacket && (info.SharedHandle == 0 || frameSender.retainTexture(&info)) {
						slot.info = info
						pushLatestSlot(frameSender.ch, slot)
						slot.release()
						slot = pool.get(expectedOutBytes)
					}
				}
				if frameSender.sharingStopped() {
					if err = dec.SetShareTexture(false); err != nil {
						break
					}
				}
				info, err = dec.Drain(slot.buf)
			}
			slot.release()
			if err != nil {
				failStreak++
				sendLog("decoder=%s decode: %v", req.Decoders[decIdx-1], err)
			} else {
				failStreak = 0
			}
			if failStreak < 5 && time.Since(lastOutput) < 2*time.Second {
				break
			}
			sendLog("decoder=%s stalled, switching fallback", req.Decoders[decIdx-1])
			if err == nil {
				err = ErrDecoderStalled
			}
			if err := openNext(err); err != nil {
				out.sendError(err)
				return
			}
			_ = out.send(msgWatchNeedPLI, nil)
		}
	}
}

func probeDirect(group string, out *ipcWriter) (liveengine.CodecInventory, error) {
	eng, err := liveengine.NewEngine()
	if err != nil {
		return liveengine.CodecInventory{}, err
	}
	defer func() { _ = eng.Close() }()
	if group != "" {
		if err := out.send(msgProbeReady); err != nil {
			return liveengine.CodecInventory{}, err
		}
	}
	return eng.ProbeCodecs(group)
}
