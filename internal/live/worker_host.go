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
	case msgAudioAppsReq:
		runWorkerAudioApps(payload, out)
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
	opts, err := probeDirect(Settings{SoftwareOnly: req.SoftwareOnly, DisableOpenH264: req.DisableOpenH264})
	resp := probeResp{Options: opts}
	if err != nil {
		resp.Err = err.Error()
	}
	_ = out.sendJSON(msgProbeResp, resp)
}

func runWorkerAudioApps(payload []byte, out *ipcWriter) {
	var req audioAppsReq
	if err := json.Unmarshal(payload, &req); err != nil {
		_ = out.sendJSON(msgAudioAppsResp, audioAppsResp{Err: err.Error()})
		return
	}
	eng, err := liveengine.NewEngine()
	if err != nil {
		_ = out.sendJSON(msgAudioAppsResp, audioAppsResp{Err: err.Error()})
		return
	}
	raw, err := eng.AudioApps(req.ExcludePID)
	if err != nil {
		_ = out.sendJSON(msgAudioAppsResp, audioAppsResp{Err: err.Error()})
		return
	}
	apps := make([]AudioApp, len(raw))
	for i, a := range raw {
		apps[i] = AudioApp{PID: a.PID, ID: a.ID, Name: a.Name, Active: a.Active}
	}
	_ = out.sendJSON(msgAudioAppsResp, audioAppsResp{Apps: apps})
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

func renderPreview(eng liveengine.Engine, req previewOpenReq, out *ipcWriter, stop <-chan struct{}) error {
	cap, err := openCapture(eng, req.CapKind, req.Target, req.HasExtraFD, req.FPS, req.MaxHeight)
	if err != nil {
		return err
	}
	defer func() { _ = cap.Close() }()
	deadline := time.Now().Add(4 * time.Second)
	ticker := time.NewTicker(time.Second / time.Duration(max(1, req.FPS)))
	defer ticker.Stop()
	for {
		frame, err := cap.NextFrame(80)
		if err != nil {
			return err
		}
		if frame != nil {
			if err = out.sendYUV(frame.Image); err != nil || req.One {
				return err
			}
			deadline = time.Time{}
		} else if !deadline.IsZero() && time.Now().After(deadline) {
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

type latestFrameSender struct {
	ch   chan liveengine.YUVFrame
	done chan struct{}
	once sync.Once
}

func newLatestFrameSender(out *ipcWriter, minInterval time.Duration) *latestFrameSender {
	s := &latestFrameSender{
		ch:   make(chan liveengine.YUVFrame, 1),
		done: make(chan struct{}),
	}
	go func() {
		defer close(s.done)
		var next time.Time
		for f := range s.ch {
			if minInterval > 0 {
				now := time.Now()
				if now.Before(next) {
					continue
				}
				if now.Sub(next) >= minInterval {
					next = now
				}
				next = next.Add(minInterval)
			}
			if err := out.sendYUV(f); err != nil {
				return
			}
		}
	}()
	return s
}

// A single producer replaces stale frames instead of blocking the capture thread.
func pushLatest[T any](ch chan T, f T) {
	select {
	case ch <- f:
		return
	default:
	}
	select {
	case <-ch:
	default:
	}
	ch <- f
}

func (s *latestFrameSender) close() {
	s.once.Do(func() {
		close(s.ch)
		<-s.done
	})
}

type captureSample struct {
	*liveengine.CapturedFrame
	backend string
}

func captureFrames(eng liveengine.Engine, req publishStartReq, frames chan captureSample, stop <-chan struct{}, log func(string, ...any)) error {
	// WinRT capture and teardown must run in the apartment that opened it.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	cap, err := openCapture(eng, req.CapKind, req.Target, req.HasExtraFD, req.Settings.FPS, req.Settings.Height)
	if err != nil {
		return err
	}
	defer func() { _ = cap.Close() }()
	backend, _ := cap.BackendInfo()
	ticker := time.NewTicker(time.Second / time.Duration(max(1, req.Settings.FPS)))
	defer ticker.Stop()
	lastCapture := time.Now()
	lastReport := lastCapture
	count := 0
	var current *liveengine.CapturedFrame
	for {
		f, err := cap.NextFrame(1)
		if err != nil {
			return err
		}
		now := time.Now()
		if f != nil {
			current = f
			lastCapture = now
			count++
		} else if now.Sub(lastCapture) > 5*time.Second {
			if current == nil {
				return ErrNoCapture
			}
			if isCamera(req.CapKind) {
				return ErrCameraTimeout
			}
		}
		// A still desktop still needs a frame when a viewer requests an IDR.
		if current != nil {
			pushLatest(frames, captureSample{current, backend})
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
	frames := make(chan captureSample, 1)
	var captureWG sync.WaitGroup
	defer captureWG.Wait()
	defer stopAll()
	captureWG.Go(func() {
		if err := captureFrames(eng, req, frames, stopCh, sendLog); err != nil {
			out.sendError(err)
			stopAll()
		}
	})
	var firstFrame captureSample
	select {
	case <-stopCh:
		return
	case firstFrame = <-frames:
	}
	backendInfo := firstFrame.backend
	firstYUV := firstFrame.Image
	sendLog("capture backend=%s color=%s src=%dx%d out=%dx%d fps=%d kbps=%d",
		backendInfo, firstFrame.ColorInfo, firstFrame.SourceWidth, firstFrame.SourceHeight,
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
			out.sendError(err)
			return
		}
		liveAudio = la
		defer func() { _ = liveAudio.Close() }()
		sendLog("live audio opened system=%t apps=%d bitrate=%dkbps", req.Audio.System, len(req.Audio.IDs), req.Settings.AudioKbps)
	}

	if err := out.sendJSON(msgPublishReady, publishReadyResp{
		BackendInfo: backendInfo,
		ColorInfo:   firstFrame.ColorInfo,
		Width:       firstYUV.Width,
		Height:      firstYUV.Height,
	}); err != nil {
		return
	}

	preview := os.NewFile(req.PreviewFD, "live-preview")
	if preview == nil {
		out.sendError(errors.New("invalid preview pipe"))
		return
	}
	defer func() { _ = preview.Close() }()
	previewSender := newLatestFrameSender(newIPCWriter(preview), time.Second/PreviewFPS)
	defer previewSender.close()

	if !previewPaused.Load() {
		pushLatest(previewSender.ch, firstYUV)
	}

	var audioWG sync.WaitGroup
	if liveAudio != nil {
		audioWG.Go(func() {
			for {
				select {
				case <-stopCh:
					return
				default:
				}
				pkt, err := liveAudio.NextPacket(100)
				if err != nil {
					out.sendError(err)
					stopAll()
					return
				}
				if len(pkt.Data) == 0 {
					continue
				}
				if err := out.send(msgEncodedAudio, encodeAudioPayload(pkt.Samples, pkt.Data)); err != nil {
					return
				}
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
		var yuv liveengine.YUVFrame
		select {
		case <-stopCh:
			return
		case f := <-frames:
			yuv = f.Image
		}
		yuv.PTSUs = time.Since(start).Microseconds()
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
			packets, err := e.encode(yuv, keyframes[i].Swap(false))
			if err != nil {
				out.sendError(err)
				return
			}
			status.Encoders[i] = e.name
			for _, pkt := range packets {
				if err := out.send(msgEncodedVideo, encodeVideoPayload(byte(i), pkt.Keyframe, pkt.PTSUs, pkt.Data)); err != nil {
					return
				}
			}
		}
		// With no video packets, progress through the capture loop feeds the watchdog.
		if status != previous || (status.Viewers == [2]int{} && time.Since(lastStatus) >= 2*time.Second) {
			if err := out.sendJSON(msgPublishStatus, status); err != nil {
				return
			}
			previous, lastStatus = status, time.Now()
		}
		if !previewPaused.Load() {
			pushLatest(previewSender.ch, yuv)
		}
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
				Codec:   req.Codec,
				Backend: name,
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

	frameSender := newLatestFrameSender(out, 0)
	defer frameSender.close()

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
		for {
			if lastOutput.IsZero() {
				if !pkt.keyframe {
					break
				}
				lastOutput = time.Now()
			}
			frames, err := dec.Decode(pkt.data, pkt.ptsUs)
			if err != nil {
				failStreak++
				sendLog("decoder=%s decode: %v", req.Decoders[decIdx-1], err)
			} else {
				failStreak = 0
				for _, f := range frames {
					lastOutput = time.Now()
					if kind == msgWatchPacket {
						pushLatest(frameSender.ch, f)
					}
				}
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

func probeDirect(s Settings) ([3]Options, error) {
	eng, err := liveengine.NewEngine()
	if err != nil {
		return [3]Options{}, err
	}
	defer func() { _ = eng.Close() }()
	inv, err := eng.ProbeCodecs(s.SoftwareOnly, s.DisableOpenH264)
	if err != nil {
		return [3]Options{}, err
	}
	return optionsFromInventory(inv), nil
}
