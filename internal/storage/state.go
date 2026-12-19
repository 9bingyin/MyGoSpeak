package storage

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"
)

var (
	ErrStateNotLoaded = errors.New("state was not loaded")
)

type MemberVolume struct {
	DB    float64 `json:"db"`
	Muted bool    `json:"muted,omitempty"`
}

type SpeakerLevel struct {
	LevelKey   uint64    `json:"key"`
	SpeechLUFS float64   `json:"speech_lufs"`
	LearnedAt  time.Time `json:"learned_at"`
}

// State holds mutable runtime UI and session state stored under $XDG_STATE_HOME/mygospeak.
type State struct {
	SidebarWidth       float32                 `json:"sidebar_width,omitempty"`
	BookmarksCollapsed bool                    `json:"bookmarks_collapsed,omitempty"`
	MicrophoneMuted    bool                    `json:"microphone_muted,omitempty"`
	SpeakerMuted       bool                    `json:"speaker_muted,omitempty"`
	MemberVolumes      map[string]MemberVolume `json:"member_volumes,omitempty"`
}

// UpdateState keeps the existing MyGo updater.json preferences across upgrades.
type UpdateState struct {
	AutomaticChecks    bool      `json:"automaticChecks"`
	AutomaticDownloads bool      `json:"automaticDownloads,omitzero"`
	SkippedVersion     string    `json:"skippedVersion,omitzero"`
	LastCheck          time.Time `json:"lastCheck,omitzero"`
}

// StateStore persists mutable runtime state under dir.
type StateStore struct {
	mu            sync.Mutex
	path          string
	levelsPath    string
	updatesPath   string
	updatesMu     sync.Mutex
	updatesLoaded bool
	loaded        bool
}

func NewStateStore(dir string) *StateStore {
	return &StateStore{
		path:        filepath.Join(dir, "state.json"),
		levelsPath:  filepath.Join(dir, "speaker_levels.json"),
		updatesPath: filepath.Join(dir, "updater.json"),
	}
}

func (s *StateStore) Load() (State, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	data, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		s.loaded = true
		return State{}, nil
	}
	if err != nil {
		s.loaded = false
		return State{}, err
	}
	var state State
	if err := json.Unmarshal(data, &state); err != nil {
		s.loaded = false
		return State{}, err
	}
	s.loaded = true
	return state, nil
}

func (s *StateStore) Save(state State) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.loaded {
		return ErrStateNotLoaded
	}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(s.path, append(data, '\n'))
}

func (s *StateStore) LoadUpdates() (UpdateState, error) {
	s.updatesMu.Lock()
	defer s.updatesMu.Unlock()
	state := UpdateState{AutomaticChecks: true}
	data, err := os.ReadFile(s.updatesPath)
	if err == nil {
		err = json.Unmarshal(data, &state)
	} else if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	s.updatesLoaded = err == nil
	if err != nil {
		return UpdateState{}, err
	}
	return state, nil
}

func (s *StateStore) SaveUpdates(state UpdateState) error {
	s.updatesMu.Lock()
	defer s.updatesMu.Unlock()
	if !s.updatesLoaded {
		return ErrStateNotLoaded
	}
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return writeFileAtomic(s.updatesPath, data)
}

func (s *StateStore) LoadSpeakerLevels() ([]SpeakerLevel, error) {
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

func (s *StateStore) SaveSpeakerLevels(levels []SpeakerLevel) error {
	data, err := json.Marshal(levels)
	if err != nil {
		return err
	}
	return writeFileAtomic(s.levelsPath, data)
}
