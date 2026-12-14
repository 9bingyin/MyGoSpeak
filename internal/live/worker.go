package live

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo/i18n"
	"github.com/egoist/mygo/ui"

	"teamspeak-client/internal/liveengine"
	"teamspeak-client/locales"
)

const MediaWorkerArg = "--media-worker"
const PreviewFPS = 30

type workerProc struct {
	previewFD uintptr
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	stdout    io.ReadCloser
	in        *ipcWriter
	out       *ipcReader
	done      chan struct{}
	once      sync.Once
	stderrMu  sync.Mutex
	stderrBuf []byte
}

func spawnWorker(extraFD *os.File, label string) (*workerProc, error) {
	return startWorker(extraFD, label, nil, nil)
}

func startWorker(extraFD *os.File, label string, preview *os.File, log DebugLog) (*workerProc, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(exe, MediaWorkerArg)
	cmd.Env = append(os.Environ(), "MYGO_LOCALE="+i18n.Locale())
	configureWorkerCmd(cmd, extraFD)
	var previewFD uintptr
	if preview != nil {
		previewFD, err = inheritPreview(cmd, preview)
		if err != nil {
			return nil, err
		}
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, writer, err := os.Pipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	defer writer.Close()
	wp := &workerProc{previewFD: previewFD, cmd: cmd, stdin: stdin, stdout: stdout, in: newIPCWriter(stdin), out: newIPCReader(stdout), done: make(chan struct{})}
	// The parent owns stdout so Wait cannot discard a short-lived child's final response.
	cmd.Stdout = writer
	cmd.Stderr = wp
	if log != nil {
		cmd.Stderr = io.MultiWriter(wp, log)
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, err
	}
	if err := attachWorkerProcess(cmd); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = stdout.Close()
		_ = stdin.Close()
		return nil, err
	}
	trackWorker(cmd.Process.Pid, label)
	go func() {
		if err := cmd.Wait(); err != nil {
			fmt.Fprintf(wp, "\n%v", err)
		}
		trackWorker(cmd.Process.Pid, "")
		close(wp.done)
	}()
	return wp, nil
}

func (w *workerProc) Write(p []byte) (int, error) {
	w.stderrMu.Lock()
	defer w.stderrMu.Unlock()
	w.stderrBuf = append(w.stderrBuf, p...)
	if len(w.stderrBuf) > 4096 {
		w.stderrBuf = w.stderrBuf[len(w.stderrBuf)-4096:]
	}
	return len(p), nil
}

func (w *workerProc) stderrTail() string {
	w.stderrMu.Lock()
	defer w.stderrMu.Unlock()
	return strings.TrimSpace(string(w.stderrBuf))
}

func (w *workerProc) exitError(err error) error {
	if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return err
	}
	// Wait briefly for stderr pipe to flush if the worker just crashed.
	select {
	case <-w.done:
	case <-time.After(150 * time.Millisecond):
	}
	if detail := w.stderrTail(); detail != "" {
		return errors.New(detail)
	}
	return err
}

func (w *workerProc) close() {
	w.once.Do(func() {
		kill := time.AfterFunc(1200*time.Millisecond, func() { _ = w.cmd.Process.Kill() })
		defer kill.Stop()
		_ = w.stdin.Close()
		<-w.done
		_ = w.stdout.Close()
	})
}

// Probe caches results per (SoftwareOnly, DisableOpenH264) in the parent process
// while executing the actual FFmpeg probe inside an isolated media worker subprocess.
var probeCache struct {
	sync.Mutex
	items map[probeReq][3]Options
}

func Probe(s Settings) ([3]Options, error) {
	return ProbeContext(context.Background(), s)
}

func ProbeContext(ctx context.Context, s Settings) ([3]Options, error) {
	key := probeReq{SoftwareOnly: s.SoftwareOnly, DisableOpenH264: s.DisableOpenH264}
	probeCache.Lock()
	if opts, ok := probeCache.items[key]; ok {
		probeCache.Unlock()
		return opts, nil
	}
	probeCache.Unlock()

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	wp, err := spawnWorker(nil, "probe")
	if err != nil {
		return [3]Options{}, err
	}
	defer wp.close()

	stopWatch := context.AfterFunc(ctx, wp.close)
	defer stopWatch()

	if err := wp.in.sendJSON(msgProbeReq, key); err != nil {
		return [3]Options{}, err
	}
	if kind, payload, err := wp.out.recv(); err != nil {
		if ctx.Err() != nil {
			return [3]Options{}, ctx.Err()
		}
		return [3]Options{}, wp.exitError(err)
	} else {
		if kind != msgProbeResp {
			return [3]Options{}, fmt.Errorf("unexpected probe response kind %d", kind)
		}
		var resp probeResp
		if err := json.Unmarshal(payload, &resp); err != nil {
			return [3]Options{}, err
		}
		if resp.Err != "" {
			return [3]Options{}, errors.New(resp.Err)
		}
		probeCache.Lock()
		if probeCache.items == nil {
			probeCache.items = make(map[probeReq][3]Options)
		}
		probeCache.items[key] = resp.Options
		probeCache.Unlock()
		return resp.Options, nil
	}
}

// AudioApps enumerates capturable applications inside a short-lived worker subprocess
// so the main UI process never loads Liveengine/WASAPI/PulseAudio.
func AudioApps(ctx context.Context) ([]AudioApp, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	wp, err := spawnWorker(nil, "audio-apps")
	if err != nil {
		return nil, err
	}
	defer wp.close()

	stopWatch := context.AfterFunc(ctx, wp.close)
	defer stopWatch()

	if err := wp.in.sendJSON(msgAudioAppsReq, audioAppsReq{ExcludePID: uint32(os.Getpid())}); err != nil {
		return nil, err
	}
	kind, payload, err := wp.out.recv()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, wp.exitError(err)
	}
	if kind != msgAudioAppsResp {
		return nil, fmt.Errorf("unexpected audio apps response kind %d", kind)
	}
	var resp audioAppsResp
	if err := json.Unmarshal(payload, &resp); err != nil {
		return nil, err
	}
	if resp.Err != "" {
		return nil, errors.New(resp.Err)
	}
	return resp.Apps, nil
}

// A picker serializes thumbnails through one process. Cancellation retires that
// process, so a late stop or frame cannot affect the next source.
type Previewer struct {
	mu     sync.Mutex
	worker *workerProc
}

func (p *Previewer) Show(ctx context.Context, src Source, one bool, show func(*ui.YUVImage)) (err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	var fd *os.File
	target := src.Target
	if src.openFD != nil {
		fd, target, err = src.openFD(ctx)
		if err != nil {
			return err
		}
		defer fd.Close()
		p.resetWorkerLocked()
		defer p.resetWorkerLocked()
	}
	if p.worker == nil {
		p.worker, err = spawnWorker(fd, "preview")
		if err != nil {
			return err
		}
	}
	wp := p.worker
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	cancel := context.AfterFunc(ctx, wp.close)
	timeout := time.AfterFunc(6*time.Second, func() { stop(context.DeadlineExceeded) })
	defer func() {
		if timeout != nil {
			timeout.Stop()
		}
		if cause := context.Cause(ctx); cause != nil {
			err = cause
		}
		if !cancel() || err != nil {
			p.resetWorkerLocked()
		}
	}()
	req := previewOpenReq{CapKind: src.CapKind, Target: target, HasExtraFD: fd != nil, One: one, MaxHeight: 480, FPS: 15}
	if one {
		req.MaxHeight = 270
	}
	if err = wp.in.sendJSON(msgPreviewOpen, req); err != nil {
		return err
	}
	for {
		var kind byte
		var payload []byte
		kind, payload, err = wp.out.recv()
		if err != nil {
			return wp.exitError(err)
		}
		switch kind {
		case msgYUVFrame:
			if timeout != nil {
				if !timeout.Stop() {
					return context.DeadlineExceeded
				}
				if isCamera(src.CapKind) && !one {
					timeout.Reset(6 * time.Second)
				} else {
					timeout = nil
				}
			}
			yuv, _, decodeErr := decodeYUVPayload(payload)
			if decodeErr != nil {
				return decodeErr
			}
			if ctx.Err() == nil {
				show(yuv)
			}
		case msgDone:
			return nil
		case msgError:
			return errors.New(string(payload))
		}
	}
}

func (p *Previewer) resetWorkerLocked() {
	if p.worker != nil {
		p.worker.close()
		p.worker = nil
	}
}

func (p *Previewer) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.resetWorkerLocked()
}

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
	opts, err := ProbeDirect(Settings{SoftwareOnly: req.SoftwareOnly, DisableOpenH264: req.DisableOpenH264})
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
	eng, err := getLocalEngine()
	if err != nil {
		_ = out.sendJSON(msgAudioAppsResp, audioAppsResp{Err: err.Error()})
		return
	}
	raw, err := eng.ListAudioApps(req.ExcludePID)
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
	eng, err := getLocalEngine()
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
	defer cap.Close()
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
			return errors.New(locales.NoPreview())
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
	defer cap.Close()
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
				return errors.New(locales.NoCapture())
			}
			if isCamera(req.CapKind) {
				return errors.New(locales.CameraTimeout())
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
	eng, err := getLocalEngine()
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
		defer liveAudio.Close()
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
	defer preview.Close()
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
	eng, err := getLocalEngine()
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
		return errors.New(locales.NoVideoDecoder(req.Codec))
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
				err = errors.New(locales.DecoderStalled())
			}
			if err := openNext(err); err != nil {
				out.sendError(err)
				return
			}
			_ = out.send(msgWatchNeedPLI, nil)
		}
	}
}
