// Package liveengine provides the independent live streaming media engine
// (FFmpeg hardware/software video codecs, native screen/window/camera capture,
// and isolated system/application Opus audio capture) via a MyGo Rust native module.
package liveengine

import (
	"io"

	"github.com/egoist/mygo/native"
)

// HardwareGroup lists the codecs a compiled backend can probe.
type HardwareGroup struct {
	Name     string
	Encoders []string
	Decoders []string
}

// CodecInventory lists broadcast encoders and playback decoders.
type CodecInventory struct {
	HardwareGroups []HardwareGroup
	H264Encoders   []string
	H264Decoders   []string
	H265Encoders   []string
	H265Decoders   []string
	AV1Encoders    []string
	AV1Decoders    []string
	VP8Decoders    []string
	VP9Decoders    []string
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

// EncodedPacketInfo locates one Annex-B (H.264/HEVC) or OBU (AV1) access unit
// inside the caller's output native.Buffer.
type EncodedPacketInfo struct {
	Offset   int
	Size     int
	PTSUs    int64
	Keyframe bool
}

// EncodedBatch describes the encoded packets written into a caller-owned output buffer.
// When RequiredBytes > 0, the output buffer was too small and the caller must grow it
// and call Drain to retrieve the pending packets without re-encoding.
// When GPUFallback is true on EncodeGPU, this encoder cannot consume the GPU frame
// directly and the caller should read back CPU planes and retry with EncodeNV12.
type EncodedBatch struct {
	Packets       []EncodedPacketInfo
	RequiredBytes int
	GPUFallback   bool
}

// VideoDecoderConfig configures a video decoder instance.
type VideoDecoderConfig struct {
	Codec        string
	Backend      string
	ShareTexture bool
}

// YUVFrameInfo describes a shared BGRA texture or an NV12/I420 frame in a native.Buffer.
// A nonzero SharedHandle is a borrowed worker-local NT handle until replacement or close.
// SharedID identifies the texture allocation within the process, not each update.
// Planes are packed tightly at offsets 0, YLen, and YLen+ULen.
// When HasFrame is false and RequiredBytes > 0, the caller must grow the output buffer
// and retry (or call Drain on VideoDecoder).
type YUVFrameInfo struct {
	HasFrame      bool
	SharedHandle  uint64
	SharedID      uint64
	SharedError   uint32 // D3D11 HRESULT; a YUV frame may still be available.
	RequiredBytes int
	Format        string
	Width         int
	Height        int
	YStride       int
	UStride       int
	VStride       int
	YLen          int
	ULen          int
	VLen          int
	Matrix        string
	FullRange     bool
	PTSUs         int64
}

// CapturedFrameInfo carries metadata for a captured frame.
// When GPUFrameID != 0, the scaled NV12 frame resides in GPU memory inside Engine and
// can be encoded zero-copy via VideoEncoder.EncodeGPU or read back via Engine.ReadGPUFrame;
// the caller must release it with Engine.ReleaseGPUFrame when done.
type CapturedFrameInfo struct {
	PauseReason  string // "minimized" or "unavailable"; empty for a frame or ordinary idle.
	Image        YUVFrameInfo
	SourceWidth  int
	SourceHeight int
	ColorInfo    string
	GPUFrameID   int64
	// GPUDeviceID changes when capture recreates its D3D11 device, even at the same resolution.
	GPUDeviceID int64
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
	Apps             []string
	Gains            []float64
	MasterGain       float64
	BitrateKbps      int
}

// OpusPacketInfo describes one stereo Opus packet written into a caller-owned native.Buffer.
type OpusPacketInfo struct {
	Size        int
	Samples     int
	SourceError string // One selected application stopped; other sources remain active.
}

// VideoEncoder encodes BGRA, I420, NV12, or GPU-resident frames into Annex-B H.264/HEVC or AV1 OBU packets.
type VideoEncoder interface {
	io.Closer
	// EncodeBGRA reads BGRA pixels from src and writes encoded packets into out.
	EncodeBGRA(width, height, stride int, src *native.Buffer, srcLen int, ptsUs int64, forceKeyframe bool, out *native.Buffer) (EncodedBatch, error)
	// EncodeI420 reads tightly packed Y, U and V planes from pixels and writes encoded packets into out.
	EncodeI420(width, height int, pixels *native.Buffer, ptsUs int64, forceKeyframe bool, out *native.Buffer) (EncodedBatch, error)
	// EncodeNV12 reads tightly packed Y and interleaved UV planes from pixels and writes encoded packets into out.
	EncodeNV12(width, height int, pixels *native.Buffer, ptsUs int64, forceKeyframe bool, out *native.Buffer) (EncodedBatch, error)
	// EncodeGPU encodes a GPU-resident frame owned by this Engine without copying pixels to CPU.
	EncodeGPU(gpuFrameID int64, ptsUs int64, forceKeyframe bool, out *native.Buffer) (EncodedBatch, error)
	// Drain writes any pending encoded packets into a resized out buffer.
	Drain(out *native.Buffer) (EncodedBatch, error)
}

// VideoDecoder decodes Annex-B H.264/HEVC, AV1 OBU, VP8 or VP9 access units into a shared YUV buffer.
type VideoDecoder interface {
	io.Closer
	// SetShareTexture enables or disables shared texture output on subsequent frames.
	SetShareTexture(enabled bool) error
	// Decode submits an encoded access unit in src and writes the first decoded frame into dst.
	Decode(src *native.Buffer, srcLen int, ptsUs int64, dst *native.Buffer) (YUVFrameInfo, error)
	// Drain writes the next buffered or previously oversized decoded frame into dst.
	Drain(dst *native.Buffer) (YUVFrameInfo, error)
}

// VideoCapture captures frames from a screen, window, or camera into a shared YUV buffer.
type VideoCapture interface {
	io.Closer
	NextFrame(timeoutMs int, dst *native.Buffer) (CapturedFrameInfo, error)
	BackendInfo() (string, error)
}

// LiveAudio captures and mixes system/application audio and encodes stereo Opus packets.
type LiveAudio interface {
	io.Closer
	NextPacket(timeoutMs int, dst *native.Buffer) (OpusPacketInfo, error)
}

type CameraDevice struct {
	ID   string
	Name string
}

// Engine owns live media codec probing, video encode/decode, native capture, and live audio.
//
//mygo:native
type Engine interface {
	io.Closer
	// An empty group enumerates software codecs and compiled hardware groups without opening devices.
	ProbeCodecs(group string) (CodecInventory, error)
	Cameras() ([]CameraDevice, error)
	AudioApps(excludePID uint32) ([]AudioApp, error)
	OpenVideoEncoder(cfg VideoEncoderConfig) (VideoEncoder, error)
	OpenVideoDecoder(cfg VideoDecoderConfig) (VideoDecoder, error)
	OpenCapture(cfg CaptureConfig) (VideoCapture, error)
	OpenLiveAudio(cfg LiveAudioConfig) (LiveAudio, error)
	// ConvertBGRAToI420 scales and converts BGRA pixels from src into dst using a cached scaler.
	ConvertBGRAToI420(width, height, stride int, src *native.Buffer, srcLen int, targetHeight int, dst *native.Buffer) (YUVFrameInfo, error)
	// ShareGPUFrame returns an empty result if sharing is unavailable. Retry with ReadGPUFrame.
	ShareGPUFrame(gpuFrameID int64) (YUVFrameInfo, error)
	// ResetGPUPreview releases the cached capture texture after switching to YUV.
	ResetGPUPreview() error
	// ReadGPUFrame copies a GPU-resident NV12 frame into dst for local preview or CPU fallback.
	ReadGPUFrame(gpuFrameID int64, dst *native.Buffer) (YUVFrameInfo, error)
	// ReleaseGPUFrame releases a previously captured GPU-resident frame handle.
	ReleaseGPUFrame(gpuFrameID int64) error
}
