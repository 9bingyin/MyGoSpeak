package storage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/honeybbq/teamspeak-go/identity"
)

const initialSecurityLevel = 8

// IdentityStore persists a TeamSpeak client identity using teamspeak-go's native format.
type IdentityStore struct {
	path string
}

// NewIdentityStore returns an IdentityStore writing under dir.
func NewIdentityStore(dir string) *IdentityStore {
	return &IdentityStore{path: filepath.Join(dir, "identity.txt")}
}

// LoadOrCreate loads an existing identity or atomically creates and persists a new one.
func (s *IdentityStore) LoadOrCreate(ctx context.Context) (*identity.Identity, error) {
	if id, err := s.load(); err == nil {
		return id, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	id, err := identity.Generate(ctx, initialSecurityLevel)
	if err != nil {
		return nil, err
	}
	if err := writeFileExclusive(s.path, []byte(id.Export()+"\n")); err != nil {
		if errors.Is(err, os.ErrExist) {
			return s.load()
		}
		return nil, err
	}
	return id, nil
}

// Save writes the exported identity atomically with owner-only permissions.
func (s *IdentityStore) Save(id *identity.Identity) error {
	return writeFileAtomic(s.path, []byte(id.Export()+"\n"))
}

func (s *IdentityStore) load() (*identity.Identity, error) {
	data, err := os.ReadFile(s.path)
	if err != nil {
		return nil, err
	}
	return identity.Parse(strings.TrimSpace(string(data)))
}
