// commit_build.go — owns the one commit constructor: newSplitCommit pins the
// entry ordering, the copy-mode verify-only source, and the rename-error
// breadcrumbs for every split, single-shot (N=1) and batch (N) alike.

package mover

import (
	"fmt"
	"strings"
)

// newSplitCommit builds the N+1-file commit for one split operation. It is the
// single source of the commit's entry shape for both single-shot (N=1) and
// batch (N) callers, so the sink-first/source-last ordering and the copy-mode
// verify-only source live in exactly one place.
//
// Every sink (caller order) is written first, then — on move — the rewritten
// source last: a failure after the sinks renamed leaves the user duplicates
// but never data loss, and the src entry's rename error names the already
// committed sinks for manual recovery. On copy the source is verify-only
// (lock-free, never written), per ADR-0001 Amendment 2.
//
// Entry labels are the role ("sink"/"src"), not the path: the rename and chmod
// breadcrumbs append the path themselves ("sink already committed at <path>"),
// so a path-bearing label would double it up.
func newSplitCommit(move bool, src renderedFile, sinks []renderedFile) commit {
	entries := make([]commitEntry, 0, len(sinks)+1)
	sinkPaths := make([]string, len(sinks))
	for i := range sinks {
		path := sinks[i].snap.path
		sinkPaths[i] = path
		first := i == 0
		entries = append(entries, commitEntry{
			label: "sink",
			snap:  sinks[i].snap,
			data:  sinks[i].bytes,
			wrapRenameErr: func(err error) error {
				if first {
					return fmt.Errorf("rename sink %s: %w", path, err)
				}
				return fmt.Errorf(
					"rename sink %s (earlier sinks may already be committed): %w",
					path,
					err,
				)
			},
		})
	}
	if !move {
		// Copy never writes the source: verify it lock-free, never lock or
		// rename it (no source sidecar in a read-only tree such as the cache).
		return commit{entries: entries, verifyOnly: []fileSnapshot{src.snap}}
	}
	noun := "sink"
	if len(sinks) > 1 {
		noun = "sinks"
	}
	committed := strings.Join(sinkPaths, ", ")
	entries = append(entries, commitEntry{
		label: "src",
		snap:  src.snap,
		data:  src.bytes,
		wrapRenameErr: func(err error) error {
			return fmt.Errorf("rename src (%s already committed at %s): %w", noun, committed, err)
		},
	})
	return commit{entries: entries}
}

// newMoveCommit and newCopyCommit are the N=1 spellings of newSplitCommit,
// kept as the ergonomic two-file builders the commit-atom unit tests use
// (write_test.go, concurrent_test.go). Production routes through runSplit →
// newSplitCommit directly.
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
