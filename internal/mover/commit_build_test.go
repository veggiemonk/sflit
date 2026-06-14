// commit_build_test.go — test-only ergonomic constructors over newSplitCommit.

package mover

// newMoveCommit and newCopyCommit are the N=1 spellings of newSplitCommit
// used only by the commit-atom unit tests; production routes through runSplit
// → newSplitCommit directly. They feed the same constructor production uses.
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
