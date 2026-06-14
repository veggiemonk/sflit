# TODO

Deferred-work ledger. Items ordered by priority — top is next. When work cannot be completed (out of scope, blocked, needs a decision, deferred improvement), append an entry here. Never silently drop incomplete work.

When an entry is fully resolved, **delete it** — do not leave it struck-through or marked RESOLVED. This file tracks only open work; git history and `CHANGELOG.md` hold the record of what shipped. If an entry is only partly resolved, trim it to the work that remains.

Entry format:

```
## <title>
- **Kind:** out of scope, blocked, needs a decision or deferred improvement.
- **Context:** what / where
- **Why deferred:** reason
- **Acceptance:** how we'll know it's done
```

---

## `analyze` package (directory) mode

- **Kind:** deferred improvement (single-file mode shipped 2026-06-13).
- **Context:** ADR-0003 specifies `-analyze <target>` accepts a `.go` file **or** a directory/package; the per-line file prefix (`<file>, <sig> …`) already generalises both modes. Shipped this session: single-file mode only (`internal/mover/analyze.go`, `cycles.go`). A directory target currently returns a usage error ("package (directory) mode is not yet implemented"). Help and `--tool-schema` document the single-file scope.
- **Why deferred:** single-file was the worked example and the lower-risk win; the handoff sanctioned single-file-first. Package mode has real design forks that deserve care, not slipping in: (1) **cross-file `refs:`** — the current resolver is `ast.Object`-based and file-local (parser resolves idents only within their own file), so package-mode cohesion edges between files would be **missed**; package mode needs a package-wide name set (the ADR's literal "match against the package-level name set" approach) instead of / in addition to the Obj walk. (2) **which files** — `_test.go` inclusion, multiple package names in one dir (`foo` vs `foo_test`, or a stray `package main`), parse-error tolerance. (3) **per-file build constraints** — the ADR's `build  probeLinux @1100` example is package-shaped (a decl is constrained via *its file*); single-file mode reports the file-level constraint once, package mode must attribute constraints per originating file/decl. (4) **header summary differs** (ADR §Consequences "two output modes to keep coherent") and large packages produce large maps (ADR revisit trigger: a scope/filter by file/receiver/exported-ness). (5) **`nodeID` uniqueness** — the cycle graph (`buildCyclesJSON`/`cyclesSection`) keys on `nodeID`, unique within one file but not across a package; package mode must guard two decls sharing a `nodeID` or it will misattribute cycle members (the shared `collectDeclFacts` walk carries `nodeID` first-class but does not yet enforce uniqueness).
- **Acceptance:** `-analyze ./pkg` parses the package's files, renders one map with the file prefix load-bearing, resolves `refs:` package-wide, attributes build constraints per file, the header summary covers the package, help/schema/CHANGELOG document package mode, and golden + testscript coverage exists (a before/after-split diff stays a cheap correctness check).

## Wire CHANGELOG.md into the release workflow

- **Kind:** deferred improvement (decided).
- **Context:** `CHANGELOG.md` exists (Keep-a-Changelog, populated retroactively v0.2.1–v0.5.0 + Unreleased). The release pipeline (goreleaser) does not yet consume it or enforce that tagged releases promote the Unreleased section.
- **Decision (2026-06-12):** promote-first flow. A release script/make target verifies Unreleased is non-empty, promotes it to `vX.Y.Z — date`, commits, tags. CI extracts that version's section and passes it to goreleaser via `--release-notes` (commit-based changelog generation disabled); a CI guard fails the release when the tagged version has no CHANGELOG heading. CHANGELOG.md is the single source of truth.
- **Acceptance:** tagging a release promotes the Unreleased section to that version heading, and the release notes are generated from it.

## `injectFileHeader` silently drops the header when no package clause is found

- **Kind:** deferred improvement (LOW; cosmetic sibling of the `stripPackageClause` fix landed 2026-06-14).
- **Context:** `injectFileHeader` (`internal/mover/render.go`) returns the bytes unchanged when `bytes.Contains(b, "package ")` is false, so a file header silently vanishes on the impossible branch. `stripPackageClause` (same file) was just changed to return an error on the equivalent "no package clause" / "no terminating newline" branches rather than dropping content; `injectFileHeader` should fail loud the same way for consistency.
- **Why deferred:** `printNode` always emits a package clause for a valid `*ast.File`, so the branch is unreachable in practice and the loss is a missing comment, not lost code — lower stakes than the `stripPackageClause` content-drop. Scoped out of the 2026-06-14 HIGH-fix pass to keep it tight.
- **Acceptance:** `injectFileHeader` returns `([]byte, error)` (or `renderSink` detects and errors), the error propagates up `renderSink`, the single caller is updated, and a red test pins the loud failure.

## `pathFoldKey` climbs ancestors with O(depth²) `EvalSymlinks` calls

- **Kind:** deferred improvement (perf, LOW/MED).
- **Context:** `pathFoldKey` (`internal/mover/paths.go`) finds the longest existing ancestor by calling `filepath.EvalSymlinks` on the full path, then the parent, then the grandparent, etc. Each `EvalSymlinks` itself walks the whole prefix, so a path N components deep does ~O(N²) stat work. Called per path-identity guard (`sameFile`, `checkInvariants`, `dirIdentity`), i.e. per plan entry.
- **Why deferred:** correctness-neutral; only bites very deep paths or large plans. Out of scope for the 2026-06-14 cleanup.
- **Acceptance:** longest-existing-ancestor resolution is linear in path depth (e.g. descend from a known-existing root, or resolve once and trim), with the existing fold-key contract and `pathFoldKey` tests unchanged.

## Triplicated "blocked splits" / analyze prose across schema.go, help.go, analyze.go

- **Kind:** deferred improvement (DRY, LOW).
- **Context:** the blocked-splits rules and analyze description prose are hand-maintained in three places — `--tool-schema` (`schema.go`), `-h` help text (`help.go`), and the analyze doc (`analyze.go`). They must be kept in sync by hand; drift is a latent doc bug. Consider generating the help text from the schema map (single source of truth).
- **Why deferred:** quality-only; not part of the 2026-06-14 mover-cleanup scope.
- **Acceptance:** one authoritative source for the blocked-splits/analyze prose, with `-h`, `--tool-schema`, and the analyze output derived from it; existing help/schema tests stay green.

## FuzzSplit target wiring the existing TypeCheckFiles + declKeys oracles

- **Kind:** deferred improvement (test coverage, MED — cheap, high bug-catching leverage). Split out of the 2026-06 multi-agent review umbrella.
- **Context:** the split pipeline has two correctness oracles already written — `TypeCheckFiles` (the output compiles) and `declKeys`/`SemEqual` (no declaration gained or lost across the split). A `FuzzSplit` target that generates source files + selection criteria and asserts both oracles after a move/copy would exercise the parser/extractor/renderer seams far past the hand-written table tests. Repro/recommendation in the 2026-06 review artifact: `~/.claude/projects/-Users-julien-perso-sflit/d4f94d76-fb73-494f-b478-8a5d428d50f7/tool-results/bvz4m2ki0.txt`.
- **Why deferred:** out of the approved scope for the review's fix batches.
- **Acceptance:** `FuzzSplit` in `internal/mover` drives a move/copy and asserts `TypeCheckFiles` + decl-key conservation on the result; a seed corpus covers the known edge cases (multi-name ValueSpec, embedded directives, build-constrained files); `go test -run=Fuzz -fuzz` finds no falsifying input in a short run.

## Resolve symlinks in the commit atom and lock identity

- **Kind:** deferred improvement (correctness, MED). **Decided 2026-06-12.** Split out of the review umbrella.
- **Context:** only `pathFoldKey` (`paths.go`) canonicalizes via `filepath.EvalSymlinks`; the commit atom and lock still operate on the spelled path (`write.go:116` explicitly notes "Symlink aliases are not resolved"). Two spellings of one symlinked target therefore get distinct locks and can race or clobber.
- **Decision (2026-06-12):** resolve, don't refuse — canonicalize via `filepath.EvalSymlinks` on parent dir + base at plan/lock time so writes, hashes, lock order, and lock identity all use the real path; hard-link aliases stay a documented out-of-scope limitation.
- **Acceptance:** plan/lock time canonicalizes each path; two symlink spellings of one target take the same lock and write the same inode; a red test pins it; hard-link limitation documented.

## JSON error object on `-json` run failure

- **Kind:** deferred improvement (CLI contract, MED). **Decided 2026-06-12.** Split out of the review umbrella.
- **Context:** with `-json`, `mover.go` encodes the result only on success (`enc.Encode(res)` on the return-0 path); a failing run prints a plain-text error and exits 1, so a JSON consumer gets no structured error. (Note `analyze_json.go` already has a `kind` field for analyze output — reuse the taxonomy.)
- **Decision (2026-06-12):** when `-json` is set and the run fails, emit a JSON error object on stdout (`{"error", "kind", "attempts"}`) with the `kind` taxonomy documented in help + tool-schema and golden-pinned.
- **Acceptance:** `-json` failures emit the error object on stdout, the `kind` taxonomy is documented in help/`--tool-schema` and golden-pinned, exit code unchanged.

## `GOOS=windows go build` CI gate

- **Kind:** deferred improvement (CI, LOW/MED). Split out of the review umbrella.
- **Context:** `lock_windows.go` is a separate build-tagged file (`internal/mover`); nothing in `.github/workflows/ci.yml` cross-builds for windows, so a break in the windows lock path ships unnoticed. Plain `go vet` on windows fails on the testscript dep — the gate must be `GOOS=windows go build`, not vet.
- **Why deferred:** out of the approved review scope.
- **Acceptance:** CI runs `GOOS=windows go build ./...` (and other platforms as cheap) and fails on a windows-only compile break.

## Swallowed `enc.Encode` error in `-json` output

- **Kind:** deferred improvement (correctness, LOW). Split out of the review umbrella.
- **Context:** `mover.go:274` and `mover.go:357` discard the encoder error (`_ = enc.Encode(res)`); a broken stdout pipe or encode failure is invisible and the process still exits 0.
- **Why deferred:** narrow; stdout encode rarely fails.
- **Acceptance:** the encode error is checked and surfaced (non-zero exit / stderr); a test pins the failure path (e.g. a failing writer).

## Help to stdout and `-h` exit codes

- **Kind:** deferred improvement (CLI ergonomics, LOW). Split out of the review umbrella.
- **Context:** review flagged that `-h`/help should print to stdout and exit 0 (so `sflit -h | less` works and scripts can capture it), while a usage *error* prints to stderr and exits non-zero. Verify current `help.go` / arg-parsing behavior against that split.
- **Why deferred:** out of the approved review scope.
- **Acceptance:** `-h` → stdout, exit 0; usage error → stderr, exit ≠ 0; a testscript pins both streams and codes.

## Decide `SemEqual` keep-vs-unexport

- **Kind:** needs a decision (LOW). Tail of the 2026-06-12 rename batch (the rest landed; `Plan`→`renderOp`, `Match`/`Extracted` unexported).
- **Context:** `SemEqual` (`semeq.go:35`) is the last deliberately-exported pipeline internal. Its fate hangs on whether a `-verify` CLI feature ships (which would make a public verifier API meaningful); otherwise it should be unexported like its siblings.
- **Acceptance:** either `-verify` is specced and `SemEqual` stays exported as its entry point, or `-verify` is declined and `SemEqual` is unexported.

## `slog.DiscardHandler` / `slices.Equal` micro-cleanups + drop the digest ratchet

- **Kind:** deferred improvement (quality, LOW) + a candidate rejection. Split out of the review umbrella.
- **Context:** three small items from the review artifact (`~/.claude/projects/-Users-julien-perso-sflit/d4f94d76-fb73-494f-b478-8a5d428d50f7/tool-results/bvz4m2ki0.txt`): (a) use `slog.DiscardHandler` / `slices.Equal` where hand-rolled equivalents remain (verify they still exist before acting); (b) the "dropping ratchet" was flagged as redundant with renovate digest pinning — likely a **reject-and-record**, not a fix.
- **Why deferred:** cosmetic / decision-only.
- **Acceptance:** each micro-cleanup either applied or confirmed already done; the ratchet either removed or its retention recorded here with the renovate-overlap reasoning.
