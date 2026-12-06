// Package audioengine provides low-latency cross-platform audio capture and
// multi-speaker playback via a MyGo Rust native module backed by cpal.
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
	// DefaultTargetLUFS is the standard loudness level for per-speaker auto-leveling.
	DefaultTargetLUFS = -18.0
)

// Device describes an OS audio input or output endpoint.
type Device struct {
	ID        string
	Name      string
	IsDefault bool
}

// Engine manages native audio capture and multi-speaker mixing playback.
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
	// SetNoiseSuppression toggles RNNoise microphone denoising.
	SetNoiseSuppression(enabled bool) error
	// SetAutoLeveling toggles per-speaker EBU R128 loudness normalization toward targetLUFS.
	SetAutoLeveling(enabled bool, targetLUFS float64) error
	// WriteSpeakerFrame queues a decoded 48kHz mono float32 LE PCM frame for speakerID.
	WriteSpeakerFrame(speakerID uint64, pcm []byte) error
	// RemoveSpeaker drops buffered audio for speakerID.
	RemoveSpeaker(speakerID uint64) error
	// ReadCaptureFrame writes the next captured 20ms 48kHz mono float32 LE frame into buf.
	ReadCaptureFrame(ctx context.Context, buf *native.Buffer) (int, error)
}
