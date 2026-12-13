// Package liveengine provides the independent live streaming media engine
// (FFmpeg hardware/software video codecs, native screen/window/camera capture,
// and isolated system/application Opus audio capture) via a MyGo Rust native module.
package liveengine

import (
	"io"

	"github.com/egoist/mygo/native"
)

// CodecInventory lists available encoders and decoders for H.264, HEVC, and AV1.
type CodecInventory struct {
	H264Encoders []string
	H264Decoders []string
	H265Encoders []string
	H265Decoders []string
	AV1Encoders  []string
	AV1Decoders  []string
}

// VideoEncoderConfig configures a video encoder instance.
type VideoEncoderConfig struct {
	Codec   string
	Backend string
	Width   int
	Height  int
	FPS     int
	Kbps    int
}

// EncodedPacket is a single Annex-B (H.264/HEVC) or OBU (AV1) encoded access unit.
type EncodedPacket struct {
	Data     []byte
	PTSUs    int64
	Keyframe bool
}

// VideoDecoderConfig configures a video decoder instance.
type VideoDecoderConfig struct {
	Codec   string
	Backend string
}

// YUVFrame holds an NV12 or I420 frame ready for GPU display or encoding.
type YUVFrame struct {
	Format    string
	Width     int
	Height    int
	Y         []byte
	U         []byte
	V         []byte
	YStride   int
	UStride   int
	VStride   int
	Matrix    string
	FullRange bool
	PTSUs     int64
}

// CapturedFrame carries the scaled I420 picture and original source metadata.
type CapturedFrame struct {
	Image                     YUVFrame
	SourceWidth, SourceHeight int
	ColorInfo                 string
}

// CaptureConfig describes a native desktop, window, or camera capture source.
type CaptureConfig struct {
	Kind      string
	Target    string
	FD        int
	FPS       int
	MaxWidth  int
	MaxHeight int
}

// AudioApp describes a running application whose audio output can be captured.
type AudioApp struct {
	PID    uint32
	ID     string
	Name   string
	Active bool
}

// LiveAudioConfig configures an independent live broadcast stereo audio session.
type LiveAudioConfig struct {
	SystemExcludePID uint32
	DiscoverPID      uint32
	ExcludedApps     []string
	Apps             []string
	Gains            []float64
	MasterGain       float64
	BitrateKbps      int
}

// OpusPacket is a single encoded stereo Opus packet and its 48kHz sample count.
type OpusPacket struct {
	Data    []byte
	Samples int
}

// VideoEncoder encodes BGRA or I420 frames into Annex-B H.264/HEVC or AV1 OBU packets.
type VideoEncoder interface {
	io.Closer
	EncodeBGRA(width, height, stride int, data []byte, ptsUs int64, forceKeyframe bool) ([]EncodedPacket, error)
	// EncodeI420 reads tightly packed Y, U and V planes from a shared buffer.
	EncodeI420(width, height int, pixels *native.Buffer, ptsUs int64, forceKeyframe bool) ([]EncodedPacket, error)
}

// VideoDecoder decodes Annex-B H.264/HEVC or AV1 OBU access units into YUV frames.
type VideoDecoder interface {
	io.Closer
	Decode(data []byte, ptsUs int64) ([]YUVFrame, error)
}

// VideoCapture captures frames from a screen, window, or camera.
type VideoCapture interface {
	io.Closer
	NextFrame(timeoutMs int) (*CapturedFrame, error)
	BackendInfo() (string, error)
}

// LiveAudio captures and mixes system/application audio and encodes stereo Opus packets.
type LiveAudio interface {
	io.Closer
	NextPacket(timeoutMs int) (OpusPacket, error)
}

// Engine owns live media codec probing, video encode/decode, native capture, and live audio.
//
//mygo:native
type Engine interface {
	io.Closer
	ProbeCodecs(softwareOnly bool, disableOpenH264 bool) (CodecInventory, error)
	ListAudioApps(excludePID uint32) ([]AudioApp, error)
	OpenVideoEncoder(cfg VideoEncoderConfig) (VideoEncoder, error)
	OpenVideoDecoder(cfg VideoDecoderConfig) (VideoDecoder, error)
	OpenCapture(cfg CaptureConfig) (VideoCapture, error)
	OpenLiveAudio(cfg LiveAudioConfig) (LiveAudio, error)
	ConvertBGRAToI420(width, height, stride int, data []byte, targetHeight int) (YUVFrame, error)
}
