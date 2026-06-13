// Package mover implements the sflit declaration-moving pipeline.
//
// It moves or copies top-level Go declarations (functions, methods, types,
// vars, consts) between files with semantic accuracy: source and sink are
// parsed to AST, matching declarations are selected, the op is validated
// (package match, no name collisions), and files are reprinted through
// gofmt with imports updated via golang.org/x/tools/imports in written files.
//
// Selection is driven by [Config]:
//   - Regex: matches any top-level declaration name (funcs, methods on any
//     receiver, vars, consts, types). Grouped var/const/type blocks are
//     narrowed — matching specs travel, siblings stay.
//   - Receiver: matches a type and all its methods (copy by default; move
//     with Config.Move).
//   - Regex + Receiver: restricts to methods of Receiver whose name matches.
//
// Entry points:
//   - [Run] — library API: takes a [Config], returns a [Result].
//   - [RunCLI] — CLI entry point invoked by the sflit binary.
//
// Guarantees on [Config.Move]: source and sink are written via temp-file +
// rename so a crash leaves both files valid. Concurrent invocations on the
// same files are safe without external coordination: each run hashes source
// and sink at parse and verifies them at commit. On move, both files are
// verified and written under per-file sidecar locks. On copy, only the sink
// is locked and written; the source pre-image is verified lock-free (a lock
// on a file the commit never writes is unnecessary and fails in read-only
// trees such as the module cache). Re-runs the pipeline on conflict up to
// [Config.Retries] times (optimistic concurrency, see docs/adr/0001). Comments associated with moved
// declarations travel with them, including doc comments, //go: directives,
// leading comments, in-body comments, inline comments, and trailing orphan
// comments when the matched declaration is at the end of the file. Moves that
// would silently change package initialization or declaration semantics are
// rejected: init functions, narrowing of iota const blocks, of const blocks
// with implicit expressions, and of unsafe multi-name value specs must be
// moved as a whole or refactored manually first.
//
// Copy mode (Move false, the default) only writes the sink, so it is valid
// only when the sink lives in a different directory than the source (same
// package name, different package). Copying into the source's own directory
// is rejected before writing: the source keeps every selected declaration,
// and the package would gain duplicate top-level names and stop compiling.
package mover

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/token"
	"io"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/veggiemonk/sflit/internal/version"
)

// Run executes the full pipeline for the given Config, re-running it on
// commit-time conflicts up to the Config.Retries bound. Selection is
// semantic, so a re-run against fresh content is well-defined: disjoint
// concurrent selections commute, overlapping ones resolve to "no matches"
// or a sink collision on the later run (ADR-0001).
func Run(cfg Config) (Result, error) {
	if err := cfg.Validate(); err != nil {
		return Result{}, err
	}
	retries := cfg.retries()
	var err error
	for attempt := 0; attempt <= retries; attempt++ {
		var res Result
		res, err = runOnce(cfg)
		if !errors.Is(err, errConflict) {
			res.Attempts = attempt + 1
			return res, err
		}
		// Only log when a retry actually follows; the final attempt gives up
		// without retrying and the message would be misleading.
		if attempt < retries {
			cfg.logger().Info("commit conflict, retrying", "attempt", attempt+1, "of", retries+1)
		}
	}
	return Result{Attempts: retries + 1}, fmt.Errorf("gave up after %d attempts: %w", retries+1, err)
}

// runOnce executes one optimistic attempt: parse, select, op, render,
// commit. A concurrent writer landing between parse and commit surfaces as
// errConflict with nothing written.
func runOnce(cfg Config) (Result, error) {
	log := cfg.logger()

	fset, src, srcSnap, err := parseGoFile(cfg.Source)
	if err != nil {
		return Result{}, err
	}
	log.Info("parsed source", "path", cfg.Source, "decls", len(src.Decls))

	sinkFset, origSink, sinkSnap, err := parseGoFileIfExists(cfg.Sink)
	if err != nil {
		return Result{}, err
	}
	if origSink != nil {
		log.Info("parsed sink", "path", cfg.Sink, "decls", len(origSink.Decls))
	} else {
		log.Info("sink will be created", "path", cfg.Sink)
	}

	matches, err := selectDecls(src, cfg)
	if err != nil {
		return Result{}, err
	}
	log.Info("selected declarations", "count", len(matches))

	extracted := extractMatches(fset, src, matches)
	op := buildRenderOp(fset, sinkFset, cfg.Source, cfg.Sink, src, origSink, extracted, cfg.Move)
	op.Selection = selectionSummary(cfg)
	if err := validateRenderOp(op, origSink, src); err != nil {
		return Result{}, err
	}
	log.Info("validation passed")

	// Only now — after validation, and only on move — is the source AST
	// mutated. Selection, extraction, and op building are read-only on
	// the source, so a copy or a failed validation never alters it.
	op.applyMove()

	srcBytes, sinkBytes, err := renderFiles(op)
	if err != nil {
		return Result{}, err
	}
	if cfg.testHookBeforeCommit != nil {
		cfg.testHookBeforeCommit()
	}
	// On move, both source and sink are locked, verified, and written. On copy,
	// only the sink is locked and written; the source pre-image is verified
	// lock-free (ADR-0001 Amendment 2). Each entry carries its own snapshot, so
	// "written" implies "locked+verified" by construction (ADR-0002 fold).
	if cfg.Move {
		if err := newMoveCommit(srcSnap, srcBytes, sinkSnap, sinkBytes).run(); err != nil {
			return Result{}, err
		}
		log.Info("wrote file", "path", cfg.Source, "bytes", len(srcBytes))
		log.Info("wrote file", "path", cfg.Sink, "bytes", len(sinkBytes))
	} else {
		if err := newCopyCommit(srcSnap, sinkSnap, sinkBytes).run(); err != nil {
			return Result{}, fmt.Errorf("write sink %s: %w", cfg.Sink, err)
		}
		log.Info("wrote file", "path", cfg.Sink, "bytes", len(sinkBytes))
	}

	matched := make([]string, 0, len(matches))
	for _, m := range matches {
		matched = append(matched, declKeys(m.Decl)...)
	}

	return Result{
		Source:                cfg.Source,
		Sink:                  cfg.Sink,
		Move:                  cfg.Move,
		Matched:               matched,
		DeclarationsRemaining: countNonImportDecls(op.SrcFile.Decls),
	}, nil
}

// countNonImportDecls returns the number of declarations that are not import
// blocks. Import GenDecls are managed by goimports after rendering and do not
// represent meaningful user-authored declarations.
func countNonImportDecls(decls []ast.Decl) int {
	n := 0
	for _, d := range decls {
		if gd, ok := d.(*ast.GenDecl); ok && gd.Tok == token.IMPORT {
			continue
		}
		n++
	}
	return n
}

// cliFlagSet builds sflit's flag set, bound to cfg and the CLI-only output
// toggles. extraction from RunCLI so the drift tests can cross-check the
// tool schema against the real flags instead of a copy of them.
func cliFlagSet(stderr io.Writer, cfg *Config, jsonOutput, debug *bool, planPath *string, dryRun *bool) *flag.FlagSet {
	fs := flag.NewFlagSet("sflit", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { printHelp(stderr) }
	fs.StringVar(&cfg.Source, "source", "", "source Go file")
	fs.StringVar(&cfg.Sink, "sink", "", "sink Go file")
	fs.StringVar(&cfg.Regex, "regex", "", "name regex")
	fs.StringVar(&cfg.Receiver, "receiver", "", "receiver type name")
	fs.StringVar(
		planPath,
		"plan",
		"",
		"JSON batch plan file (or - for stdin); mutually exclusive with the single-shot flags",
	)
	fs.BoolVar(
		dryRun,
		"dry-run",
		false,
		"validate a -plan and print the preview (matched/remaining) without writing; plan mode only",
	)
	fs.BoolVar(&cfg.Move, "move", false, "delete matched decls from source")
	fs.IntVar(
		&cfg.Retries,
		"retries",
		defaultRetries,
		"max re-runs after a concurrent-write conflict (0 or negative uses the default)",
	)
	fs.BoolVar(jsonOutput, "json", false, "print structured JSON result to stdout")
	fs.BoolVar(debug, "debug", false, "print debug logs to stderr")
	return fs
}

// RunCLI is the entry point used by main.go and by the testscript harness.
// It parses args from scratch (not via the global flag set).
func RunCLI(args []string, stdin io.Reader, stdout io.Writer, stderr io.Writer) int {
	// Handle help before flag parsing.
	if len(args) == 0 {
		printHelp(stderr)
		return 2
	}
	if args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		printHelp(stderr)
		return 0
	}
	if args[0] == "-v" || args[0] == "-version" || args[0] == "--version" {
		_, _ = fmt.Fprintln(stdout, version.Get())
		return 0
	}
	if args[0] == "--tool-schema" {
		_, _ = stdout.Write(toolSchemaJSON())
		_, _ = io.WriteString(stdout, "\n")
		return 0
	}
	// -analyze is the read-only structural map (ADR-0003): no locks, no
	// commit, output is text to stdout (data flowing to the LLM). It takes
	// exactly one target and shares the 0/1/2 exit-code contract. Both the
	// space form (-analyze x.go) and Go's equals form (-analyze=x.go) are
	// accepted, in -analyze and --analyze spellings. An optional trailing
	// -json/--json switches the map to the machine-readable form
	// (analyzeTargetJSON) so tooling can pipe analyze→plan without
	// hand-transcribing declKeys; any other trailing token is a usage error.
	if eqTarget, rest, ok := analyzeArg(args); ok {
		jsonMap := false
		target := eqTarget
		targetSet := eqTarget != ""
		badArg := false
		for _, a := range rest {
			if a == "-json" || a == "--json" {
				jsonMap = true
				continue
			}
			if targetSet {
				badArg = true // a second positional (or eqTarget + a positional)
				continue
			}
			target, targetSet = a, true
		}
		if !targetSet || badArg {
			_, _ = fmt.Fprintln(stderr, "sflit: usage: sflit -analyze <file.go> [-json]")
			return 2
		}
		analyze := analyzeTarget
		if jsonMap {
			analyze = analyzeTargetJSON
		}
		out, err := analyze(target)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "sflit:", err)
			var usageErr UsageError
			if errors.As(err, &usageErr) {
				return 2
			}
			return 1
		}
		_, _ = io.WriteString(stdout, out)
		if jsonMap {
			// analyzeTargetJSON returns no trailing newline; add one so the
			// JSON map ends cleanly on a terminal and in a pipe.
			_, _ = io.WriteString(stdout, "\n")
		}
		return 0
	}

	var cfg Config
	var jsonOutput bool
	var debug bool
	var planPath string
	var dryRun bool
	fs := cliFlagSet(stderr, &cfg, &jsonOutput, &debug, &planPath, &dryRun)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	// Go's flag package stops parsing at the first non-flag argument, so a
	// stray positional silently swallows every argument after it — including
	// a trailing -move, turning the requested move into a copy with exit 0.
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(
			stderr,
			"sflit: unexpected arguments: %q (flags after the first positional argument are ignored by Go flag parsing)\n",
			fs.Args(),
		)
		return 2
	}
	var logger *slog.Logger
	if debug {
		logger = slog.New(slog.NewTextHandler(stderr, nil))
		cfg.Logger = logger
	}

	// -dry-run is a plan-mode affordance: it previews which declarations each
	// sink would receive (and how many remain in the source) without writing.
	// It has no single-shot meaning, so requiring -plan keeps the contract
	// sharp rather than silently ignoring the flag.
	if dryRun && !planSet(fs) {
		_, _ = fmt.Fprintln(stderr, "sflit: -dry-run requires -plan (it previews a batch plan without writing)")
		return 2
	}

	// Batch (plan) mode is dispatched here, after parsing, because -plan is a
	// normal flag (it reads a file/stdin, unlike -analyze). It is mutually
	// exclusive with the single-shot selection flags: a plan carries its own
	// source/sink/selectors, so mixing the two is a usage error (exit 2).
	if planSet(fs) {
		if conflict := planFlagConflict(fs); conflict != "" {
			_, _ = fmt.Fprintf(
				stderr,
				"sflit: -plan cannot be combined with -%s; the plan carries source, sinks, and selectors\n",
				conflict,
			)
			return 2
		}
		return runPlanCLI(planPath, cfg.Retries, logger, stdin, stdout, stderr, jsonOutput, dryRun)
	}

	res, err := Run(cfg)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "sflit:", err)
		var usageErr UsageError
		if errors.As(err, &usageErr) {
			return 2
		}
		return 1
	}
	if jsonOutput {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(res)
	}
	return 0
}

// planSet reports whether -plan was passed (a non-empty default would make a
// value check ambiguous, so the set-ness is read from fs.Visit).
func planSet(fs *flag.FlagSet) bool {
	set := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "plan" {
			set = true
		}
	})
	return set
}

// planFlagConflict returns the name of the first single-shot flag that was
// passed alongside -plan, or "" if none. fs.Visit walks set flags in
// lexicographic order, so the reported conflict is deterministic.
func planFlagConflict(fs *flag.FlagSet) string {
	conflict := ""
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "source", "sink", "regex", "receiver", "move":
			if conflict == "" {
				conflict = f.Name
			}
		}
	})
	return conflict
}

// runPlanCLI reads, decodes, and executes a batch plan, mapping errors to the
// shared exit-code contract: a malformed plan (bad JSON, unknown field,
// selector-shape, disjointness) is a usage error (exit 2); a read failure or
// an operation failure (no match, collision, conflict exhausted) is exit 1.
func runPlanCLI(
	planPath string,
	retries int,
	logger *slog.Logger,
	stdin io.Reader,
	stdout, stderr io.Writer,
	jsonOutput bool,
	dryRun bool,
) int {
	var r io.Reader
	if planPath == "-" {
		r = stdin
	} else {
		data, err := os.ReadFile(filepath.Clean(planPath))
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "sflit:", err)
			return 1
		}
		r = bytes.NewReader(data)
	}
	plan, err := decodePlan(r)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "sflit:", err)
		return 2
	}
	if logger == nil {
		logger = slog.New(nopHandler{})
	}
	// -dry-run validates + resolves + renders the plan but writes nothing; its
	// PlanResult (matched per sink + declarations_remaining) is the preview.
	run := func() (PlanResult, error) { return runPlan(plan, retries, logger, nil) }
	if dryRun {
		run = func() (PlanResult, error) { return runPlanDryRun(plan, logger) }
	}
	res, err := run()
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "sflit:", err)
		var usageErr UsageError
		if errors.As(err, &usageErr) {
			return 2
		}
		return 1
	}
	if jsonOutput {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(res)
	} else if dryRun {
		// Without -json, a dry run still has to show its preview — that is the
		// whole point of the flag — so render a concise human-readable summary.
		printPlanDryRun(stdout, res)
	}
	return 0
}

// printPlanDryRun writes a human-readable preview of a dry-run plan: one line
// per sink with the declarations it would receive, then the move mode and how
// many declarations would remain in the source. It names no file as written
// because a dry run writes nothing.
func printPlanDryRun(w io.Writer, res PlanResult) {
	_, _ = fmt.Fprintf(w, "DRY RUN — no files written\n\nsource: %s (move: %t)\n", res.Source, res.Move)
	for _, s := range res.Splits {
		_, _ = fmt.Fprintf(w, "  → %s\n", s.Sink)
		for _, k := range s.Matched {
			_, _ = fmt.Fprintf(w, "      %s\n", k)
		}
	}
	_, _ = fmt.Fprintf(w, "\ndeclarations remaining in source: %d\n", res.DeclarationsRemaining)
}
