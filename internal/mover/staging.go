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

// wrapStageErr decorates a writeTempFile failure and classifies fs.ErrNotExist
// as errConflict: writeTempFile MkdirAlls the target dir immediately before
// creating the temp, so ENOENT can only mean a concurrent run removed it in
// between (its conflict rollback). The race is transient, so it must reach Run's
// retry gate rather than exit 1 (ADR-0001 fan-out-without-coordination).
func wrapStageErr(label string, err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("write %s temp: %w (%w)", label, err, errConflict)
	}
	return fmt.Errorf("write %s temp: %w", label, err)
}

// removeCreatedDirTree removes empty directories from deepest up to but not
// including stopAt (the first ancestor that existed before staging), reversing
// writeTempFile's MkdirAll. os.Remove deletes only an empty directory, so it
// can never destroy user content. A failed Remove does not stop the walk:
// deepest may sit below what a partial MkdirAll created, and climbing past a
// surviving (non-empty) directory is harmless since its Remove fails too.
func removeCreatedDirTree(deepest, stopAt string) {
	for d := deepest; d != stopAt && filepath.Dir(d) != d; d = filepath.Dir(d) {
		_ = os.Remove(d)
	}
}

// writeTempFile stages an fsynced temp file for finalPath in the same
// directory, MkdirAll-ing parents if needed. createdDir is the first ancestor
// missing before MkdirAll ran (empty if the directory existed); it is valid on
// every failure return, including a partial MkdirAll, so the caller can roll
// back orphan directories. The temp gets CreateTemp's default 0600; the commit
// sets the final mode under the lock so a chmod racing the staging is not
// silently reverted by the rename.
func writeTempFile(finalPath string, data []byte) (tmp, createdDir string, err error) {
	dir := filepath.Dir(finalPath)
	base := filepath.Base(finalPath)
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

// firstMissingAncestor returns the deepest path whose parent exists but which
// does not exist itself, or "" if dir already exists.
func firstMissingAncestor(dir string) string {
	if _, err := os.Stat(dir); err == nil {
		return ""
	}
	missing := dir
	for {
		parent := filepath.Dir(missing)
		if parent == missing {
			return missing
		}
		if _, err := os.Stat(parent); err == nil {
			return missing
		}
		missing = parent
	}
}
