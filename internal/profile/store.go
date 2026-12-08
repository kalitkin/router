package profile

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Profile lifecycle states (BackDoor Technical Brief §4.4).
const (
	StateImported  = "imported"
	StateValidated = "validated"
	StateActive    = "active"
	StateInactive  = "inactive"
	StateFailed    = "failed"
	StateStale     = "stale"
)

// Meta is the on-disk metadata of one imported VPN profile.
// Secrets (subscription URLs with tokens, raw source bodies, keys inside
// configs) are deliberately NOT stored here — see Save.
type Meta struct {
	ID            string     `json:"profile_id"`
	Name          string     `json:"name"`
	SourceType    string     `json:"source_type"` // singbox_json_file|singbox_json_url|uri_file|uri_url|subscription_url|subscription_file
	RawHash       string     `json:"raw_source_hash"`
	ConfigHash    string     `json:"normalized_config_hash"`
	Parser        string     `json:"parser"`
	State         string     `json:"state"`
	LastKnownGood bool       `json:"last_known_good,omitempty"`
	OutboundCount int        `json:"outbound_count"`
	Warnings      []string   `json:"warnings,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
	UpdatedAt     time.Time  `json:"updated_at"`
	LastFetchAt   *time.Time `json:"last_fetch_at,omitempty"`
	LastError     string     `json:"last_error,omitempty"`
}

var validID = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// ValidID reports whether id is a safe profile identifier.
func ValidID(id string) bool { return validID.MatchString(id) }

// Store is the local (on-router) profile storage rooted at the credentials
// directory: <dir>/profiles/<id>/{meta.json,config.json,source.dat,source.url}
// plus <dir>/active_profile pointing at the currently selected profile.
// Profiles and secrets never leave the device in standalone mode.
type Store struct {
	baseDir string
}

func NewStore(baseDir string) *Store { return &Store{baseDir: baseDir} }

// ProfilesDir returns the directory holding all profile subdirectories.
func (s *Store) ProfilesDir() string { return filepath.Join(s.baseDir, "profiles") }

func (s *Store) profileDir(id string) string {
	return filepath.Join(s.ProfilesDir(), id)
}

func (s *Store) activePath() string { return filepath.Join(s.baseDir, "active_profile") }

// List returns all stored profiles sorted by creation time.
func (s *Store) List() ([]Meta, error) {
	entries, err := os.ReadDir(s.ProfilesDir())
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []Meta
	for _, e := range entries {
		if !e.IsDir() || !ValidID(e.Name()) {
			continue
		}
		m, err := s.readMeta(e.Name())
		if err != nil {
			continue // tolerate partial/corrupt entries; Get surfaces real errors
		}
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// Get returns metadata and the normalized sing-box config bytes for id.
func (s *Store) Get(id string) (Meta, []byte, error) {
	if !ValidID(id) {
		return Meta{}, nil, fmt.Errorf("invalid profile id %q", id)
	}
	m, err := s.readMeta(id)
	if err != nil {
		return Meta{}, nil, err
	}
	cfg, err := os.ReadFile(filepath.Join(s.profileDir(id), "config.json"))
	if err != nil {
		if os.IsNotExist(err) {
			return m, nil, nil
		}
		return m, nil, err
	}
	return m, cfg, nil
}

// Save writes (or updates) a profile atomically. CreatedAt is preserved
// across updates. raw and config may be nil to leave existing files alone
// (a fresh profile saved with nil config simply has none yet). sourceURL,
// when non-empty, is stored in a separate 0600 file — never in meta.json.
func (s *Store) Save(m Meta, raw, config []byte, sourceURL string) error {
	if !ValidID(m.ID) {
		return fmt.Errorf("invalid profile id %q", m.ID)
	}
	dir := s.profileDir(m.ID)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}

	now := time.Now()
	if existing, err := s.readMeta(m.ID); err == nil && !existing.CreatedAt.IsZero() {
		m.CreatedAt = existing.CreatedAt
	}
	if m.CreatedAt.IsZero() {
		m.CreatedAt = now
	}
	m.UpdatedAt = now

	if err := s.writeMeta(m); err != nil {
		return err
	}
	if config != nil {
		if err := writeFilePerm(filepath.Join(dir, "config.json"), config, 0600); err != nil {
			return err
		}
	}
	if raw != nil {
		if err := writeFilePerm(filepath.Join(dir, "source.dat"), raw, 0600); err != nil {
			return err
		}
	}
	urlPath := filepath.Join(dir, "source.url")
	if sourceURL != "" {
		if err := writeFilePerm(urlPath, []byte(sourceURL), 0600); err != nil {
			return err
		}
	} else {
		_ = os.Remove(urlPath)
	}
	return nil
}

// Delete removes a profile. Deleting the active profile clears the active
// pointer (daemon will fall back to last-known-good on next reconcile).
func (s *Store) Delete(id string) error {
	if !ValidID(id) {
		return fmt.Errorf("invalid profile id %q", id)
	}
	if s.ActiveID() == id {
		_ = os.Remove(s.activePath())
	}
	return os.RemoveAll(s.profileDir(id))
}

// ActiveID returns the currently selected profile id, or "" if none.
func (s *Store) ActiveID() string {
	data, err := os.ReadFile(s.activePath())
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// SetActive selects id as the active profile.
func (s *Store) SetActive(id string) error {
	if _, err := s.readMeta(id); err != nil {
		return fmt.Errorf("profile %q: %w", id, err)
	}
	return writeFilePerm(s.activePath(), []byte(id+"\n"), 0644)
}

// ClearActive removes the active-profile pointer (no-op if unset).
// In managed mode the next reconcile tick resumes the cloud config.
func (s *Store) ClearActive() error {
	if err := os.Remove(s.activePath()); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// SetState updates lifecycle state and last error of a profile.
func (s *Store) SetState(id, state, errMsg string) error {
	m, err := s.readMeta(id)
	if err != nil {
		return err
	}
	m.State = state
	m.LastError = errMsg
	m.UpdatedAt = time.Now()
	return s.writeMeta(m)
}

// MarkLastKnownGood marks id as the last-known-good profile, clearing the
// flag on every other profile.
func (s *Store) MarkLastKnownGood(id string) error {
	list, err := s.List()
	if err != nil {
		return err
	}
	found := false
	for _, m := range list {
		want := m.ID == id
		if want {
			found = true
		}
		if m.LastKnownGood != want {
			m.LastKnownGood = want
			m.UpdatedAt = time.Now()
			if err := s.writeMeta(m); err != nil {
				return err
			}
		}
	}
	if !found {
		return fmt.Errorf("profile %q not found", id)
	}
	return nil
}

// LastKnownGood returns the profile marked last-known-good, if any.
func (s *Store) LastKnownGood() (Meta, bool) {
	list, err := s.List()
	if err != nil {
		return Meta{}, false
	}
	for _, m := range list {
		if m.LastKnownGood {
			return m, true
		}
	}
	return Meta{}, false
}

// SourceURL returns the stored subscription URL for id ("" if the profile
// came from a file).
func (s *Store) SourceURL(id string) (string, error) {
	if !ValidID(id) {
		return "", fmt.Errorf("invalid profile id %q", id)
	}
	if _, err := s.readMeta(id); err != nil {
		return "", err
	}
	data, err := os.ReadFile(filepath.Join(s.profileDir(id), "source.url"))
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

func (s *Store) readMeta(id string) (Meta, error) {
	if !ValidID(id) {
		return Meta{}, fmt.Errorf("invalid profile id %q", id)
	}
	data, err := os.ReadFile(filepath.Join(s.profileDir(id), "meta.json"))
	if err != nil {
		return Meta{}, err
	}
	var m Meta
	if err := json.Unmarshal(data, &m); err != nil {
		return Meta{}, fmt.Errorf("parse meta %s: %w", id, err)
	}
	return m, nil
}

func (s *Store) writeMeta(m Meta) error {
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(s.profileDir(m.ID), 0755); err != nil {
		return err
	}
	return writeFilePerm(filepath.Join(s.profileDir(m.ID), "meta.json"), append(data, '\n'), 0644)
}

func writeFilePerm(path string, data []byte, perm os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, perm); err != nil {
		return err
	}
	if err := os.Chmod(tmp, perm); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

// HashBytes returns the hex SHA-256 of data.
func HashBytes(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}
