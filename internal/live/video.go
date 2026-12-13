package live

import (
	"context"
	"errors"
	"fmt"
	"image"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/honeybbq/teamspeak-go/stream"
)

const (
	H264 = "H264"
	HEVC = "H265"
	AV1  = "AV1"
)

var (
	Codecs        = []string{H264, HEVC, AV1}
	Heights       = []int{360, 480, 720, 1080, 1440, -1}
	FrameRates    = []int{5, 30, 60}
	AudioBitrates = []int{64, 96, 128, 192, 256, 320}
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
		s.FPS = 30
	}
	if s.Kbps < 100 || s.Kbps > 100000 {
		s.Kbps = 6000
	}
	if !slices.Contains(AudioBitrates, s.AudioKbps) {
		s.AudioKbps = 128
	}
	s.Limit = max(0, min(65535, s.Limit))
	return s
}

type Options struct{ Encoders, Decoders []string }

func Probe(s Settings) ([3]Options, error) {
	var all [3]Options
	if err := load(); err != nil {
		return all, err
	}
	for i, codec := range Codecs {
		c := strings.ToLower(codec)
		opt := &all[i]
		if !s.SoftwareOnly {
			for _, prefix := range []string{"nvd3d11", "nv", "qsv", "amf", "va", "mf"} {
				opt.Encoders = append(opt.Encoders, prefix+c+"enc")
			}
			for _, prefix := range []string{"d3d11", "nv", "va", "qsv"} {
				opt.Decoders = append(opt.Decoders, prefix+c+"dec")
			}
			if codec != AV1 {
				opt.Encoders = append(opt.Encoders, "vtenc_"+c+"_hw")
			}
			opt.Decoders = append(opt.Decoders, "vtdec_hw")
		}
		switch codec {
		case H264:
			if !s.DisableOpenH264 {
				opt.Encoders = append(opt.Encoders, "openh264enc")
				opt.Decoders = append(opt.Decoders, "openh264dec")
			}
			opt.Encoders = append(opt.Encoders, "x264enc")
		case HEVC:
			opt.Encoders = append(opt.Encoders, "x265enc")
		case AV1:
			opt.Encoders = append(opt.Encoders, "av1enc", "rav1enc", "svtav1enc")
			opt.Decoders = append(opt.Decoders, "dav1ddec", "av1dec")
		}
		opt.Decoders = append(opt.Decoders, "avdec_"+c)
		filter := func(names []string, plugin string) []string {
			if !available(plugin) {
				return nil
			}
			return slices.DeleteFunc(names, func(name string) bool { return !available(name) })
		}
		opt.Encoders = filter(opt.Encoders, "rtp"+c+"pay")
		opt.Decoders = filter(opt.Decoders, "rtp"+c+"depay")
	}
	return all, nil
}

func prefer(names []string, name string) []string {
	if slices.Contains(names, name) {
		return []string{name}
	}
	return names
}

// Source holds a platform capture description or a system picker.
type Source struct {
	Kind      stream.Source
	Name      string
	PID       uint32
	input     string
	fallback  string
	Minimized bool
	Pick      func(context.Context, Source) (Source, func(), error)
	open      func(context.Context) (string, func(), error)
	feed      func(context.Context, *pipeline, int) error
}

type Config struct {
	Settings
	Source  Source
	Audio   AudioMix
	Private bool
}

func (s Source) start(ctx context.Context, fps int, spec string) (*pipeline, error) {
	p, err := startPipeline(spec)
	if err != nil || s.feed == nil {
		return p, err
	}
	capture, cancel := context.WithCancelCause(ctx)
	done := make(chan struct{})
	p.capture = capture
	p.stopCapture = func() {
		cancel(nil)
		<-done
	}
	go func() {
		defer close(done)
		cancel(s.feed(capture, p, fps))
	}()
	return p, nil
}

func (s Source) Preview(ctx context.Context, one bool, show func(*image.RGBA)) error {
	if s.open != nil {
		input, release, err := s.open(ctx)
		if err != nil {
			return err
		}
		defer release()
		s.input = input
	}
	if s.Minimized || s.input == "" {
		return errors.New("无法预览该来源")
	}
	err := s.preview(ctx, one, show)
	if err != nil && ctx.Err() == nil && s.fallback != "" {
		s.input, s.fallback = s.fallback, ""
		return s.preview(ctx, one, show)
	}
	return err
}

func (s Source) preview(ctx context.Context, one bool, show func(*image.RGBA)) error {
	width := 640
	if one {
		width = 304
	}
	spec := fmt.Sprintf("%s ! videorate drop-only=true ! videoscale ! video/x-raw,width=%d,height=[1,1080],framerate=[1/1,10/1],pixel-aspect-ratio=1/1", s.input, width)
	p, err := s.start(ctx, 10, spec+frameSink)
	if err != nil {
		return err
	}
	defer p.close()
	deadline := time.Now().Add(5 * time.Second)
	if one && s.fallback != "" {
		deadline = time.Now().Add(750 * time.Millisecond)
	}
	for ctx.Err() == nil {
		img, err := p.frame(100*time.Millisecond, nil)
		if err != nil {
			return err
		}
		if img == nil && !deadline.IsZero() && time.Now().After(deadline) {
			return errors.New("等待预览首帧超时")
		}
		if img != nil {
			deadline = time.Time{}
			show(img)
			if one {
				return nil
			}
		}
	}
	return ctx.Err()
}

func encoder(name string, s Settings) string {
	switch name {
	case "openh264enc":
		return fmt.Sprintf("openh264enc bitrate=%d gop-size=%d complexity=low", s.Kbps*1000, s.FPS)
	case "x264enc", "x265enc":
		return fmt.Sprintf("%s tune=zerolatency speed-preset=ultrafast bitrate=%d key-int-max=%d", name, s.Kbps, s.FPS)
	case "vaav1enc":
		return fmt.Sprintf("vaav1enc hierarchical-level=1 bitrate=%d key-int-max=%d", s.Kbps, s.FPS)
	case "av1enc":
		return fmt.Sprintf("av1enc usage-profile=realtime cpu-used=8 lag-in-frames=0 target-bitrate=%d keyframe-max-dist=%d", s.Kbps, s.FPS)
	case "svtav1enc":
		// Capped CRF keeps forced keyframes enabled. SVT's low-delay mode can
		// block GStreamer's packet drain after the first frame.
		return fmt.Sprintf("svtav1enc name=svt preset=9 crf=35 intra-period-length=%d parameters-string=hierarchical-levels=2:enable-tf=0:lookahead=0:mbr=%d", s.FPS-1, s.Kbps)
	case "rav1enc":
		return fmt.Sprintf("rav1enc speed-preset=10 low-latency=true rdo-lookahead-frames=1 bitrate=%d max-key-frame-interval=%d", s.Kbps*1000, s.FPS)
	}
	extra := ""
	switch {
	case strings.HasPrefix(name, "va"):
		extra = "key-int-max"
	case strings.HasPrefix(name, "vt"):
		return fmt.Sprintf("%s realtime=true bitrate=%d max-keyframe-interval=%d", name, s.Kbps, s.FPS)
	default:
		extra = "gop-size"
	}
	return fmt.Sprintf("%s bitrate=%d %s=%d", name, s.Kbps, extra, s.FPS)
}

const alignVideo = " ! videobox name=alignment ! video/x-raw,format=I420"

func (c Config) spec(name string) string {
	scale := ""
	if c.Height > 0 {
		scale = fmt.Sprintf(",height=%d", c.Height)
	}
	rate := fmt.Sprintf("video/x-raw,framerate=%d/1", c.FPS)
	// Without drop-only, videorate holds a static window’s first frame until the next update.
	dropOnly := c.Source.Kind == stream.SourceWindow || strings.HasPrefix(c.Source.input, "pipewiresrc ")
	if dropOnly {
		rate += fmt.Sprintf(";video/x-raw,framerate=[1/1,%d/1]", c.FPS)
	}
	input := fmt.Sprintf("%s ! videorate drop-only=%t ! %s ! tee name=split", c.Source.input, dropOnly, rate)
	preview := fmt.Sprintf(" split. ! queue max-size-buffers=1 leaky=downstream ! valve name=preview ! videorate drop-only=true ! video/x-raw,framerate=[1/1,%d/1] ! videoscale ! video/x-raw,width=[1,1280],height=[1,720],pixel-aspect-ratio=1/1", min(15, c.FPS))
	if c.Source.Kind == stream.SourceWindow || c.Source.Kind == stream.SourceScreen {
		scale += ",colorimetry=bt709"
	}
	output := " split. ! queue max-size-buffers=3 leaky=downstream ! videoconvertscale ! video/x-raw,format=I420" + scale + ",pixel-aspect-ratio=1/1" + alignVideo
	if c.Codec != H264 {
		// Keep at most one raw buffer available for peers negotiating H.264.
		output += " ! tee name=aligned aligned. ! appsink name=raw sync=false async=false max-buffers=1 drop=true wait-on-eos=false aligned."
	}
	return input + preview + frameSink + output + c.Settings.encode(name)
}

func (s Settings) encode(name string) string {
	codec := strings.ToLower(s.Codec)
	encoded := encoder(name, s)
	parser := codec + "parse"
	pay := "rtp" + codec + "pay mtu=1150"
	switch s.Codec {
	case H264:
		// Let the parser insert one SPS/PPS pair per IDR, including after a PLI.
		encoded += " ! video/x-h264,profile=constrained-baseline"
		parser += " config-interval=-1 ! video/x-h264,stream-format=avc,alignment=au"
		pay += " aggregate-mode=zero-latency"
	case HEVC:
		pay += " config-interval=-1"
	}
	return " ! videoconvert ! " + encoded + " ! " + parser + " ! " + pay + packetSink
}

type Display struct {
	Debug  DebugLog
	Paused atomic.Bool
	Volume atomic.Int32
	Image  atomic.Pointer[image.RGBA]
	spare  atomic.Pointer[image.RGBA]
}

// Recycle returns the previous bitmap only after MyGo has switched to a new frame.
func (d *Display) Recycle(previous *image.RGBA) {
	if previous != nil {
		d.spare.Store(previous)
	}
}

func (d *Display) show(ctx context.Context, p *pipeline, requestKeyframe func()) error {
	last := time.Now()
	paused := false
	for ctx.Err() == nil {
		if next := d.Paused.Load(); paused != next && p.gate != 0 {
			paused = next
			gst.set(p.gate, "drop", fmt.Sprint(paused))
		}
		img, err := p.frame(80*time.Millisecond, &d.spare)
		if err != nil {
			return err
		}
		if img == nil {
			if requestKeyframe != nil && time.Since(last) >= 500*time.Millisecond && ctx.Err() == nil {
				requestKeyframe()
				last = time.Now()
			}
			continue
		}
		last = time.Now()
		if !d.Paused.Load() {
			img = d.Image.Swap(img)
		}
		d.Recycle(img)
	}
	return ctx.Err()
}
