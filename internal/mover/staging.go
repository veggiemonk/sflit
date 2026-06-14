// staging.go — owns temp-file staging + created-dir rollback (the filesystem
// side of the commit atom in write.go).

package mover

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// wrapStageErr decorates a writeTempFile failure for the entry label, and
// classifies fs.ErrNotExist as errConflict: writeTempFile MkdirAlls the target
// directory immediately before creating the temp, so ENOENT can only mean a
// concurrent run removed that directory in between (its conflict rollback). The
// race is transient, so it must reach Run's retry gate rather than exit 1 and
// break the fan-out-without-coordination guarantee (ADR-0001).
func wrapStageErr(label string, err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("write %s temp: %w (%w)", label, err, errConflict)
	}
	return fmt.Errorf("write %s temp: %w", label, err)
}

// removeCreatedDirTree removes empty directories from deepest up to but not
// including stopAt (the first ancestor that existed before staging). Each
// os.Remove deletes only an empty directory, so it can never destroy user
// content — it just reverses writeTempFile's MkdirAll. A failed Remove does not
// stop the walk: deepest may sit below what a partial MkdirAll created, and
// climbing past any other failure is harmless (a surviving directory makes its
// ancestors non-empty, so their Removes fail too).
func removeCreatedDirTree(deepest, stopAt string) {
	for d := deepest; d != stopAt && filepath.Dir(d) != d; d = filepath.Dir(d) {
		_ = os.Remove(d)
	}
}

// writeTempFile stages an fsynced temp file for finalPath in the same
// directory, MkdirAll-ing parents if needed. It returns the temp path and the
// first ancestor that was missing before MkdirAll ran (empty if the directory
// existed) — createdDir, which the caller uses to roll back orphan directories
// and which is valid on every failure return, including a partial MkdirAll.
//
// The temp is created at CreateTemp's default 0600; the commit sets the final
// mode under the lock, after verify, so a chmod racing the staging is not
// silently reverted by the rename.
func writeTempFile(finalPath string, data []byte) (tmp, createdDir string, err error) {
	dir := filepath.Dir(finalPath)
	base := filepath.Base(finalPath)
	// Returned on EVERY failure path from here on, including MkdirAll's own:
	// MkdirAll can create some ancestors then fail, and dropping createdDir
	// would leak that partial tree.
	createdDir = firstMissingAncestor(dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", createdDir, err
	}
	f, err := os.CreateTemp(dir, base+".tmp*")
	if err != nil {
		return "", createdDir, err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return "", createdDir, err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return "", createdDir, err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(f.Name())
		return "", createdDir, err
	}
	return f.Name(), createdDir, nil
}

// firstMissingAncestor walks up the directory tree starting at dir and
// returns the deepest path whose parent exists but which does not exist
// itself. Returns "" if dir already exists (no ancestor needs to be created).
func firstMissingAncestor(dir string) string {
	if _, err := os.Stat(dir); err == nil {
		return "" // already exists
	}
	missing := dir
	for {
		parent := filepath.Dir(missing)
		if parent == missing {
			return missing // reached root
		}
		if _, err := os.Stat(parent); err == nil {
			return missing // parent exists, missing is the first gap
		}
		missing = parent
	}
}
