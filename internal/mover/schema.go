package mover

import "encoding/json"

// splitProperties is the shared parameter set for the move and copy commands
// (one place, so the two cannot drift). The sink note differs by verb, so
// copyCommand overrides it.
func splitProperties() map[string]any {
	return map[string]any{
		"source": map[string]any{
			"type":        "string",
			"description": "Source Go file path (required)",
		},
		"sink": map[string]any{
			"type":        "string",
			"description": "Destination Go file path; created if absent, merged and re-rendered with the selected declarations if present (required)",
		},
		"regex": map[string]any{
			"type":        "string",
			"description": "Regex matched against top-level declaration names — funcs, methods (method name only, any receiver), vars, consts, types. Grouped var/const/type blocks are narrowed — matching specs travel, siblings stay. Combine with -receiver to restrict to methods of one type.",
		},
		"receiver": map[string]any{
			"type":        "string",
			"description": "Receiver type name. Alone: selects the type declaration if present plus every method. With -regex: restricts to methods of that type matching the regex.",
		},
		"retries": map[string]any{
			"type":        "integer",
			"description": "Max re-runs after a concurrent-write conflict (another process changed source or sink between parse and commit). 0 or negative uses the default; retry cannot be disabled. Rarely needs changing — fanning out more than ~16 concurrent movers on one file needs retries >= N.",
			"default":     defaultRetries,
		},
		"json": map[string]any{
			"type":        "boolean",
			"description": "Print structured JSON result to stdout",
			"default":     false,
		},
		"debug": map[string]any{
			"type":        "boolean",
			"description": "Print debug logs to stderr",
			"default":     false,
		},
		"dry-run": map[string]any{
			"type":        "boolean",
			"description": "Validate and preview the split — which declarations the sink would receive and how many would remain in the source — without writing any file. Add -json for the preview as structured JSON.",
			"default":     false,
		},
	}
}

func splitParameters() map[string]any {
	return map[string]any{
		"type":       "object",
		"properties": splitProperties(),
		"required":   []string{"source", "sink"},
		"anyOf": []map[string]any{
			{"required": []string{"regex"}},
			{"required": []string{"receiver"}},
		},
	}
}

func selectionRules() []map[string]string {
	return []map[string]string{
		{
			"flags":    "-regex R",
			"behavior": "Any top-level decl whose name matches R (funcs, methods by method name only, vars, consts, types). Grouped var/const/type blocks are narrowed — matching specs travel, siblings stay.",
		},
		{"flags": "-receiver T", "behavior": "Type T if present and all its methods"},
		{"flags": "-receiver T -regex R", "behavior": "Only methods of T matching R (type stays)"},
	}
}

func moveCommand() map[string]any {
	return map[string]any{
		"command":         "sflit move -source <file> -sink <file> (-regex R | -receiver T [-regex R]) [-retries N] [-json] [-debug] [-dry-run]",
		"description":     "Move top-level declarations from source to sink: the matched declarations are deleted from source after the sink is written. Source and sink are written via temp-file + rename so a crash leaves both files valid.",
		"parameters":      splitParameters(),
		"selection_rules": selectionRules(),
		"examples": []map[string]any{
			{
				"description": "Move a type and all its methods",
				"command":     "sflit move -source big.go -receiver MyStruct -sink my_struct.go -json",
				"output": map[string]any{
					"source": "big.go",
					"sink":   "my_struct.go",
					"move":   true,
					"matched": []string{
						"type MyStruct",
						"MyStruct.Filter",
						"MyStruct.Validate",
					},
					"declarations_remaining": 12,
					"attempts":               1,
				},
			},
			{
				"description": "Reverse a move (swap source and sink)",
				"command":     "sflit move -source filter.go -regex '^Filter' -sink big.go -json",
				"output": map[string]any{
					"source":                 "filter.go",
					"sink":                   "big.go",
					"move":                   true,
					"matched":                []string{"FilterByName"},
					"declarations_remaining": 2,
					"attempts":               1,
				},
			},
		},
	}
}

func copyCommand() map[string]any {
	params := splitParameters()
	// Copy keeps the declarations in source, so a same-directory sink would
	// duplicate them; the sink must be a different directory (a different
	// package). Stamp that onto the shared sink note.
	props, ok := params["properties"].(map[string]any)
	if !ok {
		panic("splitParameters() invariant: properties must be map[string]any")
	}
	props["sink"] = map[string]any{
		"type":        "string",
		"description": "Destination Go file path in a DIFFERENT directory (a different package); created if absent, merged and re-rendered if present (required). A same-directory copy is rejected because it would duplicate the declarations — use the move command instead.",
	}
	return map[string]any{
		"command":         "sflit copy -source <file> -sink <file> (-regex R | -receiver T [-regex R]) [-retries N] [-json] [-debug] [-dry-run]",
		"description":     "Copy top-level declarations into a sink in a DIFFERENT directory, leaving source unchanged. Same-directory copy is rejected before writing (the package would gain duplicate names and stop compiling); use the move command for a same-directory split.",
		"parameters":      params,
		"selection_rules": selectionRules(),
		"examples": []map[string]any{
			{
				"description": "Copy declarations matching a regex into another directory",
				"command":     "sflit copy -source big.go -regex '^Filter' -sink otherpkg/filter.go -json",
				"output": map[string]any{
					"source":                 "big.go",
					"sink":                   "otherpkg/filter.go",
					"move":                   false,
					"matched":                []string{"FilterByName", "FilterByAge"},
					"declarations_remaining": 15,
					"attempts":               1,
				},
			},
		},
	}
}

func analyzeCommand() map[string]any {
	return map[string]any{
		"command":        "sflit analyze <file.go|dir> [-json]",
		"description":    "Read-only structural map of a Go file or package for split planning (ADR-0003). Prints a go-api-style Markdown map to stdout and exits; no locks, no commit, AST only. One line per top-level declaration (exported AND unexported) with its @start,end line span, the package-level names it references (refs:, cohesion signal), and the imports it uses (uses:, advisory). Followed by Receivers, a Constraints list of move-blocking hazards (iota const blocks, init functions, file build constraints), and a Cycles list of mutually-recursive declarations that cannot be separated. Every signature round-trips to a selector key (strip receiver *, drop params), so the map names declarations directly. refs/uses are syntactic (no type checker): a shadowing local can mis-edge, and only bare names and receiver-self method calls resolve, so cross-type method cycles may be under-reported — they inform clustering, not correctness. A directory target is package mode: one map over the package's non-test .go files (test files excluded; >1 package in the directory is a usage error), with declarations grouped under per-file ### subsections, refs: resolved package-wide, and each constraint naming its file.",
		"json":           "Add -json (sflit analyze <file.go|dir> -json) to emit the same map as machine-readable JSON: {file, package, lines, declarations:[{key, kind, name, receiver?, file?, start, end, exported, refs, uses}], receivers, constraints, cycles}. Each declaration's \"key\" is byte-identical to the declKey the plan command's keys selector consumes, so an agent can pipe analyze -json straight into a plan without hand-transcribing names. In package mode each declaration and constraint carries a \"file\" (its source-file basename) and top-level \"file\" is the analyzed directory.",
		"data_direction": "Markdown output is human-readable text (data flowing TO the LLM); -json emits the same facts for programmatic plan-building. The plan an LLM writes back is strict JSON (data flowing FROM the LLM).",
		"example_output": "# analyze app.go\n\nmain — 1208 lines, 47 decls (12 exported, 35 unexported)\n\n## Declarations\n\napp.go, type App struct  @42,78  refs:keyMap,streamState\napp.go, method (App) View() string  @202,290  uses:lipgloss  refs:App.renderHeader,headerStyle\napp.go, const C  @10,14  iota-group:C,D\n\n## Constraints\n\niota   C,D @10,14  splitting the const block changes iota values\n\n## Cycles (cannot be separated)\n\nApp.Update ↔ App.handleKey",
	}
}

func planCommand() map[string]any {
	return map[string]any{
		"command":     "sflit plan <file.json>   (or: sflit plan -   to read the plan from stdin)",
		"description": "Batch mode (ADR-0002): apply N splits from ONE source in a single process and commit every sink plus the rewritten source as one atomic N+1-file write. Collapses an orchestrator's whole decomposition to one tool round trip instead of N. All selections are validated disjoint BEFORE anything is written; a half-applied split cannot exist on disk. Runtime knobs stay flags: -retries/-json/-debug describe the run, not the plan.",
		"format": map[string]any{
			"source": "single source Go file (string, required)",
			"move":   "plan-level move flag (bool, default false); copy and move cannot be mixed within one plan",
			"splits": "ordered array of entries; each is {sink, <selector>, header?} where <selector> is EXACTLY ONE of: regex (name pattern), receiver (type, optionally narrowed with regex), or keys (explicit declKeys list). keys is mutually exclusive with regex/receiver.",
			"header": "optional per-entry string; when the sink is newly created, it becomes a one-line file comment (// <header>) before the package clause. Ignored when the sink already exists (existing file headers are left untouched).",
		},
		"dry_run": "Add the -dry-run flag (sflit plan <file.json> -dry-run) to validate, resolve, and render the whole plan and print its preview — which declarations each sink would receive and how many remain in the source — WITHOUT writing any file. Add -json for the preview as structured JSON. This is the safe way to confirm a plan before the atomic commit.",
		"selectors": map[string]string{
			"regex":    "Same as the move/copy -regex: name pattern over all top-level decls, grouped blocks narrowed.",
			"receiver": "Same as the move/copy -receiver: a type and its methods; add regex to restrict to matching methods.",
			"keys":     "An explicit list of declKeys exactly as analyze emits them (Foo, T.Foo, type T, var X, const X). The round-trip selector: name the exact declarations analyze showed, no regex to mis-anchor. A key matching no declaration is a sharp 'unknown key' error.",
		},
		"disjointness":    "Every selected declaration must belong to exactly one entry, every sink must be unique, and no sink may be the source. Overlaps, duplicate sinks, and sink==source are reported as a single structured usage error (exit 2) before any write. Each per-entry validation error (no match, collision, package/build-constraint mismatch, cross-package stranded reference) is attributed as 'plan entry N (sink <path>): <message>'.",
		"strict_decoding": "Unknown fields and trailing data are usage errors (exit 2). There is no version field — an old binary rejects a newer plan loudly via the strict decoder, and this schema is the source of truth.",
		"example_plan": map[string]any{
			"source": "app.go",
			"move":   true,
			"splits": []map[string]any{
				{"sink": "keys.go", "regex": "^key|^defaultKeyMap$"},
				{"sink": "view.go", "receiver": "App", "regex": "^View$|^render"},
				{"sink": "stream.go", "receiver": "StreamState"},
				{
					"sink":   "io.go",
					"keys":   []string{"readConfig", "App.flush", "errClosed"},
					"header": "io.go — config load + flush",
				},
			},
		},
		"example_output": map[string]any{
			"source":                 "app.go",
			"move":                   true,
			"attempts":               1,
			"declarations_remaining": 9,
			"splits": []map[string]any{
				{"sink": "keys.go", "matched": []string{"keyMap", "defaultKeyMap"}},
				{"sink": "view.go", "matched": []string{"App.View", "App.renderHeader"}},
			},
		},
	}
}

func toolSchemaJSON() []byte {
	schema := map[string]any{
		"name":        "sflit",
		"description": "Moves or copies top-level Go declarations (functions, methods, types, vars, consts) between files through the AST. Files are re-parsed and reprinted through gofmt; imports are updated in written files. Comments associated with moved declarations travel with them. Conservatively refuses any operation that could change what the program means. A verb-per-action CLI: move, copy, analyze, plan, schema, version.",
		"commands": map[string]any{
			"move":    moveCommand(),
			"copy":    copyCommand(),
			"analyze": analyzeCommand(),
			"plan":    planCommand(),
			"schema": map[string]any{
				"command":     "sflit schema",
				"description": "Print this JSON tool definition (the agent-facing contract) to stdout and exit.",
			},
			"version": map[string]any{
				"command":     "sflit version [-json]",
				"description": "Print version information. Add -json for a machine-readable object.",
			},
		},
		"blocked_splits": []string{
			"init functions (copy and move alike): moving may change package initialization order, copying duplicates init so it runs twice",
			"narrowing an iota const block (copy and move alike)",
			"narrowing a const block with implicit expressions (copy and move alike)",
			"narrowing a multi-name var/const spec unless values map one-to-one to names (copy and move alike)",
			"generated files, as source or as existing sink",
			"build-constraint mismatch: an EXISTING sink must carry the same explicit //go:build lines as the source (a NEW sink inherits them instead of being rejected), and the filename-implied constraints (_GOOS/_GOARCH/_test suffixes) must match on both filenames since the sink cannot be renamed — e.g. foo_linux.go into bar.go is rejected for new and existing sinks alike",
			"cgo files using import C, as source or as existing sink",
			"dot imports in source or sink files: they obscure dependencies and defeat collision detection",
			"declarations carrying //go:embed or //go:linkname moving or copying into a different directory (embed patterns are directory-relative; linkname binds a symbol of the source package); same-directory moves carry the required blank import into the sink",
			"copying into a sink in the source's own directory, because the source keeps the declarations and the package would gain duplicates; use the move command or a sink in a different directory",
			"splits into a different directory (a different package) when a moved declaration references a top-level name staying behind in the source file, or a remaining declaration references a name that moves away — either file would stop compiling; move them together or refactor first (file-local check: sibling files of the source are not seen)",
			"splits where an import binds a name that collides on the other side: source and sink importing different paths under the same local name, an import whose name a package-level declaration shadows, or a moved declaration whose name shadows a sink import. An unaliased import's local name is guessed from its path (goimports' heuristic: base element minus a trailing version and a 'go-' prefix), so the check can over-reject when a package's name differs from its path base (e.g. two paths whose base is 'template'); add an explicit alias to one of the imports to disambiguate",
		},
		"concurrency": "Safe to fan out N concurrent invocations on the same files with no external coordination. Each run hashes source and sink at parse and verifies them under a short per-file lock at commit; a conflicting write (sflit or any other tool) triggers a re-run against the fresh content, up to -retries times. Sidecar lock files (.<name>.sflit.lock) are removed on release; on windows they are left behind (best-effort platform) and are safe to ignore.",
		"exit_codes": map[string]string{
			"0": "Success",
			"1": "Operation error (collision, package mismatch, same-directory copy, build-constraint mismatch, generated/cgo/dot-import file, parse error, no matches, write error, conflict retries exhausted)",
			"2": "Usage error (invalid flags, missing required arguments, unknown command, bad plan shape)",
		},
		"json_errors": map[string]any{
			"description": "With -json, a failed move/copy/plan run prints a structured error object to stdout (instead of only a stderr line) so a JSON consumer gets a parseable failure. The exit code is unchanged; the object is {error, kind, attempts}. Malformed command-line arguments rejected before the run starts (unknown flags, stray positionals, unknown command) still report on stderr.",
			"shape": map[string]string{
				"error":    "human-readable failure message (same text as the stderr line, without the 'sflit:' prefix)",
				"kind":     "one of the kind values below",
				"attempts": "pipeline attempt count (mirrors the success payload's attempts); 0 when the run never started, the exhausted retry count for a conflict",
			},
			"kind": map[string]string{
				"usage":    "invalid invocation or plan shape (exit 2)",
				"no_match": "the selection matched no declarations (exit 1)",
				"conflict": "a concurrent write changed a participating file and -retries were exhausted (exit 1)",
				"failed":   "any other operation failure — name collision, blocked split, package/build-constraint mismatch, generated/cgo/dot-import file, parse/render error, or I/O failure (exit 1)",
			},
			"example": map[string]any{
				"command": "sflit move -source big.go -sink filter.go -regex '^NoMatch' -json",
				"output": map[string]any{
					"error":    "no declarations matched in big.go for -regex \"^NoMatch\"",
					"kind":     "no_match",
					"attempts": 1,
				},
			},
		},
	}
	data, _ := json.MarshalIndent(schema, "", "  ")
	return data
}
