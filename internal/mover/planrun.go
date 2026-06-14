// planrun.go — owns the batch (-plan) entry points and plan-specific
// validation: runPlan / runPlanDryRun lower a Plan to []splitInput and route
// through the shared runSplit pipeline (split.go), and the validatePlan*
// helpers enforce the path-level guarantees a plan adds over single-shot
// (selection disjointness, no duplicate sinks, same-directory move). The
// parse→select→validate→render→commit body itself lives once in split.go;
// single-shot (Run) is its N=1 case (ADR-0002).
package mover

import (
	"fmt"
	"go/ast"
	"log/slog"
)

// splitEntry is one resolved split: its built renderOp (which carries the sink
// path, selection summary, and header), the matched declaration keys (for the
// result and for disjointness), the comment-carrying extractions (for the
// combined applyMove), and the sink's pre-image snapshot for the commit. It is
// the per-entry unit both single-shot (N=1) and batch (N) resolution produce.
type splitEntry struct {
	op        renderOp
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
	out, err := runSplitWithRetry(
		plan.Source, plan.Move, planInputs(plan),
		retries, log, hookBeforeCommit, planEntryErr,
	)
	return out.planResult(), err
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
	out, err := runSplit(plan.Source, plan.Move, planInputs(plan), log, nil, true, planEntryErr)
	if err != nil {
		return PlanResult{}, err
	}
	out.attempts = 1
	return out.planResult(), nil
}

// planInputs lowers a plan's N entries to the mode-neutral []splitInput runSplit
// consumes: each entry's sink, header, selection summary, and a selector closure
// deferring to selectForSplit (keys, or regex/receiver). Path-level disjointness
// (sink==source, duplicate sinks) is validated once by validatePlanPreFlight
// before the retry loop — it depends only on the plan's paths.
func planInputs(plan Plan) []splitInput {
	inputs := make([]splitInput, len(plan.Splits))
	for i := range plan.Splits {
		ps := plan.Splits[i]
		inputs[i] = splitInput{
			sink:      ps.Sink,
			header:    ps.Header,
			selection: splitSelectionSummary(ps),
			selector:  func(f *ast.File) ([]match, error) { return selectForSplit(f, ps) },
		}
	}
	return inputs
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
func validatePlanKeysDisjoint(entries []splitEntry) error {
	owner := make(map[string]int)
	for i := range entries {
		for _, k := range entries[i].keys {
			if prev, ok := owner[k]; ok {
				return usageError(fmt.Errorf(
					"plan entries %d (sink %s) and %d (sink %s) both select %s; selections must be disjoint",
					prev+1,
					entries[prev].op.SinkPath,
					i+1,
					entries[i].op.SinkPath,
					k,
				))
			}
			owner[k] = i
		}
	}
	return nil
}
