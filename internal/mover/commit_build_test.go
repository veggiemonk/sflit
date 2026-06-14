// commit_build_test.go — test-only ergonomic constructors over newSplitCommit.

package mover

// newMoveCommit and newCopyCommit are the N=1 (two-file) spellings of
// newSplitCommit, the ergonomic builders the commit-atom unit tests use
// (write_test.go, concurrent_test.go). They live in test scope, not production:
// production routes through runSplit → newSplitCommit directly, so the only
// callers are tests. They still construct the exact renderedFile /
// []renderedFile shape production builds and feed the same newSplitCommit, so
// the commit atom is exercised through its real constructor.
func newMoveCommit(srcSnap fileSnapshot, srcBytes []byte, sinkSnap fileSnapshot, sinkBytes []byte) commit {
	return newSplitCommit(
		true,
		renderedFile{snap: srcSnap, bytes: srcBytes},
		[]renderedFile{{snap: sinkSnap, bytes: sinkBytes}},
	)
}

func newCopyCommit(srcSnap, sinkSnap fileSnapshot, sinkBytes []byte) commit {
	return newSplitCommit(
		false,
		renderedFile{snap: srcSnap},
		[]renderedFile{{snap: sinkSnap, bytes: sinkBytes}},
	)
}
