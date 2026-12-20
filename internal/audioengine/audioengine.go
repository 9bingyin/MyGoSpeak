// Package audioengine provides low-latency cross-platform audio capture,
// microphone denoising with voice activity detection, libopus encoding/decoding with
// adaptive jitter buffering (FEC + PLC), and per-speaker loudness-balanced
// mixing via a MyGo Rust native module.
package audioengine

import (
	"errors"
	"io"
	"time"

	"github.com/egoist/mygo/native"
)

const (
	// SampleRate is the internal 48kHz PCM sample rate used across capture, Opus, and mixing.
	SampleRate = 48000
	// FrameSamples is one 20ms mono frame at 48kHz.
	FrameSamples = 960
	// FrameBytes is the byte length of one float32 little-endian mono 20ms frame.
	FrameBytes = FrameSamples * 4
	// MaxRecvOpusBytes matches RFC 6716 maximum single-frame incoming Opus payload size.
	MaxRecvOpusBytes = 1276
)

// Device describes an addressable OS audio input or output endpoint.
type Device struct {
	ID        string
	Name      string
	IsDefault bool
}

// SpeakerGain keeps manual volume separate from the optional automatic gain history.
type SpeakerGain struct {
	Volume   float64
	LevelKey uint64
}

type SpeakerLevel struct {
	LevelKey   uint64    `json:"key"`
	SpeechLUFS float64   `json:"speech_lufs"`
	LearnedAt  time.Time `json:"learned_at"`
}

// Stats combines engine counters with readings from the current audio frames.
// A nil reading means the corresponding processor has no active sample.
type Stats struct {
	RustHeapBytes        uint64
	PlaybackStreamErrors uint64
	LastDecoderError     string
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
	MicLevelDBFS         *float64
	SpeechProbability    *float64
	LocalSnrDB           *float64
	EchoReductionDB      *float64
	EchoDelayMs          *int
	MeanGainDB           *float64
}

// AudioApp describes a running application or process whose audio output can be captured.
type AudioApp struct {
	PID    uint32
	ID     string
	Name   string
	Active bool
}

var ErrNoAudioDevice = errors.New("no audio device available")

type NoiseMode string

const (
	NoiseRNNoise        NoiseMode = "RNNoise"
	NoiseDeepFilterNet3 NoiseMode = "DeepFilterNet 3"
	NoiseWebRTC         NoiseMode = "WebRTC"
	NoiseOff            NoiseMode = "off"
)

// MicGate controls only the microphone, before mixing shared audio.
type MicGate string

const (
	MicVAD    MicGate = "vad"
	MicClosed MicGate = "closed"
	MicOpen   MicGate = "open"
)

// Speech uses the system voice independently of the call audio device.
//
//mygo:native
type Speech interface {
	io.Closer
	SetLanguage(language string) error
	// Speak waits for this utterance to finish. Close interrupts an active call.
	Speak(text string, volume float64) error
}

// Effect plays one decoded stereo notification on a specific device. Close interrupts Play.
//
//mygo:native
type Effect interface {
	io.Closer
	Play(deviceID string, rate int32, samples []float32) error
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
	// SetInputVolume sets the post-DSP microphone gain (linear, unity 1.0).
	SetInputVolume(volume float64) error
	// SetOutputVolume sets the playback master gain (linear, unity 1.0).
	SetOutputVolume(volume float64) error
	// SetOutputMuted mutes or unmutes playback output inside the audio mixer.
	SetOutputMuted(muted bool) error
	// SetInputMuted mutes or unmutes microphone capture inside the audio engine.
	SetInputMuted(muted bool) error
	SetMutedSpeechDetection(enabled bool) error
	TakeMutedSpeech() (bool, error)
	// SetVoicePacketLoss sets the expected percentage of lost outgoing speech packets.
	SetVoicePacketLoss(percent int32) error
	// SetNoiseSuppression selects RNNoise, DeepFilterNet 3, WebRTC, or off.
	SetNoiseSuppression(mode NoiseMode) error
	// SetMicLeveling adjusts outgoing microphone speech before manual gain.
	SetMicLeveling(enabled bool) error
	// SetEchoCancellation toggles WebRTC AEC3 acoustic echo cancellation on the capture path.
	SetEchoCancellation(enabled bool) error
	// SetAutoLeveling toggles per-speaker loudness normalization.
	SetAutoLeveling(enabled bool) error
	// SetTargetLUFS sets the desired active-speech loudness for enabled levelers.
	SetTargetLUFS(target float64) error
	RestoreSpeakerLevels(levels []SpeakerLevel) error
	SpeakerLevels() ([]SpeakerLevel, error)
	// WriteSpeakerOpus enqueues a compressed Opus packet from a shared buffer into
	// speakerKey's adaptive jitter buffer for sequence reordering, FEC/PLC, speech leveling,
	// and mixing. arrivalUs is a relative monotonic arrival timestamp in microseconds.
	// byteLen == 0 signals end-of-speech for speakerKey.
	WriteSpeakerOpus(speakerKey uint64, seq uint16, arrivalUs int64, gain SpeakerGain, buf *native.Buffer, byteLen int) error
	// WriteSpeakerPCM queues 48kHz mono float32 LE samples from a shared buffer into the mixer.
	WriteSpeakerPCM(speakerKey uint64, buf *native.Buffer, byteLen int) error
	// RemoveSpeaker drops jitter buffer, decoder, and buffered audio for speakerKey.
	RemoveSpeaker(speakerKey uint64) error
	// ResetSpeakers drops all per-speaker jitter buffers, decoders, and buffered audio.
	ResetSpeakers() error
	// PollCaptureOpus encodes within the packet budget given by buf.Len().
	// A negative count means no packet yet, zero ends speech.
	PollCaptureOpus(buf *native.Buffer, gate MicGate) (int, error)
	// PollCapturePCM returns a 20ms mono float32 LE frame or a negative count if none is ready.
	PollCapturePCM(buf *native.Buffer) (int, error)
	// SetMicMonitor routes the processed microphone to local playback instead of the encoder.
	SetMicMonitor(enabled bool) error
	// SetDiagnostics enables the live audio metrics while the Debug panel is visible.
	SetDiagnostics(enabled bool) error
	// Stats returns a snapshot of real-time stream, ring, jitter, FEC, and PLC counters.
	Stats() (Stats, error)
}
