package storage

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

var (
	ErrBadProfile       = errors.New("invalid profile header")
	ErrNoKeychain       = errors.New("profile keychain unavailable")
	ErrNoLocalIdentity  = errors.New("profile has no local identity")
	ErrProfileNotLoaded = errors.New("profile not loaded")
)

type Bookmark struct {
	ID, Name, Address, Nickname                                         string
	ServerPassword, DefaultChannel, ChannelPassword, IdentityID, Folder string
	DisableMyTeamSpeak                                                  bool `json:",omitempty"`
}

type Profile struct {
	Identities      []Identity
	Bookmarks       []Bookmark
	DisplayedBadges string `json:",omitempty"`
}

func NewID() string {
	var id [16]byte
	rand.Read(id[:])
	id[6] = id[6]&15 | 64
	id[8] = id[8]&63 | 128
	return fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
}

func (p Profile) Identity(id string) (Identity, bool) {
	for _, item := range p.Identities {
		if item.ID == id || (id == "" && item.Default) {
			return item, true
		}
	}
	if id == "" && len(p.Identities) > 0 {
		return p.Identities[0], true
	}
	return Identity{}, false
}

func (p Profile) Equal(other Profile) bool {
	return p.DisplayedBadges == other.DisplayedBadges && slices.Equal(p.Identities, other.Identities) && slices.Equal(p.Bookmarks, other.Bookmarks)
}

func (p Profile) Clone() Profile {
	p.Identities = slices.Clone(p.Identities)
	p.Bookmarks = slices.Clone(p.Bookmarks)
	return p
}

type SecretStore interface {
	Get(string) ([]byte, error)
	Set(string, []byte) error
}

// ProfileStore keeps the local identities and their bookmarks in one atomic file.
type ProfileStore struct {
	mu         sync.Mutex
	path       string
	pendingDir string
	cacheDir   string
	secrets    SecretStore
	keyID      string
	aead       cipher.AEAD
	loaded     bool
}

func NewProfileStore(dir string, secrets SecretStore) *ProfileStore {
	return &ProfileStore{
		path:       filepath.Join(dir, "local.dat"),
		pendingDir: dir,
		cacheDir:   dir,
		secrets:    secrets,
	}
}

// NewProfileStoreWithDirs stores identities and pending sync drafts in Data
// and rebuildable cloud caches in Cache.
func NewProfileStoreWithDirs(dirs AppDirs, secrets SecretStore) *ProfileStore {
	return &ProfileStore{
		path:       filepath.Join(dirs.Data, "local.dat"),
		pendingDir: dirs.Data,
		cacheDir:   dirs.Cache,
		secrets:    secrets,
	}
}

func (s *ProfileStore) setKey(name string, key []byte) error {
	block, err := aes.NewCipher(key)
	if err != nil {
		return err
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return err
	}
	s.keyID, s.aead = name, aead
	return nil
}

func (s *ProfileStore) Load() (profile Profile, loadErr error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer func() { s.loaded = loadErr == nil }()
	data, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		id, createErr := NewIdentity(context.Background(), "Default", "TeamSpeakUser")
		if createErr != nil {
			return Profile{}, createErr
		}
		id.Default = true
		p := Profile{Identities: []Identity{id}}
		if err := s.write(p, true); !errors.Is(err, os.ErrExist) {
			return p, err
		}
		data, err = os.ReadFile(s.path)
	}
	if err != nil {
		return Profile{}, err
	}
	name, payload, ok := bytes.Cut(data, []byte("\n"))
	if !ok {
		return Profile{}, ErrBadProfile
	}
	header := string(name)
	data = payload
	if header != "local" {
		if s.secrets == nil || !strings.HasPrefix(header, "profile-") {
			return Profile{}, ErrNoKeychain
		}
		if s.keyID != header {
			key, err := s.secrets.Get(header)
			if err != nil {
				return Profile{}, err
			}
			if err = s.setKey(header, key); err != nil {
				return Profile{}, err
			}
		}
		data, err = s.aead.Open(nil, nil, data, nil)
		if err != nil {
			return Profile{}, err
		}
	}
	var p Profile
	if err = json.Unmarshal(data, &p); err != nil {
		return Profile{}, err
	}
	if _, ok := p.Identity(""); !ok {
		return Profile{}, ErrNoLocalIdentity
	}
	return p, nil
}

func (s *ProfileStore) Save(p Profile) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.loaded {
		return ErrProfileNotLoaded
	}
	return s.write(p, false)
}

func (s *ProfileStore) write(p Profile, create bool) error {
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	if s.secrets != nil && s.aead == nil {
		key := make([]byte, 32)
		rand.Read(key)
		name := "profile-" + NewID()
		if err = s.secrets.Set(name, key); errors.Is(err, errors.ErrUnsupported) {
			s.secrets = nil
		} else if err != nil {
			return err
		} else if err = s.setKey(name, key); err != nil {
			return err
		}
	}
	header := "local"
	if s.aead != nil {
		header = s.keyID
		data = s.aead.Seal(nil, nil, data, nil)
	}
	data = append([]byte(header+"\n"), data...)
	return writeFile(s.path, data, create)
}

func accountPath(dir, kind, owner string) string {
	return filepath.Join(dir, fmt.Sprintf("%s-%x.dat", kind, sha256.Sum256([]byte(owner))))
}

func (s *ProfileStore) SavePending(owner string, data []byte) error {
	return saveAccountFile(accountPath(s.pendingDir, "pending", owner), data)
}

func (s *ProfileStore) LoadPending(owner string) ([]byte, error) {
	return loadAccountFile(accountPath(s.pendingDir, "pending", owner))
}

func (s *ProfileStore) SaveCache(owner string, data []byte) error {
	return saveAccountFile(accountPath(s.cacheDir, "cloud", owner), data)
}

func (s *ProfileStore) LoadCache(owner string) ([]byte, error) {
	return loadAccountFile(accountPath(s.cacheDir, "cloud", owner))
}

func saveAccountFile(path string, data []byte) error {
	if data == nil {
		err := os.Remove(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return writeFileAtomic(path, data)
}

func loadAccountFile(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return data, err
}
