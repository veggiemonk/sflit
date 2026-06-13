// planrun.go — owns the batch executor: parse one source, fan N selections
// over it, validate disjointness and cross-entry stranded refs, apply every
// drop to the single source AST in one pass, render one source + N sinks, and
// commit all N+1 files as one ADR-0001 atom (generalised in write.go).
//
// The whole plan is one optimistic transaction: an errConflict re-runs the
// entire pipeline against fresh content inside runPlan's retry loop, exactly
// as single-shot Run does (ADR-0002 §"Commit and retry").
package mover

import (
	"errors"
	"fmt"
	"go/ast"
	"go/token"
	"log/slog"
	"path/filepath"
	"strings"
)

// planEntry is one resolved split: the plan entry, its built renderOp, the
// matched declaration keys (for the result and for disjointness), the
// comment-carrying extractions (for the combined applyMove), and the sink's
// pre-image snapshot for the commit.
type planEntry struct {
	op        renderOp
	ps        PlanSplit
	extracted []extraction
	keys      []string
	sinkSnap  fileSnapshot
}

// validatePlanPreFlight runs the plan-level static checks that are invariant
// across content-conflict retries and are shared between runPlan and
// runPlanDryRun: shape validation, path-level disjointness, and the
// same-directory copy guard (F3).
func validatePlanPreFlight(plan Plan) error {
	if err := plan.validate(); err != nil {
		return err
	}
	if err := validatePlanSinks(plan); err != nil {
		return err
	}
	if err := validatePlanMoveForSameDir(plan); err != nil {
		return err
	}
	return nil
}

// runPlan executes a batch plan, re-running the whole pipeline on a commit-time
// conflict up to the retry bound — the same optimistic-transaction contract as
// single-shot Run. retries<=0 uses the default; the conflict surface spans all
// N+1 pre-images, so a sibling write to any participating file retries the
// entire plan (ADR-0002 §Consequences "retry amplification").
func runPlan(plan Plan, retries int, log *slog.Logger, hookBeforeCommit func()) (PlanResult, error) {
	if err := validatePlanPreFlight(plan); err != nil {
		return PlanResult{}, err
	}
	if retries <= 0 {
		retries = defaultRetries
	}
	var err error
	for attempt := 0; attempt <= retries; attempt++ {
		var res PlanResult
		res, err = runPlanOnce(plan, log, hookBeforeCommit, false)
		if !errors.Is(err, errConflict) {
			res.Attempts = attempt + 1
			return res, err
		}
		if attempt < retries {
			log.Info("plan commit conflict, retrying", "attempt", attempt+1, "of", retries+1)
		}
	}
	return PlanResult{Attempts: retries + 1}, fmt.Errorf("gave up after %d attempts: %w", retries+1, err)
}

// runPlanDryRun validates, resolves, and renders a plan exactly as runPlan
// would, but skips hookBeforeCommit and the commit itself — nothing is written
// to disk. It returns a populated PlanResult (Attempts=1) so callers can
// inspect which declarations matched each sink and how many would remain in the
// source, without side effects. A nil logger is handled gracefully.
func runPlanDryRun(plan Plan, log *slog.Logger) (PlanResult, error) {
	if log == nil {
		log = slog.New(nopHandler{})
	}
	if err := validatePlanPreFlight(plan); err != nil {
		return PlanResult{}, err
	}
	res, err := runPlanOnce(plan, log, nil, true)
	if err != nil {
		return PlanResult{}, err
	}
	res.Attempts = 1
	return res, nil
}

// runPlanOnce is one optimistic attempt: parse the source once, resolve every
// entry's selection against that one AST, validate each entry structurally plus
// the plan-wide disjointness and stranded-ref checks, then — only after all
// validation passes — apply every move to the source, render, and commit. A
// validation failure leaves nothing written and the source AST untouched.
//
// When dryRun is true, hookBeforeCommit and the commit are skipped: the
// function returns the populated PlanResult without touching the filesystem.
func runPlanOnce(plan Plan, log *slog.Logger, hookBeforeCommit func(), dryRun bool) (PlanResult, error) {
	fset, src, srcSnap, err := parseGoFile(plan.Source)
	if err != nil {
		return PlanResult{}, err
	}
	log.Info("parsed plan source", "path", plan.Source, "decls", len(src.Decls), "entries", len(plan.Splits))

	// Path-level disjointness (sink==source, duplicate sinks) is validated once
	// in runPlan before the retry loop: it depends only on the plan's paths,
	// invariant across content-conflict retries.

	entries := make([]planEntry, len(plan.Splits))
	for i, ps := range plan.Splits {
		sinkFset, origSink, sinkSnap, err := parseGoFileIfExists(ps.Sink)
		if err != nil {
			return PlanResult{}, err
		}
		matches, err := selectForSplit(src, ps)
		if err != nil {
			return PlanResult{}, planEntryErr(i, ps.Sink, err)
		}
		extracted := extractMatches(fset, src, matches)
		op := buildRenderOp(fset, sinkFset, plan.Source, ps.Sink, src, origSink, extracted, plan.Move)
		op.Selection = splitSelectionSummary(ps)
		op.Header = ps.Header
		// Structural checks per entry; the stranded-ref check is replaced by the
		// plan-wide pass below (a sibling sink in the same package must not read
		// as "staying behind").
		if _, err := validateRenderOpStructural(op, origSink, src); err != nil {
			return PlanResult{}, planEntryErr(i, ps.Sink, err)
		}
		entries[i] = planEntry{
			op:        op,
			ps:        ps,
			extracted: extracted,
			keys:      matchedKeys(matches),
			sinkSnap:  sinkSnap,
		}
	}

	if err := validatePlanKeysDisjoint(entries); err != nil {
		return PlanResult{}, err
	}
	if err := validatePlanStrandedRefs(src, plan.Source, plan.Move, entries); err != nil {
		return PlanResult{}, err
	}

	// All validation passed: now mutate. Apply every entry's drops to the one
	// source AST in a single classifyTravel pass (move only); copy leaves the
	// source intact.
	var srcBytes []byte
	if plan.Move {
		var all []extraction
		for i := range entries {
			all = append(all, entries[i].extracted...)
		}
		combined := renderOp{Fset: fset, SrcFile: src, SrcPath: plan.Source, extracted: all, Move: true}
		combined.applyMove()
		srcBytes, err = renderSource(combined)
		if err != nil {
			return PlanResult{}, err
		}
	}

	sinks := make([]commitEntry, 0, len(entries))
	splitResults := make([]PlanSplitResult, len(entries))
	for i := range entries {
		b, err := renderSink(entries[i].op)
		if err != nil {
			return PlanResult{}, planEntryErr(i, entries[i].ps.Sink, err)
		}
		sinkPath := entries[i].ps.Sink
		sinks = append(sinks, commitEntry{
			label: "sink " + sinkPath,
			snap:  entries[i].sinkSnap,
			data:  b,
			wrapRenameErr: func(rerr error) error {
				return fmt.Errorf(
					"rename sink %s (earlier sinks may already be committed): %w",
					sinkPath,
					rerr,
				)
			},
		})
		splitResults[i] = PlanSplitResult{Sink: sinkPath, Matched: entries[i].keys}
	}

	if !dryRun {
		if hookBeforeCommit != nil {
			hookBeforeCommit()
		}
		if err := newPlanCommit(plan.Move, srcSnap, srcBytes, sinks).run(); err != nil {
			return PlanResult{}, err
		}
		for _, s := range sinks {
			log.Info("wrote file", "path", s.snap.path, "bytes", len(s.data))
		}
		if plan.Move {
			log.Info("wrote file", "path", plan.Source, "bytes", len(srcBytes))
		}
	}

	return PlanResult{
		Source:                plan.Source,
		Move:                  plan.Move,
		DeclarationsRemaining: countNonImportDecls(src.Decls),
		Splits:                splitResults,
	}, nil
}

// matchedKeys returns the declKeys of every match, the per-entry "matched"
// report and the disjointness key set.
func matchedKeys(matches []match) []string {
	keys := make([]string, 0, len(matches))
	for _, m := range matches {
		keys = append(keys, declKeys(m.Decl)...)
	}
	return keys
}

// planEntryErr attributes an entry-level error to its 1-based index and sink
// so the orchestrator can fix one entry without re-deriving which selection
// misfired (ADR-0002). %w preserves a wrapped UsageError's exit-2 class.
func planEntryErr(i int, sink string, err error) error {
	return fmt.Errorf("plan entry %d (sink %s): %w", i+1, sink, err)
}

// validatePlanMoveForSameDir checks that any sink sharing the source's
// directory has move:true in the plan. A same-directory copy would duplicate
// declarations (the source keeps them; the sink would add another copy), so
// such a plan is a usage error (exit 2). This plan-level pre-check runs before
// any per-entry content work and names the offending sink so the author can
// fix the plan without guessing which entry triggered the rejection.
func validatePlanMoveForSameDir(plan Plan) error {
	if plan.Move {
		return nil // move is fine for any directory
	}
	for _, ps := range plan.Splits {
		same, err := sameDir(plan.Source, ps.Sink)
		if err != nil {
			return err
		}
		if same {
			return usageError(fmt.Errorf(
				"plan: sink %s is in the source's directory but move is false; a same-directory split must set \"move\": true (copy would duplicate the declarations)",
				ps.Sink,
			))
		}
	}
	return nil
}

// validatePlanSinks enforces the path-level disjointness guarantees (ADR-0002
// §"Static disjointness validation" step 5): no sink is the source, and no two
// entries target the same sink. Knowable from the plan's paths alone (no
// selection), so it runs before any per-entry content check and reports
// usage errors (exit 2). os.SameFile via sameFile catches case- and
// symlink-aliased spellings.
func validatePlanSinks(plan Plan) error {
	for i := range plan.Splits {
		same, err := sameFile(plan.Source, plan.Splits[i].Sink)
		if err != nil {
			return err
		}
		if same {
			return usageError(fmt.Errorf(
				"plan entry %d: sink %s is the same file as the source %s; choose a different sink",
				i+1, plan.Splits[i].Sink, plan.Source,
			))
		}
		for j := i + 1; j < len(plan.Splits); j++ {
			same, err := sameFile(plan.Splits[i].Sink, plan.Splits[j].Sink)
			if err != nil {
				return err
			}
			if same {
				return usageError(fmt.Errorf(
					"plan entries %d and %d target the same sink %s; use one entry per sink and combine their selections",
					i+1,
					j+1,
					plan.Splits[i].Sink,
				))
			}
		}
	}
	return nil
}

// validatePlanKeysDisjoint enforces selection disjointness (ADR-0002 step 3):
// no declaration is selected by two entries. A usage error (exit 2) — the
// orchestrator fixes the overlap in the plan.
func validatePlanKeysDisjoint(entries []planEntry) error {
	owner := make(map[string]int)
	for i := range entries {
		for _, k := range entries[i].keys {
			if prev, ok := owner[k]; ok {
				return usageError(fmt.Errorf(
					"plan entries %d (sink %s) and %d (sink %s) both select %s; selections must be disjoint",
					prev+1,
					entries[prev].ps.Sink,
					i+1,
					entries[i].ps.Sink,
					k,
				))
			}
			owner[k] = i
		}
	}
	return nil
}

// dirIdentity returns a stable key for the directory of path: pathFoldKey
// canonicalizes the longest existing ancestor (symlink-resolved) and
// case-folds the not-yet-created remainder. Two paths share a destination
// package iff their identities are equal. The source directory always exists
// and resolves; multiple new sinks in one new directory group together — and,
// because the remainder is case-folded, two aliased spellings of one new
// package directory (e.g. new/ vs New/) now group as ONE destination, so a
// legitimate cross-reference between two such sinks is no longer falsely
// flagged stranded. (Unicode-normalization aliases of the not-yet-created
// remainder remain the documented blind spot shared with canonicalLockOrder;
// see TODO.md.)
func dirIdentity(path string) string {
	return pathFoldKey(filepath.Dir(filepath.Clean(path)))
}

// validatePlanStrandedRefs is the cross-entry generalisation of
// validateNoStrandedRefs: a reference X→Y is stranded iff X and Y end up in
// different destination packages (directories). It assigns every top-level
// declaration a destination directory (the source dir, or the sink dir of the
// entry that moves it), then checks both directions. The per-entry single-shot
// check cannot be reused because it treats a declaration moving to a sibling
// sink as "staying behind" and would reject valid splits where two sinks share
// one new package (ADR-0002; TODO.md "consumer fork in travelSet"). Resolution
// is file-local (ast.Object), carrying the same blind spots as the single-shot
// check (sibling source files, shadowing locals).
func validatePlanStrandedRefs(src *ast.File, srcPath string, move bool, entries []planEntry) error {
	pd := buildPlanDest(src, srcPath, entries)

	// Forward (both modes): a declaration moved to dir d must not reference a
	// top-level name whose destination differs from d — the sink would not
	// compile. e.Decl is the synthetic narrowed node for a partial spec, so
	// narrowing is handled by construction.
	for i := range entries {
		homeDir := dirIdentity(entries[i].ps.Sink)
		for _, e := range entries[i].extracted {
			stranded := pd.crossDirRefs(e.Decl, homeDir)
			if len(stranded) > 0 {
				return planEntryErr(i, entries[i].ps.Sink, fmt.Errorf(
					"cannot %s declarations into a different package: %s references %s, which does not land in the same package; move them into the same sink or refactor first",
					entries[i].op.opVerb(),
					joinKeys(declKeys(e.Decl)),
					joinKeys(stranded),
				))
			}
		}
	}

	// Reverse (move only): a declaration staying in the source must not
	// reference a name that moves to a different package.
	if !move {
		return nil
	}
	srcDir := pd.srcDir
	for _, d := range src.Decls {
		switch x := d.(type) {
		case *ast.FuncDecl:
			if pd.declDest[x] != srcDir {
				continue // moves away; handled by the forward pass
			}
			if away := pd.crossDirRefs(x, srcDir); len(away) > 0 {
				return strandedReverseErr(srcPath, declKeys(x), away)
			}
		case *ast.GenDecl:
			if x.Tok == token.IMPORT {
				continue
			}
			for _, s := range x.Specs {
				if pd.declDest[s] != srcDir && pd.declDest[s] != "" {
					continue // whole spec moves away
				}
				vs, ok := s.(*ast.ValueSpec)
				if ok && pd.nameDest[vs] != nil {
					// Narrowed spec: the shared type and the kept names' values
					// stay in the source; check only those.
					if vs.Type != nil {
						if away := pd.crossDirRefs(vs.Type, srcDir); len(away) > 0 {
							return strandedReverseErr(srcPath, specKeys(x.Tok, vs), away)
						}
					}
					for j, n := range vs.Names {
						if pd.nameDest[vs][n.Name] != "" && pd.nameDest[vs][n.Name] != srcDir {
							continue // this name moves away
						}
						if j >= len(vs.Values) {
							continue
						}
						if away := pd.crossDirRefs(vs.Values[j], srcDir); len(away) > 0 {
							return strandedReverseErr(srcPath, []string{n.Name}, away)
						}
					}
					continue
				}
				if away := pd.crossDirRefs(s, srcDir); len(away) > 0 {
					return strandedReverseErr(srcPath, specKeys(x.Tok, s), away)
				}
			}
		}
	}
	return nil
}

func strandedReverseErr(srcPath string, keys, away []string) error {
	return fmt.Errorf(
		"cannot move out of %s: remaining declaration %s references %s, which moves to a different package; move them together or refactor first",
		srcPath,
		joinKeys(keys),
		joinKeys(away),
	)
}

// planDest maps each top-level declaration (and each narrowed value-spec name)
// to the directory identity it ends up in after the plan applies. Everything
// defaults to the source directory; an entry overrides its selection to the
// entry's sink directory.
type planDest struct {
	declDest map[any]string                       // FuncDecl or spec node -> dir identity
	nameDest map[*ast.ValueSpec]map[string]string // narrowed name -> dir identity
	srcDir   string
}

func buildPlanDest(src *ast.File, srcPath string, entries []planEntry) planDest {
	srcDir := dirIdentity(srcPath)
	pd := planDest{
		srcDir:   srcDir,
		declDest: make(map[any]string),
		nameDest: make(map[*ast.ValueSpec]map[string]string),
	}
	for _, d := range src.Decls {
		switch x := d.(type) {
		case *ast.FuncDecl:
			pd.declDest[x] = srcDir
		case *ast.GenDecl:
			if x.Tok == token.IMPORT {
				continue
			}
			for _, s := range x.Specs {
				pd.declDest[s] = srcDir
			}
		}
	}
	for i := range entries {
		dir := dirIdentity(entries[i].ps.Sink)
		tc := renderOp{extracted: entries[i].extracted}.classifyTravel()
		for d := range tc.decls {
			if gd, ok := d.(*ast.GenDecl); ok {
				for _, s := range gd.Specs {
					pd.declDest[s] = dir
				}
				continue
			}
			pd.declDest[d] = dir
		}
		for s := range tc.specs {
			pd.declDest[s] = dir
		}
		for vs, idx := range tc.names {
			if pd.nameDest[vs] == nil {
				pd.nameDest[vs] = make(map[string]string)
			}
			for j := range idx {
				pd.nameDest[vs][vs.Names[j].Name] = dir
			}
		}
	}
	return pd
}

// crossDirRefs returns, deduplicated and in first-appearance order, the
// top-level names referenced by node whose destination directory differs from
// homeDir. Struct-literal field-name keys are skipped (they resolve to file
// scope, go.dev/issue/45160), matching validateNoStrandedRefs.
func (pd planDest) crossDirRefs(node ast.Node, homeDir string) []string {
	var out []string
	seen := make(map[string]bool)
	skip := fieldNameKeys(node)
	ast.Inspect(node, func(n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		if !ok || skip[id] {
			return true
		}
		if id.Obj == nil || id.Obj.Decl == nil {
			return true
		}
		dir, isTop := pd.destOf(id)
		if isTop && dir != homeDir && !seen[id.Name] {
			seen[id.Name] = true
			out = append(out, id.Name)
		}
		return true
	})
	return out
}

// destOf resolves the destination directory of the top-level declaration id
// refers to. A narrowed value-spec name resolves to its per-name destination;
// otherwise the declaring node's destination. isTop is false when id does not
// resolve to a top-level declaration of the source file.
func (pd planDest) destOf(id *ast.Ident) (dir string, isTop bool) {
	decl := id.Obj.Decl
	if vs, ok := decl.(*ast.ValueSpec); ok {
		if m := pd.nameDest[vs]; m != nil {
			if d, ok := m[id.Name]; ok {
				return d, true
			}
		}
	}
	if d, ok := pd.declDest[decl]; ok {
		return d, true
	}
	return "", false
}

func joinKeys(keys []string) string {
	return strings.Join(keys, ", ")
}

// newPlanCommit builds the N+1-file commit for a plan: every sink (plan order)
// first, then — on move — the rewritten source last, the same "failure leaves
// duplicates, never data loss" ordering as the single-shot move generalised to
// N sinks. On copy the source is verify-only (lock-free, never written),
// exactly as newCopyCommit (ADR-0001 Amendment 2).
func newPlanCommit(move bool, srcSnap fileSnapshot, srcBytes []byte, sinks []commitEntry) commit {
	if move {
		entries := make([]commitEntry, 0, len(sinks)+1)
		entries = append(entries, sinks...)
		entries = append(entries, commitEntry{
			label: "src",
			snap:  srcSnap,
			data:  srcBytes,
			wrapRenameErr: func(err error) error {
				return fmt.Errorf("rename src (sinks already committed): %w", err)
			},
		})
		return commit{entries: entries}
	}
	return commit{entries: sinks, verifyOnly: []fileSnapshot{srcSnap}}
}
