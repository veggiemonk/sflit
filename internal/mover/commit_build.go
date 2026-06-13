// commit_build.go — owns the single-shot commit constructors (move/copy);
// the batch sibling newPlanCommit lives in planrun.go.

package mover

import "fmt"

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
			{
				label:         "sink",
				snap:          sinkSnap,
				data:          sinkBytes,
				wrapRenameErr: func(err error) error { return err },
			},
		},
		verifyOnly: []fileSnapshot{srcSnap},
	}
}
