package storage

import (
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
)

const (
	DefaultTargetLUFS = -18
	MinTargetLUFS     = -30
	MaxTargetLUFS     = -12
)

// AudioSettings holds persisted audio device and DSP preferences.
type AudioSettings struct {
	InputDeviceID    string  `json:"input_device_id,omitempty"`
	OutputDeviceID   string  `json:"output_device_id,omitempty"`
	InputVolume      float64 `json:"input_volume"`
	OutputVolume     float64 `json:"output_volume"`
	NoiseSuppression bool    `json:"noise_suppression"`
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
		NoiseSuppression: true,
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
	s.InputVolume = volume(s.InputVolume, 2, 1)
	s.OutputVolume = volume(s.OutputVolume, 2, 1)
	s.AppAudioVolume = volume(s.AppAudioVolume, 1, DefaultAudioSettings().AppAudioVolume)
	if !(s.TargetLUFS >= MinTargetLUFS && s.TargetLUFS <= MaxTargetLUFS) {
		s.TargetLUFS = DefaultTargetLUFS
	}
	return s
}

// AudioSettingsStore persists AudioSettings in the user data directory.
type AudioSettingsStore struct {
	path string
}

// NewAudioSettingsStore returns an AudioSettingsStore writing under dir.
func NewAudioSettingsStore(dir string) *AudioSettingsStore {
	return &AudioSettingsStore{path: filepath.Join(dir, "audio_settings.json")}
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
	if err := json.Unmarshal(data, &settings); err != nil {
		return defaults, err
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
