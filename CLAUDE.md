# sflit — agent notes

## Quality gate
- `make check` = lint + vuln + test + build + doc. Must be green before a task is done.
- `make fix` runs `golangci-lint --fix`: auto-fixes gofumpt/golines/fieldalignment/dupword, but (a) `fieldalignment` reorders struct fields — update positional literals to NAMED fields, and (b) it can over-fix: `dupword` strips intentional repeated column words like `"init   init"` (guard with `//nolint:dupword`).
- Lint config (`govet: enable-all`) applies `fieldalignment`, `gocritic` (incl. `rangeValCopy`), and `prealloc` to TEST files too. Range large structs by index/pointer, not by value.

## Golden tests
- Regenerate ALL goldens with `go test ./internal/mover/ -update` (no `-run` filter — the `-run TestGolden` filter misses `TestAnalyzeJSON_GoldenWriteGo`, which also pins source line numbers). `-update` flag defined in `golden_test.go`.
- Goldens analyze the real source files, so editing a source file shifts `start`/`end` line numbers → regen the golden. Verify the diff is only line-numbers/key-order, never field-name/value changes (those are the published contract).

## Comments in Go code
CODE MUST BE FREE FROM COMMENTS!!! UNLESS:
- Litmus: "reader assume bug / genuinely surprised without it?" No → delete.
- Exported ≠ document. `internal/` has no godoc audience. Proverb: Documentation is for users.
- Restating code = noise, bloats file + context, rots.
- Last resort, not default. Fix the name first, good name kills the comment.
- Keep ONLY: package doc; `// file.go — owns …` header (1 line); copied-code attribution; external-contract field (JSON/CLI/wire); surprise (why NOT the obvious thing — upstream-quirk workaround, non-obvious ordering/invariant, deviation a reader would flag as bug).
- Be extremely concise and sacrifice grammar for the sake of concision.
