// commit_build.go — owns the one commit constructor: newSplitCommit pins the
// entry ordering, the copy-mode verify-only source, and the rename-error
// breadcrumbs for every split, single-shot (N=1) and batch (N) alike.

package mover

import (
	"fmt"
	"strings"
)

// newSplitCommit builds the N+1-file commit for one split (N=1 and N alike).
//
// Sinks are written first, then — on move — the rewritten source last: a
// failure after the sinks renamed leaves duplicates but never data loss. On
// copy the source is verify-only (lock-free, never written; ADR-0001
// Amendment 2). Entry labels are the role, not the path, so the breadcrumbs
// that append the path do not double it up.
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
