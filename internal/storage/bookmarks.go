package storage

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// Bookmark stores connection details for a saved TeamSpeak server.
type Bookmark struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Address        string `json:"address"`
	Nickname       string `json:"nickname"`
	ServerPassword string `json:"server_password,omitempty"`
	DefaultChannel string `json:"default_channel,omitempty"`
}

// BookmarkStore persists server bookmarks in the user data directory.
type BookmarkStore struct {
	path string
}

// NewBookmarkStore returns a BookmarkStore writing under dir.
func NewBookmarkStore(dir string) *BookmarkStore {
	return &BookmarkStore{path: filepath.Join(dir, "bookmarks.json")}
}

// Load reads saved bookmarks. A missing file returns an empty slice.
func (s *BookmarkStore) Load() ([]Bookmark, error) {
	data, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read bookmarks %s: %w", s.path, err)
	}

	var bookmarks []Bookmark
	if err := json.Unmarshal(data, &bookmarks); err != nil {
		return nil, fmt.Errorf("decode bookmarks %s: %w", s.path, err)
	}
	return bookmarks, nil
}

// Save writes bookmarks atomically with owner-only permissions.
func (s *BookmarkStore) Save(bookmarks []Bookmark) error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return fmt.Errorf("create bookmark directory: %w", err)
	}

	data, err := json.MarshalIndent(bookmarks, "", "  ")
	if err != nil {
		return fmt.Errorf("encode bookmarks: %w", err)
	}
	data = append(data, '\n')

	tmpPath := s.path + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0o600); err != nil {
		return fmt.Errorf("write temporary bookmarks file: %w", err)
	}
	if err := os.Rename(tmpPath, s.path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("replace bookmarks file: %w", err)
	}
	return nil
}
