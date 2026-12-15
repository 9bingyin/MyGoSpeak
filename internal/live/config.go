// Package live connects TeamSpeak's P2P signalling to WebRTC and the isolated
// native media engine (FFmpeg codecs + OS native screen/window/camera/audio capture).
package live

import (
	"context"
	"os"
	"slices"

	"github.com/honeybbq/teamspeak-go/stream"

	"mygospeak/internal/liveengine"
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

type Settings struct {
	SoftwareOnly                        bool
	DisableOpenH264                     bool
	Backends                            [3]struct{ Encoder, Decoder string }
	Codec                               string
	Height, FPS, Kbps, AudioKbps, Limit int
}

func (s Settings) Normalized() Settings {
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

type Config struct {
	Settings
	Source  Source
	Audio   AudioMix
	Private bool
}
