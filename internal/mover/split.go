// split.go — owns the unified move/copy pipeline (runSplit), committing one source + N sinks as one ADR-0001/0002 atom.

package mover

import (
	"errors"
	"fmt"
	"go/ast"
	"log/slog"
)

type entryErrFunc func(i int, sink string, err error) error

func rawEntryErr(_ int, _ string, err error) error { return err }

type splitInput struct {
	selector  func(*ast.File) ([]match, error)
	sink      string
	header    string
	selection string
}

type splitOutcome struct {
	source                string
	entries               []PlanSplitResult
	declarationsRemaining int
	attempts              int
	move                  bool
}

func (out splitOutcome) result() Result {
	r := Result{
		Source:                out.source,
		Move:                  out.move,
		DeclarationsRemaining: out.declarationsRemaining,
		Attempts:              out.attempts,
	}
	if len(out.entries) > 0 {
		r.Sink = out.entries[0].Sink
		r.Matched = out.entries[0].Matched
	}
	return r
}

func (out splitOutcome) planResult() PlanResult {
	return PlanResult{
		Source:                out.source,
		Splits:                out.entries,
		DeclarationsRemaining: out.declarationsRemaining,
		Attempts:              out.attempts,
		Move:                  out.move,
	}
}

// runSplitWithRetry re-runs the whole pipeline on a commit-time conflict up to
// the retry bound (ADR-0001 §retry, ADR-0002 §"Commit and retry"). The conflict
// surface spans all N+1 pre-images, so a sibling write to any participating file
// retries the entire split.
func runSplitWithRetry(
	source string,
	move bool,
	inputs []splitInput,
	retries int,
	log *slog.Logger,
	hookBeforeCommit func(),
	attrib entryErrFunc,
) (splitOutcome, error) {
	if retries <= 0 {
		retries = defaultRetries
	}
	var err error
	for attempt := 0; attempt <= retries; attempt++ {
		var out splitOutcome
		out, err = runSplit(source, move, inputs, log, hookBeforeCommit, false, attrib)
		if !errors.Is(err, errConflict) {
			out.attempts = attempt + 1
			return out, err
		}
		if attempt < retries {
			log.Info("commit conflict, retrying", "attempt", attempt+1, "of", retries+1)
		}
	}
	return splitOutcome{attempts: retries + 1}, fmt.Errorf("gave up after %d attempts: %w", retries+1, err)
}

// runSplit is one optimistic attempt of the move/copy pipeline. Only after ALL
// validation passes does it mutate: a validation failure leaves nothing written
// and the source AST untouched. Copy never mutates or renders the source (it is
// verify-only at commit), so only sinks are rendered.
func runSplit(
	source string,
	move bool,
	inputs []splitInput,
	log *slog.Logger,
	hookBeforeCommit func(),
	dryRun bool,
	attrib entryErrFunc,
) (splitOutcome, error) {
	fset, src, srcSnap, err := parseGoFile(source)
	if err != nil {
		return splitOutcome{}, err
	}
	log.Info("parsed source", "path", source, "decls", len(src.Decls), "entries", len(inputs))

	entries := make([]splitEntry, len(inputs))
	for i, in := range inputs {
		sinkFset, origSink, sinkSnap, err := parseGoFileIfExists(in.sink)
		if err != nil {
			return splitOutcome{}, err
		}
		if origSink != nil {
			log.Info("parsed sink", "path", in.sink, "decls", len(origSink.Decls))
		} else {
			log.Info("sink will be created", "path", in.sink)
		}
		matches, err := in.selector(src)
		if err != nil {
			return splitOutcome{}, attrib(i, in.sink, err)
		}
		log.Info("selected declarations", "sink", in.sink, "count", len(matches))
		extracted := extractMatches(fset, src, matches)
		op := buildRenderOp(fset, sinkFset, source, in.sink, src, origSink, extracted, move)
		op.Selection = in.selection
		op.Header = in.header
		entries[i] = splitEntry{
			op:        op,
			extracted: extracted,
			keys:      matchedKeys(matches),
			sinkSnap:  sinkSnap,
		}
	}

	if err := validateEntries(src, source, move, entries, attrib); err != nil {
		return splitOutcome{}, err
	}
	log.Info("validation passed")

	srcRendered := renderedFile{snap: srcSnap}
	if move {
		total := 0
		for i := range entries {
			total += len(entries[i].extracted)
		}
		all := make([]extraction, 0, total)
		for i := range entries {
			all = append(all, entries[i].extracted...)
		}
		combined := renderOp{Fset: fset, SrcFile: src, SrcPath: source, extracted: all, Move: true}
		combined.applyMove()
		b, err := renderSource(combined)
		if err != nil {
			return splitOutcome{}, err
		}
		srcRendered.bytes = b
	}

	sinks := make([]renderedFile, len(entries))
	results := make([]PlanSplitResult, len(entries))
	for i := range entries {
		b, err := renderSink(entries[i].op)
		if err != nil {
			return splitOutcome{}, attrib(i, entries[i].op.SinkPath, err)
		}
		sinks[i] = renderedFile{snap: entries[i].sinkSnap, bytes: b}
		results[i] = PlanSplitResult{Sink: entries[i].op.SinkPath, Matched: entries[i].keys}
	}

	if !dryRun {
		if hookBeforeCommit != nil {
			hookBeforeCommit()
		}
		if err := newSplitCommit(move, srcRendered, sinks).run(); err != nil {
			return splitOutcome{}, err
		}
		for i := range sinks {
			log.Info("wrote file", "path", sinks[i].snap.path, "bytes", len(sinks[i].bytes))
		}
		if move {
			log.Info("wrote file", "path", source, "bytes", len(srcRendered.bytes))
		}
	}

	return splitOutcome{
		source:                source,
		entries:               results,
		declarationsRemaining: countNonImportDecls(src.Decls),
		move:                  move,
	}, nil
}
