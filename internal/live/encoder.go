package live

import (
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo/native"

	"mygospeak/internal/liveengine"
)

const initialEncodedBufBytes = 1 << 20 // 1 MiB reusable buffer for encoded access units

// yuvSlot owns a native.Buffer holding packed YUV planes and returns to its pool
// when all consumers (capture, encoder, preview) release it.
type yuvSlot struct {
	pool         *yuvSlotPool
	buf          *native.Buffer
	info         liveengine.YUVFrameInfo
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
	if s.refs.Add(-1) == 0 && s.pool != nil {
		s.pool.put(s)
	}
}

// Native allocations are reclaimed by GC but don't contribute to the Go
// heap trigger. Grow geometrically during resize instead of once per frame.
func growBuffer(buf *native.Buffer, n int) *native.Buffer {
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

func (e *publishEncoder) encodeBuffer(enc liveengine.VideoEncoder, f liveengine.YUVFrameInfo, pixels *native.Buffer, force bool) (liveengine.EncodedBatch, error) {
	if !f.HasFrame || f.Width != f.YStride || f.UStride*2 != f.Width || f.VStride != f.UStride || f.YLen != f.Width*f.Height || f.ULen*4 != f.YLen || f.VLen != f.ULen {
		return liveengine.EncodedBatch{}, errors.New("invalid packed I420 frame")
	}
	if e.outBuf == nil {
		e.outBuf = native.NewBuffer(initialEncodedBufBytes)
	}
	batch, err := enc.EncodeI420(f.Width, f.Height, pixels, f.PTSUs, force, e.outBuf)
	if err == nil && batch.RequiredBytes > 0 {
		e.outBuf = growBuffer(e.outBuf, batch.RequiredBytes)
		batch, err = enc.Drain(e.outBuf)
	}
	return batch, err
}

func (e *publishEncoder) encode(f liveengine.YUVFrameInfo, pixels *native.Buffer, force bool) ([]encodedPacket, error) {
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
			e.log("opening encoder=%s %dx%d@%d", e.name, f.Width, f.Height, e.settings.FPS)
			e.enc, err = e.engine.OpenVideoEncoder(liveengine.VideoEncoderConfig{
				Codec: e.settings.Codec, Backend: e.name, Width: f.Width, Height: f.Height,
				FPS: e.settings.FPS, Kbps: e.settings.Kbps,
			})
			if err != nil {
				e.enc = nil
				e.candidates = e.candidates[1:]
				e.log("encoder=%s open: %v", e.name, err)
				continue
			}
			e.width = 0
		}
		now := time.Now()
		if e.width != f.Width || e.height != f.Height {
			e.width, e.height = f.Width, f.Height
			e.headers = parameterSets{}
			e.ready = false
			e.lastOutput, e.keyRequested = now, now
			e.lastReport, e.frames = now, 0
			force = true
		}
		if force && e.keyRequested.IsZero() {
			e.keyRequested = now
		}
		var batch liveengine.EncodedBatch
		batch, err = e.encodeBuffer(e.enc, f, pixels, force)
		if err == nil {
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
		e.log("encoder=%s failed: %v", e.name, err)
		e.candidates = e.candidates[1:]
		e.close()
	}
}
