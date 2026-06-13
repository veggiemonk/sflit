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

// wrapStageErr decorates a writeTempFile failure for the entry label.
// fs.ErrNotExist is additionally classified as errConflict: writeTempFile
// MkdirAlls the target directory immediately before creating the temp, so
// ENOENT from staging can only mean a concurrent run removed that directory
// in between (its conflict rollback removing a created-dir tree). The race
// is transient — a re-run re-stages from parse and re-creates the directory
// — so it must reach Run's retry gate instead of exiting 1 and breaking the
// fan-out-without-coordination guarantee (ADR-0001). errConflict's
// nothing-has-been-written contract holds: the caller cleans up staged
// temps and created directories before returning this error.
func wrapStageErr(label string, err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("write %s temp: %w (%w)", label, err, errConflict)
	}
	return fmt.Errorf("write %s temp: %w", label, err)
}

// removeCreatedDirTree removes empty directories starting at deepest and
// climbing up to but not including stopAt (the first ancestor that existed
// before the commit staged its temps). Each os.Remove call only deletes an
// empty directory, so this can never destroy user content — it merely
// reverses the MkdirAll that writeTempFile performed. A failed Remove does
// not stop the walk: deepest may sit below what MkdirAll actually created
// when MkdirAll itself failed partway (ENOENT on the missing levels), and
// climbing past any other failure is harmless — a directory that survives
// its Remove makes every ancestor non-empty, so their Removes fail too.
func removeCreatedDirTree(deepest, stopAt string) {
	for d := deepest; d != stopAt && filepath.Dir(d) != d; d = filepath.Dir(d) {
		_ = os.Remove(d)
	}
}

// writeTempFile stages a temp file for finalPath in the same directory,
// fsynced. It creates parent directories with MkdirAll if needed, and
// returns the path to the created temp and the first ancestor directory
// that was missing before MkdirAll ran (empty string if the directory
// already existed). The caller uses createdDir to roll back orphan
// directories on failure; createdDir is valid on every failure return,
// including a partial MkdirAll, where the rollback's skip-and-climb walk
// (removeCreatedDirTree) absorbs the levels that were never created.
//
// The temp is created at CreateTemp's default 0600; the commit window
// (runCommitWindow) sets the final mode under the lock, after verify, so a
// chmod racing the staging cannot be silently reverted by the rename.
func writeTempFile(finalPath string, data []byte) (tmp, createdDir string, err error) {
	dir := filepath.Dir(finalPath)
	base := filepath.Base(finalPath)
	// createdDir is returned on EVERY failure path from here on, including
	// MkdirAll's own: MkdirAll can create some ancestors and then fail
	// (name limits, permissions), and dropping createdDir would skip the
	// caller's rollback and leak the partial tree.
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
