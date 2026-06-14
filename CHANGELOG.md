# Changelog

All notable changes to sflit are documented here.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- `sflit -analyze <dir>` package (directory) mode (ADR-0003). A directory
  target now renders one structural map over the package's non-test `.go`
  files instead of a usage error. Declarations are grouped under a per-file
  `### <file>` subsection (keeping their `file,` prefix), `refs:` resolve
  package-wide so cross-file cohesion edges and cycles surface, and each
  `Constraints` entry names the file that carries it. Test files are excluded;
  a directory holding more than one package is a usage error (exit 2). `-json`
  adds a `file` field to each declaration and constraint, with top-level
  `file` set to the analyzed directory. Single-`.go`-file mode is unchanged.

### Fixed

- A broken stdout pipe or encode failure while writing `-json` output is no
  longer swallowed: both the success (`Result`/`PlanResult`) and failure
  (error object) JSON paths now surface the encode error on stderr and exit
  non-zero instead of reporting success.

### Added

- Structured JSON errors on failure with `-json`. A failed run now prints a
  `{"error", "kind", "attempts"}` object to stdout (previously only a
  plain-text line went to stderr), so a JSON consumer gets a parseable
  failure with the same `attempts` field as the success payload. `kind` is one
  of `usage` (invalid invocation/plan shape, exit 2), `no_match` (the
  selection matched nothing, exit 1), `conflict` (a concurrent write exhausted
  `-retries`, exit 1), or `failed` (any other operation error, exit 1). Exit
  codes are unchanged. Malformed command-line arguments rejected before the
  run starts still report on stderr. The taxonomy is documented in `-h` and
  `--tool-schema` (a top-level `json_errors` section) and golden-pinned.
- `sflit -plan <file.json>` (or `-plan -` to read from stdin): batch mode
  (ADR-0002). Applies N splits from one source in a single process and
  commits every sink plus the rewritten source as one atomic N+1-file write,
  collapsing an orchestrator's whole decomposition to one tool round trip.
  The JSON plan has a single `source`, a plan-level `move` flag, and an
  ordered `splits` array; each entry is `{sink, <selector>}` where the
  selector is exactly one of `regex`, `receiver` (optionally narrowed with
  `regex`), or `keys` — an explicit `declKeys` list (`Foo`, `T.Foo`,
  `type T`, `var X`, `const X`) consumed verbatim from `-analyze`'s map, with
  a sharp "unknown key" error when a name is stale. All selections are
  validated disjoint, all sinks unique, and no sink the source, before
  anything is written — overlaps, duplicate sinks, and `sink == source` are
  one structured usage error (exit 2); per-entry validation errors are
  attributed as `plan entry N (sink <path>): <message>`. Decoding is strict
  (unknown fields and trailing data are exit-2 errors; no `version` field).
  The whole plan is one optimistic transaction, retried on conflict like a
  single-shot run. `-plan` is mutually exclusive with
  `-source`/`-sink`/`-regex`/`-receiver`/`-move`. Documented in `--tool-schema`
  (a top-level `plan` section) and `-h`.
- A cross-package stranded-reference check for plans: two sinks in one
  destination package referencing each other are allowed (they land
  together), while a declaration moved to a different package than a name it
  references is rejected — the cross-entry generalisation of the single-shot
  file-local check.
- `sflit -analyze <file.go>`: a read-only structural map of a Go file for
  LLM split planning (ADR-0003). Prints a dense go-api-style Markdown map to
  stdout — one line per top-level declaration (exported and unexported) with
  its `@start,end` line span, the package-level names it references
  (`refs:`), and the imports it uses (`uses:`) — followed by a Receivers
  list, a Constraints list of move-blocking hazards (iota const blocks,
  init functions, file build constraints), and a Cycles list of
  mutually-recursive declarations. AST-only: no locks, no commit, no
  `go/types`. Signatures round-trip to sflit's selector keys. `refs`/`uses`
  are resolved syntactically and carry the same file-local false-edge caveat
  as the stranded-refs check. Single `.go` file only for now;
  directory/package mode is planned. Documented in `--tool-schema`.
- `sflit -analyze <file.go> -json`: the same structural map as
  machine-readable JSON (`{file, package, lines, declarations:[{key, kind,
  name, receiver?, start, end, exported, refs, uses}], receivers,
  constraints, cycles}`). Each declaration's `key` is byte-identical to the
  `declKeys` the plan's `keys` selector consumes, so tooling can pipe
  `analyze -json` straight into a `-plan` without hand-transcribing names
  from the Markdown. Read-only, same single-file scope and exit codes as the
  Markdown form.
- `sflit -plan <file.json> -dry-run`: validate, resolve, and render the whole
  plan and print its preview — which declarations each sink would receive and
  how many would remain in the source — without writing any file. Add `-json`
  for the preview as the structured result shape; without it, a concise
  human-readable summary. `-dry-run` requires `-plan` (it has no single-shot
  meaning) and is the safe check before the atomic commit.
- Plan entries accept an optional `header` string: when the sink is newly
  created it becomes a one-line file comment (`// <header>`) before the
  `package` clause; ignored when the sink already exists, so existing file
  headers are left untouched.
- A same-directory split with `move:false` is now rejected up front with a
  targeted hint naming the offending sink and pointing at `"move": true`,
  instead of the generic per-entry same-directory-copy rejection. `move` is
  never silently inferred — that would turn an omitted flag into a
  destructive delete.

### Changed

- Plan per-entry error messages now number entries from 1 (`plan entry 1
  (sink …)`) instead of 0, matching how a human reads a plan's `splits` list.
- Optimistic concurrency for parallel invocations: it is safe to fan out N
  concurrent runs on the same files with no external coordination. Each run
  records SHA-256 pre-image snapshots at parse, verifies them under a short
  per-file lock at commit, and re-runs against fresh content on conflict —
  bounded by the new `-retries` flag (default 16). See ADR-0001.
- Sidecar lock files (`.<name>.sflit.lock`) are removed on release on unix;
  on windows they are left behind (best-effort platform) and are safe to
  ignore.
- `-json` output (and the library `Result`) includes `attempts`: how many
  pipeline attempts the run took. `1` means no commit-time conflict;
  higher values mean concurrent writers forced re-runs — observability
  for orchestrators fanning out parallel invocations (ADR-0001).
- Splits into a different directory (a different package) are now rejected
  when they would tear package-internal references apart: a moved
  declaration referencing a top-level name that stays behind in the source
  file, or — on move — a remaining declaration referencing a name that
  moves away. Previously sflit wrote files that did not compile. The check
  is file-local; references involving sibling files of the source package
  are not seen.
- Splits into a sink that imports a different path under an alias the
  source also uses are now rejected; the carried named import would have
  declared the alias twice and the sink would not compile.
- A new sink now inherits the source's explicit `//go:build` lines instead
  of being rejected, so splitting a build-constrained file (e.g. carving
  declarations out of a `//go:build linux` file into a brand-new sink) just
  works; the rendered sink carries the constraint lines. An existing sink
  still must already carry identical lines. Additionally, filename-implied
  constraints (`_GOOS`/`_GOARCH`/`_test` suffixes) are now validated on both
  filenames — the sink cannot be renamed — so moving from `foo_linux.go`
  into `bar.go` is rejected for new and existing sinks alike, closing a
  previously silent hole where a name-derived constraint was ignored.

### Changed

- Help text, tool schema, and docs reworked around the canonical vocabulary:
  sflit is a declaration mover (split and merge are its two directions),
  partially selected grouped blocks are *narrowed*, and a move back is a
  *reversal*. Wording only; no behavior change.

### Fixed

- The commit atom and its lock now operate on the symlink-resolved real path,
  not the spelled path. Snapshot paths are canonicalized at parse time
  (`canonicalPath`: longest existing ancestor resolved via
  `filepath.EvalSymlinks`, the not-yet-existing remainder appended), so two
  symlink spellings of one target — whether the file itself or a parent
  directory is the symlink — take one lock and write the same inode instead of
  racing for distinct locks, and a rename now writes *through* a symlinked sink
  to its real inode rather than replacing the link with a regular file.
  Hard-link aliases (one inode, two paths) remain a documented out-of-scope
  limitation. `pathFoldKey` shares the same resolver.
- Import-collision validation now covers unaliased imports, closing four
  holes that wrote broken or miscompiled sinks. The alias-only check missed:
  a sink `import "fmt"` colliding with a source `import fmt "other/path"`
  (redeclaration); a source `import "fmt"` whose use silently rebinds to a
  sink alias `fmt "other/path"` (wrong package); a moved `func fmt` shadowing
  a sink's unaliased `import "fmt"` (goimports prunes it, exit 0 with a broken
  sink); and the mirror, a sink decl shadowing the moved code's unaliased
  import. The local name of an unaliased import is guessed from its path
  (goimports' heuristic), so the check can over-reject when a package's name
  differs from its path base — escape hatch: add an explicit alias. One
  `importBindings` predicate now drives validation, import carrying
  (`carryNamedImports`), and `analyze`'s import-local set.
- Lock ordering and the not-yet-existing path-identity guards are now
  Unicode-normalization aware (`golang.org/x/text/unicode/norm`). On
  normalization-insensitive volumes (macOS APFS) the NFC and NFD spellings of
  one accented filename (e.g. `café.go`) name the same inode but compared
  unequal under the previous case-only fold: two concurrent runs could lock
  the same files in opposite orders and deadlock in untimed flock, and two
  new sinks spelled NFC vs NFD could slip past the duplicate-write guard and
  clobber one inode at commit. A single `foldKey` (NFC-normalize then
  case-fold) now drives the lock-sort key, the `lockAll` dedup probe, and
  `pathFoldKey` (`sameFile`/`checkInvariants`/`dirIdentity`).
- A plan entry's `header` is rejected as a usage error (exit 2) when it
  contains a newline, with the entry attributed (`plan entry N (sink <path>):
  header must be a single line`). Previously a multi-line header rendered as
  one `//`-prefixed line followed by bare uncompilable text and failed late
  and opaquely inside `imports.Process`, aborting the whole atomic plan with
  exit 1 and no indication the header was at fault.
- `sflit -analyze -json <file.go>` now accepts `-json` before the target, not
  only after it, and `sflit -analyze -json` with the file omitted is a usage
  error (exit 2) instead of a misleading "no such file: -json" operation
  error — the flag is no longer swallowed as the filename.
- `--tool-schema` now documents the `-debug` flag (it was missing) and shows
  the `attempts` field in its example outputs; the documented `retries`
  default is tied to the implementation constant instead of duplicating it.
- Lock acquisition order is canonicalized to prevent deadlock between
  concurrent runs; collision keys handle parenthesized receivers.
- A doc comment on a spec split out of a grouped `var`/`const`/`type` block
  now prints above the keyword in the sink. Previously the keyword rendered
  on its own line with the comment wedged between keyword and spec —
  syntactically valid but not gofmt-stable, and the doc comment was demoted
  to a floating comment.
- Named imports (`f "fmt"`) now travel with moved declarations. goimports
  cannot infer an alias from the identifier, so a split into a directory with
  no sibling files previously wrote a sink that referenced the alias without
  importing it and did not compile.
- Copy mode no longer creates or locks a sidecar next to the source, so
  copying out of read-only trees (Go module cache, 0555 checkouts) works
  and source directories see no transient lock dotfiles. The source
  pre-image is still verified at commit (ADR-0001 Amendment 2).
- A source import alias colliding with a sink package-level declaration —
  in either direction — is rejected before writing. Previously sflit
  exited 0 and wrote a sink that did not compile (goimports pruned the
  carried import as shadowed) or silently rebound the name.
- Generated-file detection follows the official line-anchored convention
  (`go/ast.IsGenerated`) on the already-parsed AST: markers below line 20
  are now honored, mid-sentence mentions no longer false-positive, and the
  check cannot race a concurrent writer by re-reading the file from disk.
- Moving declarations into an existing cgo sink is rejected (`import "C"`
  and its preamble are file-sensitive); previously only cgo sources were.
- Lock acquisition order is case-folded, so concurrent runs spelling the
  same files with different case cannot AB-BA deadlock on case-insensitive
  filesystems (macOS, Windows); case-aliased spellings of one file dedup
  by file identity instead of by string.
- Sidecar lock files are created mode 0644 instead of 0600, so a sidecar
  left behind by a crashed run does not lock other users out of the file.
- A failed run removes the directories it created for a new sink instead
  of leaving an empty package-less directory behind.
- Source and sink naming the same file — exactly (`-source a.go -sink a.go`)
  or via a case-aliased spelling (`A.go` on macOS/Windows) — is rejected in
  both modes. Previously a move whose selection escaped the collision check
  (blank-identifier declarations like `var _ io.Reader = …`) exited 0 and
  silently deleted the declaration: the rewritten source overwrote the
  just-committed sink.
- The same-directory copy guard compares directories by file identity, not
  by path bytes, so a case-aliased directory spelling (`PKG/` vs `pkg/`)
  can no longer slip a duplicate declaration into the package; the same
  identity test keeps same-directory moves classified correctly.
- A failure inside the commit window (chmod or rename) releases the file
  locks before rolling back created directories; previously the sidecar
  still inside the new sink directory made the rollback stop, orphaning
  the directory tree the run had created.
- A commit-window failure after the sink was already renamed into place
  now always names the committed sink in the error, including the chmod
  step between the two renames; previously that path returned the bare
  chmod error and a degraded move (decls duplicated in both files) gave
  no recovery breadcrumb.
- Directories created before a failed `MkdirAll` (disk full, permission
  change mid-walk) are rolled back; previously that one staging failure
  path skipped the rollback and leaked the partial tree.
- A concurrent run's conflict rollback deleting a freshly shared sink
  directory between another run's `MkdirAll` and temp creation now
  classifies as a conflict and is retried; previously it surfaced as a
  hard exit 1, breaking fan-out-without-coordination for new-directory
  sinks.
- Help and tool schema document that cgo files are rejected as source or
  as existing sink; the prose previously claimed the cgo rule was
  source-only while the code rejected sinks too.
- A `chmod` racing the commit window is preserved: the committed file's
  mode is sampled under the lock, not before it.
- `SemEqual` (the test oracle) now detects a dropped or added doc comment
  on a grouped `var`/`const`/`type` block; previously group-level docs
  were invisible to the comparison.

## [0.5.0] - 2026-06-10

### Changed

- **Breaking:** `--tool-schema` output renames `blocked_moves` to
  `blocked_splits`.

### Fixed

- Semantic guards (init functions, iota blocks, multi-name specs) now apply
  to copy mode as well, not just move.
- Same-directory copy is rejected before writing: the source keeps the
  declarations, so the package would gain duplicate names and stop
  compiling.
- Extraction no longer steals comments owned by neighboring declarations.

### Added

- goreleaser release pipeline and govulncheck in CI; Renovate for
  dependency updates.

## [0.4.0] - 2026-04-26

### Added

- Blocked splits — operations rejected before any write because they could
  silently change semantics or produce invalid Go:
  - `init` functions (moving may change package initialization order;
    copying duplicates init so it runs twice).
  - Narrowing of const blocks with iota or implicit expressions.
  - Partial selection of multi-name var/const specs unless each name has a
    corresponding explicit value.
  - Generated sources, cgo files, dot-import files, and build-constraint
    mismatches between source and sink.
- Blank-identifier declarations (e.g. interface assertions) do not collide
  with each other.

### Fixed

- iota const block detection.

## [0.3.0] - 2026-04-26

### Fixed

- Doc comments, in-body comments, and iota chains are preserved across
  moves.

## [0.2.1] - 2026-04-25

Earliest tagged release. The fixes below came out of the first field test:
moving a 1208-line file into 11 files (see
[docs/splitting-a-real-file.md](docs/splitting-a-real-file.md)).

### Changed

- **Breaking:** `-regex` matches any top-level declaration by name — funcs,
  methods (by method name, any receiver), vars, consts, and types.
  Previously methods and top-level vars were silently skipped, and selecting
  free functions plus methods required two invocations. Grouped
  var/const/type blocks are narrowed spec-by-spec; multi-name specs
  (`var a, b = 1, 2`) name-by-name.

### Fixed

- Trailing orphan comments after the last moved declaration travel with it
  instead of being stranded in the source.

[Unreleased]: https://github.com/veggiemonk/sflit/compare/v0.5.0...HEAD
[0.5.0]: https://github.com/veggiemonk/sflit/compare/v0.4.0...v0.5.0
[0.4.0]: https://github.com/veggiemonk/sflit/compare/v0.3.0...v0.4.0
[0.3.0]: https://github.com/veggiemonk/sflit/compare/v0.2.1...v0.3.0
[0.2.1]: https://github.com/veggiemonk/sflit/releases/tag/v0.2.1
