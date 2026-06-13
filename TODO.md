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

## Commit-seam and validation cleanups (2026-06-12 verification review)

- **Kind:** deferred improvement.
- **Context:** confirmed duplications. (1) `lockAll`'s case-alias probe (`internal/mover/write.go`) re-opens the sidecar with flags/mode copy-pasted from `acquireFileLockInfo`, synced only by a nolint comment; a `sidecarAlreadyHeld` helper belongs in `lock.go` (which already hosts `acquireFileLockInfo` for this caller) and flattens the 6-deep probe nesting. (2) `validateImportAliases` Direction A hand-rolls package-level name extraction — a near-verbatim copy of `collisionKeys` that already diverges on blank handling — and Direction B filters methods by sniffing `strings.Contains(k, ".")` on the serialized key format; Direction A should consume `collisionKeys` (behavior-identical, verified) with a structural method filter.
- **Why deferred:** quality-only; out of scope for the verification pass that confirmed them.
- **Acceptance:** one sidecar-open site, one package-level-name rule; full suite green.
- **`analyze` adds more duplications of the same shape (2026-06-13 code review of ADR-0003 impl):** (5) `genDeclValueNames` duplicates the `ValueSpec`-name loop in `collisionKeys` (now `specNameKeys` in `validate.go`, with the same `_` skip) — extract `valueSpecNames`. (6) `constraintsSection`'s build-constraint scan re-walks `file.Comments` calling `isBuildConstraintLine`, mirroring `buildConstraintLinesFromAST` (`edge_cases.go:9`) — analyze additionally needs the comment's *line number*, so either widen that helper to return positions or share the predicate. Fold these into the same consolidation pass.
- **Done (this entry's item 4):** the top-level decl-node walk (`FuncDecl` + non-import `GenDecl` specs) that `collectFacts`, `validateNoStrandedRefs` (forward + reverse), `validateImportAliases`, `buildPlanDest`, and the plan reverse-stranded pass each hand-copied is now one `topLevelNodes(*ast.File) iter.Seq2[token.Token, ast.Node]` in `parse.go` — the token pairs each spec with its enclosing `GenDecl` keyword so callers spell var/const keys without re-deriving the parent.
- **Done (this entry's items 3 + 7):** the named-imports collection loop (`validate.go` ×2 + `render.go`) and `collectFacts`'s import-local-name computation are now one `importBindings(*ast.File)` predicate in `imports.go`, covering aliased and implicit-name (unaliased) imports.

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

## New sink could inherit the source's build constraints instead of rejecting

- **Kind:** deferred improvement (decided: inherit + suffix check).
- **Decision (2026-06-12):** new sinks inherit the source's explicit `//go:build` lines and the rejection branch only fires for existing sinks. Additionally close the pre-existing silent hole: validate filename-implied constraints (`_linux`, `_arm64`, `_test` suffixes) are compatible between source and sink — `foo_linux.go` (no explicit line) → `bar.go` must be rejected, for both new and existing sinks. Behavior change is the backward-compatible direction (rejection → success); help/schema/CHANGELOG updated, golden refreshed.
- **Context:** `validateBuildConstraints` rejects moving from a build-constrained source into a *new* sink ("new sink without matching constraints"), pinned by `TestValidate_NewSinkRejectsBuildConstrainedSource`. But sflit writes the new sink from scratch — it could copy the source's `//go:build` lines into it and proceed, which is almost always what the user wants when splitting a `_linux.go` file.
- **Why deferred:** behavior change to a released rejection; interacts with filename-implied constraints (`_linux.go`, `_test.go` suffixes) which the constraint-line copy would not cover. Surfaced while pinning the branch in the test-improvement batch; the pin records current behavior, not desired behavior.
- **Acceptance:** new sinks receive the source's constraint lines, the rejection branch only fires for existing sinks, filename-implied constraint mismatches are rejected with a red test per direction, help/schema/CHANGELOG updated, golden refreshed.

## Remaining findings from the 2026-06 multi-agent quality review

- **Kind:** deferred improvement (explicitly scoped out of the agreed fix sequence — "only if the user asks / time permits").
- **Context:** the 70-agent review confirmed 65 findings; the four agreed batches (correctness, CLI/write/retries, doc pipeline, glossary sweep) landed on `docs/adr-0001-parallel-editing`. The rest, with repros and per-finding recommendations, live in the review artifact: `~/.claude/projects/-Users-julien-perso-sflit/d4f94d76-fb73-494f-b478-8a5d428d50f7/tool-results/bvz4m2ki0.txt`. Highlights: symlink handling in the commit atom and lock identity (`write.go`), a FuzzSplit target wiring the existing TypeCheckFiles + declKeys oracles, splitting 600-line `validate.go` with sflit itself (declkeys.go + strandedrefs.go), `slog.DiscardHandler`/`slices.Equal` cleanups, help-to-stdout and `-h` exit codes, JSON error payloads for `-json`, copy-mode wasted source render, unexporting pipeline internals (Plan/Match/Extracted/SemEqual), a `GOOS=windows go build` CI gate (vet fails on the testscript dep), dropping ratchet (redundant with renovate digest pinning), THIRD_PARTY notices for the vendored flock code, and the swallowed `enc.Encode` error.
- **Why deferred:** out of the approved scope for this pass.
- **Decisions (2026-06-12):** the three decision-blocked items are settled. (1) **Symlink policy:** resolve, don't refuse — canonicalize via `filepath.EvalSymlinks` on parent dir + base at plan/lock time so writes, hashes, lock order, and lock identity all use the real path; hard-link aliases stay a documented out-of-scope limitation. (2) **JSON error contract:** when `-json` is set and the run fails, emit a JSON error object on stdout (`{"error", "kind", "attempts"}`) with the `kind` taxonomy documented in help + tool-schema and golden-pinned. (3) **Renames:** both — **done 2026-06-12** on `docs/adr-0001-parallel-editing`: `Plan` → `renderOp` (plan.go → renderop.go), `internal/splitter` → `internal/mover` (splitter.go → mover.go), `Match`/`SpecOrigin`/`Extracted` unexported as `match`/`specOrigin`/`extraction`, glossary anchors the code names. `SemEqual` deliberately left exported — its keep-vs-unexport hangs on the possible `-verify` CLI feature (separate finding, still open).
- **Acceptance:** each item either fixed with a red test, or explicitly rejected with a reason recorded here.
