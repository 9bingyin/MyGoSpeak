package live

import (
	"errors"
	"runtime"
	"time"

	"github.com/egoist/mygo/native"

	"teamspeak-client/internal/liveengine"
	"teamspeak-client/locales"
)

// Captures are tightly packed I420. Reuse the native call buffer across frames.
type encoderInput struct{ pixels *native.Buffer }

func (in *encoderInput) encode(enc liveengine.VideoEncoder, f liveengine.YUVFrame, force bool) ([]liveengine.EncodedPacket, error) {
	if f.Width != f.YStride || f.UStride*2 != f.Width || f.VStride != f.UStride || len(f.Y) != f.Width*f.Height || len(f.U)*4 != len(f.Y) || len(f.V) != len(f.U) {
		return nil, errors.New("invalid packed I420 frame")
	}
	size := len(f.Y) + len(f.U) + len(f.V)
	if in.pixels.Len() < size {
		in.pixels = native.NewBuffer(size)
	}
	pixels := in.pixels.Bytes()
	n := copy(pixels, f.Y)
	n += copy(pixels[n:], f.U)
	copy(pixels[n:], f.V)
	packets, err := enc.EncodeI420(f.Width, f.Height, in.pixels, f.PTSUs, force)
	runtime.KeepAlive(in.pixels)
	return packets, err
}

type publishEncoder struct {
	input                    encoderInput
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
}

func (e *publishEncoder) close() {
	if e.enc != nil {
		_ = e.enc.Close()
		e.enc = nil
		e.input.pixels = nil
		e.headers = parameterSets{}
	}
}

func (e *publishEncoder) encode(f liveengine.YUVFrame, force bool) ([]liveengine.EncodedPacket, error) {
	var err error
	for {
		if e.enc == nil {
			if len(e.candidates) == 0 {
				if err == nil {
					err = errors.New(locales.NoVideoEncoder())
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
		var packets []liveengine.EncodedPacket
		packets, err = e.input.encode(e.enc, f, force)
		if err == nil {
			out := packets[:0]
			for _, pkt := range packets {
				pkt.Data, pkt.Keyframe = e.headers.prepare(e.settings.Codec, pkt.Data)
				if pkt.Keyframe {
					e.ready = true
					e.keyRequested = time.Time{}
				}
				if e.ready && len(pkt.Data) > 0 {
					out = append(out, pkt)
					e.lastOutput = now
				}
			}
			if now.Sub(e.lastOutput) < 2*time.Second && (e.keyRequested.IsZero() || now.Sub(e.keyRequested) < 3*time.Second) {
				e.frames += len(out)
				if elapsed := now.Sub(e.lastReport); elapsed >= 5*time.Second {
					e.log("encoder=%s output=%.1ffps size=%dx%d", e.name, float64(e.frames)/elapsed.Seconds(), f.Width, f.Height)
					e.lastReport, e.frames = now, 0
				}
				return out, nil
			}
			err = errors.New(locales.KeyframeTimeout())
		}
		e.log("encoder=%s failed: %v", e.name, err)
		e.candidates = e.candidates[1:]
		e.close()
	}
}
