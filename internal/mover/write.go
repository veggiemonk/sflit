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
)

// errConflict reports that a file changed, appeared, or vanished between
// parse and commit — including a sink directory removed by a concurrent
// run's rollback between staging's MkdirAll and temp creation (see
// wrapStageErr). Run retries the whole pipeline on this error; nothing has
// been written when it is returned (staging failures clean up their temps
// and created directories before returning).
var errConflict = errors.New("conflict: file changed since parse")

// commit owns the atomicity of a write against concurrent sflit runs and
// other writers. It locks every written entry's sidecar in sorted-path order
// (rules out deadlock between runs locking the same pair), re-reads each
// pre-image and compares hashes, and only then renames temp files into place.
// Temp files must be created before locking: writeTempFile may MkdirAll the
// target directory, and the critical section stays at a re-read plus renames.
// An empty commit (no entries) verifies nothing and takes no locks; it writes
// nothing.
//
// entries is the single source of truth for what is written: every entry
// carries its own pre-image snapshot (entry.snap), so a written path is
// locked and verified by construction — there is no parallel "what to write"
// vs "what to lock/verify" list to keep in sync (ADR-0002 fold). lockAll and
// verify derive the lock/verify set from entries (see lockSnaps).
//
// verifyOnly holds pre-images the rendered bytes were derived from but that
// this commit never writes (the source, in copy mode). verify checks the
// entries' snapshots AND verifyOnly; lockAll locks only the entries. The lock
// guards the write window; copy never writes the source, so no source sidecar
// is created. A lock-free re-read+hash verify stays serializable: if the
// source changes after verify but before the sink rename, the copy is
// equivalent to one that completed entirely before that change.
//
// beforeRename, if set, runs under the locks after verify and immediately
// before the rename loop. It is a test seam (mirrors Config.testHookBeforeCommit)
// for injecting a deterministic post-verify rename failure; nil in production.
type commit struct {
	entries      []commitEntry
	verifyOnly   []fileSnapshot
	beforeRename func()
}

// lockSnaps returns the pre-image snapshots of every written entry — the set
// that lockAll locks and verify checks. Derived from entries so "written"
// and "locked+verified" cannot drift apart.
func (c commit) lockSnaps() []fileSnapshot {
	snaps := make([]fileSnapshot, len(c.entries))
	for i, e := range c.entries {
		snaps[i] = e.snap
	}
	return snaps
}

// checkInvariants rejects the two N+1-generalisation hazards the 2-file
// constructors made unreachable but a caller-supplied N+1 entry list can hit
// (TODO.md "N+1 generalization gaps"). It makes them structural so EVERY
// commit caller is protected, not only the plan validator:
//
//   - duplicate written-entry paths: lockAll dedups paths but the rename loop
//     does not, so two entries for one file lock once and rename twice — the
//     second silently clobbering the first;
//   - a verifyOnly path that is also a written entry: the source in copy mode
//     must never become a written entry (it would create a source sidecar and
//     break the lock-free-source invariant, ADR-0001 Amendment 2).
//
// Paths are compared by case-folded key (pathFoldKey), the same fold the lock
// layer uses (canonicalLockOrder), so on a case-insensitive volume two aliased
// spellings of one NOT-YET-EXISTING target are rejected as a duplicate write
// here — the load-bearing structural backstop against the second rename
// clobbering the first inode at commit (no os.SameFile is possible before the
// file exists). This is a programming-error guard (not a concurrency
// conflict), so it returns a plain error; plan-level disjointness validation
// reports the same family of mistakes earlier with entry attribution.
func (c commit) checkInvariants() error {
	written := make(map[string]string, len(c.entries))
	for _, e := range c.entries {
		key := pathFoldKey(e.snap.path)
		if prev, ok := written[key]; ok {
			return fmt.Errorf("commit has duplicate write targets %q and %q for one file", prev, e.snap.path)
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

// lockAll acquires the sidecar lock of every snapshot path in sorted order
// and returns one release for all of them. The order must agree across
// processes regardless of how each spelled the paths (cwd-relative vs
// absolute), so paths are canonicalized before sorting; exact-string dedup
// keeps aliased snapshots of one file from self-deadlocking on a second fd.
// Symlink aliases are not resolved (filepath.EvalSymlinks fails on
// not-yet-existing sinks).
//
// On case-insensitive volumes (macOS APFS default) two differently-spelled
// paths can name the same sidecar inode. canonicalLockOrder sorts by the
// case-folded primary key so both spellings sort to the same position
// relative to all other paths (no AB-BA deadlock). Within a folded-equal
// run, lockAll probes each new path's sidecar via os.SameFile against every
// lock already held in that run; if the sidecar is the same file, the lock
// is already held and the new path is skipped. The probe is race-free: only
// the holder unlinks a sidecar, and we ARE the holder of the compared lock,
// so its inode binding is stable. The probe fd is closed immediately
// (never funlocked — that would unlink the shared sidecar under the held lock).
func (c commit) lockAll() (release func(), err error) {
	paths, err := canonicalLockOrder(c.lockSnaps())
	if err != nil {
		return nil, err
	}
	type heldLock struct {
		unlock func() error
		info   fs.FileInfo
		path   string
	}
	held := make([]heldLock, 0, len(paths))
	release = func() {
		for i := len(held) - 1; i >= 0; i-- {
			_ = held[i].unlock()
		}
	}
	for i, p := range paths {
		// Within a folded-equal run, check whether this path's sidecar is
		// already held (case-insensitive alias of an earlier path). The
		// comparison walks held, not paths: a skipped alias never enters
		// held, so the two lists do not stay index-aligned.
		if i > 0 && strings.EqualFold(p, paths[i-1]) {
			lp := lockPath(p)
			//nolint:gosec // probe for identity dedup; mode matches acquireFileLockInfo
			probe, probeErr := os.OpenFile(filepath.Clean(lp), os.O_CREATE|os.O_RDONLY, 0o644)
			if probeErr == nil {
				probeInfo, statErr := probe.Stat()
				_ = probe.Close() // never funlock — that would unlink the shared sidecar
				if statErr == nil {
					alreadyHeld := false
					// The current folded-equal run is the tail of held: sorting
					// groups folded-equal paths adjacently and held appends in
					// acquisition order.
					for k := len(held) - 1; k >= 0 && strings.EqualFold(held[k].path, p); k-- {
						if os.SameFile(probeInfo, held[k].info) {
							alreadyHeld = true
							break
						}
					}
					if alreadyHeld {
						continue
					}
				}
			}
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

// canonicalLockOrder returns the lock-acquisition sequence for snaps:
// absolute paths, sorted by (strings.ToLower(abs), abs), deduplicated by
// exact string. Canonicalizing before sorting is what makes the order agree
// across processes that spelled the same files differently (cwd-relative vs
// absolute) — sorting the raw spellings reintroduces the e0ab1ed AB-BA
// deadlock.
//
// The case-folded primary key closes a second AB-BA variant on
// case-insensitive volumes (macOS APFS default): two runs spelling the same
// two files with different case ('B' vs 'b') sort them in opposite byte-wise
// orders and deadlock in untimed flock. Sorting by (ToLower, raw) gives one
// global total order on every platform: on case-insensitive volumes the two
// spellings of one file order identically vs everything else; on
// case-sensitive volumes genuinely distinct case-differing files get a
// deterministic order from the raw tiebreak. ToLower is not APFS's exact
// folding, but any fold that all processes compute identically yields a
// consistent order — exactness is irrelevant.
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
		li, lj := strings.ToLower(paths[i]), strings.ToLower(paths[j])
		if li != lj {
			return li < lj
		}
		return paths[i] < paths[j]
	})
	return slices.Compact(paths), nil
}

// verify re-reads every snapshot and compares against the pre-image.
// It checks both snaps (the files being written, under lock) and verifyOnly
// (files derived from but not written, e.g. the source in copy mode).
// Must run under lockAll.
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

// commitEntry is one file to be written by the commit window helper. snap is
// the pre-image the rendered data was derived from: its path is the write
// target and the lock/verify key, so carrying it here makes every written
// path locked+verified by construction (ADR-0002 fold). label appears in
// staging error messages; wrapRenameErr decorates a rename failure (a func,
// not a format string — paths may contain % signs).
type commitEntry struct {
	wrapRenameErr func(error) error
	label         string
	snap          fileSnapshot
	data          []byte
}

// run is the shared lock→verify→rename atom for every commit shape. It stages
// temps (one per entry, in order), acquires all locks, verifies all pre-images
// (entries' snapshots plus verifyOnly), then — under the lock — stats each
// rename target to pick the committed mode (existing file keeps its current
// mode; new file gets 0644), chmods the temp, and renames. Any failure at any
// stage cleans up remaining temps and any directory subtrees that were
// created by writeTempFile for this call. Every post-lock failure path
// releases the locks BEFORE cleaning up: the sidecar lives in the target's
// directory, so cleaning first leaves removeCreatedDirTree stuck on
// ENOTEMPTY and orphans the created tree (release is idempotent, so the
// success-path defer stays safe). A failure after any entry has renamed
// names the already-committed entries — the files now hold the data and a
// re-run will collide on them, so the user needs the breadcrumb to recover.
//
// The ordered-entry shape generalises the commit atom from 2 files to N+1,
// the interface batch/plan mode builds on (ADR-0002). newMoveCommit and
// newCopyCommit are the constructors that pin the entry order and error
// strings; the window logic lives here exactly once.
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

	// cleanupOne removes a temp and any dirs this entry's writeTempFile created.
	cleanupOne := func(s staged) {
		_ = os.Remove(filepath.Clean(s.tmp))
		if s.createdDir != "" {
			removeCreatedDirTree(filepath.Dir(s.entry.snap.path), filepath.Dir(s.createdDir))
		}
	}
	cleanupAll := func() {
		for _, s := range stagedList {
			cleanupOne(s)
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
		// Release the lock BEFORE cleanup: on unix, release unlinks the sidecar
		// from the target's directory. If we cleaned first, os.Remove on the
		// target dir would fail (non-empty: sidecar still present), leaving an
		// orphan directory tree. Release is idempotent so the defer below is safe.
		release()
		cleanupAll()
		return err
	}
	// Success path: release after all renames complete.
	defer release()

	// Test seam: inject a deterministic post-verify failure (e.g. make a target
	// directory read-only) under the locks, before any rename. nil in production.
	if c.beforeRename != nil {
		c.beforeRename()
	}

	// Under the lock: stat each rename target to pick the correct mode, chmod
	// the temp to that mode, then rename. Mode is sampled here — not in
	// writeTempFile — so a chmod between staging and locking is not silently
	// reverted by the rename.
	for i, s := range stagedList {
		mode := fs.FileMode(0o644)
		if info, statErr := os.Stat(filepath.Clean(s.entry.snap.path)); statErr == nil {
			mode = info.Mode().Perm()
		}
		if err := os.Chmod(filepath.Clean(s.tmp), mode); err != nil {
			// Release before cleanup (see the verify path), then clean
			// remaining temps; already-renamed files are committed and the
			// error must say so — stagedList[:i] now holds the data and a
			// re-run collides on it without the breadcrumb.
			release()
			for _, rem := range stagedList[i:] {
				cleanupOne(rem)
			}
			if i > 0 {
				committed := make([]string, 0, i)
				for _, prev := range stagedList[:i] {
					committed = append(
						committed,
						fmt.Sprintf(
							"%s already committed at %s",
							prev.entry.label,
							prev.entry.snap.path,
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
			// committed-sink breadcrumb on the pair's src entry (pinned string).
			release()
			cleanupOne(s)
			for _, rem := range stagedList[i+1:] {
				cleanupOne(rem)
			}
			return s.entry.wrapRenameErr(err)
		}
	}
	return nil
}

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

// newMoveCommit builds the move-mode commit: both source and sink are locked,
// verified, and written. Each file goes to a temp in its own directory,
// fsynced; then, under the locks and only if every snapshot still verifies,
// both are renamed into place. Sink is renamed first so that if the source
// rename fails the user has duplicates but no data loss; the src entry's
// rename error names the committed sink for manual recovery.
func newMoveCommit(srcSnap fileSnapshot, srcBytes []byte, sinkSnap fileSnapshot, sinkBytes []byte) commit {
	sinkPath := sinkSnap.path
	return commit{entries: []commitEntry{
		{label: "sink", snap: sinkSnap, data: sinkBytes, wrapRenameErr: func(err error) error {
			return fmt.Errorf("rename sink: %w", err)
		}},
		{label: "src", snap: srcSnap, data: srcBytes, wrapRenameErr: func(err error) error {
			return fmt.Errorf("rename src (sink already committed at %s): %w", sinkPath, err)
		}},
	}}
}

// newCopyCommit builds the copy-mode commit: only the sink is locked and
// written. The source pre-image goes to verifyOnly and is verified lock-free
// — the lock guards the write window only, and copy never writes the source,
// so no source sidecar is created or opened.
func newCopyCommit(srcSnap, sinkSnap fileSnapshot, sinkBytes []byte) commit {
	return commit{
		entries: []commitEntry{
			{label: "sink", snap: sinkSnap, data: sinkBytes, wrapRenameErr: func(err error) error { return err }},
		},
		verifyOnly: []fileSnapshot{srcSnap},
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
