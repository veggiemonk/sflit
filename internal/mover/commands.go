// commands.go — owns the six subcommand bodies (move, copy, analyze, plan,
// schema, version) and the helpers they share. Each body parses its own
// flag.FlagSet, does its own stdout/stderr reporting, and returns an error
// solely to convey the exit code to RunCLI (which prints nothing). move and
// copy collapse to one runSplitCmd; their -dry-run previews through the
// single-shot runDryRun, so it reports the same errors as the live run.

package mover

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/veggiemonk/sflit/internal/cli"
	"github.com/veggiemonk/sflit/internal/version"
)

// bindSplitFlags registers the flags move and copy share, collapsing what was a
// copy-paste seam to one place. The bool flags are returned as pointers; the
// rest land on cfg.
func bindSplitFlags(fs *flag.FlagSet, cfg *Config) (jsonOut, dryRun, debug *bool) {
	fs.StringVar(&cfg.Source, "source", "", "source Go file (required)")
	fs.StringVar(
		&cfg.Sink,
		"sink",
		"",
		"destination Go file; created if absent, re-rendered if present (required)",
	)
	fs.StringVar(&cfg.Regex, "regex", "", "regex matched against declaration names")
	fs.StringVar(&cfg.Receiver, "receiver", "", "receiver type name")
	fs.IntVar(
		&cfg.Retries,
		"retries",
		defaultRetries,
		"max re-runs after a concurrent-write conflict (0 or negative uses the default)",
	)
	jsonOut = fs.Bool("json", false, "print structured JSON result to stdout")
	dryRun = fs.Bool("dry-run", false, "validate and preview the split without writing any file")
	debug = fs.Bool("debug", false, "print debug logs to stderr")
	return jsonOut, dryRun, debug
}

// runSplitCmd backs both move (move=true) and copy (move=false). Non-dry-run
// routes through the Run library API (the published Result JSON shape);
// -dry-run routes through the single-shot runDryRun (same validation, no
// commit), so a dry-run reports the same error and exit code as the live run.
func runSplitCmd(s cli.Streams, args []string, move bool, verb string) error {
	var cfg Config
	fs := flag.NewFlagSet(verb, flag.ContinueOnError)
	fs.SetOutput(s.Stderr)
	fs.Usage = func() { splitUsage(s.Stderr, verb) }
	jsonOut, dryRun, debug := bindSplitFlags(fs, &cfg)
	if err := fs.Parse(args); err != nil {
		return usageError(err)
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(s.Stderr, "sflit: %s takes no positional arguments, got %q\n", verb, fs.Args())
		return usageError(errors.New("unexpected arguments"))
	}
	cfg.Move = move

	var logger *slog.Logger
	if *debug {
		logger = slog.New(slog.NewTextHandler(s.Stderr, nil))
		cfg.Logger = logger
	}

	if err := cfg.Validate(); err != nil {
		return reportRunErr(s, *jsonOut, err, 0)
	}

	if *dryRun {
		res, err := runDryRun(cfg, logger)
		if err != nil {
			return reportRunErr(s, *jsonOut, err, res.Attempts)
		}
		if *jsonOut {
			return reportResult(s, true, res)
		}
		printPlanDryRun(s.Stdout, res)
		return nil
	}

	res, err := Run(cfg)
	if err != nil {
		return reportRunErr(s, *jsonOut, err, res.Attempts)
	}
	return reportResult(s, *jsonOut, res)
}

func cmdAnalyze(s cli.Streams, args []string) error {
	fs := flag.NewFlagSet("analyze", flag.ContinueOnError)
	fs.SetOutput(s.Stderr)
	fs.Usage = func() { analyzeUsage(s.Stderr) }
	jsonOut := fs.Bool("json", false, "emit the structural map as JSON")
	target, err := parseSinglePositional(fs, args, "analyze", "<file.go|dir> [-json]")
	if err != nil {
		return err
	}
	render := analyzeTarget
	if *jsonOut {
		render = analyzeTargetJSON
	}
	out, rerr := render(target)
	if rerr != nil {
		fmt.Fprintln(s.Stderr, "sflit:", rerr)
		return rerr
	}
	_, _ = io.WriteString(s.Stdout, out)
	if *jsonOut {
		_, _ = io.WriteString(s.Stdout, "\n")
	}
	return nil
}

func cmdPlan(s cli.Streams, args []string, stdin io.Reader) error {
	fs := flag.NewFlagSet("plan", flag.ContinueOnError)
	fs.SetOutput(s.Stderr)
	fs.Usage = func() { planUsage(s.Stderr) }
	jsonOut := fs.Bool("json", false, "print structured JSON result to stdout")
	dryRun := fs.Bool("dry-run", false, "validate and preview the plan without writing any file")
	debug := fs.Bool("debug", false, "print debug logs to stderr")
	retries := fs.Int(
		"retries",
		defaultRetries,
		"max re-runs after a concurrent-write conflict (0 or negative uses the default)",
	)
	planPath, err := parseSinglePositional(fs, args, "plan", "<file.json | ->")
	if err != nil {
		return err
	}

	var r io.Reader
	if planPath == "-" {
		r = stdin
	} else {
		data, rerr := os.ReadFile(filepath.Clean(planPath))
		if rerr != nil {
			return reportRunErr(s, *jsonOut, rerr, 0)
		}
		r = bytes.NewReader(data)
	}
	plan, err := decodePlan(r)
	if err != nil {
		return reportRunErr(s, *jsonOut, err, 0)
	}

	var logger *slog.Logger
	if *debug {
		logger = slog.New(slog.NewTextHandler(s.Stderr, nil))
	}
	return executePlan(s, plan, *retries, logger, *jsonOut, *dryRun)
}

func cmdSchema(s cli.Streams, args []string) error {
	fs := flag.NewFlagSet("schema", flag.ContinueOnError)
	fs.SetOutput(s.Stderr)
	fs.Usage = func() { fmt.Fprintln(s.Stderr, "usage: sflit schema") }
	if err := fs.Parse(args); err != nil {
		return usageError(err)
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(s.Stderr, "sflit: schema takes no arguments, got %q\n", fs.Args())
		return usageError(errors.New("unexpected arguments"))
	}
	_, _ = s.Stdout.Write(toolSchemaJSON())
	_, _ = io.WriteString(s.Stdout, "\n")
	return nil
}

func cmdVersion(s cli.Streams, args []string) error {
	fs := flag.NewFlagSet("version", flag.ContinueOnError)
	fs.SetOutput(s.Stderr)
	fs.Usage = func() { fmt.Fprintln(s.Stderr, "usage: sflit version [-json]") }
	jsonOut := fs.Bool("json", false, "print version information as JSON")
	if err := fs.Parse(args); err != nil {
		return usageError(err)
	}
	v := version.Get()
	if *jsonOut {
		_, _ = fmt.Fprintln(s.Stdout, v.AsJSON())
		return nil
	}
	_, _ = fmt.Fprintln(s.Stdout, v.String())
	return nil
}

// executePlan runs an already-decoded plan and reports per the -json/-dry-run
// policy. Shared by cmdPlan and runSplitCmd's dry-run branch.
func executePlan(
	s cli.Streams,
	plan Plan,
	retries int,
	logger *slog.Logger,
	jsonOut, dryRun bool,
) error {
	if logger == nil {
		logger = slog.New(nopHandler{})
	}
	var (
		res PlanResult
		err error
	)
	if dryRun {
		res, err = runPlanDryRun(plan, logger)
	} else {
		res, err = runPlan(plan, retries, logger, nil)
	}
	if err != nil {
		return reportRunErr(s, jsonOut, err, res.Attempts)
	}
	if jsonOut {
		return reportResult(s, true, res)
	}
	if dryRun {
		printPlanDryRun(s.Stdout, res)
	}
	return nil
}

// parseSinglePositional parses leading flags, takes exactly one positional, then
// parses any flags trailing it. Go's flag package stops at the first non-flag
// arg, so without the second parse `cmd <target> -json` would silently ignore
// -json.
func parseSinglePositional(fs *flag.FlagSet, args []string, verb, argHelp string) (string, error) {
	if err := fs.Parse(args); err != nil {
		return "", usageError(err)
	}
	rest := fs.Args()
	if len(rest) == 0 {
		fmt.Fprintf(fs.Output(), "sflit: usage: sflit %s %s\n", verb, argHelp)
		return "", usageError(fmt.Errorf("%s: missing target", verb))
	}
	target := rest[0]
	if err := fs.Parse(rest[1:]); err != nil {
		return "", usageError(err)
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(fs.Output(), "sflit: usage: sflit %s %s\n", verb, argHelp)
		return "", usageError(fmt.Errorf("%s: unexpected arguments %q", verb, fs.Args()))
	}
	return target, nil
}

// reportRunErr prints err per the -json policy (a structured object to stdout,
// else a "sflit:" line to stderr) and returns it so RunCLI maps it to an exit
// code without re-printing.
func reportRunErr(s cli.Streams, jsonOut bool, err error, attempts int) error {
	if jsonOut {
		if encErr := encodeJSONError(s.Stdout, err, attempts); encErr != nil {
			_, _ = fmt.Fprintln(s.Stderr, "sflit:", err)
			_, _ = fmt.Fprintln(s.Stderr, "sflit: writing JSON error output:", encErr)
		}
		return err
	}
	_, _ = fmt.Fprintln(s.Stderr, "sflit:", err)
	return err
}

// reportResult writes the success payload as JSON when requested. A broken
// stdout pipe must not pass as success, so an encode error is surfaced and
// returned (exit 1) even though the files were already committed.
func reportResult(s cli.Streams, jsonOut bool, v any) error {
	if !jsonOut {
		return nil
	}
	if err := encodeJSONIndent(s.Stdout, v); err != nil {
		_, _ = fmt.Fprintln(s.Stderr, "sflit: writing JSON output:", err)
		return err
	}
	return nil
}

// exitCode maps a dispatch result to the exit-code contract: nil is 0, any
// usage error (mover's value type or the dispatcher's pointer type) is 2, every
// other error is 1.
func exitCode(err error) int {
	if err == nil {
		return cli.ExitOK
	}
	// `sflit <verb> -h` surfaces as flag.ErrHelp after the command's usage has
	// already printed; that is a successful help request, not a failure.
	if errors.Is(err, flag.ErrHelp) {
		return cli.ExitOK
	}
	var mu UsageError
	var cu *cli.UsageError
	if errors.As(err, &mu) || errors.As(err, &cu) {
		return cli.ExitUsage
	}
	return cli.ExitErr
}
