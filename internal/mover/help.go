// help.go — owns the human-facing help text: printHelp renders the top-level
// command list (no args, -h, help, unknown verb), and the per-command usage
// funcs render each verb's flags on `sflit <verb> -h` or a flag-parse error.

package mover

import (
	"fmt"
	"io"
)

var topLevelHelp = fmt.Sprintf(`sflit - moves Go declarations between files

Moves or copies top-level Go declarations between files through the AST, and
refuses any operation that could change what the program means. Files are
re-parsed and reprinted through gofmt; imports are updated in written files.
Comments associated with moved declarations travel with them.

Usage:
  sflit <command> [flags] [args]

Commands:
  move      Move declarations from source to sink (deletes them from source)
  copy      Copy declarations into a sink in a DIFFERENT directory
  analyze   Print a read-only structural map of a file or package (split planning)
  plan      Apply N splits from one source in one atomic commit (JSON plan)
  schema    Print the JSON tool definition with examples (for agent integration)
  version   Print version information
  help      Print this message

Run 'sflit <command> -h' for a command's flags.

Concurrency:
  Safe to fan out N concurrent invocations on the same files with no external
  coordination. Each run hashes source and sink at parse and verifies them
  under a short per-file lock at commit; a conflicting write (sflit or any
  other tool) triggers a re-run against the fresh content, up to -retries
  times (default %d). Sidecar lock files (.<name>.sflit.lock) are removed on
  release; on windows they are left behind (safe to ignore).

Exit codes:
  0  Success
  1  Operation error (collision, package mismatch, same-directory copy,
     build-constraint mismatch, generated/cgo/dot-import file, parse error,
     no matches, write error, conflict retries exhausted)
  2  Usage error (invalid flags, missing required arguments, bad plan shape)
`, defaultRetries)

func printHelp(w io.Writer) {
	_, _ = io.WriteString(w, topLevelHelp)
}

var splitFlagsHelp = fmt.Sprintf(`Flags:
  -source    string  Source Go file (required)
  -sink      string  Destination Go file; created if absent, re-rendered if
                     present (required)
  -regex     string  Regex matched against declaration names
  -receiver  string  Receiver type name
  -retries   int     Max re-runs after a concurrent-write conflict
                     (default: %d; 0 or negative uses the default — retry
                     cannot be disabled). Fanning out more than ~%d concurrent
                     movers on one file needs -retries >= N.
  -json              Print structured JSON result to stdout
  -debug             Print debug logs to stderr
  -dry-run           Validate and preview the split (which decls the sink gets,
                     how many remain) without writing. Add -json for the
                     preview as JSON.

Selection rules:
  -regex R              Any top-level decl whose name matches R — funcs,
                        methods (matched by method name only, any receiver),
                        vars, consts, types. Grouped var/const/type blocks are
                        narrowed — matching specs travel, siblings stay behind.
  -receiver T           Type T if present and all its methods.
  -receiver T -regex R  Only methods of T matching R (type stays).

At least one of -regex or -receiver is required.

Blocked splits (move and copy alike):
  - init functions; narrowing an iota const block or a block with implicit
    expressions; narrowing a multi-name var/const spec without one-to-one
    values; generated, cgo (import "C"), and dot-import files; build-constraint
    mismatch; //go:embed / //go:linkname into a different directory; and splits
    into a different directory that strand a cross-file reference. See the
    schema command for the full list.`, defaultRetries, defaultRetries)

func splitUsage(w io.Writer, verb string) {
	switch verb {
	case "move":
		_, _ = io.WriteString(w, "sflit move - move declarations from source to sink\n\n")
		_, _ = io.WriteString(
			w,
			"Usage:\n  sflit move -source <file> -sink <file> (-regex R | -receiver T [-regex R]) [flags]\n\n",
		)
		_, _ = io.WriteString(
			w,
			"Move deletes the matched declarations from source after writing the sink.\n\n",
		)
	case "copy":
		_, _ = io.WriteString(w, "sflit copy - copy declarations into a sink in a different directory\n\n")
		_, _ = io.WriteString(
			w,
			"Usage:\n  sflit copy -source <file> -sink <file> (-regex R | -receiver T [-regex R]) [flags]\n\n",
		)
		_, _ = io.WriteString(
			w,
			"Copy keeps the declarations in source, so the sink MUST be in a different\ndirectory (a different package); a same-directory copy is rejected because it\nwould duplicate the declarations. Use move for a same-directory split.\n\n",
		)
	}
	_, _ = io.WriteString(w, splitFlagsHelp)
	_, _ = io.WriteString(w, "\n")
}

func analyzeUsage(w io.Writer) {
	_, _ = io.WriteString(w, `sflit analyze - read-only structural map for split planning (ADR-0003)

Usage:
  sflit analyze <file.go|dir> [-json]

Prints a go-api-style Markdown map to stdout and exits. Read-only: no locks, no
commit, AST only. One line per top-level declaration (exported AND unexported)
carrying its @start,end line span, the package-level names it references
(refs:, the cohesion signal for clustering), and the imports it uses (uses:,
advisory). Followed by a Receivers list, a Constraints list of move-blocking
hazards (iota const blocks, init functions, file build constraints), and a
Cycles list of mutually-recursive declarations.

A directory target is package mode: one map over the package's non-test .go
files (test files excluded; a directory holding more than one package is a
usage error), with declarations grouped under per-file ### subsections and
refs: resolved package-wide. A single .go file is single-file mode.

Flags:
  -json   Emit the same map as machine-readable JSON — declarations with their
          exact declKeys, receivers, constraints, and cycles — so tooling can
          build a plan without hand-transcribing names.
`)
}

func planUsage(w io.Writer) {
	_, _ = fmt.Fprintf(w, `sflit plan - apply N splits from one source in one atomic commit (ADR-0002)

Usage:
  sflit plan <file.json>   (or: sflit plan -   to read the plan from stdin)

Read a JSON plan and apply every split from one source in a single process,
committing all sinks plus the rewritten source as one atomic N+1-file write.
All selections are validated disjoint before anything is written, so a
half-applied split cannot exist on disk.

Flags:
  -json      Print structured JSON result to stdout
  -debug     Print debug logs to stderr
  -dry-run   Validate, resolve, and preview the whole plan (matched per sink,
             declarations remaining) without writing anything — the safe check
             before the atomic commit. Add -json for the preview as JSON.
  -retries   int  Max re-runs after a concurrent-write conflict (default: %d)

Plan format (strict JSON; unknown fields are rejected with exit 2):
  {
    "source": "app.go",
    "move": true,
    "splits": [
      { "sink": "keys.go",   "regex": "^key|^defaultKeyMap$" },
      { "sink": "view.go",   "receiver": "App", "regex": "^View$|^render" },
      { "sink": "stream.go", "receiver": "StreamState" },
      { "sink": "io.go",     "keys": ["readConfig", "App.flush"],
        "header": "io.go — config load + flush" }
    ]
  }

Each entry uses exactly one selector form: regex, receiver (optionally with
regex), or keys (the explicit declKeys 'sflit analyze' emits). Selections must
be disjoint, every sink must be unique, and no sink may be the source.
`, defaultRetries)
}
