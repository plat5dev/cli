package auth

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/plat5dev/cli/internal/fsutil"
	"github.com/plat5dev/cli/internal/xdg"
)

// StoredCredential is one cached login session for a control-plane base URL.
type StoredCredential struct {
	Issuer        string    `json:"issuer"`
	IssuerName    string    `json:"issuer_name,omitempty"`
	ClientID      string    `json:"client_id"`
	Audience      string    `json:"audience,omitempty"`
	Scopes        []string  `json:"scopes,omitempty"`
	TokenSource   string    `json:"token_source,omitempty"` // "access_token" (default) or "id_token"
	TokenEndpoint string    `json:"token_endpoint,omitempty"`
	AccessToken   string    `json:"access_token,omitempty"`
	IDToken       string    `json:"id_token,omitempty"`
	RefreshToken  string    `json:"refresh_token,omitempty"`
	ExpiresAt     time.Time `json:"expires_at,omitempty"`
}

// ActiveToken returns the JWT the control plane expects according to TokenSource.
func (c *StoredCredential) ActiveToken() string {
	if c == nil {
		return ""
	}
	if c.TokenSource == "id_token" {
		if c.IDToken != "" {
			return c.IDToken
		}
		return c.AccessToken
	}
	if c.AccessToken != "" {
		return c.AccessToken
	}
	return c.IDToken
}

// Expired reports whether the token is expired (or within a 30s clock-skew buffer).
func (c *StoredCredential) Expired(now time.Time) bool {
	if c == nil || c.ExpiresAt.IsZero() {
		return false
	}
	return !now.Add(30 * time.Second).Before(c.ExpiresAt)
}

// Store persists login credentials in $XDG_STATE_HOME/plat5/credentials.json (0600),
// synchronized with an exclusive lockfile around load->refresh->save (C4-3).
type Store struct {
	Path string
}

type credFile struct {
	ControlPlanes map[string]*StoredCredential `json:"control_planes"`
}

// DefaultStore returns the XDG credential store.
func DefaultStore() (*Store, error) {
	dir, err := xdg.Plat5StateDir()
	if err != nil {
		return nil, err
	}
	return &Store{Path: filepath.Join(dir, "credentials.json")}, nil
}

func normalizeURL(u string) string {
	return strings.TrimRight(strings.TrimSpace(u), "/")
}

func (s *Store) lockPath() string {
	return s.Path + ".lock"
}

func (s *Store) readUnlocked() (*credFile, error) {
	data, err := os.ReadFile(s.Path)
	if errors.Is(err, os.ErrNotExist) {
		return &credFile{ControlPlanes: map[string]*StoredCredential{}}, nil
	}
	if err != nil {
		return nil, err
	}
	var cf credFile
	if err := json.Unmarshal(data, &cf); err != nil {
		return nil, fmt.Errorf("corrupt credentials file %s: %w (run `plat5 logout --all` to reset)", s.Path, err)
	}
	if cf.ControlPlanes == nil {
		cf.ControlPlanes = map[string]*StoredCredential{}
	}
	return &cf, nil
}

func (s *Store) writeUnlocked(cf *credFile) error {
	data, err := json.MarshalIndent(cf, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return fsutil.WriteFileAtomic(s.Path, data, 0o600)
}

func (s *Store) Load(baseURL string) (*StoredCredential, error) {
	unlock, err := lockFile(s.lockPath())
	if err != nil {
		return nil, err
	}
	defer unlock()
	cf, err := s.readUnlocked()
	if err != nil {
		return nil, err
	}
	return cf.ControlPlanes[normalizeURL(baseURL)], nil
}

func (s *Store) Save(baseURL string, cred *StoredCredential) error {
	unlock, err := lockFile(s.lockPath())
	if err != nil {
		return err
	}
	defer unlock()
	cf, err := s.readUnlocked()
	if err != nil {
		return err
	}
	cf.ControlPlanes[normalizeURL(baseURL)] = cred
	return s.writeUnlocked(cf)
}

// Update runs fn under the store's exclusive flock lockfile for a single
// control plane entry, saving any non-nil replacement returned by fn (C4-3).
func (s *Store) Update(baseURL string, fn func(cur *StoredCredential) (*StoredCredential, bool, error)) (*StoredCredential, error) {
	unlock, err := lockFile(s.lockPath())
	if err != nil {
		return nil, err
	}
	defer unlock()
	cf, err := s.readUnlocked()
	if err != nil {
		return nil, err
	}
	key := normalizeURL(baseURL)
	cur := cf.ControlPlanes[key]
	next, save, err := fn(cur)
	if err != nil {
		return nil, err
	}
	if save {
		cf.ControlPlanes[key] = next
		if err := s.writeUnlocked(cf); err != nil {
			return nil, err
		}
	}
	return next, nil
}

func (s *Store) Delete(baseURL string) (bool, error) {
	unlock, err := lockFile(s.lockPath())
	if err != nil {
		return false, err
	}
	defer unlock()
	cf, err := s.readUnlocked()
	if err != nil {
		return false, err
	}
	key := normalizeURL(baseURL)
	if _, ok := cf.ControlPlanes[key]; !ok {
		return false, nil
	}
	delete(cf.ControlPlanes, key)
	return true, s.writeUnlocked(cf)
}

func (s *Store) ClearAll() error {
	unlock, err := lockFile(s.lockPath())
	if err != nil {
		return err
	}
	defer unlock()
	if err := os.Remove(s.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
