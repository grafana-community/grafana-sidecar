// Package files keeps a set of files on disk in line with a desired state.
package files

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// reservedPrefix marks files that belong to the sidecar itself. They have no
// extension, so Grafana ignores them.
const reservedPrefix = ".grafana-sidecar"

// ErrOutside is returned for paths that are not in an allowed folder.
var ErrOutside = errors.New("path is outside of the allowed folders")

// PathError reports files that could not be written or removed while the
// others were handled.
type PathError struct{ Errs []error }

func (e *PathError) Error() string   { return errors.Join(e.Errs...).Error() }
func (e *PathError) Unwrap() []error { return e.Errs }

// FileError is an entry of PathError.
type FileError struct {
	Op, Path string
	Err      error
}

func (e *FileError) Error() string { return e.Op + " " + e.Path + ": " + e.Err.Error() }
func (e *FileError) Unwrap() error { return e.Err }

// File is the desired content of a file. It is only read if the file on disk is
// different.
type File struct {
	Sum  [sha256.Size]byte
	Read func() ([]byte, error)
}

// Data returns a File for content that is in memory.
func Data(data []byte) File {
	return File{Sum: sha256.Sum256(data), Read: func() ([]byte, error) { return data, nil }}
}

// Target owns the files of one provisioner. Files it did not create are only
// touched if a desired file has the same path.
type Target struct {
	folders []string
	name    string
	mode    os.FileMode
	logger  *slog.Logger
	state   state
	fresh   bool
}

// state survives restarts of the container, because it is stored next to the
// files. It makes it possible to remove files whose resource was deleted while
// the sidecar was not running, and to catch up on a reload that didn't happen.
type state struct {
	Files         []string `json:"files"`
	ReloadPending bool     `json:"reloadPending"`
}

// NewTarget creates the first folder if needed and loads the state from it.
// Files may be written to every folder and its subfolders. The other folders are
// created together with their first file.
func NewTarget(name string, folders []string, mode os.FileMode, logger *slog.Logger) (*Target, error) {
	t := &Target{name: name, mode: mode, logger: logger}

	for _, folder := range folders {
		t.folders = append(t.folders, filepath.Clean(folder))
	}

	if err := os.MkdirAll(t.folders[0], 0o755); err != nil {
		return nil, fmt.Errorf("create folder: %w", err)
	}

	raw, err := os.ReadFile(t.statePath())

	switch {
	case errors.Is(err, fs.ErrNotExist):
		t.fresh = true
		return t, nil
	case err != nil:
		return nil, fmt.Errorf("read state: %w", err)
	}

	if err := json.Unmarshal(raw, &t.state); err != nil {
		logger.Warn("Ignoring unreadable state, files of deleted resources may stay behind", "error", err)

		t.state = state{}
	}

	return t, nil
}

func (t *Target) statePath() string { return statePath(t.folders[0], t.name) }

func statePath(folder, name string) string {
	return filepath.Join(folder, reservedPrefix+"-"+name)
}

// HasState reports whether a Target with this name and first folder has ever
// written something and was not forgotten.
func HasState(folder, name string) bool {
	_, err := os.Stat(statePath(folder, name))
	return err == nil
}

// RenameState hands the files of a Target over to one with another name.
func RenameState(folder, from, to string) error {
	if err := os.Rename(statePath(folder, from), statePath(folder, to)); err != nil {
		return fmt.Errorf("rename state: %w", err)
	}

	return nil
}

// Forget removes the state if there is nothing left to do.
func (t *Target) Forget() error {
	if len(t.state.Files) > 0 || t.state.ReloadPending {
		return nil
	}

	if err := os.Remove(t.statePath()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove state: %w", err)
	}

	return nil
}

// Fresh reports whether the folder had no state yet, i.e. Grafana has not been
// provisioned from it before.
func (t *Target) Fresh() bool { return t.fresh }

// ReloadPending reports whether files changed since the last SetReloaded.
func (t *Target) ReloadPending() bool { return t.state.ReloadPending }

// SetReloaded records that Grafana knows the current files.
func (t *Target) SetReloaded() error {
	next := t.state
	next.ReloadPending = false

	return t.save(next)
}

// Resolve returns the path of a file in dir, which is relative to the first
// folder unless it is absolute.
func (t *Target) Resolve(dir, filename string) (string, error) {
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(t.folders[0], dir)
	}

	path := filepath.Join(dir, filename)

	if filename == "" || filename != filepath.Base(path) || strings.HasPrefix(filename, reservedPrefix) {
		return "", fmt.Errorf("invalid file name %q", filename)
	}

	if _, _, ok := t.split(path); !ok {
		return "", fmt.Errorf("%w: %s", ErrOutside, path)
	}

	return path, nil
}

// split returns the most specific folder that contains path.
func (t *Target) split(path string) (folder, rel string, ok bool) {
	for _, f := range t.folders {
		r, err := filepath.Rel(f, path)
		if err == nil && r != "." && filepath.IsLocal(r) && len(f) > len(folder) {
			folder, rel, ok = f, r, true
		}
	}

	return folder, rel, ok
}

// Apply writes the desired files and removes those of an earlier Apply that
// are neither desired nor in keep. A *PathError means that only some files
// failed; any other error means that nothing could be done.
func (t *Target) Apply(desired map[string]File, keep map[string]bool) error {
	roots := map[string]*os.Root{}

	defer func() {
		for _, root := range roots {
			_ = root.Close()
		}
	}()

	open := func(path string) (*os.Root, string, error) {
		folder, rel, ok := t.split(path)
		if !ok {
			return nil, "", fmt.Errorf("%w: %s", ErrOutside, path)
		}

		if root, ok := roots[folder]; ok {
			return root, rel, nil
		}

		// os.Root does not follow symlinks out of the folder.
		root, err := os.OpenRoot(folder)
		if err != nil {
			return nil, "", err
		}

		roots[folder] = root

		return root, rel, nil
	}

	var write, remove []string

	tracked := make([]string, 0, len(desired)+len(keep))

	for _, path := range slices.Sorted(maps.Keys(desired)) {
		tracked = append(tracked, path)

		root, rel, err := open(path)
		if err == nil {
			// Comparing with the disk also repairs files changed by others.
			var current []byte
			if current, err = root.ReadFile(rel); err == nil && sha256.Sum256(current) == desired[path].Sum {
				continue
			}
		}

		// Errors show up again when writing.
		write = append(write, path)
	}

	for _, path := range t.state.Files {
		if _, ok := desired[path]; ok {
			continue
		}

		if keep[path] {
			tracked = append(tracked, path)
		} else {
			remove = append(remove, path)
		}
	}

	slices.Sort(tracked)

	// Record the files before touching them, so that none is forgotten if the
	// process dies in between.
	all := slices.Concat(tracked, remove)
	slices.Sort(all)

	pending := t.state.ReloadPending
	if err := t.save(state{Files: all, ReloadPending: pending || len(write)+len(remove) > 0}); err != nil {
		return err
	}

	var (
		errs    []error
		changed bool
	)

	for _, path := range write {
		data, err := desired[path].Read()
		if err == nil {
			err = t.writeTo(open, path, data)
		}

		if err != nil {
			errs = append(errs, &FileError{Op: "write", Path: path, Err: err})
			continue
		}

		changed = true

		t.logger.Info("Wrote file", "path", path)
	}

	for _, path := range remove {
		root, rel, err := open(path)

		switch {
		case errors.Is(err, ErrOutside), errors.Is(err, fs.ErrNotExist):
			// The configuration changed, or the whole folder is gone.
			continue
		case err == nil:
			err = root.Remove(rel)
		}

		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, &FileError{Op: "remove", Path: path, Err: err})
			tracked = append(tracked, path)

			continue
		}

		changed = true

		t.logger.Info("Removed file", "path", path)
		removeEmptyParents(root, rel)
	}

	slices.Sort(tracked)

	if err := t.save(state{Files: tracked, ReloadPending: pending || changed}); err != nil {
		return err
	}

	if len(errs) > 0 {
		return &PathError{Errs: errs}
	}

	return nil
}

func (t *Target) writeTo(open func(string) (*os.Root, string, error), path string, data []byte) error {
	if folder, _, ok := t.split(path); ok {
		if err := os.MkdirAll(folder, 0o755); err != nil {
			return err
		}
	}

	root, rel, err := open(path)
	if err != nil {
		return err
	}

	return t.write(root, rel, data)
}

// write replaces the file atomically, because Grafana may read it at any time.
func (t *Target) write(root *os.Root, rel string, data []byte) error {
	dir := filepath.Dir(rel)
	if err := root.MkdirAll(dir, 0o755); err != nil {
		return err
	}

	tmp := filepath.Join(dir, reservedPrefix+"-"+t.name+".tmp")

	err := root.WriteFile(tmp, data, 0o600)
	if err == nil {
		// Not left to WriteFile, which is subject to the umask.
		err = root.Chmod(tmp, t.mode)
	}

	if err == nil {
		err = root.Rename(tmp, rel)
	}

	if err != nil {
		_ = root.Remove(tmp) //nolint:errcheck // The first error matters.
	}

	return err
}

// removeEmptyParents removes folders without content, because Grafana can
// mirror the folder structure.
func removeEmptyParents(root *os.Root, rel string) {
	for dir := filepath.Dir(rel); dir != "."; dir = filepath.Dir(dir) {
		if root.Remove(dir) != nil {
			return
		}
	}
}

func (t *Target) save(next state) error {
	if !t.fresh && next.ReloadPending == t.state.ReloadPending && slices.Equal(next.Files, t.state.Files) {
		return nil
	}

	raw, err := json.Marshal(next)
	if err != nil {
		return fmt.Errorf("encode state: %w", err)
	}

	tmp := t.statePath() + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return fmt.Errorf("write state: %w", err)
	}

	if err := os.Rename(tmp, t.statePath()); err != nil {
		return fmt.Errorf("write state: %w", err)
	}

	t.state, t.fresh = next, false

	return nil
}
