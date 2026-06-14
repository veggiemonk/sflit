// Package cli owns the stdlib-flag subcommand dispatcher: it resolves a verb to
// a Command and hands that Command its argv tail plus the per-invocation Streams.
//
// Why it exists: subcommands make sflit's illegal flag combinations
// structurally impossible (a verb only sees the flags it declares), replacing
// the hand-coded mutual-exclusion guards the flat flag namespace needed. Each
// Command owns its own flag.FlagSet inside Run, so there is no global flag
// state. The package has zero dependency on mover (mover depends on it) — it
// knows nothing about moving declarations, only about routing verbs.
//
// Adapted from github.com/veggiemonk/tooltemplate internal/cli/dispatch.go
// ("a little copying is better than a little dependency"); the *config.Config
// field of Streams is dropped — sflit has no global runtime config.
package cli

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"sort"
)

// Exit codes surfaced by callers (main) based on the error returned
// from Dispatch. Kept here so any caller (tests, main, future wrappers)
// agrees on the meaning.
const (
	ExitOK    = 0
	ExitErr   = 1 // generic runtime error
	ExitUsage = 2 // bad invocation: missing/unknown verb, bad flags
)

// Streams bundles the per-invocation dependencies a Command receives: the
// writers it should print to and a *slog.Logger. Passing them in (rather than
// reaching for os.Stdout or slog.Default) keeps Commands testable in-process.
//
// Logger is never nil: Dispatch substitutes a discard logger if the App was
// constructed without one.
type Streams struct {
	Stdout io.Writer
	Stderr io.Writer
	Logger *slog.Logger
}

// UsageError marks errors that should surface as ExitUsage (2) rather
// than the generic ExitErr (1). Dispatch wraps its own missing/unknown
// verb errors this way; commands can do the same for flag-parse failures.
type UsageError struct{ Err error }

func (e *UsageError) Error() string { return e.Err.Error() }
func (e *UsageError) Unwrap() error { return e.Err }

// Command is a single subcommand.
type Command struct {
	// Run receives argv after the verb (so flag parsing happens inside).
	Run   func(ctx context.Context, s Streams, args []string) error
	Name  string
	Short string // one-line description shown in --help
}

// App wires a set of Commands into a single CLI.
type App struct {
	Stdout io.Writer
	Stderr io.Writer
	Logger *slog.Logger // optional; nil is replaced by a discard logger
	// Usage, when set, renders the top-level help (no args, -h/--help/help,
	// unknown verb) instead of the built-in command list. sflit sets it so one
	// renderer owns the help the user sees and the golden pins. Added to the
	// tooltemplate original.
	Usage    func(w io.Writer)
	Name     string
	Commands []Command
}

// Dispatch parses argv, resolves the verb, and invokes Command.Run.
//
// Special handling:
//   - no args: print usage to Stderr and return an error.
//   - "-h"/"--help"/"help": print usage to Stdout and return nil.
//   - unknown verb: print usage to Stderr and return an error.
//
// The returned error is not itself printed by Dispatch; the caller
// (typically main) is expected to print it once before exiting.
func (a App) Dispatch(ctx context.Context, argv []string) error {
	if len(argv) == 0 {
		a.printUsage(a.Stderr)
		return &UsageError{Err: fmt.Errorf("%s: missing command", a.Name)}
	}
	switch argv[0] {
	case "-h", "--help", "help":
		a.printUsage(a.Stdout)
		return nil
	}
	logger := a.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	streams := Streams{Stdout: a.Stdout, Stderr: a.Stderr, Logger: logger}
	for _, c := range a.Commands {
		if c.Name == argv[0] {
			return c.Run(ctx, streams, argv[1:])
		}
	}
	a.printUsage(a.Stderr)
	return &UsageError{Err: fmt.Errorf("%s: unknown command %q", a.Name, argv[0])}
}

func (a App) printUsage(w io.Writer) {
	if a.Usage != nil {
		a.Usage(w)
		return
	}
	fmt.Fprintf(w, "Usage: %s <command> [flags] [args]\n\nCommands:\n", a.Name)
	cmds := append([]Command(nil), a.Commands...)
	sort.Slice(cmds, func(i, j int) bool { return cmds[i].Name < cmds[j].Name })
	for _, c := range cmds {
		fmt.Fprintf(w, "  %-12s  %s\n", c.Name, c.Short)
	}
	fmt.Fprintf(w, "\nRun '%s <command> -h' for per-command flags.\n", a.Name)
}
