package codeversion

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Version is one stored version of an agent's code.
type Version struct {
	Number   int       `json:"number"`
	Digest   string    `json:"digest"`
	Source   string    `json:"source"` // "upload" or "git"
	RepoURL  string    `json:"repo_url,omitempty"`
	Ref      string    `json:"ref,omitempty"`
	Commit   string    `json:"commit,omitempty"`
	Size     int64     `json:"size"`
	Files    int       `json:"files"`
	Manifest Manifest  `json:"manifest"`
	Created  time.Time `json:"created_at"`
	By       string    `json:"created_by,omitempty"`
	// PauseSafe is the deploy-time replay check's verdict (ADR-0064 part 4.7): nil until it ran; false means the
	// code asked something different when run again, so a pause cannot be resumed by replay ("cannot pause safely").
	PauseSafe  *bool  `json:"pause_safe,omitempty"`
	PauseCheck string `json:"pause_check,omitempty"`
}

// agentIndex is everything kept for one agent's code: its versions, the one new runs use, and its variables.
type agentIndex struct {
	Versions  []Version         `json:"versions"`
	Current   int               `json:"current,omitempty"`
	Variables map[string]string `json:"variables,omitempty"`
}

// Store keeps code versions on disk under root: <kitchen>/<agent>/index.json and one normalised archive per
// digest. It serves one control plane; several replicas need a shared store (Pro).
type Store struct {
	root string
	mu   sync.Mutex
}

// Refusals.
var (
	ErrNoVersion       = errors.New("no such code version")
	ErrInUse           = errors.New("the version is still in use")
	ErrMissingRequired = errors.New("a variable the version requires has no value")
	ErrSecretVariable  = errors.New("secrets are an AgentOven Pro feature; the community edition has plain variables only")
	ErrVariable        = errors.New("a variable is not valid")
	safeName           = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
)

// NewStore opens (creating it if need be) a store under root.
func NewStore(root string) (*Store, error) {
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, err
	}
	return &Store{root: root}, nil
}

func (s *Store) dir(kitchen, agent string) (string, error) {
	if !safeName.MatchString(kitchen) || !safeName.MatchString(agent) {
		return "", fmt.Errorf("kitchen and agent names must be simple names")
	}
	return filepath.Join(s.root, kitchen, agent), nil
}

func (s *Store) load(dir string) (*agentIndex, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "index.json"))
	if os.IsNotExist(err) {
		return &agentIndex{}, nil
	}
	if err != nil {
		return nil, err
	}
	var ix agentIndex
	if err := json.Unmarshal(raw, &ix); err != nil {
		return nil, fmt.Errorf("code index %s: %w", dir, err)
	}
	return &ix, nil
}

func (s *Store) save(dir string, ix *agentIndex) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(ix, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, "index.json.tmp")
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, "index.json"))
}

func archiveName(digest string) string {
	return strings.TrimPrefix(digest, "sha256:") + ".tar.gz"
}

// Add stores code as a new version, unless the latest version already has the same digest (then that version is
// returned and created is false). The first version of an agent becomes its current one.
func (s *Store) Add(kitchen, agent string, code *Code, v Version) (Version, bool, error) {
	dir, err := s.dir(kitchen, agent)
	if err != nil {
		return Version{}, false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ix, err := s.load(dir)
	if err != nil {
		return Version{}, false, err
	}
	digest := code.Digest()
	if n := len(ix.Versions); n > 0 && ix.Versions[n-1].Digest == digest {
		return ix.Versions[n-1], false, nil
	}
	archive, err := code.Archive()
	if err != nil {
		return Version{}, false, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return Version{}, false, err
	}
	if err := os.WriteFile(filepath.Join(dir, archiveName(digest)), archive, 0o600); err != nil {
		return Version{}, false, err
	}
	v.Number = 1
	if n := len(ix.Versions); n > 0 {
		v.Number = ix.Versions[n-1].Number + 1
	}
	v.Digest, v.Size, v.Files, v.Manifest = digest, code.Size, len(code.Files), code.Manifest
	if v.Created.IsZero() {
		v.Created = time.Now().UTC()
	}
	ix.Versions = append(ix.Versions, v)
	if ix.Current == 0 {
		ix.Current = v.Number
	}
	return v, true, s.save(dir, ix)
}

// SetPauseCheck records the replay check's verdict on version n.
func (s *Store) SetPauseCheck(kitchen, agent string, n int, safe bool, note string) error {
	dir, err := s.dir(kitchen, agent)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ix, err := s.load(dir)
	if err != nil {
		return err
	}
	for i := range ix.Versions {
		if ix.Versions[i].Number == n {
			ix.Versions[i].PauseSafe, ix.Versions[i].PauseCheck = &safe, note
			return s.save(dir, ix)
		}
	}
	return ErrNoVersion
}

// List returns an agent's versions, oldest first, and the number of the current one (0 when there is none).
func (s *Store) List(kitchen, agent string) ([]Version, int, error) {
	dir, err := s.dir(kitchen, agent)
	if err != nil {
		return nil, 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ix, err := s.load(dir)
	if err != nil {
		return nil, 0, err
	}
	return append([]Version{}, ix.Versions...), ix.Current, nil
}

// Get returns version n, or the current version when n is 0.
func (s *Store) Get(kitchen, agent string, n int) (Version, error) {
	versions, current, err := s.List(kitchen, agent)
	if err != nil {
		return Version{}, err
	}
	if n == 0 {
		n = current
	}
	for _, v := range versions {
		if v.Number == n {
			return v, nil
		}
	}
	return Version{}, ErrNoVersion
}

// ByDigest returns the version with that digest.
func (s *Store) ByDigest(kitchen, agent, digest string) (Version, error) {
	versions, _, err := s.List(kitchen, agent)
	if err != nil {
		return Version{}, err
	}
	for _, v := range versions {
		if v.Digest == digest {
			return v, nil
		}
	}
	return Version{}, ErrNoVersion
}

// Code reads a stored version's files back.
func (s *Store) Code(kitchen, agent, digest string) (*Code, error) {
	dir, err := s.dir(kitchen, agent)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(filepath.Join(dir, archiveName(digest)))
	if os.IsNotExist(err) {
		return nil, ErrNoVersion
	}
	if err != nil {
		return nil, err
	}
	c, err := ReadArchive(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	if c.Digest() != digest {
		return nil, fmt.Errorf("stored code for %s does not match its digest", digest)
	}
	return c, nil
}

// Activate makes version n the one new runs use. It is refused when a variable the version requires has no
// value (ADR-0064 part 4.6: the community edition has one environment, so activating is its promotion).
func (s *Store) Activate(kitchen, agent string, n int) (Version, error) {
	dir, err := s.dir(kitchen, agent)
	if err != nil {
		return Version{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ix, err := s.load(dir)
	if err != nil {
		return Version{}, err
	}
	for _, v := range ix.Versions {
		if v.Number != n {
			continue
		}
		if missing := MissingRequired(v.Manifest, ix.Variables); len(missing) > 0 {
			return Version{}, fmt.Errorf("%w: %s", ErrMissingRequired, strings.Join(missing, ", "))
		}
		ix.Current = n
		return v, s.save(dir, ix)
	}
	return Version{}, ErrNoVersion
}

// Delete removes version n. inUse reports whether a run still waits on a digest; the current version and one a
// run waits on are kept (ADR-0064 part 4.4).
func (s *Store) Delete(kitchen, agent string, n int, inUse func(digest string) bool) error {
	dir, err := s.dir(kitchen, agent)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ix, err := s.load(dir)
	if err != nil {
		return err
	}
	for i, v := range ix.Versions {
		if v.Number != n {
			continue
		}
		if ix.Current == n {
			return fmt.Errorf("%w: it is the current version", ErrInUse)
		}
		if inUse != nil && inUse(v.Digest) {
			return fmt.Errorf("%w: a run started on it has not finished", ErrInUse)
		}
		ix.Versions = append(ix.Versions[:i], ix.Versions[i+1:]...)
		shared := false
		for _, o := range ix.Versions {
			shared = shared || o.Digest == v.Digest
		}
		if !shared {
			_ = os.Remove(filepath.Join(dir, archiveName(v.Digest)))
		}
		return s.save(dir, ix)
	}
	return ErrNoVersion
}

// SetVariables replaces an agent's plain variables. allowRefs lets a value be a secret reference (Pro); the
// community edition takes plain values only, and refuses a value for a variable its current code declares secret.
func (s *Store) SetVariables(kitchen, agent string, vars map[string]string, allowRefs bool) error {
	dir, err := s.dir(kitchen, agent)
	if err != nil {
		return err
	}
	for k, v := range vars {
		if !varName.MatchString(k) {
			return fmt.Errorf("%w: %q must be upper case letters, digits and _ (at most 64)", ErrVariable, k)
		}
		if len(v) > 32<<10 {
			return fmt.Errorf("%w: the value of %s is longer than 32 KiB", ErrVariable, k)
		}
		if !allowRefs && IsSecretRef(v) {
			return fmt.Errorf("%w (%s)", ErrSecretVariable, k)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ix, err := s.load(dir)
	if err != nil {
		return err
	}
	if !allowRefs {
		for _, ver := range ix.Versions {
			if ver.Number != ix.Current {
				continue
			}
			for _, d := range ver.Manifest.Variables {
				if _, set := vars[d.Name]; set && d.Secret {
					return fmt.Errorf("%w (%s is declared secret)", ErrSecretVariable, d.Name)
				}
			}
		}
	}
	ix.Variables = map[string]string{}
	for k, v := range vars {
		ix.Variables[k] = v
	}
	return s.save(dir, ix)
}

// Variables returns an agent's variables.
func (s *Store) Variables(kitchen, agent string) (map[string]string, error) {
	dir, err := s.dir(kitchen, agent)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ix, err := s.load(dir)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for k, v := range ix.Variables {
		out[k] = v
	}
	return out, nil
}

// MissingRequired lists the required variables of m that have no value in vars.
func MissingRequired(m Manifest, vars map[string]string) []string {
	var missing []string
	for _, d := range m.Variables {
		if d.Required && strings.TrimSpace(vars[d.Name]) == "" {
			missing = append(missing, d.Name)
		}
	}
	return missing
}

// DeclaresSecret reports whether the manifest declares a secret variable.
func DeclaresSecret(m Manifest) bool {
	for _, d := range m.Variables {
		if d.Secret {
			return true
		}
	}
	return false
}

// IsSecretRef reports whether a value names a secret instead of being one.
func IsSecretRef(v string) bool {
	for _, p := range []string{"secret://", "vault://", "azure-kv://", "aws-sm://", "env://", "k8s://"} {
		if strings.HasPrefix(v, p) {
			return true
		}
	}
	return false
}
