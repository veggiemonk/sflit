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
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/token"
	"io"
	"log/slog"

	"github.com/veggiemonk/sflit/internal/cli"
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

// runDryRun is Run's preview twin: it validates and renders the single-shot
// split exactly as Run would (same per-entry validation, so same error message
// and exit class) but skips the commit. It deliberately does NOT lower to a
// Plan — the plan path's same-dir pre-flight reports a plan-shaped usage error
// (exit 2), which would make -dry-run disagree with the live copy (exit 1).
func runDryRun(cfg Config, logger *slog.Logger) (PlanResult, error) {
	if err := cfg.Validate(); err != nil {
		return PlanResult{}, err
	}
	if logger == nil {
		logger = slog.New(nopHandler{})
	}
	input := splitInput{
		sink:      cfg.Sink,
		selection: selectionSummary(cfg),
		selector:  func(f *ast.File) ([]match, error) { return selectDecls(f, cfg) },
	}
	out, err := runSplit(cfg.Source, cfg.Move, []splitInput{input}, logger, nil, true, rawEntryErr)
	if err != nil {
		return PlanResult{}, err
	}
	out.attempts = 1
	return out.planResult(), nil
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

// RunCLI is the entry point the sflit binary calls. It builds the subcommand
// app, dispatches argv, and maps the returned error to the exit-code contract
// (usage error 2, other error 1, success 0). Every command body owns its own
// stdout/stderr output, so RunCLI prints nothing itself.
func RunCLI(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	app := cli.App{
		Name:   "sflit",
		Stdout: stdout,
		Stderr: stderr,
		Usage:  func(w io.Writer) { printHelp(w) },
		Commands: []cli.Command{
			{
				Name: "move",
				Run: func(_ context.Context, s cli.Streams, a []string) error {
					return runSplitCmd(s, a, true, "move")
				},
			},
			{
				Name: "copy",
				Run: func(_ context.Context, s cli.Streams, a []string) error {
					return runSplitCmd(s, a, false, "copy")
				},
			},
			{
				Name: "analyze",
				Run: func(_ context.Context, s cli.Streams, a []string) error {
					return cmdAnalyze(s, a)
				},
			},
			{
				Name: "plan",
				Run: func(_ context.Context, s cli.Streams, a []string) error {
					return cmdPlan(s, a, stdin)
				},
			},
			{
				Name: "schema",
				Run: func(_ context.Context, s cli.Streams, a []string) error {
					return cmdSchema(s, a)
				},
			},
			{
				Name: "version",
				Run: func(_ context.Context, s cli.Streams, a []string) error {
					return cmdVersion(s, a)
				},
			},
		},
	}
	err := app.Dispatch(context.Background(), args)
	// Command bodies print their own errors; only the dispatcher's own verb
	// errors reach here unprinted. Its message already carries the "sflit"
	// prefix, so print it bare after the usage list Dispatch emitted.
	var cu *cli.UsageError
	if errors.As(err, &cu) {
		_, _ = fmt.Fprintln(stderr, cu)
	}
	return exitCode(err)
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
