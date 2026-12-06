// Package audioengine provides low-latency cross-platform audio capture,
// RNNoise denoising with neural VAD, official libopus encoding/decoding with PLC,
// and per-speaker EBU R128 loudness-balanced mixing via a MyGo Rust native module.
package audioengine

import (
	"context"

	"github.com/egoist/mygo/native"
)

const (
	// SampleRate is the PCM sample rate used across capture, Opus, and playback.
	SampleRate = 48000
	// FrameSamples is one 20ms mono frame at 48kHz.
	FrameSamples = 960
	// FrameBytes is the byte length of one float32 little-endian mono 20ms frame.
	FrameBytes = FrameSamples * 4
	// MaxOpusFrameBytes matches TeamSpeak's maximum voice payload size per packet.
	MaxOpusFrameBytes = 484
	// DefaultTargetLUFS is the standard loudness level for per-speaker auto-leveling.
	DefaultTargetLUFS = -18.0
)

// Device describes an OS audio input or output endpoint.
type Device struct {
	ID        string
	Name      string
	IsDefault bool
}

// Engine manages native audio capture, DSP, Opus codec, and multi-speaker mixing playback.
//
//mygo:native
type Engine interface {
	// InputDevices lists available microphone capture devices.
	InputDevices() ([]Device, error)
	// OutputDevices lists available audio playback devices.
	OutputDevices() ([]Device, error)
	// StartPlayback opens the output stream for deviceID (empty for system default).
	StartPlayback(deviceID string) error
	// StopPlayback closes the active output stream.
	StopPlayback() error
	// StartCapture opens the microphone stream for deviceID (empty for system default).
	StartCapture(deviceID string) error
	// StopCapture closes the active microphone stream.
	StopCapture() error
	// SetOutputMuted mutes or unmutes playback output inside the audio mixer.
	SetOutputMuted(muted bool) error
	// SetInputMuted mutes or unmutes microphone capture inside the audio engine.
	SetInputMuted(muted bool) error
	// SetNoiseSuppression toggles RNNoise microphone denoising and neural VAD.
	SetNoiseSuppression(enabled bool) error
	// SetAutoLeveling toggles per-speaker EBU R128 loudness normalization toward targetLUFS.
	SetAutoLeveling(enabled bool, targetLUFS float64) error
	// WriteSpeakerOpus decodes a compressed Opus packet (with PLC on sequence gaps),
	// applies optional EBU R128 leveling, and queues it into speakerID's playback track.
	// An empty opusPacket signals end-of-speech for speakerID.
	WriteSpeakerOpus(speakerID uint64, seq uint16, opusPacket []byte) error
	// WriteSpeakerPCM queues a 48kHz mono float32 LE frame from shared memory without copying.
	WriteSpeakerPCM(speakerID uint64, buf *native.Buffer, byteLen int) error
	// RemoveSpeaker drops decoder and buffered audio for speakerID.
	RemoveSpeaker(speakerID uint64) error
	// ReadCaptureOpus blocks until the microphone produces a voiced Opus packet
	// (returned byte count > 0) or an end-of-speech transition (returned byte count == 0).
	// Silence frames are discarded inside Rust without waking Go.
	ReadCaptureOpus(ctx context.Context, buf *native.Buffer) (int, error)
	// ReadCapturePCM writes the next captured 20ms 48kHz mono float32 LE frame into buf.
	ReadCapturePCM(ctx context.Context, buf *native.Buffer) (int, error)
}
