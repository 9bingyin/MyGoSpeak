package storage

import (
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"

	"time"
)

const (
	NoiseRNNoise        = "RNNoise"
	NoiseDeepFilterNet3 = "DeepFilterNet 3"
	NoiseWebRTC         = "WebRTC"
	NoiseOff            = "off"
	MaxGainDB           = 20
	DefaultTargetLUFS   = -18
	MinTargetLUFS       = -30
	MaxTargetLUFS       = -12
)

// AudioSettings holds persisted audio device and DSP preferences.
type AudioSettings struct {
	InputDeviceID    string  `json:"input_device_id,omitempty"`
	OutputDeviceID   string  `json:"output_device_id,omitempty"`
	InputVolume      float64 `json:"input_volume"`
	OutputVolume     float64 `json:"output_volume"`
	NoiseSuppression string  `json:"noise_mode"`
	MicLeveling      bool    `json:"mic_leveling"`
	EchoCancellation bool    `json:"echo_cancellation"`
	AutoLeveling     bool    `json:"auto_leveling"`
	TargetLUFS       float64 `json:"target_lufs"`
	AppAudioVolume   float64 `json:"app_audio_volume"`
}

// DefaultAudioSettings returns recommended out-of-the-box voice DSP settings.
func DefaultAudioSettings() AudioSettings {
	return AudioSettings{
		InputVolume:      1.0,
		OutputVolume:     1.0,
		NoiseSuppression: NoiseRNNoise,
		EchoCancellation: true,
		AutoLeveling:     true,
		TargetLUFS:       DefaultTargetLUFS,
		AppAudioVolume:   0.5,
	}
}

func (s AudioSettings) Normalized() AudioSettings {
	volume := func(v, limit, fallback float64) float64 {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return fallback
		}
		return max(0, min(limit, v))
	}
	maxGain := math.Pow(10, MaxGainDB/20.0)
	s.InputVolume = volume(s.InputVolume, maxGain, 1)
	s.OutputVolume = volume(s.OutputVolume, maxGain, 1)
	s.AppAudioVolume = volume(s.AppAudioVolume, 1, DefaultAudioSettings().AppAudioVolume)
	switch s.NoiseSuppression {
	case NoiseRNNoise, NoiseDeepFilterNet3, NoiseWebRTC, NoiseOff:
	default:
		s.NoiseSuppression = NoiseRNNoise
	}
	if !(s.TargetLUFS >= MinTargetLUFS && s.TargetLUFS <= MaxTargetLUFS) {
		s.TargetLUFS = DefaultTargetLUFS
	}
	return s
}

type SpeakerLevel struct {
	LevelKey  uint64    `json:"key"`
	GainDB    float64   `json:"gain_db"`
	LearnedAt time.Time `json:"learned_at"`
}

// AudioSettingsStore persists AudioSettings in the user data directory.
type AudioSettingsStore struct {
	path       string
	levelsPath string
}

// NewAudioSettingsStore returns an AudioSettingsStore writing under dir.
func NewAudioSettingsStore(dir string) *AudioSettingsStore {
	return &AudioSettingsStore{
		path:       filepath.Join(dir, "audio_settings.json"),
		levelsPath: filepath.Join(dir, "speaker_levels.json"),
	}
}

// Load reads saved audio settings, returning DefaultAudioSettings if none exist yet.
func (s *AudioSettingsStore) Load() (AudioSettings, error) {
	defaults := DefaultAudioSettings()
	data, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return defaults, nil
		}
		return defaults, err
	}

	settings := defaults
	legacy := struct {
		*AudioSettings
		Enabled *bool `json:"noise_suppression"`
	}{AudioSettings: &settings}
	if err := json.Unmarshal(data, &legacy); err != nil {
		return defaults, err
	}
	if legacy.Enabled != nil && !*legacy.Enabled {
		settings.NoiseSuppression = NoiseOff
	}
	return settings.Normalized(), nil
}

// Save writes audio settings atomically with owner-only permissions.
func (s *AudioSettingsStore) Save(settings AudioSettings) error {
	data, err := json.MarshalIndent(settings.Normalized(), "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(s.path, append(data, '\n'))
}

func (s *AudioSettingsStore) LoadSpeakerLevels() ([]SpeakerLevel, error) {
	data, err := os.ReadFile(s.levelsPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var levels []SpeakerLevel
	if err := json.Unmarshal(data, &levels); err != nil {
		return nil, err
	}
	return levels, nil
}

func (s *AudioSettingsStore) SaveSpeakerLevels(levels []SpeakerLevel) error {
	data, err := json.Marshal(levels)
	if err != nil {
		return err
	}
	return writeFileAtomic(s.levelsPath, data)
}
