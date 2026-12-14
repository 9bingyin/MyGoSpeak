// Package live connects TeamSpeak's P2P signalling to WebRTC and the isolated
// native media engine (FFmpeg codecs + OS native screen/window/camera/audio capture).
package live

import (
	"context"
	"maps"
	"os"
	"runtime/debug"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/honeybbq/teamspeak-go/stream"

	"teamspeak-client/internal/liveengine"
	"teamspeak-client/locales"
)

const (
	H264 = "H264"
	HEVC = "H265"
	AV1  = "AV1"

	PresetFPS = 30
)

var (
	Codecs        = []string{H264, HEVC, AV1}
	Heights       = []int{360, 480, 720, 1080, 1440, -1}
	FrameRates    = []int{5, 30, 60}
	AudioBitrates = []int{64, 96, 128, 192, 256, 320}
	Presets       = []struct{ Height, Kbps int }{{480, 1500}, {720, 3000}, {1080, 5000}}
)

type CodecOptions struct{ Encoder, Decoder string }

type Settings struct {
	SoftwareOnly                        bool
	DisableOpenH264                     bool
	Backends                            [3]CodecOptions
	Codec                               string
	Height, FPS, Kbps, AudioKbps, Limit int
}

func (s Settings) Normalize() Settings {
	if !slices.Contains(Codecs, s.Codec) {
		s.Codec = H264
	}
	if !slices.Contains(Heights, s.Height) {
		s.Height = 720
	}
	if !slices.Contains(FrameRates, s.FPS) {
		s.FPS = PresetFPS
	}
	if s.Kbps < 100 || s.Kbps > 100000 {
		s.Kbps = 3000
		for _, preset := range Presets {
			if s.Height == preset.Height {
				s.Kbps = preset.Kbps
				break
			}
		}
	}
	if !slices.Contains(AudioBitrates, s.AudioKbps) {
		s.AudioKbps = 128
	}
	s.Limit = max(0, min(65535, s.Limit))
	return s
}

type Options struct{ Encoders, Decoders []string }

func optionsFromInventory(inv liveengine.CodecInventory) [3]Options {
	return [3]Options{
		{Encoders: inv.H264Encoders, Decoders: inv.H264Decoders},
		{Encoders: inv.H265Encoders, Decoders: inv.H265Decoders},
		{Encoders: inv.AV1Encoders, Decoders: inv.AV1Decoders},
	}
}

func prefer(names []string, name string) []string {
	if i := slices.Index(names, name); i > 0 {
		names = slices.Clone(names)
		copy(names[1:i+1], names[:i])
		names[0] = name
	}
	return names
}

// Source holds a native platform capture descriptor or a system picker.
type Source struct {
	Kind      stream.Source
	Name      string
	PID       uint32
	CapKind   string // "screen", "window", "camera", "pipewire", "x11_screen", "x11_window", "v4l2"
	Target    string // platform handle / rect / device path / PipeWire node ID
	Minimized bool
	Pick      func(context.Context, Source) (Source, func(), error)
	openFD    func(context.Context) (*os.File, string, error)
}

// AudioApp describes a running application whose audio can be shared in live streams.
type AudioApp struct {
	PID    uint32
	ID     string
	Name   string
	Active bool
}

// AudioMix configures the independent live broadcast audio source.
type AudioMix struct {
	IDs     []string
	Gains   []float64
	System  bool
	Dynamic bool
	Volume  float64
}

func (m AudioMix) Enabled() bool {
	return m.System || m.Dynamic || len(m.IDs) > 0
}

type Config struct {
	Settings
	Source  Source
	Audio   AudioMix
	Private bool
}

// Display holds the latest decoded or preview YUV frame for MyGo's GPU YUV renderer.
type Display struct {
	publishStatus atomic.Pointer[publishStatus]
	Debug         DebugLog
	Paused        atomic.Bool
	Volume        atomic.Int32
	pending       atomic.Pointer[displayFrame]
	spare         atomic.Pointer[displayFrame]
	shown         *displayFrame // UI thread only
}

type displayFrame struct {
	image   *ui.YUVImage
	payload []byte
}

func (d *Display) SetPreview(img *ui.YUVImage) {
	d.pending.Store(&displayFrame{image: img})
}

func (d *Display) queueFrame(payload []byte) error {
	img, _, err := decodeYUVPayload(payload)
	if err != nil {
		return err
	}
	if old := d.pending.Swap(&displayFrame{image: img, payload: payload}); old != nil {
		d.spare.Store(old)
	}
	return nil
}

// UpdateBitmap runs on the UI thread. MyGo borrows the current planes until the next update.
func (d *Display) UpdateBitmap(bitmap *ui.Bitmap) bool {
	frame := d.pending.Swap(nil)
	if frame == nil {
		return false
	}
	bitmap.UpdateYUV(frame.image)
	if d.shown != nil && d.shown.payload != nil {
		d.spare.Store(d.shown)
	}
	d.shown = frame
	return true
}

func (d *Display) ClearFrames() {
	d.pending.Store(nil)
	d.spare.Store(nil)
	d.shown = nil
}

// FrameBytes counts the YUV planes retained by the display, on the UI thread.
func (d *Display) FrameBytes() int {
	var total int
	for _, frame := range []*displayFrame{d.shown, d.pending.Load(), d.spare.Load()} {
		if frame != nil {
			for _, plane := range frame.image.Planes {
				total += len(plane)
			}
		}
	}
	return total
}

var mediaMetrics struct {
	sync.Mutex
	workers     map[int]string
	lastCleanup time.Time
	lastBackend string
	reclaim     *time.Timer
}

func trackWorker(pid int, backend string) {
	mediaMetrics.Lock()
	defer mediaMetrics.Unlock()
	if backend != "" {
		if mediaMetrics.workers == nil {
			mediaMetrics.workers = make(map[int]string)
		}
		mediaMetrics.workers[pid] = backend
		mediaMetrics.lastBackend = backend
		if mediaMetrics.reclaim != nil {
			mediaMetrics.reclaim.Stop()
		}
		return
	}
	delete(mediaMetrics.workers, pid)
	if len(mediaMetrics.workers) == 0 {
		mediaMetrics.lastCleanup = time.Now()
		if mediaMetrics.lastBackend != "probe" && mediaMetrics.lastBackend != "audio-apps" {
			// Coalesce thumbnail workers and let the UI release its last bitmap first.
			mediaMetrics.reclaim = time.AfterFunc(2*time.Second, debug.FreeOSMemory)
		}
	}
}

func WorkerProcesses() map[int]string {
	mediaMetrics.Lock()
	defer mediaMetrics.Unlock()
	return maps.Clone(mediaMetrics.workers)
}

func MediaStats() (active int, peers int64, lastCleanup time.Time) {
	mediaMetrics.Lock()
	defer mediaMetrics.Unlock()
	return len(mediaMetrics.workers), activePeers.Load(), mediaMetrics.lastCleanup
}

func EngineStatus() string {
	mediaMetrics.Lock()
	defer mediaMetrics.Unlock()
	if len(mediaMetrics.workers) == 0 {
		return locales.MediaIdle()
	}
	if mediaMetrics.lastBackend != "" {
		return locales.MediaActive(mediaMetrics.lastBackend)
	}
	return locales.MediaRunning()
}

// Local in-process liveengine singleton, used only inside the media worker subprocess
// (or directly in unit tests). Main UI processes use the worker subprocess so FFmpeg
// and GPU capture drivers never stay resident in the main process.
var (
	localEngineOnce sync.Once
	localEngineInst liveengine.Engine
	localEngineErr  error
)

func getLocalEngine() (liveengine.Engine, error) {
	localEngineOnce.Do(func() {
		localEngineInst, localEngineErr = liveengine.NewEngine()
	})
	return localEngineInst, localEngineErr
}

func ProbeDirect(s Settings) ([3]Options, error) {
	eng, err := getLocalEngine()
	if err != nil {
		return [3]Options{}, err
	}
	inv, err := eng.ProbeCodecs(s.SoftwareOnly, s.DisableOpenH264)
	if err != nil {
		return [3]Options{}, err
	}
	return optionsFromInventory(inv), nil
}
