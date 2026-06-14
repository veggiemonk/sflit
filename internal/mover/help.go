package mover

import (
	"fmt"
	"io"
)

var helpText = fmt.Sprintf(`sflit - moves Go declarations between files

Moves or copies top-level Go declarations between files through the AST,
and refuses any operation that could change what the program means.
Files are re-parsed and reprinted through gofmt; imports are updated in written files.

Usage:
  sflit -source <file> -sink <file> [flags]

Flags:
  -source    string  Source Go file (required)
  -sink      string  Destination Go file; created if absent, re-rendered if present (required)
  -regex     string  Regex matched against declaration names
  -receiver  string  Receiver type name
  -move              Delete matched decls from source after writing (default: copy)
  -retries   int     Max re-runs after a concurrent-write conflict
                     (default: %d; 0 or negative uses the default — retry
                     cannot be disabled). Fanning out more than ~%d
                     concurrent movers on one file needs -retries >= N.
  -json              Print structured JSON result to stdout
  -debug             Print debug logs to stderr
  -dry-run           Plan mode only: validate a -plan and print the preview
                     (which decls each sink gets, how many remain) without
                     writing. Add -json for the preview as JSON.

Selection rules:
  -regex R              Any top-level decl whose name matches R — funcs,
                        methods (matched by method name only, any receiver),
                        vars, consts, types. Grouped var/const/type blocks
                        are narrowed — matching specs travel, siblings
                        stay behind.
  -receiver T           Type T if present and all its methods (copy by default; move with -move).
  -receiver T -regex R  Only methods of T matching R (type stays).

At least one of -regex or -receiver is required.

Blocked splits (copy and move alike):
  - init functions are rejected: moving them may change package
    initialization order, and copying duplicates init so it runs twice.
  - Narrowing a const block with iota or implicit expressions is blocked;
    select the whole block or refactor the constants manually first.
  - Narrowing a multi-name var/const spec is blocked unless each name has
    a corresponding explicit value.
  - Generated files are rejected, as source or as existing sink: generated
    files should be changed at the generator source.
  - Build constraints must match. A new sink inherits the source's explicit
    //go:build lines (so splitting a constrained file just works); an existing
    sink must already carry identical lines. Filename-implied constraints
    (_GOOS/_GOARCH/_test suffixes) must match on both filenames — the sink
    cannot be renamed — so foo_linux.go into bar.go is rejected either way.
  - Files using cgo import "C" are rejected, as source or as existing
    sink: import "C" and its preamble are file-sensitive.
  - Dot imports are rejected in both source and sink: they obscure
    dependencies and defeat collision detection.
  - Declarations carrying //go:embed or //go:linkname cannot move or copy
    into a different directory: embed patterns are directory-relative and
    linkname binds a symbol of the source package. Same-directory moves
    carry the directive's required blank import (_ "embed" / _ "unsafe")
    into the sink.
  - Copying (without -move) into a sink in the source's own directory is
    rejected: the source keeps the declarations, so the package would gain
    duplicates and stop compiling. Use -move, or copy into a different
    directory.
  - Splits into a different directory (a different package) are rejected
    when a moved declaration references a top-level name that stays behind
    in the source file, or a remaining declaration references a name that
    moves away: either file would stop compiling. Move the declarations
    together or refactor first. (File-local check: references involving
    sibling files of the source are not seen.)
  - Splits are rejected when an import binds a name that collides on the
    other side: source and sink importing different paths under the same
    local name, an import whose name a package-level declaration shadows,
    or a moved declaration whose name shadows a sink import. The local
    name of an unaliased import is guessed from its path (goimports'
    heuristic: base element, minus a trailing version and a "go-" prefix),
    so the check can over-reject when a package's name differs from its
    path base (e.g. two distinct paths whose base is "template"). Add an
    explicit alias to one of the imports to disambiguate.

Concurrency:
  Safe to fan out N concurrent invocations on the same files with no
  external coordination. Each run hashes source and sink at parse and
  verifies them under a short per-file lock at commit; if another writer
  (sflit or not) changed a file in between, the run re-runs against the
  fresh content, up to -retries times. Sidecar lock files
  (.<name>.sflit.lock) are removed on release; on windows they are left
  behind (best-effort platform) and are safe to ignore.

Comments:
  Comments associated with moved declarations travel with them, including
  doc comments, //go: directives, free-floating lead comments, in-body
  comments, inline spec/statement comments, and trailing orphan comments
  when the matched declaration is at the end of the file.

Examples:
  # Split a file: move declarations matching a regex into a new file
  sflit -source big.go -regex '^Filter' -sink filter.go -move

  # Copy declarations into another directory
  # (copying within the same directory would duplicate them; use -move)
  sflit -source big.go -regex '^Filter' -sink otherpkg/filter.go

  # Move a type and all its methods
  sflit -source big.go -receiver MyStruct -sink my_struct.go -move

  # Move specific methods
  sflit -source big.go -receiver MyStruct -regex '^Filter' -sink my_struct_filter.go -move

  # Reversal: moved a declaration and regret it? Swap source and sink to move it back
  sflit -source small.go -regex '^Filter' -sink big.go -move

Analyze (read-only structural map for split planning):
  sflit -analyze <file.go|dir>
      Print a go-api-style Markdown map to stdout and exit. Read-only: no
      locks, no commit, AST only. One line per top-level declaration
      (exported AND unexported) carrying its @start,end line span, the
      package-level names it references (refs:, the cohesion signal for
      clustering), and the imports it uses (uses:, advisory). Followed by a
      Receivers list, a Constraints list of move-blocking hazards (iota const
      blocks, init functions, file build constraints), and a Cycles list of
      mutually-recursive declarations. Every signature round-trips to a
      selector key (strip receiver *, drop params), so the map's lines name
      the declarations directly. refs/uses are resolved syntactically (no
      type checker): a shadowing local can mis-edge, and only bare names and
      receiver-self method calls resolve, so cross-type method cycles may be
      under-reported. They inform clustering, not correctness.

      A directory target is package mode: one map over the package's non-test
      .go files (test files are excluded; a directory holding more than one
      package is a usage error). Declarations are grouped under a per-file
      ### subsection and keep their file prefix, so refs: resolve package-wide
      and each constraint names the file that carries it. A single .go file
      is single-file mode (no subsections, one file in the header).

      Add -json (sflit -analyze <file.go|dir> -json) for the same map as
      machine-readable JSON — declarations with their exact declKeys,
      receivers, constraints, and cycles — so tooling can build a -plan
      without hand-transcribing names from the Markdown. In package mode each
      declaration and constraint carries a "file" field; top-level "file" is
      the analyzed directory.

Batch plan (apply N splits from one source in one atomic commit):
  sflit -plan <file.json>   (or: sflit -plan -   to read from stdin)
      Read a JSON plan and apply every split from one source in a single
      process, committing all sinks plus the rewritten source as one
      atomic N+1-file write. All selections are validated disjoint before
      anything is written, so a half-applied split cannot exist on disk.
      -plan is mutually exclusive with -source/-sink/-regex/-receiver/-move;
      -retries/-json/-debug still apply (they describe the run, not the plan).
      Add -dry-run to validate and preview the whole plan (matched per sink,
      declarations remaining) without writing anything — the safe check
      before the atomic commit.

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

      Each entry uses exactly one selector form: regex, receiver (optionally
      with regex), or keys. The keys form takes an explicit list of declKeys
      exactly as 'sflit -analyze' emits them (Foo, T.Foo, type T, var X,
      const X) — the precise round-trip selector, with an exact "unknown key"
      error when a name is stale. The optional "header" becomes a one-line
      file comment on a newly-created sink (ignored if the sink already
      exists). Selections must be disjoint, every sink must be unique, and no
      sink may be the source; violations are one structured usage error
      (exit 2). Per-entry errors are attributed as
      "plan entry N (sink <path>): <message>" (entries numbered from 1).

Other:
  -v, -version, --version  Print version information
  --tool-schema  Print JSON tool definition with examples (for agent integration)

Exit codes:
  0  Success
  1  Operation error (collision, package mismatch, same-directory copy,
     build-constraint mismatch, generated/cgo/dot-import file, parse error,
     no matches, write error, conflict retries exhausted)
  2  Flag/usage error (invalid flags or missing required arguments)

JSON failures:
  With -json, a failed run prints a structured error object to stdout
  (instead of only a stderr line) so a JSON consumer gets a parseable
  failure: {"error": <message>, "kind": <kind>, "attempts": <n>}. The
  exit code is unchanged. "kind" is one of:
    usage     invalid invocation or plan shape (exit 2)
    no_match  the selection matched no declarations (exit 1)
    conflict  a concurrent write changed a file, -retries exhausted (exit 1)
    failed    any other operation error (collision, blocked split,
              build-constraint mismatch, parse/render/I/O error) (exit 1)
  "attempts" is the pipeline attempt count (0 if the run never started).
  Malformed command-line arguments rejected before the run starts (unknown
  flags, stray positionals) still report on stderr.
`, defaultRetries, defaultRetries)

func printHelp(w io.Writer) {
	_, _ = io.WriteString(w, helpText)
}
