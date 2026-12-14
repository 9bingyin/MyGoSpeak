package storage

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
)

type LiveSettings struct {
	SoftwareOnly                        bool
	DisableOpenH264                     bool
	Backends                            [3]struct{ Encoder, Decoder string }
	Codec                               string
	Height, FPS, Kbps, AudioKbps, Limit int
}

type MemberVolume struct {
	DB    float64 `json:"db"`
	Muted bool    `json:"muted,omitempty"`
}

// Preferences belong to this device across local and cloud profiles.
type Preferences struct {
	Live               LiveSettings            `json:"video"`
	MemberVolumes      map[string]MemberVolume `json:"member_volumes,omitempty"`
	Theme              int                     `json:"theme"`
	LightTheme         string                  `json:"light_theme,omitempty"`
	DarkTheme          string                  `json:"dark_theme,omitempty"`
	ThemeAccent        string                  `json:"theme_accent,omitempty"`
	LiquidGlass        bool                    `json:"liquid_glass,omitempty"`
	SidebarWidth       float32                 `json:"sidebar_width"`
	BookmarksCollapsed bool                    `json:"bookmarks_collapsed"`
	MicrophoneMuted    bool                    `json:"microphone_muted"`
	SpeakerMuted       bool                    `json:"speaker_muted"`
	ShareClientInfo    bool                    `json:"share_client_info,omitempty"`
	SoundVolume        float64                 `json:"sound_volume"`
	DisabledSounds     []string                `json:"disabled_sounds,omitempty"`
	SpokenSounds       []string                `json:"spoken_sounds,omitempty"`
}

func (s *ProfileStore) LoadPreferences() (Preferences, error) {
	prefs := Preferences{SoundVolume: 100}
	data, err := os.ReadFile(filepath.Join(filepath.Dir(s.path), "preferences.json"))
	if errors.Is(err, os.ErrNotExist) {
		return prefs, nil
	}
	if err != nil {
		return prefs, err
	}
	if err := json.Unmarshal(data, &prefs); err != nil {
		return Preferences{}, err
	}
	return prefs, nil
}

func (s *ProfileStore) SavePreferences(prefs Preferences) error {
	data, err := json.MarshalIndent(prefs, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(filepath.Dir(s.path), "preferences.json"), append(data, '\n'))
}
