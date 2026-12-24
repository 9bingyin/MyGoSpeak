// Package live connects TeamSpeak's P2P signalling to WebRTC and the isolated
// native media engine (FFmpeg codecs + OS native screen/window/camera/audio capture).
package live

import (
	"context"
	"fmt"
	"os"
	"slices"

	"github.com/honeybbq/teamspeak-go/stream"

	"mygospeak/internal/liveengine"
	"mygospeak/locales"
)

const (
	H264 = "H264"
	HEVC = "H265"
	AV1  = "AV1"
	VP8  = "VP8"
	VP9  = "VP9"
)

var (
	ReceiveCodecs = [...]string{H264, HEVC, AV1, VP8, VP9}
	PublishCodecs = ReceiveCodecs[:3:3]
	Heights       = []int{360, 480, 720, 1080, 1440, -1}
	FrameRates    = []int{5, 30, 60}
	AudioBitrates = []int{64, 96, 128, 192, 256, 320}
	Presets       = []struct{ Height, FPS, Kbps int }{
		{720, 30, 1500}, {1080, 30, 3000},
		{-1, 30, 3000}, {1080, 60, 5000},
	}
)

type Backends [len(ReceiveCodecs)]struct{ Encoder, Decoder string }

type Settings struct {
	SoftwareOnly                        bool
	Backends                            Backends
	Codec                               string
	Height, FPS, Kbps, AudioKbps, Limit int
}

func (s Settings) Normalized() Settings {
	if !slices.Contains(PublishCodecs, s.Codec) {
		s.Codec = H264
	}
	if !slices.Contains(Heights, s.Height) {
		s.Height = 1080
	}
	if !slices.Contains(FrameRates, s.FPS) {
		s.FPS = 30
	}
	if s.Kbps < 100 || s.Kbps > 100000 {
		switch {
		case s.Height == 360 || s.Height == 480:
			s.Kbps = 1500
		case s.Height == 1440:
			s.Kbps = 8000
		case s.Height == 1080 && s.FPS == 60:
			s.Kbps = 5000
		default:
			s.Kbps = 3000
		}
	}
	if !slices.Contains(AudioBitrates, s.AudioKbps) {
		s.AudioKbps = 128
	}
	s.Limit = max(0, min(65535, s.Limit))
	return s
}

type Options struct {
	Encoders, Decoders     []string
	EncoderErr, DecoderErr error `json:"-"`
}

type CodecOptions [len(ReceiveCodecs)]Options

func optionsFromInventory(inv liveengine.CodecInventory) CodecOptions {
	return CodecOptions{
		{Encoders: inv.H264Encoders, Decoders: inv.H264Decoders},
		{Encoders: inv.H265Encoders, Decoders: inv.H265Decoders},
		{Encoders: inv.AV1Encoders, Decoders: inv.AV1Decoders},
		{Decoders: inv.VP8Decoders},
		{Decoders: inv.VP9Decoders},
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
	closed    <-chan struct{} // Portal permission lifetime, including across worker replacements.
	openFD    func(context.Context) (*os.File, string, error)
}

func (s Source) SameDevice(other Source) bool {
	return s.CapKind != "" && s.CapKind == other.CapKind && s.Target == other.Target &&
		s.PID == other.PID && s.openFD == nil && other.openFD == nil
}

func cameraSources(devices []liveengine.CameraDevice) []Source {
	// Reserve system names before assigning suffixes to duplicate devices.
	counts := make(map[string]int, len(devices))
	out := make([]Source, len(devices))
	for i, device := range devices {
		name := device.Name
		if name == "" {
			name = locales.Camera()
		}
		counts[name] = 0
		out[i] = Source{Kind: stream.SourceCamera, CapKind: "camera", Target: device.ID, Name: name}
	}
	for i, src := range out {
		counts[src.Name]++
		for counts[src.Name] > 1 {
			name := fmt.Sprintf("%s (%d)", src.Name, counts[src.Name])
			if _, taken := counts[name]; !taken {
				out[i].Name = name
				break
			}
			counts[src.Name]++
		}
	}
	return out
}

// AudioApp describes a running application whose audio can be shared in live streams.
type AudioApp struct {
	PID         uint32
	ID          string
	Name        string
	Active      bool
	Recommended bool `json:"-"`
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

func (m AudioMix) Equal(other AudioMix) bool {
	if m.System != other.System || m.Dynamic != other.Dynamic || m.Volume != other.Volume ||
		len(m.IDs) != len(m.Gains) || len(other.IDs) != len(other.Gains) || len(m.IDs) != len(other.IDs) {
		return false
	}
	gains := make(map[string]float64, len(m.IDs))
	for i, id := range m.IDs {
		gains[id] = m.Gains[i]
	}
	for i, id := range other.IDs {
		if gain, ok := gains[id]; !ok || gain != other.Gains[i] {
			return false
		}
	}
	return true
}

type Config struct {
	Settings
	Source  Source
	Release func() // nil when reusing the current capture permission
	Audio   AudioMix
	Private bool
}
