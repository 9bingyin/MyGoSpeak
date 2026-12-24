package live

import (
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo/native"

	"mygospeak/internal/errutil"
	"mygospeak/internal/liveengine"
)

const initialEncodedBufBytes = 1 << 20 // 1 MiB reusable buffer for encoded access units

// yuvSlot owns a native.Buffer holding packed YUV planes and/or a GPU-resident
// NV12 frame handle inside liveengine.Engine, returning to its pool when all
// consumers (capture, encoder, preview) release it.
type yuvSlot struct {
	pool         *yuvSlotPool
	engine       liveengine.Engine
	buf          *native.Buffer
	info         liveengine.YUVFrameInfo
	gpuFrameID   int64
	gpuDeviceID  int64
	pauseReason  string
	cpuReady     bool
	readErr      error
	sourceWidth  int
	sourceHeight int
	backend      string
	colorInfo    string
	refs         atomic.Int32
}

func (s *yuvSlot) release() {
	if s == nil {
		return
	}
	if s.refs.Add(-1) == 0 {
		if s.gpuFrameID != 0 && s.engine != nil {
			_ = s.engine.ReleaseGPUFrame(s.gpuFrameID)
		}
		s.gpuFrameID = 0
		s.gpuDeviceID = 0
		s.readErr = nil
		s.engine = nil
		if s.pool != nil {
			s.pool.put(s)
		}
	}
}

func (s *yuvSlot) ensureCPU() error {
	if s.cpuReady || s.gpuFrameID == 0 || s.readErr != nil {
		return s.readErr
	}
	s.ensureSize(s.info.YLen + s.info.ULen + s.info.VLen)
	info, err := s.engine.ReadGPUFrame(s.gpuFrameID, s.buf)
	if err == nil && !info.HasFrame {
		err = errors.New("GPU frame readback returned no frame")
	}
	if err != nil {
		s.readErr = err
		return err
	}
	info.PTSUs = s.info.PTSUs
	s.info = info
	s.cpuReady = true
	return nil
}

// Native allocations are reclaimed by GC but don't contribute to the Go
// heap trigger. Grow geometrically during resize instead of once per frame.
func growBuffer(buf *native.Buffer, n int) *native.Buffer {
	if buf == nil {
		return native.NewBuffer(max(1, n))
	}
	if n <= buf.Len() {
		return buf
	}
	return native.NewBuffer(max(n, buf.Len()+buf.Len()/2))
}

func (s *yuvSlot) ensureSize(n int) {
	s.buf = growBuffer(s.buf, n)
}

type yuvSlotPool struct {
	mu   sync.Mutex
	free []*yuvSlot
}

func (p *yuvSlotPool) get(initialBytes int) *yuvSlot {
	p.mu.Lock()
	var s *yuvSlot
	if n := len(p.free); n > 0 {
		s = p.free[n-1]
		p.free = p.free[:n-1]
	}
	p.mu.Unlock()
	if s == nil {
		s = &yuvSlot{pool: p, buf: native.NewBuffer(max(initialBytes, 1))}
	} else if initialBytes > 0 {
		s.ensureSize(initialBytes)
	}
	s.pauseReason = ""
	s.cpuReady = false
	s.refs.Store(1)
	return s
}

func (p *yuvSlotPool) put(s *yuvSlot) {
	p.mu.Lock()
	if len(p.free) < 4 {
		p.free = append(p.free, s)
	}
	p.mu.Unlock()
}

type encodedPacket struct {
	Data     []byte
	PTSUs    int64
	Keyframe bool
}

type publishEncoder struct {
	outBuf                   *native.Buffer
	engine                   liveengine.Engine
	settings                 Settings
	candidates               []string
	log                      func(string, ...any)
	enc                      liveengine.VideoEncoder
	name                     string
	width, height            int
	headers                  parameterSets
	ready                    bool
	pauseReason              string
	gpuDeviceID              int64
	gpuDisabled              bool
	gpuLogged                bool
	lastOutput, keyRequested time.Time
	lastReport               time.Time
	frames                   int
	outScratch               []encodedPacket
}

func (e *publishEncoder) close() {
	if e.enc != nil {
		_ = e.enc.Close()
		e.enc = nil
		e.outBuf = nil
		e.headers = parameterSets{}
	}
}

func (e *publishEncoder) encodeFrame(slot *yuvSlot, gpu bool, ptsUs int64, force bool) (liveengine.EncodedBatch, error) {
	f := slot.info
	if !gpu && !f.HasFrame {
		return liveengine.EncodedBatch{}, errors.New("empty YUV frame")
	}
	if e.outBuf == nil {
		e.outBuf = native.NewBuffer(initialEncodedBufBytes)
	}
	var (
		batch liveengine.EncodedBatch
		err   error
	)
	switch {
	case gpu:
		batch, err = e.enc.EncodeGPU(slot.gpuFrameID, ptsUs, force, e.outBuf)
	case f.Format == "nv12":
		if f.Width != f.YStride || f.UStride != f.Width || f.VStride != 0 || f.YLen != f.Width*f.Height || f.ULen*2 != f.YLen || f.VLen != 0 {
			return liveengine.EncodedBatch{}, errors.New("invalid packed NV12 frame")
		}
		batch, err = e.enc.EncodeNV12(f.Width, f.Height, slot.buf, ptsUs, force, e.outBuf)
	default:
		if f.Width != f.YStride || f.UStride*2 != f.Width || f.VStride != f.UStride || f.YLen != f.Width*f.Height || f.ULen*4 != f.YLen || f.VLen != f.ULen {
			return liveengine.EncodedBatch{}, errors.New("invalid packed I420 frame")
		}
		batch, err = e.enc.EncodeI420(f.Width, f.Height, slot.buf, ptsUs, force, e.outBuf)
	}
	if err == nil && batch.RequiredBytes > 0 {
		e.outBuf = growBuffer(e.outBuf, batch.RequiredBytes)
		batch, err = e.enc.Drain(e.outBuf)
	}
	return batch, err
}

func (e *publishEncoder) encode(slot *yuvSlot, ptsUs int64, force bool) ([]encodedPacket, error) {
	f := slot.info
	var err error
	for {
		if e.enc == nil {
			if len(e.candidates) == 0 {
				if err == nil {
					err = ErrNoVideoEncoder
				}
				return nil, err
			}
			e.name = e.candidates[0]
			e.gpuDisabled = false
			e.gpuLogged = false
			e.log("opening encoder=%s %dx%d@%d", e.name, f.Width, f.Height, e.settings.FPS)
			cfg := liveengine.VideoEncoderConfig{
				Codec: e.settings.Codec, Backend: e.name,
				FPS: e.settings.FPS, Kbps: e.settings.Kbps,
			}
			// Zero dimensions defer opening FFmpeg until the first GPU frame
			// supplies its device. Don't create a throwaway CPU-input session.
			if slot.gpuFrameID == 0 {
				cfg.Width, cfg.Height = f.Width, f.Height
			}
			e.enc, err = e.engine.OpenVideoEncoder(cfg)
			if err != nil {
				e.enc = nil
				e.candidates = e.candidates[1:]
				e.log("encoder=%s open: %v", e.name, err)
				continue
			}
			e.width = 0
		}
		now := time.Now()
		if e.gpuDeviceID != slot.gpuDeviceID {
			e.gpuDeviceID = slot.gpuDeviceID
			e.gpuDisabled, e.gpuLogged = false, false
			e.width = 0
		}
		formatChanged := e.width != f.Width || e.height != f.Height
		if formatChanged {
			e.width, e.height = f.Width, f.Height
			e.headers = parameterSets{}
		}
		if formatChanged || e.pauseReason != slot.pauseReason {
			e.pauseReason = slot.pauseReason
			e.ready = false
			e.lastOutput, e.keyRequested = now, now
			e.lastReport, e.frames = now, 0
			force = true
		}
		if force && e.keyRequested.IsZero() {
			e.keyRequested = now
		}
		gpuInput := slot.gpuFrameID != 0 && !e.gpuDisabled
		if !gpuInput {
			if readErr := slot.ensureCPU(); readErr != nil {
				// Only D3D11 capture reopens on CPU after a failed staging read.
				if slot.gpuDeviceID == 0 {
					return nil, errutil.Join(err, readErr)
				}
				e.log("GPU readback failed: %v", readErr)
				e.width = 0
				return nil, nil
			}
		}
		var batch liveengine.EncodedBatch
		batch, err = e.encodeFrame(slot, gpuInput, ptsUs, force)
		if err == nil && !batch.GPUFallback {
			if gpuInput && !e.gpuLogged && len(batch.Packets) > 0 {
				e.gpuLogged = true
				e.log("encoder=%s using GPU input", e.name)
			}
			raw := e.outBuf.Bytes()
			out := e.outScratch[:0]
			for _, meta := range batch.Packets {
				data := raw[meta.Offset : meta.Offset+meta.Size]
				prepared, key := e.headers.prepare(e.settings.Codec, data)
				if key {
					e.ready = true
					e.keyRequested = time.Time{}
				}
				if e.ready && len(prepared) > 0 {
					out = append(out, encodedPacket{Data: prepared, PTSUs: meta.PTSUs, Keyframe: key})
					e.lastOutput = now
				}
			}
			e.outScratch = out
			if now.Sub(e.lastOutput) < 2*time.Second && (e.keyRequested.IsZero() || now.Sub(e.keyRequested) < 3*time.Second) {
				e.frames += len(out)
				if elapsed := now.Sub(e.lastReport); elapsed >= 5*time.Second {
					e.log("encoder=%s output=%.1ffps size=%dx%d", e.name, float64(e.frames)/elapsed.Seconds(), f.Width, f.Height)
					e.lastReport, e.frames = now, 0
				}
				return out, nil
			}
			err = ErrKeyframeTimeout
		}
		if gpuInput {
			// Retry this frame once on the same encoder. Changing input recreates
			// the codec context, so its parameter sets must be collected anew.
			if err != nil {
				e.log("encoder=%s GPU input failed: %v", e.name, err)
			}
			e.log("encoder=%s switching to CPU NV12 input", e.name)
			e.gpuDisabled = true
			e.width = 0
			continue
		}
		e.log("encoder=%s failed: %v", e.name, err)
		e.candidates = e.candidates[1:]
		e.close()
	}
}
