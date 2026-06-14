// paths.go — owns the filesystem path-identity guards used before any write; the fold agrees with the lock layer's foldKey (write.go).

package mover

import (
	"fmt"
	"os"
	"path/filepath"
)

// canonicalPath resolves path to its real on-disk location: the longest
// existing ancestor is canonicalized through symlinks (filepath.EvalSymlinks,
// which also merges the case/normalization aliases the volume already
// collapsed) and the not-yet-existing remainder is appended cleaned. Two
// spellings of one symlinked target — whether the file itself is a symlink or
// a parent directory is — therefore collapse to one absolute path, so the
// commit atom locks, hashes, verifies, and renames the real inode instead of
// the alias (a rename onto a symlink spelling would otherwise replace the link
// with a regular file rather than write through it). Hard-link aliases share an
// inode but not a path and remain a documented out-of-scope limitation.
//
// It errors only when filepath.Abs fails (os.Getwd unavailable); a missing
// path is not an error — its existing prefix is resolved and the absent tail
// appended. This is the single longest-existing-ancestor resolver shared with
// pathFoldKey.
func canonicalPath(path string) (string, error) {
	abs, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", path, err)
	}
	existing := abs
	var remainder string
	for {
		if resolved, err := filepath.EvalSymlinks(existing); err == nil {
			if remainder == "" {
				return resolved, nil
			}
			return filepath.Join(resolved, remainder), nil
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			return abs, nil // reached root; nothing resolved
		}
		remainder = filepath.Join(filepath.Base(existing), remainder)
		existing = parent
	}
}

// pathFoldKey folds path the same way the lock layer (foldKey in write.go) does,
// so path-identity guards agree with lock ordering. NFC/NFD spellings of a
// not-yet-existing remainder fold equal, closing the blind spot for aliased new targets.
func pathFoldKey(path string) string {
	canon, err := canonicalPath(path)
	if err != nil {
		return foldKey(filepath.Clean(path))
	}
	return foldKey(canon)
}

// sameFile reports whether the source and sink paths name one file.
// Byte-equal cleaned absolute paths match without touching the filesystem;
// otherwise the sink is stat-ed. When the sink EXISTS, identity is decided by
// os.SameFile (inode), so case-aliased spellings and hardlinks on a
// case-insensitive volume compare equal, while two genuinely distinct files
// that merely fold to one key on a case-SENSITIVE volume (e.g. Handler.go and
// handler.go, both present) are correctly reported as different — the inode is
// the ground truth when it exists.
//
// When the sink does NOT exist (no inode to compare), the source is stat-ed to
// probe the volume's folding behavior, which decides the two remaining cases:
//
//   - Source EXISTS: had the volume folded the two spellings together (a
//     case-/normalization-insensitive volume), os.Stat(sink) above would have
//     resolved to the source's inode and we would not be here. That it failed
//     proves the volume keeps them distinct, so a same-directory move to a new
//     case-/normalization-variant name (Handler.go -> handler.go on Linux) is
//     legitimate and reported as different. Folding here instead would falsely
//     reject that move (HIGH #2).
//   - Source ALSO does not exist: no inode anywhere to probe the volume with,
//     so fall back to the case-folded key (pathFoldKey, the same fold the lock
//     layer uses). Two aliased brand-new spellings compare equal so they cannot
//     both pass and clobber one inode at commit; genuinely distinct new names
//     compare unequal. commit.checkInvariants is the structural backstop for a
//     real aliased-new-target clobber that slips past here.
func sameFile(source, sink string) (bool, error) {
	src, err := filepath.Abs(filepath.Clean(source))
	if err != nil {
		return false, fmt.Errorf("resolve %s: %w", source, err)
	}
	snk, err := filepath.Abs(filepath.Clean(sink))
	if err != nil {
		return false, fmt.Errorf("resolve %s: %w", sink, err)
	}
	if src == snk {
		return true, nil
	}
	sinkInfo, err := os.Stat(snk)
	if err != nil {
		if _, srcErr := os.Stat(src); srcErr == nil {
			return false, nil
		}
		//nolint:nilerr // a missing sink is expected, not an error: fold-key decides
		return pathFoldKey(source) == pathFoldKey(sink), nil
	}
	srcInfo, err := os.Stat(src)
	if err != nil {
		return false, fmt.Errorf("stat source %s: %w", source, err)
	}
	return os.SameFile(srcInfo, sinkInfo), nil
}

func sameDir(a, b string) (bool, error) {
	da, err := filepath.Abs(filepath.Dir(filepath.Clean(a)))
	if err != nil {
		return false, fmt.Errorf("resolve directory of %s: %w", a, err)
	}
	db, err := filepath.Abs(filepath.Dir(filepath.Clean(b)))
	if err != nil {
		return false, fmt.Errorf("resolve directory of %s: %w", b, err)
	}
	if da == db {
		return true, nil
	}
	dbInfo, err := os.Stat(db)
	if err != nil {
		return false, nil //nolint:nilerr // a sink directory that cannot be stat-ed cannot be the source's existing directory
	}
	daInfo, err := os.Stat(da)
	if err != nil {
		return false, fmt.Errorf("stat directory of %s: %w", a, err)
	}
	return os.SameFile(daInfo, dbInfo), nil
}
