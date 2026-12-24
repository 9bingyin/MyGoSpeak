package live

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo/i18n"
	"github.com/egoist/mygo/plugins/permissionflow"
	"github.com/honeybbq/teamspeak-go/stream"
)

const (
	WorkerProbe       = "probe"
	WorkerListSources = "list-sources"
)

type Manager struct {
	mu           sync.Mutex
	probes       probeCache
	activePeers  atomic.Int64
	workers      map[int]string
	lastCleanup  time.Time
	needsReclaim bool
	reclaim      *time.Timer
}

func (m *Manager) trackWorker(pid int, backend string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if backend != "" {
		if m.workers == nil {
			m.workers = make(map[int]string)
		}
		m.workers[pid] = backend
		if m.reclaim != nil {
			m.needsReclaim = m.reclaim.Stop()
			m.reclaim = nil
		}
		if backend != WorkerProbe && backend != WorkerListSources {
			m.needsReclaim = true
		}
		return
	}
	delete(m.workers, pid)
	if len(m.workers) == 0 {
		m.lastCleanup = time.Now()
		if m.needsReclaim {
			m.needsReclaim = false
			// Coalesce thumbnail workers and let the UI release its last bitmap first.
			m.reclaim = time.AfterFunc(2*time.Second, debug.FreeOSMemory)
		}
	}
}

func (m *Manager) WorkerProcesses() map[int]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return maps.Clone(m.workers)
}

func (m *Manager) MediaStats() (active int, peers int64, lastCleanup time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.workers), m.activePeers.Load(), m.lastCleanup
}

type workerProc struct {
	textures  textureReceiver
	previewFD uintptr
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	stdout    io.ReadCloser
	in        *ipcWriter
	out       *ipcReader
	done      chan struct{}
	waitErr   error
	once      sync.Once
	stderrMu  sync.Mutex
	stderrBuf []byte
}

func (m *Manager) spawnWorker(extraFD *os.File, label string) (*workerProc, error) {
	return m.startWorker(extraFD, label, nil, nil)
}

func (m *Manager) startWorker(extraFD *os.File, label string, preview *os.File, log DebugLog) (*workerProc, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(exe, MediaWorkerArg)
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
	defer func() { _ = writer.Close() }()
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
	m.trackWorker(cmd.Process.Pid, label)
	go func() {
		wp.waitErr = cmd.Wait()
		if wp.waitErr != nil {
			_, _ = fmt.Fprintf(wp, "\n%v", wp.waitErr)
		}
		m.trackWorker(cmd.Process.Pid, "")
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

func workerEOF(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

func (w *workerProc) exitError(err error) error {
	if !workerEOF(err) {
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

func (m *Manager) ProbeContext(ctx context.Context, softwareOnly bool) (CodecOptions, error) {
	return m.probes.probe(ctx, softwareOnly, m.runProbe)
}

func (m *Manager) runProbe(ctx context.Context, group string, ready func()) (probeResp, error) {
	wp, err := m.spawnWorker(nil, WorkerProbe)
	if err != nil {
		return probeResp{}, err
	}
	defer wp.close()
	stop := context.AfterFunc(ctx, func() { _ = wp.cmd.Process.Kill() })
	defer stop()

	if err := wp.in.sendJSON(msgProbeReq, probeReq{Group: group}); err != nil {
		return probeResp{}, err
	}
	kind, payload, err := wp.out.recv()
	started := group != "" && kind == msgProbeReady && err == nil
	if started {
		ready()
		kind, payload, err = wp.out.recv()
	}
	if err != nil {
		if ctx.Err() != nil {
			return probeResp{}, ctx.Err()
		}
		// Only cache an abnormal exit after the engine entered the driver probe.
		if started && workerEOF(err) {
			wp.close()
			if wp.waitErr != nil {
				return probeResp{}, wp.waitErr
			}
		}
		return probeResp{}, wp.exitError(err)
	}
	if kind != msgProbeResp {
		return probeResp{}, fmt.Errorf("unexpected probe response kind %d", kind)
	}
	var resp probeResp
	if err := json.Unmarshal(payload, &resp); err != nil {
		return probeResp{}, err
	}
	if resp.Err != "" {
		return probeResp{}, errors.New(resp.Err)
	}
	return resp, nil
}

// Keep device drivers and Liveengine out of the UI process.
func (m *Manager) listSources(ctx context.Context, req listSourcesReq) (*listSourcesResp, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	wp, err := m.spawnWorker(nil, WorkerListSources)
	if err != nil {
		return nil, err
	}
	defer wp.close()

	stopWatch := context.AfterFunc(ctx, wp.close)
	defer stopWatch()

	if err := wp.in.sendJSON(msgListSourcesReq, req); err != nil {
		return nil, err
	}
	kind, payload, err := wp.out.recv()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, wp.exitError(err)
	}
	if kind != msgListSourcesResp {
		return nil, fmt.Errorf("unexpected source list response kind %d", kind)
	}
	var resp listSourcesResp
	if err := json.Unmarshal(payload, &resp); err != nil {
		return nil, err
	}
	if resp.Err != "" {
		return nil, errors.New(resp.Err)
	}
	return &resp, nil
}

func (m *Manager) Sources(ctx context.Context, kind stream.Source) ([]Source, error) {
	if kind != stream.SourceCamera || runtime.GOOS == "linux" {
		return platformSources(kind)
	}
	status, err := permissionflow.Request(ctx, permissionflow.Camera)
	if err != nil {
		return nil, err
	}
	if status != permissionflow.Granted {
		return nil, ErrCameraPermission
	}
	resp, err := m.listSources(ctx, listSourcesReq{Cameras: true})
	if err != nil {
		return nil, err
	}
	return cameraSources(resp.Cameras), nil
}

func (m *Manager) AudioApps(ctx context.Context, src Source) ([]AudioApp, error) {
	resp, err := m.listSources(ctx, listSourcesReq{ExcludePID: uint32(os.Getpid())})
	if err != nil {
		return nil, err
	}
	if src.Kind == stream.SourceWindow {
		return recommendWindowAudio(src, resp.Apps), nil
	}
	return resp.Apps, nil
}

// A picker serializes thumbnails through one process. Cancellation retires that
// process, so a late stop or frame cannot affect the next source.
type Previewer struct {
	manager *Manager
	mu      sync.Mutex
	worker  *workerProc
}

func (p *Previewer) Show(ctx context.Context, src Source, one bool, show func(*Frame)) (err error) {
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
		defer func() { _ = fd.Close() }()
		p.resetWorkerLocked()
		defer p.resetWorkerLocked()
	}
	if p.worker == nil {
		p.worker, err = p.manager.spawnWorker(fd, "preview")
		if err != nil {
			return err
		}
	}
	wp := p.worker
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	watchPermission(ctx, src.closed, stop)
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
	req := captureRequest{
		CapKind: src.CapKind, Target: target, SourcePID: src.PID, HasExtraFD: fd != nil,
		One: one, MaxHeight: 480, FPS: 15, Locale: i18n.Locale(),
	}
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
		case msgYUVFrame, msgPreviewIdle:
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
			if kind == msgPreviewIdle {
				continue
			}
			yuv, decodeErr := decodeYUVPayload(payload)
			if decodeErr != nil {
				return decodeErr
			}
			if ctx.Err() == nil {
				show(yuv)
			}
		case msgDone:
			return nil
		case msgError:
			return workerError(string(payload))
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

func (m *Manager) NewPreviewer() *Previewer { return &Previewer{manager: m} }
