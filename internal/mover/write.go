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

// errConflict reports that a file changed, appeared, or vanished between parse
// and commit — including a sink directory removed by a concurrent run's
// rollback between staging's MkdirAll and temp creation (see wrapStageErr). Run
// retries the whole pipeline on this error; nothing has been written when it is
// returned.
var errConflict = errors.New("conflict: file changed since parse")

// commit owns the atomicity of a write against concurrent sflit runs and other
// writers: it locks every written entry's sidecar in sorted-path order (rules
// out AB-BA deadlock between runs), re-reads each pre-image and compares
// hashes, and only then renames temp files into place. Temps must be created
// before locking, because writeTempFile may MkdirAll the target directory and
// the critical section must stay at a re-read plus renames.
//
// entries is the single source of truth for what is written: every entry
// carries its own pre-image snapshot (entry.snap), so a written path is locked
// and verified by construction — no parallel write vs lock/verify list to keep
// in sync (ADR-0002 fold).
//
// verifyOnly holds pre-images the rendered bytes were derived from but that
// this commit never writes (the source, in copy mode): verify checks it too,
// but lockAll skips it. Copy never writes the source, so no source sidecar is
// created, and a lock-free re-read+hash verify stays serializable — if the
// source changes after verify but before the sink rename, the copy is
// equivalent to one that completed before that change.
//
// beforeRename is a test seam (mirrors Config.testHookBeforeCommit) for
// injecting a deterministic post-verify rename failure; nil in production.
type commit struct {
	beforeRename func()
	entries      []commitEntry
	verifyOnly   []fileSnapshot
}

// lockSnaps returns the pre-image snapshots of every written entry — the set
// lockAll locks and verify checks.
func (c commit) lockSnaps() []fileSnapshot {
	snaps := make([]fileSnapshot, len(c.entries))
	for i, e := range c.entries {
		snaps[i] = e.snap
	}
	return snaps
}

// checkInvariants rejects the two N+1-generalisation hazards a caller-supplied
// entry list can hit (TODO.md "N+1 generalization gaps"):
//
//   - duplicate written-entry paths: lockAll dedups paths but the rename loop
//     does not, so two entries for one file lock once and rename twice — the
//     second silently clobbering the first;
//   - a verifyOnly path that is also a written entry: the source in copy mode
//     must never become a written entry (it would create a source sidecar and
//     break the lock-free-source invariant, ADR-0001 Amendment 2).
//
// Paths are compared by case-folded key (pathFoldKey), the same fold the lock
// layer uses, so on a case-insensitive volume two aliased spellings of one
// NOT-YET-EXISTING target are caught here — the structural backstop against
// the second rename clobbering the first inode, since no os.SameFile is
// possible before the file exists.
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

// lockAll acquires the sidecar lock of every snapshot path in sorted order and
// returns one release for all of them. The order must agree across processes
// regardless of how each spelled the paths, so paths are canonicalized before
// sorting (symlink aliases are already resolved upstream by parse.go's
// canonicalPath). Within a folded-equal run, lockAll skips a path whose sidecar
// is already held under a case- or normalization-aliased spelling: locking a
// second fd on the same inode would self-deadlock.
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
		// Skip an alias of the immediately-preceding path whose sidecar is already held.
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

// foldKey is the comparison key that decides which path spellings name one file
// on a case- and normalization-insensitive volume (macOS APFS default). It
// folds the two aliasings the volume collapses but byte comparison does not:
// Unicode normalization (NFC, run first so ToLower sees converged bytes) then
// case. The fold need not match the volume's exact rule — any fold every
// process computes identically yields a consistent result.
func foldKey(path string) string {
	return strings.ToLower(norm.NFC.String(path))
}

// canonicalLockOrder returns the lock-acquisition sequence for snaps: absolute
// paths, sorted by (foldKey(abs), abs), deduplicated by exact string.
// Canonicalizing before sorting is what makes the order agree across processes
// that spelled the same files differently — sorting raw spellings reintroduces
// the e0ab1ed AB-BA deadlock. The folded primary key closes the case/NFC
// variants: a byte-wise sort with a third path between two spellings of one
// file orders them oppositely across runs and deadlocks in untimed flock,
// whereas (foldKey, raw) gives one global total order (the raw tiebreak keeps
// distinct files that merely fold together deterministic).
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

// verify re-reads every snapshot (written entries plus verifyOnly) and compares
// against the pre-image. Must run under lockAll.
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

// commitEntry is one file to be written. snap is the pre-image the rendered
// data was derived from: its path is the write target and the lock/verify key,
// so carrying it here makes every written path locked+verified by construction
// (ADR-0002 fold). wrapRenameErr is a func, not a format string, because paths
// may contain % signs.
type commitEntry struct {
	wrapRenameErr func(error) error
	label         string
	data          []byte
	snap          fileSnapshot
}

// run is the shared lock→verify→rename atom for every commit shape (ADR-0002):
// stage temps in entry order, acquire all locks, verify all pre-images, then —
// under the lock — stat each rename target to pick the committed mode (existing
// file keeps its mode, new file gets 0644), chmod the temp, and rename.
//
// Every post-lock failure path releases the locks BEFORE cleaning up: the
// sidecar lives in the target's directory, so cleaning first leaves
// removeCreatedDirTree stuck on ENOTEMPTY and orphans the created tree (release
// is idempotent, so the success-path defer stays safe). A failure after any
// entry has renamed names the already-committed entries — those files now hold
// the data and a re-run will collide on them, so the user needs the breadcrumb.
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
			// The failed entry never reaches stagedList, but writeTempFile may
			// already have created its directory tree — roll that back too.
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
		// Release before cleanup: release unlinks the sidecar from the target's
		// directory, so cleaning first would leave an orphan tree (os.Remove
		// fails on the non-empty dir). Release is idempotent so the defer is safe.
		release()
		cleanupAll()
		return err
	}
	defer release()

	if c.beforeRename != nil {
		c.beforeRename()
	}

	// Mode is sampled here, under the lock — not in writeTempFile — so a chmod
	// between staging and locking is not silently reverted by the rename.
	for i := range stagedList {
		s := &stagedList[i]
		mode := fs.FileMode(0o644)
		if info, statErr := os.Stat(filepath.Clean(s.entry.snap.path)); statErr == nil {
			mode = info.Mode().Perm()
		}
		if err := os.Chmod(filepath.Clean(s.tmp), mode); err != nil {
			// Release before cleanup (see the verify path). Already-renamed
			// files (stagedList[:i]) are committed; the error must name them.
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
			// Release before cleanup, as above. wrapRenameErr carries the
			// committed-sink breadcrumb.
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
