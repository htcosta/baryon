package instance

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"go.yaml.in/yaml/v3"

	"github.com/htcosta/bunk/internal/fsutil"
)

// Errors returned by Store.
var (
	ErrNotFound = errors.New("instance not found")
	ErrExists   = errors.New("instance already exists")
)

const specFile = "instance.yaml"

// Store keeps one directory per instance below <root>/instances. instance.yaml in it is the
// source of truth; the disk and other files of the instance live next to it.
type Store struct {
	Root string // storage root, e.g. /var/lib/bunk
}

func (s *Store) dir() string { return filepath.Join(s.Root, "instances") }

// Dir returns the directory of an instance. The name is validated, so the result is always
// directly below the instances directory.
func (s *Store) Dir(name string) (string, error) {
	if !ValidName(name) {
		return "", fmt.Errorf("invalid instance name %q", name)
	}
	return filepath.Join(s.dir(), name), nil
}

// Create stores a new instance. It fails with ErrExists if the name is taken.
func (s *Store) Create(i *Instance) error {
	dir, err := s.Dir(i.Name)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(s.dir(), 0o755); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o700); err != nil { // private: the disk and cloud-init data are the guest's secrets. atomic: exactly one creator wins
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("%w: %s", ErrExists, i.Name)
		}
		return err
	}
	if err := s.Save(i); err != nil {
		os.RemoveAll(dir)
		return err
	}
	return nil
}

// Save atomically writes the instance's instance.yaml.
func (s *Store) Save(i *Instance) error {
	dir, err := s.Dir(i.Name)
	if err != nil {
		return err
	}
	data, err := yaml.Marshal(i)
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(filepath.Join(dir, specFile), data, 0o600)
}

// Harden makes existing instance directories and records private to the daemon's user. They
// used to be world-readable, and instance.yaml can hold cloud-init user-data with passwords.
func (s *Store) Harden() error {
	entries, err := os.ReadDir(s.dir())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		d := filepath.Join(s.dir(), e.Name())
		errs = append(errs, os.Chmod(d, 0o700))
		if err := os.Chmod(filepath.Join(d, specFile), 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Get loads one instance.
func (s *Store) Get(name string) (*Instance, error) {
	dir, err := s.Dir(name)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(dir, specFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, name)
	}
	if err != nil {
		return nil, err
	}
	var i Instance
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&i); err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Join(dir, specFile), err)
	}
	if i.Name != name {
		return nil, fmt.Errorf("%s: name %q does not match its directory", filepath.Join(dir, specFile), i.Name)
	}
	i.RemovedVNC = false // a record from before the graphical console was removed still loads; the flag is not written again
	return &i, nil
}

// List returns all instances sorted by name. A directory that does not hold a readable
// instance is reported as an error, not silently skipped.
func (s *Store) List() ([]*Instance, error) {
	ents, err := os.ReadDir(s.dir())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []*Instance
	var errs []error
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		i, err := s.Get(e.Name())
		if err != nil {
			errs = append(errs, err)
			continue
		}
		out = append(out, i)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Name < out[b].Name })
	return out, errors.Join(errs...)
}

// Delete removes an instance and everything in its directory.
func (s *Store) Delete(name string) error {
	dir, err := s.Dir(name)
	if err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(dir, specFile)); errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: %s", ErrNotFound, name)
	}
	return os.RemoveAll(dir)
}
