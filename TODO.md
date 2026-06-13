# TODO

Deferred-work ledger. Items ordered by priority — top is next. When work cannot be completed (out of scope, blocked, needs a decision, deferred improvement), append an entry here. Never silently drop incomplete work.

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
- **Why deferred:** single-file was the worked example and the lower-risk win; the handoff sanctioned single-file-first. Package mode has real design forks that deserve care, not slipping in: (1) **cross-file `refs:`** — the current resolver is `ast.Object`-based and file-local (parser resolves idents only within their own file), so package-mode cohesion edges between files would be **missed**; package mode needs a package-wide name set (the ADR's literal "match against the package-level name set" approach) instead of / in addition to the Obj walk. (2) **which files** — `_test.go` inclusion, multiple package names in one dir (`foo` vs `foo_test`, or a stray `package main`), parse-error tolerance. (3) **per-file build constraints** — the ADR's `build  probeLinux @1100` example is package-shaped (a decl is constrained via *its file*); single-file mode reports the file-level constraint once, package mode must attribute constraints per originating file/decl. (4) **header summary differs** (ADR §Consequences "two output modes to keep coherent") and large packages produce large maps (ADR revisit trigger: a scope/filter by file/receiver/exported-ness).
- **Acceptance:** `-analyze ./pkg` parses the package's files, renders one map with the file prefix load-bearing, resolves `refs:` package-wide, attributes build constraints per file, the header summary covers the package, help/schema/CHANGELOG document package mode, and golden + testscript coverage exists (a before/after-split diff stays a cheap correctness check).

## Batch/plan mode (one invocation, N splits)

- **Kind:** deferred improvement.
- **Context:** ADR-0001 (`docs/adr/0001-optimistic-concurrency-for-parallel-edits.md`) Option E: `sflit -plan plan.json` parses the source once, validates all selections are disjoint, writes every sink + source in one process. Contention-free by construction; most token-efficient shape for an orchestrator that pre-plans a whole split.
- **Why deferred:** complementary to, not a substitute for, the optimistic-concurrency design — it doesn't cover independently fanned-out agents, which is the actual contention scenario. Builds on ADR-0001's commit atom (lock → verify hashes → rename, generalized from 2 files to N+1), so it must land after it. Needs its own plan-format design.
- **N+1 generalization gaps surfaced by the 2026-06-13 code review** (latent today — the two constructors and same-package validation make them unreachable; they become live when batch builds N+1 caller-supplied entries):
  - **`verify`/`lockAll` dedup asymmetry** (`write.go`): `lockAll` dedups paths (`canonicalLockOrder` → `slices.Compact`) but `verify` does not. The fold made "written ⊆ locked+verified" structural; "written paths are unique" is not enforced. A batch plan emitting two entries for one path locks it once but the rename loop renames two temps onto it sequentially — the second silently clobbers the first. Batch must validate entry-path uniqueness (the disjointness check above), or `run` must reject duplicate entry paths.
  - **`verifyOnly` is a hand-synced parallel list** (`write.go` `commit`): copy mode puts the source in `verifyOnly`, not `entries`. Nothing enforces `verifyOnly` is disjoint from entries' snaps, or that a copy's source isn't accidentally added as a written entry (which would create a source sidecar and break the lock-free-source invariant, ADR-0001 Amendment 2). An N+1 copy commit reproduces the split at scale — fold or invariant-check it.
  - **Consumer fork relocated into `travelSet`** (`renderop.go`): `classifyTravel` collapsed the `e.Origin`/`o.Names` switch, but the GenDecl-expand-to-specs + index→name transform validateNoStrandedRefs needs still lives in `travelSet`'s adapter. Batch's single-pass `applyMove` rework (Sequencing step 2, now done) consumes `classifyTravel` directly; if batch also needs per-selection stranded-ref validation it must reach through `travelSet` (re-walking name maps) or re-derive the expansion. Consider moving the expansion into the shared layer when batch lands.
- **Acceptance:** a plan file format is specified, `sflit -plan` applies N splits atomically with disjointness validation, testscript coverage exists, and `--tool-schema` documents it.

## Wire CHANGELOG.md into the release workflow

- **Kind:** deferred improvement (decided).
- **Context:** `CHANGELOG.md` exists (Keep-a-Changelog, populated retroactively v0.2.1–v0.5.0 + Unreleased). The release pipeline (goreleaser) does not yet consume it or enforce that tagged releases promote the Unreleased section.
- **Decision (2026-06-12):** promote-first flow. A release script/make target verifies Unreleased is non-empty, promotes it to `vX.Y.Z — date`, commits, tags. CI extracts that version's section and passes it to goreleaser via `--release-notes` (commit-based changelog generation disabled); a CI guard fails the release when the tagged version has no CHANGELOG heading. CHANGELOG.md is the single source of truth.
- **Acceptance:** tagging a release promotes the Unreleased section to that version heading, and the release notes are generated from it.

## Reject implicit-name import collisions (alias vs unaliased)

- **Kind:** deferred improvement (decided).
- **Decision (2026-06-12):** reject, using the refined goimports-style heuristic to guess implicit package names: `path.Base` + strip `/vN` and `.vN` version suffixes + strip `go-` prefix. Rare false rejections are accepted (dot-import precedent); the error message names both sides and the escape hatch is adding an explicit alias, which routes through the exact named-import check. Document the false-positive class in help/schema like the stranded-refs caveat.
- **Context:** `validateImportAliases` (`internal/mover/validate.go`) only compares *named* imports on both sides. Four adjacent holes still write or produce broken sinks. Import-vs-import: (1) sink has `import "fmt"`, source has `import fmt "other/path"` — the carried named import redeclares `fmt` and the sink does not compile; (2) source has unaliased `import "fmt"` and the sink binds alias `fmt` to a different path — the moved code's `fmt.X` silently resolves to the *wrong package* (type error at best, silent miscompile if APIs overlap), because goimports sees the ident as already satisfied. Found in the deep-review pass of `e46c38c`. Decl-vs-unaliased-import (confirmed and reproduced in the 2026-06-12 verification review, cross-directory only — same-dir pre-states don't compile): (3) a moved decl named like a sink unaliased import's package (`func fmt() int` moved into a sink using `fmt.Println`) — goimports prunes the now-shadowed import and the written sink does not compile, exit 0; (4) the mirror direction, a sink decl shadowing the moved code's unaliased-import usage.
- **Why deferred:** detecting all four requires guessing the implicit package name of an unaliased import at parse level (no type info). `path.Base` is the goimports heuristic, but it false-positives when the package name differs from the path base (`go-foo` → `foo`, `yaml.v3` → `yaml`). Whether a rare false rejection is acceptable to close a wrote-non-compiling-output hole is a product call — the dot-import precedent says yes, but it should be decided, not slipped in.
- **Acceptance:** all four directions (sink-unaliased vs source-alias, source-unaliased vs sink-alias, moved-decl vs sink-unaliased-import, sink-decl vs source-unaliased-import-usage) are rejected with a message naming both sides, a red test exists for each, and the heuristic's false-positive class is documented in help/schema like the file-local stranded-refs caveat.

## Unicode-normalization aliases reopen the AB-BA lock deadlock

- **Kind:** deferred improvement (decided: take the dependency).
- **Decision (2026-06-12):** add `golang.org/x/text/unicode/norm`, NFC-normalize the lock-sort key, and extend the `lockAll` `os.SameFile` dedup probe to normalization-equal runs. An indefinite hang of an unattended agent is the failure mode ADR-0001 exists to prevent; binary-size cost of the NFC tables is accepted. Fix the false "one global total order" comment as part of the change.
- **Context:** `canonicalLockOrder` (`internal/mover/write.go`) sorts by `(strings.ToLower(abs), abs)`. APFS is normalization-insensitive: NFC and NFD spellings of `café.go` name the same file but are neither exact-equal (no `slices.Compact` dedup) nor `EqualFold`-equal (the `lockAll` `os.SameFile` probe never fires). Demonstrated in the 2026-06-12 verification review: with a third path sorting between the two encodings, two processes lock the same pair in opposite orders and block forever in untimed flock — the same family the case-folding fix closed. The `write.go` comment "gives one global total order on every platform" is false on normalization-insensitive volumes.
- **Why deferred:** a correct shared fold needs Unicode normalization (`golang.org/x/text/unicode/norm`) — a new dependency, and copying NFC tables is not realistic. Scenario requires non-ASCII filenames reaching two concurrent runs in opposite spellings; consequence is a hang (kill releases flock; no data loss).
- **Acceptance:** lock-sort key and dedup probe are normalization-aware; a regression test pins identical lock order for NFC/NFD spellings; the `canonicalLockOrder` comment is corrected.

## Commit-seam and validation cleanups (2026-06-12 verification review)

- **Kind:** deferred improvement.
- **Context:** three confirmed duplications. (1) `lockAll`'s case-alias probe (`internal/mover/write.go`) re-opens the sidecar with flags/mode copy-pasted from `acquireFileLockInfo`, synced only by a nolint comment; a `sidecarAlreadyHeld` helper belongs in `lock.go` (which already hosts `acquireFileLockInfo` for this caller) and flattens the 6-deep probe nesting. (2) `validateImportAliases` Direction A hand-rolls package-level name extraction — a near-verbatim copy of `collisionKeys` that already diverges on blank handling — and Direction B filters methods by sniffing `strings.Contains(k, ".")` on the serialized key format; Direction A should consume `collisionKeys` (behavior-identical, verified) with a structural method filter. (3) the named-imports collection loop is copy-pasted at `validate.go` ×2 and `render.go` (`carryNamedImports`) — one `sourceNamedImports(f *ast.File)` helper; render's doc comment explicitly relies on validation mirroring its predicate.
- **Why deferred:** quality-only; out of scope for the verification pass that confirmed them.
- **Acceptance:** one sidecar-open site, one package-level-name rule, one named-imports predicate; full suite green.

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
