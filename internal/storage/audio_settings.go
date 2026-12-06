package storage

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

const DefaultTargetLUFS = -18.0

// AudioSettings holds persisted audio device and DSP preferences.
type AudioSettings struct {
	InputDeviceID    string  `json:"input_device_id,omitempty"`
	OutputDeviceID   string  `json:"output_device_id,omitempty"`
	NoiseSuppression bool    `json:"noise_suppression"`
	AutoLeveling     bool    `json:"auto_leveling"`
	TargetLUFS       float64 `json:"target_lufs"`
}

// DefaultAudioSettings returns recommended out-of-the-box voice DSP settings.
func DefaultAudioSettings() AudioSettings {
	return AudioSettings{
		NoiseSuppression: true,
		AutoLeveling:     true,
		TargetLUFS:       DefaultTargetLUFS,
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
		return defaults, fmt.Errorf("read audio settings %s: %w", s.path, err)
	}

	settings := defaults
	if err := json.Unmarshal(data, &settings); err != nil {
		return defaults, fmt.Errorf("decode audio settings %s: %w", s.path, err)
	}
	if settings.TargetLUFS == 0 {
		settings.TargetLUFS = DefaultTargetLUFS
	}
	return settings, nil
}

// Save writes audio settings atomically with owner-only permissions.
func (s *AudioSettingsStore) Save(settings AudioSettings) error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return fmt.Errorf("create audio settings directory: %w", err)
	}
	if settings.TargetLUFS == 0 {
		settings.TargetLUFS = DefaultTargetLUFS
	}

	data, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return fmt.Errorf("encode audio settings: %w", err)
	}
	data = append(data, '\n')

	tmpPath := s.path + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0o600); err != nil {
		return fmt.Errorf("write temporary audio settings file: %w", err)
	}
	if err := os.Rename(tmpPath, s.path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("replace audio settings file: %w", err)
	}
	return nil
}
