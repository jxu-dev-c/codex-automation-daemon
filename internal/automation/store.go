package automation

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/jasonxu/codex-automation-daemon/internal/paths"
)

// Store is a directory of <id>/automation.toml folders.
type Store struct{ Dir string }

func DefaultStore() Store { return Store{Dir: paths.Automations()} }

// LoadError reports a folder that could not be loaded.
type LoadError struct {
	ID  string
	Err error
}

func (e LoadError) Error() string { return fmt.Sprintf("%s: %v", e.ID, e.Err) }

// List loads every automation, sorted by name. Invalid folders are returned as errors.
func (s Store) List() ([]*Automation, []LoadError) {
	entries, err := os.ReadDir(s.Dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, []LoadError{{ID: s.Dir, Err: err}}
	}
	var out []*Automation
	var errs []LoadError
	for _, e := range entries {
		if !e.IsDir() || e.Name()[0] == '.' {
			continue
		}
		a, err := ReadFile(filepath.Join(s.Dir, e.Name()))
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, LoadError{ID: e.Name(), Err: err})
			}
			continue
		}
		if a.ID != e.Name() {
			errs = append(errs, LoadError{ID: e.Name(), Err: fmt.Errorf("id %q does not match folder name", a.ID)})
			continue
		}
		if err := a.Validate(); err != nil {
			errs = append(errs, LoadError{ID: e.Name(), Err: err})
			continue
		}
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, errs
}

func (s Store) Get(id string) (*Automation, error) {
	a, err := ReadFile(filepath.Join(s.Dir, id))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("automation %q not found", id)
		}
		return nil, err
	}
	return a, nil
}

func (s Store) Exists(id string) bool {
	_, err := os.Stat(filepath.Join(s.Dir, id, "automation.toml"))
	return err == nil
}

// Save validates and atomically writes a, bumping updated_at.
func (s Store) Save(a *Automation) error {
	if a.CreatedAt == 0 {
		a.CreatedAt = NowMs()
	}
	a.UpdatedAt = NowMs()
	if err := a.Validate(); err != nil {
		return err
	}
	return WriteFile(filepath.Join(s.Dir, a.ID), a)
}

// Delete moves the automation folder (including memory.md) to ~/.cad/trash.
func (s Store) Delete(id string) error {
	src := filepath.Join(s.Dir, id)
	if _, err := os.Stat(src); err != nil {
		return fmt.Errorf("automation %q not found", id)
	}
	trash := filepath.Join(paths.Home(), "trash")
	if err := os.MkdirAll(trash, 0o755); err != nil {
		return err
	}
	return os.Rename(src, filepath.Join(trash, fmt.Sprintf("%s-%s", id, time.Now().Format("20060102-150405"))))
}

// Fingerprint summarizes automation.toml mtimes and sizes, used to detect edits.
func (s Store) Fingerprint() string {
	entries, _ := os.ReadDir(s.Dir)
	var fp []byte
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		fi, err := os.Stat(filepath.Join(s.Dir, e.Name(), "automation.toml"))
		if err != nil {
			continue
		}
		fp = fmt.Appendf(fp, "%s:%d:%d;", e.Name(), fi.ModTime().UnixNano(), fi.Size())
	}
	return string(fp)
}

func randHex(n int) string {
	b := make([]byte, (n+1)/2)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)[:n]
}

// NewUUID returns a random RFC 4122 v4 UUID string.
func NewUUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}
