// split.go — owns the unified move/copy pipeline: runSplit resolves N
// selections against one source AST, validates, renders one source + N sinks,
// and commits them as one ADR-0001/0002 atom. Single-shot (Run) is the N=1
// case and batch (-plan, runPlan) the N case — both build []splitInput and
// route through here, so the parse→select→validate→render→commit body lives in
// exactly one place (the dominant copy-paste seam this collapse removed).

package mover

import (
	"errors"
	"fmt"
	"go/ast"
	"log/slog"
)

// entryErrFunc attributes a per-entry error to its 0-based index and sink.
// Batch passes planEntryErr (prefixes "plan entry N (sink …)"); single-shot
// passes rawEntryErr, whose errors carry no plan vocabulary.
type entryErrFunc func(i int, sink string, err error) error

// rawEntryErr returns the error unchanged: a single-shot run has no plan, so
// its errors must not gain "plan entry N (sink …)" attribution.
func rawEntryErr(_ int, _ string, err error) error { return err }

// splitInput is one entry's pre-selection input: where its declarations go
// (sink), how to select them (selector — a closure over selectDecls or
// selectByKeys, so runSplit stays agnostic to the selection vocabulary), the
// selection summary for the "no declarations matched" message, and the
// optional new-sink header. Single-shot builds one; a plan builds N.
type splitInput struct {
	selector  func(*ast.File) ([]match, error)
	sink      string
	header    string
	selection string
}

// splitOutcome is the mode-neutral result of the pipeline: the source, the
// move flag, how many declarations remain in the source, one result per entry
// (sink + matched keys, in input order), and the attempt count. Run maps it to
// [Result] (N=1), runPlan to [PlanResult] (N).
type splitOutcome struct {
	source                string
	entries               []PlanSplitResult
	declarationsRemaining int
	attempts              int
	move                  bool
}

// result maps the outcome to the single-shot [Result] (entry 0 is the one
// sink). Attempts is carried even on the error path, where the outcome is zero
// but for its attempt count, exactly as the pre-collapse Run.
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

// planResult maps the outcome to the batch [PlanResult].
func (out splitOutcome) planResult() PlanResult {
	return PlanResult{
		Source:                out.source,
		Splits:                out.entries,
		DeclarationsRemaining: out.declarationsRemaining,
		Attempts:              out.attempts,
		Move:                  out.move,
	}
}

// runSplitWithRetry runs runSplit, re-running the whole pipeline on a
// commit-time conflict up to the retry bound — the optimistic-transaction
// contract shared by single-shot and batch (ADR-0001 §retry, ADR-0002
// §"Commit and retry"). retries<=0 uses the default; the conflict surface
// spans all N+1 pre-images, so a sibling write to any participating file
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
		// Only log when a retry actually follows; the final attempt gives up
		// without retrying and the message would be misleading.
		if attempt < retries {
			log.Info("commit conflict, retrying", "attempt", attempt+1, "of", retries+1)
		}
	}
	return splitOutcome{attempts: retries + 1}, fmt.Errorf("gave up after %d attempts: %w", retries+1, err)
}

// runSplit is one optimistic attempt of the move/copy pipeline, shared by
// single-shot (N=1) and batch (N): parse the source once, resolve every
// entry's selection against that one AST, validate each entry structurally
// plus the cross-entry disjointness and stranded-ref checks, then — only after
// ALL validation passes — apply every move to the source in one classifyTravel
// pass, render one source + N sinks, and commit all N+1 files as one atom. A
// validation failure leaves nothing written and the source AST untouched.
//
// Copy never mutates or renders the source (it is verify-only at commit), so
// only sinks are rendered. When dryRun is true, hookBeforeCommit and the
// commit are skipped: the populated outcome is returned without touching disk.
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
		if err := validateRenderOpStructural(op, origSink, src); err != nil {
			return splitOutcome{}, attrib(i, in.sink, err)
		}
		entries[i] = splitEntry{
			op:        op,
			extracted: extracted,
			keys:      matchedKeys(matches),
			sinkSnap:  sinkSnap,
		}
	}

	if err := validatePlanKeysDisjoint(entries); err != nil {
		return splitOutcome{}, err
	}
	if err := validateStrandedRefs(src, source, move, entries, attrib); err != nil {
		return splitOutcome{}, err
	}
	log.Info("validation passed")

	// All validation passed: now mutate. Apply every entry's drops to the one
	// source AST in a single classifyTravel pass (move only); copy leaves the
	// source intact and is never rendered (verify-only at commit).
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
