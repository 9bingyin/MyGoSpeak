package storage

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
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
}

// DefaultAudioSettings returns recommended out-of-the-box voice DSP settings.
func DefaultAudioSettings() AudioSettings {
	return AudioSettings{
		InputVolume:      1.0,
		OutputVolume:     1.0,
		NoiseSuppression: true,
		EchoCancellation: true,
		AutoLeveling:     true,
	}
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
	return settings, nil
}

// Save writes audio settings atomically with owner-only permissions.
func (s *AudioSettingsStore) Save(settings AudioSettings) error {
	data, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(s.path, append(data, '\n'))
}
