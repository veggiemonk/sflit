// lock.go — per-file advisory lock around the commit window (ADR-0001).
//
// The lock is taken on a sidecar file, not the target itself: temp+rename
// swaps the target's inode, so a waiter flocking the target would hold a
// lock on a dead inode. On release the sidecar is unlinked while the lock
// is still held (unix). Unlinking creates its own hazard — a waiter can be
// granted the lock on the unlinked inode while a third process locks a
// freshly created sidecar, two winners — so acquirers re-check after
// locking that the fd and the path still name the same file (os.SameFile)
// and retry on mismatch. Only the lock holder unlinks, so a recheck that
// passes under the lock proves the live inode is held. On windows the
// sidecar is never unlinked (deleting an open file needs POSIX delete
// semantics; best-effort platform, ADR-0001 Amendment 1), the recheck
// passes trivially, and lock files remain — inert and safe to gitignore.
//
// The kernel drops the flock on process death, so no lock STATE survives a
// crash. The sidecar FILE can remain (always on windows; after a crash on
// unix). A stale sidecar is inert — flock requires no write access — but
// only if any user can open it. The mode is 0644 (not 0600) so that a
// sidecar left by user A is still openable and lockable by user B.
//
// Platform lock calls live in lock_unix.go / lock_windows.go, adapted from
// github.com/gofrs/flock (BSD-3-Clause, Copyright 2015 Tim Heckman,
// 2018-2024 The Gofrs) rather than imported.

package mover

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
)

// testHookBetweenUnlinkAndFunlock runs in release between the sidecar
// unlink and the flock release. Tests use it to pin that order: the unlink
// must happen while the lock is still held, or the two-winners race the
// acquire-side recheck closes is reopened. No-op outside tests.
var testHookBetweenUnlinkAndFunlock = func() {}

// lockPath returns the sidecar lockfile path for target:
// dir/name.go -> dir/.name.go.sflit.lock.
func lockPath(target string) string {
	dir, base := filepath.Split(target)
	return filepath.Join(dir, "."+base+".sflit.lock")
}

// openSidecar opens (creating if absent) the sidecar lockfile at path with the
// single shared flags+mode. Mode is 0644 (not 0600) so a sidecar left behind by
// one user after a crash stays openable and lockable by another (see the lock.go
// header). Both the lock acquirer (acquireFileLockInfo) and lockAll's case-alias
// identity probe (sidecarAlreadyHeld) open through here, so neither copies the
// flags. The path is cleaned for the gosec taint check.
func openSidecar(path string) (*os.File, error) {
	//nolint:gosec // sidecar must be openable by other users after a crash leaves it behind
	return os.OpenFile(filepath.Clean(path), os.O_CREATE|os.O_RDONLY, 0o644)
}

// heldLock pairs a held sidecar lock's release with the locked inode's FileInfo
// (used by sidecarAlreadyHeld to detect case-/normalization-aliased spellings of
// one file) and the path it was taken on. lockAll accumulates these.
type heldLock struct {
	unlock func() error
	info   fs.FileInfo
	path   string
}

// sidecarAlreadyHeld reports whether target's sidecar lockfile is the same inode
// as a lock already held — a case- or Unicode-normalization-aliased spelling of
// an earlier path in the same folded-equal run, which lockAll must skip to avoid
// self-deadlocking on a second fd against one file. It opens the sidecar
// (openSidecar, the same flags acquireFileLockInfo uses) only to stat it, then
// closes WITHOUT funlocking — funlock would unlink the shared sidecar out from
// under the held lock. The probe is race-free: only the holder unlinks a sidecar
// and every entry in held is one we hold, so each compared inode binding is
// stable. os.SameFile is true only for an actual same inode, so comparing against
// the whole held set (not just the folded-equal tail) is equivalent. An open or
// stat failure reports "not held", so lockAll falls through to a real lock
// attempt that surfaces the error.
func sidecarAlreadyHeld(target string, held []heldLock) bool {
	probe, err := openSidecar(lockPath(target))
	if err != nil {
		return false
	}
	info, err := probe.Stat()
	_ = probe.Close() // never funlock — that would unlink the shared sidecar
	if err != nil {
		return false
	}
	for i := range held {
		if os.SameFile(info, held[i].info) {
			return true
		}
	}
	return false
}

// acquireFileLock takes an exclusive advisory lock on target's sidecar
// lockfile, blocking until it is available, and returns the func that
// releases it. Locks exclude between file descriptors, not just between
// processes.
func acquireFileLock(target string) (release func() error, err error) {
	release, _, err = acquireFileLockInfo(target)
	return release, err
}

// acquireFileLockInfo is acquireFileLock plus the locked fd's FileInfo.
// lockAll uses the FileInfo to detect case-aliased sidecars on
// case-insensitive volumes: if two differently-spelled paths yield the
// same sidecar inode (os.SameFile), the second lock is already held and
// must be skipped to avoid self-deadlock.
func acquireFileLockInfo(target string) (release func() error, info fs.FileInfo, err error) {
	path := filepath.Clean(lockPath(target))
	for {
		f, err := openSidecar(path)
		if err != nil {
			return nil, nil, err
		}
		if err := flockExclusive(f); err != nil {
			_ = f.Close()
			return nil, nil, err
		}
		current, err := lockfileCurrent(f, path)
		if err != nil {
			_ = funlock(f)
			_ = f.Close()
			return nil, nil, err
		}
		if !current {
			// A releasing holder unlinked this inode between open and lock;
			// the lock held is on a dead file. Drop it and lock the fresh one.
			_ = funlock(f)
			_ = f.Close()
			continue
		}
		fi, err := f.Stat()
		if err != nil {
			_ = funlock(f)
			_ = f.Close()
			return nil, nil, err
		}
		// Idempotent: a second call must not run removeLockFile without
		// holding the lock — that would unlink the current holder's sidecar
		// and reopen the two-winners race the recheck exists to close.
		var once sync.Once
		rel := func() (err error) {
			once.Do(func() {
				removeLockFile(path) // must happen while the lock is still held
				testHookBetweenUnlinkAndFunlock()
				if err = funlock(f); err != nil {
					_ = f.Close()
					return
				}
				err = f.Close()
			})
			return err
		}
		return rel, fi, nil
	}
}

// lockfileCurrent reports whether the locked fd still names path — false if
// a releasing holder unlinked it (and another acquirer possibly re-created
// it) between open and lock grant.
func lockfileCurrent(f *os.File, path string) (bool, error) {
	fi, err := f.Stat()
	if err != nil {
		return false, err
	}
	pi, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return os.SameFile(fi, pi), nil
}
