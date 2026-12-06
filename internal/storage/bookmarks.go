package storage

import (
	"encoding/json"
	"errors"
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
		return nil, err
	}

	var bookmarks []Bookmark
	if err := json.Unmarshal(data, &bookmarks); err != nil {
		return nil, err
	}
	return bookmarks, nil
}

// Save writes bookmarks atomically with owner-only permissions.
func (s *BookmarkStore) Save(bookmarks []Bookmark) error {
	data, err := json.MarshalIndent(bookmarks, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(s.path, append(data, '\n'))
}
