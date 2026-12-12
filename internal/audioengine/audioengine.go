// Package audioengine provides low-latency cross-platform audio capture,
// RNNoise denoising with neural VAD, libopus encoding/decoding with
// adaptive jitter buffering (FEC + PLC), and per-speaker loudness-balanced
// mixing via a MyGo Rust native module.
package audioengine

import (
	"context"
	"io"

	"github.com/egoist/mygo/native"
)

const (
	// SampleRate is the internal 48kHz PCM sample rate used across capture, Opus, and mixing.
	SampleRate = 48000
	// FrameSamples is one 20ms mono frame at 48kHz.
	FrameSamples = 960
	// FrameBytes is the byte length of one float32 little-endian mono 20ms frame.
	FrameBytes = FrameSamples * 4
	// MaxOpusFrameBytes matches TeamSpeak's maximum outgoing voice payload budget per packet.
	MaxOpusFrameBytes = 484
)

// Device describes an addressable OS audio input or output endpoint.
type Device struct {
	ID        string
	Name      string
	IsDefault bool
}

// Stats reports real-time audio engine diagnostics separating OS stream errors,
// ring buffer underruns/drops, and network jitter/recovery outcomes.
type Stats struct {
	PlaybackStreamErrors uint64
	CaptureStreamErrors  uint64
	PlaybackUnderruns    uint64
	CaptureDrops         uint64
	PacketsReceived      uint64
	PacketsInvalid       uint64
	PacketsLate          uint64
	PacketsDuplicate     uint64
	PacketsReordered     uint64
	FramesFEC            uint64
	FramesPLC            uint64
	JitterBufferMs       uint64
}

// AudioApp describes a running application or process whose audio output can be captured.
type AudioApp struct {
	ID     string
	Name   string
	Active bool
}

// SpeakerLevel reports real-time loudness, gain, and active limiter diagnostics
// for a single speaker track inside the audio mixer.
type SpeakerLevel struct {
	SpeakerKey  uint64
	InputLUFS   float64
	OutputLUFS  float64
	GainDB      float64
	NoiseDBFS   float64
	SpeechProb  float64
	LimitReason string
}

// Engine manages native audio capture, DSP, Opus codec, and multi-speaker mixing playback.
//
//mygo:native
type Engine interface {
	io.Closer
	// InputDevices lists addressable microphone capture devices.
	InputDevices() ([]Device, error)
	// OutputDevices lists addressable audio playback devices.
	OutputDevices() ([]Device, error)
	// StartPlayback opens or switches the output stream for deviceID (empty for system default).
	StartPlayback(deviceID string) error
	// StopPlayback closes the active output stream.
	StopPlayback() error
	// StartCapture opens or switches the microphone stream for deviceID (empty for system default).
	StartCapture(deviceID string) error
	// StopCapture closes the active microphone stream.
	StopCapture() error
	// AudioApps lists running applications whose audio output can be shared.
	AudioApps() ([]AudioApp, error)
	// StartAppAudio captures audio from the selected application ID and mixes it into outgoing audio.
	StartAppAudio(appID string) error
	// StopAppAudio stops any active application audio capture.
	StopAppAudio() error
	// AppAudioActive reports whether an application audio capture stream is currently alive.
	AppAudioActive() (bool, error)
	// SetAppAudioVolume sets the outgoing mix gain (0.0..=1.0) for captured application audio.
	SetAppAudioVolume(volume float64) error
	// SetInputVolume sets the post-DSP microphone gain (0.0..=2.0, default 1.0).
	SetInputVolume(volume float64) error
	// SetOutputVolume sets the playback master gain (0.0..=2.0, default 1.0).
	SetOutputVolume(volume float64) error
	// SetOutputMuted mutes or unmutes playback output inside the audio mixer.
	SetOutputMuted(muted bool) error
	// SetInputMuted mutes or unmutes microphone capture inside the audio engine.
	SetInputMuted(muted bool) error
	// SetNoiseSuppression toggles RNNoise microphone denoising and neural VAD.
	SetNoiseSuppression(enabled bool) error
	// SetEchoCancellation toggles WebRTC AEC3 acoustic echo cancellation on the capture path.
	SetEchoCancellation(enabled bool) error
	// SetAutoLeveling toggles per-speaker loudness normalization.
	SetAutoLeveling(enabled bool) error
	// SetTargetLUFS sets the desired active-speech loudness of remote speakers.
	SetTargetLUFS(target float64) error
	// WriteSpeakerOpus enqueues a compressed Opus packet into speakerKey's adaptive
	// jitter buffer for sequence reordering, FEC/PLC, speech leveling, and mixing.
	// arrivalUs is a relative monotonic arrival timestamp in microseconds.
	// An empty opusPacket signals end-of-speech for speakerKey.
	WriteSpeakerOpus(speakerKey uint64, seq uint16, arrivalUs int64, opusPacket []byte) error
	// WriteSpeakerPCM queues 48kHz mono float32 LE samples from a shared buffer into the mixer.
	WriteSpeakerPCM(speakerKey uint64, buf *native.Buffer, byteLen int) error
	// RemoveSpeaker drops jitter buffer, decoder, and buffered audio for speakerKey.
	RemoveSpeaker(speakerKey uint64) error
	// ResetSpeakers drops all per-speaker jitter buffers, decoders, and buffered audio.
	ResetSpeakers() error
	// ReadCaptureOpus blocks until the microphone produces a voiced Opus packet
	// (returned byte count > 0) or an end-of-speech transition (returned byte count == 0).
	// Silence frames are discarded inside Rust without waking Go.
	ReadCaptureOpus(ctx context.Context, buf *native.Buffer) (int, error)
	// ReadCapturePCM writes the next captured 20ms 48kHz mono float32 LE frame into buf.
	ReadCapturePCM(ctx context.Context, buf *native.Buffer) (int, error)
	// Stats returns a snapshot of real-time stream, ring, jitter, FEC, and PLC counters.
	Stats() (Stats, error)
	// SpeakerLevels returns real-time per-speaker loudness and gain telemetry for diagnostics.
	SpeakerLevels() ([]SpeakerLevel, error)
}
