package storage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/honeybbq/teamspeak-go/identity"
)

const defaultSecurityLevel = 8

// IdentityStore persists a TeamSpeak client identity using teamspeak-go's native format.
type IdentityStore struct {
	path string
}

// NewIdentityStore returns an IdentityStore writing under dir.
func NewIdentityStore(dir string) *IdentityStore {
	return &IdentityStore{path: filepath.Join(dir, "identity.txt")}
}

// LoadOrCreate loads an existing identity or generates and saves a new one.
func (s *IdentityStore) LoadOrCreate(ctx context.Context) (*identity.Identity, error) {
	data, err := os.ReadFile(s.path)
	if err == nil {
		id, parseErr := identity.Parse(strings.TrimSpace(string(data)))
		if parseErr != nil {
			return nil, fmt.Errorf("parse identity %s: %w", s.path, parseErr)
		}
		return id, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read identity %s: %w", s.path, err)
	}

	id, err := identity.Generate(ctx, defaultSecurityLevel)
	if err != nil {
		return nil, fmt.Errorf("generate identity: %w", err)
	}
	if err := s.Save(id); err != nil {
		return nil, err
	}
	return id, nil
}

// Save writes the exported identity atomically with owner-only permissions.
func (s *IdentityStore) Save(id *identity.Identity) error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return fmt.Errorf("create identity directory: %w", err)
	}

	tmpPath := s.path + ".tmp"
	if err := os.WriteFile(tmpPath, []byte(id.Export()+"\n"), 0o600); err != nil {
		return fmt.Errorf("write temporary identity file: %w", err)
	}
	if err := os.Rename(tmpPath, s.path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("replace identity file: %w", err)
	}
	return nil
}
