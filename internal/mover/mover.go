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

func Run(cfg Config) (Result, error) {
	if err := cfg.Validate(); err != nil {
		return Result{}, err
	}
	input := splitInput{
		sink:      cfg.Sink,
		selection: selectionSummary(cfg),
		selector:  func(f *ast.File) ([]match, error) { return selectDecls(f, cfg) },
	}
	out, err := runSplitWithRetry(
		cfg.Source,
		cfg.Move,
		[]splitInput{input},
		cfg.retries(),
		cfg.logger(),
		cfg.testHookBeforeCommit,
		rawEntryErr,
	)
	return out.result(), err
}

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

func RunCLI(args []string, stdin io.Reader, stdout io.Writer, stderr io.Writer) int {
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
	// -analyze accepts both the space form (-analyze x.go) and Go's equals
	// form (-analyze=x.go), in -analyze and --analyze spellings. An optional
	// trailing -json/--json switches the map to JSON; any other trailing
	// token is a usage error.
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
				badArg = true
				continue
			}
			target, targetSet = a, true
		}
		if !targetSet || badArg {
			_, _ = fmt.Fprintln(stderr, "sflit: usage: sflit -analyze <file.go|dir> [-json]")
			return 2
		}
		analyze := analyzeTarget
		if jsonMap {
			analyze = analyzeTargetJSON
		}
		out, err := analyze(target)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, "sflit:", err)
			if errors.As(err, &UsageError{}) {
				return 2
			}
			return 1
		}
		_, _ = io.WriteString(stdout, out)
		if jsonMap {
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
	// stray positional silently swallows every flag after it — including a
	// trailing -move, turning the requested move into a copy with exit 0.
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

	// -dry-run has no single-shot meaning, so requiring -plan keeps the
	// contract sharp rather than silently ignoring the flag.
	if dryRun && !planSet(fs) {
		_, _ = fmt.Fprintln(stderr, "sflit: -dry-run requires -plan (it previews a batch plan without writing)")
		return 2
	}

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
		return failRun(stdout, stderr, jsonOutput, err, res.Attempts)
	}
	if jsonOutput {
		return reportJSON(stdout, stderr, res)
	}
	return 0
}

// reportJSON encodes v to stdout. A broken stdout pipe must not pass as
// success, so an encode error is surfaced on stderr and reported as exit 1
// even though the files were already committed.
func reportJSON(stdout, stderr io.Writer, v any) int {
	if err := encodeJSONIndent(stdout, v); err != nil {
		_, _ = fmt.Fprintln(stderr, "sflit: writing JSON output:", err)
		return 1
	}
	return 0
}

// failRun maps an operation failure to the exit-code contract: a wrapped
// UsageError is 2, every other operation failure is 1. With -json the
// structured error object goes to stdout, falling back to stderr if stdout
// is unwritable so the failure is never lost.
func failRun(stdout, stderr io.Writer, jsonOutput bool, err error, attempts int) int {
	if jsonOutput {
		if encErr := encodeJSONError(stdout, err, attempts); encErr != nil {
			_, _ = fmt.Fprintln(stderr, "sflit:", err)
			_, _ = fmt.Fprintln(stderr, "sflit: writing JSON error output:", encErr)
		}
	} else {
		_, _ = fmt.Fprintln(stderr, "sflit:", err)
	}
	if errors.As(err, &UsageError{}) {
		return 2
	}
	return 1
}

func planSet(fs *flag.FlagSet) bool {
	set := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "plan" {
			set = true
		}
	})
	return set
}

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
			return failRun(stdout, stderr, jsonOutput, err, 0)
		}
		r = bytes.NewReader(data)
	}
	plan, err := decodePlan(r)
	if err != nil {
		return failRun(stdout, stderr, jsonOutput, err, 0)
	}
	if logger == nil {
		logger = slog.New(nopHandler{})
	}
	run := func() (PlanResult, error) { return runPlan(plan, retries, logger, nil) }
	if dryRun {
		run = func() (PlanResult, error) { return runPlanDryRun(plan, logger) }
	}
	res, err := run()
	if err != nil {
		return failRun(stdout, stderr, jsonOutput, err, res.Attempts)
	}
	if jsonOutput {
		return reportJSON(stdout, stderr, res)
	} else if dryRun {
		printPlanDryRun(stdout, res)
	}
	return 0
}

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
