package cli_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/veggiemonk/sflit/internal/cli"
)

// makeApp builds a minimal App wired with two commands ("alpha" and "beta")
// whose Run functions record the args they received and return a configurable
// error. The Streams are seeded with the provided Stdout/Stderr writers.
func makeApp(stdout, stderr *bytes.Buffer) cli.App {
	return cli.App{
		Name:   "sflit",
		Stdout: stdout,
		Stderr: stderr,
		Commands: []cli.Command{
			{
				Name:  "beta",
				Short: "do beta things",
				Run: func(_ context.Context, _ cli.Streams, _ []string) error {
					return nil
				},
			},
			{
				Name:  "alpha",
				Short: "do alpha things",
				Run: func(_ context.Context, _ cli.Streams, _ []string) error {
					return nil
				},
			},
		},
	}
}

// TestDispatch_NoArgs verifies that an empty argv triggers usage on Stderr and
// returns a *UsageError wrapping a "missing command" message.
func TestDispatch_NoArgs(t *testing.T) {
	var stdout, stderr bytes.Buffer
	app := makeApp(&stdout, &stderr)

	err := app.Dispatch(t.Context(), nil)

	if err == nil {
		t.Fatal("expected non-nil error for empty argv")
	}
	var ue *cli.UsageError
	if !errors.As(err, &ue) {
		t.Fatalf("expected *cli.UsageError, got %T: %v", err, err)
	}
	if !strings.Contains(err.Error(), "missing command") {
		t.Errorf("error message should contain %q, got: %q", "missing command", err.Error())
	}
	if stderr.Len() == 0 {
		t.Error("expected usage printed to Stderr, got nothing")
	}
	if stdout.Len() != 0 {
		t.Errorf("expected nothing on Stdout, got: %q", stdout.String())
	}
}

// TestDispatch_HelpVerbs verifies that -h, --help, and "help" all print usage
// to Stdout (not Stderr) and return nil.
func TestDispatch_HelpVerbs(t *testing.T) {
	helpVerbs := []string{"-h", "--help", "help"}
	for _, verb := range helpVerbs {
		t.Run(verb, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			app := makeApp(&stdout, &stderr)

			err := app.Dispatch(t.Context(), []string{verb})
			if err != nil {
				t.Fatalf("expected nil error for %q, got: %v", verb, err)
			}
			if stdout.Len() == 0 {
				t.Error("expected usage printed to Stdout, got nothing")
			}
			if stderr.Len() != 0 {
				t.Errorf("expected nothing on Stderr, got: %q", stderr.String())
			}
		})
	}
}

// TestDispatch_UnknownVerb verifies that an unrecognised verb prints usage to
// Stderr and returns a *UsageError containing "unknown command".
func TestDispatch_UnknownVerb(t *testing.T) {
	var stdout, stderr bytes.Buffer
	app := makeApp(&stdout, &stderr)

	err := app.Dispatch(t.Context(), []string{"frobnicate"})

	if err == nil {
		t.Fatal("expected non-nil error for unknown verb")
	}
	var ue *cli.UsageError
	if !errors.As(err, &ue) {
		t.Fatalf("expected *cli.UsageError, got %T: %v", err, err)
	}
	if !strings.Contains(err.Error(), "unknown command") {
		t.Errorf("error message should contain %q, got: %q", "unknown command", err.Error())
	}
	if stderr.Len() == 0 {
		t.Error("expected usage printed to Stderr, got nothing")
	}
	if stdout.Len() != 0 {
		t.Errorf("expected nothing on Stdout, got: %q", stdout.String())
	}
}

// TestDispatch_KnownVerb_NilReturn verifies that a known verb is routed to its
// Command.Run, which receives the tail args (everything after the verb), and
// that a nil return from Run propagates as nil.
func TestDispatch_KnownVerb_NilReturn(t *testing.T) {
	var stdout, stderr bytes.Buffer
	var capturedArgs []string

	app := cli.App{
		Name:   "sflit",
		Stdout: &stdout,
		Stderr: &stderr,
		Commands: []cli.Command{
			{
				Name:  "move",
				Short: "move things",
				Run: func(_ context.Context, _ cli.Streams, args []string) error {
					capturedArgs = args
					return nil
				},
			},
		},
	}

	err := app.Dispatch(t.Context(), []string{"move", "--dry-run", "src.go"})
	if err != nil {
		t.Fatalf("expected nil, got: %v", err)
	}
	want := []string{"--dry-run", "src.go"}
	if len(capturedArgs) != len(want) {
		t.Fatalf("args length: want %d, got %d (%v)", len(want), len(capturedArgs), capturedArgs)
	}
	for i := range want {
		if capturedArgs[i] != want[i] {
			t.Errorf("args[%d]: want %q, got %q", i, want[i], capturedArgs[i])
		}
	}
}

// TestDispatch_KnownVerb_ErrorReturn verifies that a non-nil error returned by
// Command.Run propagates through Dispatch unchanged (same pointer).
func TestDispatch_KnownVerb_ErrorReturn(t *testing.T) {
	var stdout, stderr bytes.Buffer
	sentinel := errors.New("run failed")

	app := cli.App{
		Name:   "sflit",
		Stdout: &stdout,
		Stderr: &stderr,
		Commands: []cli.Command{
			{
				Name:  "move",
				Short: "move things",
				Run: func(_ context.Context, _ cli.Streams, _ []string) error {
					return sentinel
				},
			},
		},
	}

	err := app.Dispatch(t.Context(), []string{"move"})
	if !errors.Is(err, sentinel) {
		t.Errorf("expected sentinel error, got: %v", err)
	}
}

// TestDispatch_KnownVerb_TailEmpty verifies that when only the verb is given
// (no trailing args), Run receives an empty (non-nil) slice.
func TestDispatch_KnownVerb_TailEmpty(t *testing.T) {
	var stdout, stderr bytes.Buffer
	var capturedArgs []string

	app := cli.App{
		Name:   "sflit",
		Stdout: &stdout,
		Stderr: &stderr,
		Commands: []cli.Command{
			{
				Name:  "move",
				Short: "move things",
				Run: func(_ context.Context, _ cli.Streams, args []string) error {
					capturedArgs = args
					return nil
				},
			},
		},
	}

	if err := app.Dispatch(t.Context(), []string{"move"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// argv[1:] on a 1-element slice gives []string{} — not nil, but length 0.
	if len(capturedArgs) != 0 {
		t.Errorf("expected empty args slice, got: %v", capturedArgs)
	}
}

// TestDispatch_LoggerNil_SubstitutesDiscard verifies that when App.Logger is
// nil, the Streams passed to Command.Run carry a non-nil Logger (discard).
func TestDispatch_LoggerNil_SubstitutesDiscard(t *testing.T) {
	var stdout, stderr bytes.Buffer
	var capturedStreams cli.Streams

	app := cli.App{
		Name:   "sflit",
		Stdout: &stdout,
		Stderr: &stderr,
		Logger: nil, // deliberately nil
		Commands: []cli.Command{
			{
				Name:  "move",
				Short: "move things",
				Run: func(_ context.Context, s cli.Streams, _ []string) error {
					capturedStreams = s
					return nil
				},
			},
		},
	}

	if err := app.Dispatch(t.Context(), []string{"move"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if capturedStreams.Logger == nil {
		t.Error("expected non-nil Logger in Streams when App.Logger is nil")
	}
}

// TestDispatch_LoggerProvided verifies that a non-nil App.Logger is passed
// through to Streams unmodified.
func TestDispatch_LoggerProvided(t *testing.T) {
	var stdout, stderr bytes.Buffer
	var capturedStreams cli.Streams
	providedLogger := slog.New(slog.NewTextHandler(&stderr, nil))

	app := cli.App{
		Name:   "sflit",
		Stdout: &stdout,
		Stderr: &stderr,
		Logger: providedLogger,
		Commands: []cli.Command{
			{
				Name:  "move",
				Short: "move things",
				Run: func(_ context.Context, s cli.Streams, _ []string) error {
					capturedStreams = s
					return nil
				},
			},
		},
	}

	if err := app.Dispatch(t.Context(), []string{"move"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if capturedStreams.Logger != providedLogger {
		t.Error("expected the provided Logger to be passed through to Streams unchanged")
	}
}

// TestDispatch_BuiltinUsage_SortedAndListed verifies that when App.Usage is
// nil, the built-in printUsage lists all commands sorted by Name with their
// Short descriptions.
func TestDispatch_BuiltinUsage_SortedAndListed(t *testing.T) {
	var stdout, stderr bytes.Buffer

	app := cli.App{
		Name:   "sflit",
		Stdout: &stdout,
		Stderr: &stderr,
		// Usage intentionally nil — triggers built-in renderer.
		Commands: []cli.Command{
			{Name: "zebra", Short: "do zebra things"},
			{Name: "alpha", Short: "do alpha things"},
			{Name: "mover", Short: "do mover things"},
		},
	}

	// Trigger built-in usage via help verb (goes to Stdout for easy capture).
	if err := app.Dispatch(t.Context(), []string{"-h"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	output := stdout.String()
	for _, name := range []string{"alpha", "mover", "zebra"} {
		if !strings.Contains(output, name) {
			t.Errorf("expected %q in built-in usage output", name)
		}
	}
	// Verify sort order: alpha before mover before zebra.
	alphaPos := strings.Index(output, "alpha")
	moverPos := strings.Index(output, "mover")
	zebraPos := strings.Index(output, "zebra")
	if !(alphaPos < moverPos && moverPos < zebraPos) {
		t.Errorf("commands not in sorted order in output:\n%s", output)
	}
	// Short descriptions must appear.
	for _, short := range []string{"do alpha things", "do mover things", "do zebra things"} {
		if !strings.Contains(output, short) {
			t.Errorf("expected short description %q in output", short)
		}
	}
}

// TestDispatch_CustomUsageHook verifies that when App.Usage is set, the hook
// is called instead of the built-in renderer, and the built-in command list
// does NOT appear.
func TestDispatch_CustomUsageHook(t *testing.T) {
	const customBanner = "CUSTOM USAGE BANNER"
	var stdout, stderr bytes.Buffer
	hookCalled := false

	app := cli.App{
		Name:   "sflit",
		Stdout: &stdout,
		Stderr: &stderr,
		Usage: func(w io.Writer) {
			hookCalled = true
			fmt.Fprint(w, customBanner)
		},
		Commands: []cli.Command{
			{Name: "alpha", Short: "do alpha things"},
		},
	}

	if err := app.Dispatch(t.Context(), []string{"-h"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !hookCalled {
		t.Error("expected custom Usage hook to be called")
	}
	output := stdout.String()
	if !strings.Contains(output, customBanner) {
		t.Errorf("expected %q in output, got: %q", customBanner, output)
	}
	// Built-in "Commands:" header must NOT appear when App.Usage is set.
	if strings.Contains(output, "Commands:") {
		t.Errorf("built-in command list should not appear when App.Usage is set; got:\n%s", output)
	}
}
