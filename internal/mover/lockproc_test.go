// lockproc_test.go — child-process entry points for the multi-process lock
// tests. Exported so testscript_test.go can register them as scripttest.Main
// commands while reaching the unexported lock seam from an in-package test
// file, staying out of the shipped library.

package mover

import (
	"fmt"
	"io"
)

// LockHoldMain implements sflit-lockhold: acquire the lock on target, print
// LOCKED, then hold it until stdin EOF. The release-on-death tests SIGKILL
// the process here, while the lock is held.
func LockHoldMain(target string, stdin io.Reader, stdout, stderr io.Writer) int {
	release, err := acquireFileLock(target)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintln(stdout, "LOCKED")
	_, _ = io.Copy(io.Discard, stdin)
	if err := release(); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

// LockStressMain implements sflit-lockstress: acquire every path's lock
// through the real commit.lockAll and release, iterations times. Paths are
// taken as spelled — the deadlock test spells the same two files
// cwd-relative from different working dirs so their raw sort orders oppose.
func LockStressMain(iterations int, paths []string, stderr io.Writer) int {
	snaps := make([]fileSnapshot, len(paths))
	for i, p := range paths {
		snaps[i] = fileSnapshot{path: p}
	}
	c := lockCommit(snaps...)
	for range iterations {
		release, err := c.lockAll()
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		release()
	}
	return 0
}
