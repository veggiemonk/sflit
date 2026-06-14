// write.go — owns the commit seam: the lock–verify–rename atom (ADR-0001).

package mover

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"golang.org/x/text/unicode/norm"
)

var errConflict = errors.New("conflict: file changed since parse")

type commit struct {
	beforeRename func()
	entries      []commitEntry
	verifyOnly   []fileSnapshot
}

func (c commit) lockSnaps() []fileSnapshot {
	snaps := make([]fileSnapshot, len(c.entries))
	for i, e := range c.entries {
		snaps[i] = e.snap
	}
	return snaps
}

// checkInvariants compares paths by case-folded key (pathFoldKey, the lock
// layer's fold) so on a case-insensitive volume two aliased spellings of one
// not-yet-existing target are caught here — the structural backstop against the
// second rename clobbering the first inode, since no os.SameFile is possible
// before the file exists. verifyOnly must never overlap a written entry: the
// copy-mode source must stay lock-free (ADR-0001 Amendment 2).
func (c commit) checkInvariants() error {
	written := make(map[string]string, len(c.entries))
	for _, e := range c.entries {
		key := pathFoldKey(e.snap.path)
		if prev, ok := written[key]; ok {
			return fmt.Errorf(
				"commit has duplicate write targets %q and %q for one file",
				prev,
				e.snap.path,
			)
		}
		written[key] = e.snap.path
	}
	for _, s := range c.verifyOnly {
		if prev, ok := written[pathFoldKey(s.path)]; ok {
			return fmt.Errorf("commit verify-only path %q overlaps written entry %q", s.path, prev)
		}
	}
	return nil
}

// lockAll acquires the sidecar lock of every snapshot path in canonical order
// (see canonicalLockOrder) and returns one release for all. Within a
// folded-equal run it skips a path whose sidecar is already held under a case-
// or normalization-aliased spelling: a second fd on the same inode would
// self-deadlock.
func (c commit) lockAll() (release func(), err error) {
	paths, err := canonicalLockOrder(c.lockSnaps())
	if err != nil {
		return nil, err
	}
	held := make([]heldLock, 0, len(paths))
	release = func() {
		for i := len(held) - 1; i >= 0; i-- {
			_ = held[i].unlock()
		}
	}
	for i, p := range paths {
		if i > 0 && foldKey(p) == foldKey(paths[i-1]) && sidecarAlreadyHeld(p, held) {
			continue
		}
		unlock, info, lockErr := acquireFileLockInfo(p)
		if lockErr != nil {
			release()
			return nil, fmt.Errorf("lock %s: %w", p, lockErr)
		}
		held = append(held, heldLock{unlock: unlock, info: info, path: p})
	}
	return release, nil
}

// foldKey decides which path spellings name one file on a case- and
// normalization-insensitive volume: NFC first (so ToLower sees converged
// bytes), then case. The fold need not match the volume's exact rule — any fold
// every process computes identically yields a consistent result.
func foldKey(path string) string {
	return strings.ToLower(norm.NFC.String(path))
}

// canonicalLockOrder returns the lock-acquisition sequence: absolute paths
// sorted by (foldKey(abs), abs), deduplicated by exact string. Canonicalizing
// before sorting makes the order agree across processes that spelled the same
// files differently — sorting raw spellings reintroduces the AB-BA deadlock,
// and a byte-wise sort with a third path between two spellings of one file
// orders them oppositely across runs (the (foldKey, raw) key gives one global
// total order).
func canonicalLockOrder(snaps []fileSnapshot) ([]string, error) {
	paths := make([]string, 0, len(snaps))
	for _, s := range snaps {
		p, err := filepath.Abs(s.path)
		if err != nil {
			return nil, fmt.Errorf("lock %s: %w", s.path, err)
		}
		paths = append(paths, p)
	}
	sort.Slice(paths, func(i, j int) bool {
		fi, fj := foldKey(paths[i]), foldKey(paths[j])
		if fi != fj {
			return fi < fj
		}
		return paths[i] < paths[j]
	})
	return slices.Compact(paths), nil
}

// verify re-reads every snapshot and compares against the pre-image. Must run
// under lockAll.
func (c commit) verify() error {
	for _, s := range slices.Concat(c.lockSnaps(), c.verifyOnly) {
		data, err := os.ReadFile(filepath.Clean(s.path))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			if s.exists {
				return fmt.Errorf("%s deleted since parse: %w", s.path, errConflict)
			}
		case err != nil:
			return fmt.Errorf("verify %s: %w", s.path, err)
		case !s.exists:
			return fmt.Errorf("%s created since parse: %w", s.path, errConflict)
		case sha256.Sum256(data) != s.sum:
			return fmt.Errorf("%s changed since parse: %w", s.path, errConflict)
		}
	}
	return nil
}

type commitEntry struct {
	wrapRenameErr func(error) error
	label         string
	data          []byte
	snap          fileSnapshot
}

// run is the shared lock→verify→rename atom for every commit shape (ADR-0002).
// Every post-lock failure path releases the locks BEFORE cleaning up: the
// sidecar lives in the target's directory, so cleaning first leaves
// removeCreatedDirTree stuck on ENOTEMPTY and orphans the created tree (release
// is idempotent, so the success-path defer stays safe). A failure after any
// entry has renamed names the already-committed entries so a re-run's collision
// is explicable.
func (c commit) run() error {
	if err := c.checkInvariants(); err != nil {
		return err
	}
	entries := c.entries
	type staged struct {
		tmp        string
		createdDir string
		entry      commitEntry
	}
	stagedList := make([]staged, 0, len(entries))

	cleanupOne := func(s *staged) {
		_ = os.Remove(filepath.Clean(s.tmp))
		if s.createdDir != "" {
			removeCreatedDirTree(filepath.Dir(s.entry.snap.path), filepath.Dir(s.createdDir))
		}
	}
	cleanupAll := func() {
		for i := range stagedList {
			cleanupOne(&stagedList[i])
		}
	}

	for _, e := range entries {
		tmp, createdDir, err := writeTempFile(e.snap.path, e.data)
		if err != nil {
			// The failed entry never reaches stagedList; roll back any tree it
			// created.
			if createdDir != "" {
				removeCreatedDirTree(filepath.Dir(e.snap.path), filepath.Dir(createdDir))
			}
			cleanupAll()
			return wrapStageErr(e.label, err)
		}
		stagedList = append(stagedList, staged{entry: e, tmp: tmp, createdDir: createdDir})
	}

	release, err := c.lockAll()
	if err != nil {
		cleanupAll()
		return err
	}

	if err := c.verify(); err != nil {
		// Release before cleanup (release unlinks the sidecar from the target's
		// directory; cleaning first orphans the tree). Idempotent, so the defer
		// is safe.
		release()
		cleanupAll()
		return err
	}
	defer release()

	if c.beforeRename != nil {
		c.beforeRename()
	}

	// Mode is sampled under the lock, not in writeTempFile, so a chmod between
	// staging and locking is not silently reverted by the rename.
	for i := range stagedList {
		s := &stagedList[i]
		mode := fs.FileMode(0o644)
		if info, statErr := os.Stat(filepath.Clean(s.entry.snap.path)); statErr == nil {
			mode = info.Mode().Perm()
		}
		if err := os.Chmod(filepath.Clean(s.tmp), mode); err != nil {
			// Release before cleanup (see the verify path). Already-renamed
			// files are committed; the error must name them.
			release()
			rem := stagedList[i:]
			for k := range rem {
				cleanupOne(&rem[k])
			}
			if i > 0 {
				committed := make([]string, 0, i)
				prev := stagedList[:i]
				for k := range prev {
					committed = append(
						committed,
						fmt.Sprintf(
							"%s already committed at %s",
							prev[k].entry.label,
							prev[k].entry.snap.path,
						),
					)
				}
				return fmt.Errorf(
					"chmod %s temp (%s): %w",
					s.entry.label,
					strings.Join(committed, ", "),
					err,
				)
			}
			return fmt.Errorf("chmod %s temp: %w", s.entry.label, err)
		}
		if err := os.Rename(s.tmp, s.entry.snap.path); err != nil {
			// Release before cleanup, as above.
			release()
			cleanupOne(s)
			rem := stagedList[i+1:]
			for k := range rem {
				cleanupOne(&rem[k])
			}
			return s.entry.wrapRenameErr(err)
		}
	}
	return nil
}
