package mover

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// planWrite writes content to dir/name (creating parent dirs), failing on error.
func planWrite(t *testing.T, dir, name, content string) {
	t.Helper()
	full := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func planRead(t *testing.T, dir, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func discardLogger() *slog.Logger { return slog.New(nopHandler{}) }

// TestRunPlan_MoveMultipleSameDir is the common case: split one file into
// several feature files in the same package, in one atomic commit.
func TestRunPlan_MoveMultipleSameDir(t *testing.T) {
	dir := t.TempDir()
	planWrite(t, dir, "big.go", `package p

import "fmt"

func FilterA() { fmt.Println("a") }

func FilterB() { fmt.Println("b") }

func Other() {}
`)
	t.Chdir(dir)

	plan := Plan{
		Source: "big.go",
		Move:   true,
		Splits: []PlanSplit{
			{Sink: "a.go", Regex: "^FilterA$"},
			{Sink: "b.go", Keys: []string{"FilterB"}},
		},
	}
	res, err := runPlan(plan, 0, discardLogger(), nil)
	if err != nil {
		t.Fatalf("runPlan: %v", err)
	}
	if res.DeclarationsRemaining != 1 {
		t.Errorf("declarations_remaining = %d, want 1", res.DeclarationsRemaining)
	}
	if len(res.Splits) != 2 || res.Splits[0].Matched[0] != "FilterA" || res.Splits[1].Matched[0] != "FilterB" {
		t.Errorf("splits = %+v", res.Splits)
	}
	if a := planRead(t, dir, "a.go"); !strings.Contains(a, "func FilterA()") {
		t.Errorf("a.go missing FilterA:\n%s", a)
	}
	if b := planRead(t, dir, "b.go"); !strings.Contains(b, "func FilterB()") {
		t.Errorf("b.go missing FilterB:\n%s", b)
	}
	big := planRead(t, dir, "big.go")
	if strings.Contains(big, "FilterA") || strings.Contains(big, "FilterB") || !strings.Contains(big, "func Other()") {
		t.Errorf("big.go wrong after move:\n%s", big)
	}
	if err := TypeCheckFiles(filepath.Join(dir, "big.go"), filepath.Join(dir, "a.go"), filepath.Join(dir, "b.go")); err != nil {
		t.Errorf("type check: %v", err)
	}
}

// TestRunPlan_CrossDirSamePackageNotStranded is the key correctness gain over
// the per-entry stranded check: two sinks in one new package referencing each
// other are NOT stranded (they land in the same package).
func TestRunPlan_CrossDirSamePackageNotStranded(t *testing.T) {
	dir := t.TempDir()
	planWrite(t, dir, "big.go", `package p

func f() int { return g() }

func g() int { return 1 }
`)
	t.Chdir(dir)

	plan := Plan{
		Source: "big.go",
		Move:   true,
		Splits: []PlanSplit{
			{Sink: "sub/a.go", Keys: []string{"f"}},
			{Sink: "sub/b.go", Keys: []string{"g"}},
		},
	}
	if _, err := runPlan(plan, 0, discardLogger(), nil); err != nil {
		t.Fatalf("runPlan: %v (two sinks in one new package must not strand)", err)
	}
	if err := TypeCheckFiles(filepath.Join(dir, "sub", "a.go"), filepath.Join(dir, "sub", "b.go")); err != nil {
		t.Errorf("type check sub package: %v", err)
	}
}

// TestRunPlan_CrossDirStranded: a decl moved to a different package that
// references a name staying behind is rejected (exit 1).
func TestRunPlan_CrossDirStranded(t *testing.T) {
	dir := t.TempDir()
	planWrite(t, dir, "big.go", `package p

func f() int { return helper() }

func helper() int { return 1 }
`)
	t.Chdir(dir)

	plan := Plan{
		Source: "big.go",
		Move:   true,
		Splits: []PlanSplit{
			{Sink: "sub/a.go", Keys: []string{"f"}},
		},
	}
	_, err := runPlan(plan, 0, discardLogger(), nil)
	if err == nil || !strings.Contains(err.Error(), "helper") {
		t.Fatalf("want stranded error naming helper, got %v", err)
	}
	var ue UsageError
	if errors.As(err, &ue) {
		t.Errorf("stranded ref should be operation error (exit 1), got usage error")
	}
}

func TestRunPlan_DisjointnessErrors(t *testing.T) {
	tests := []struct {
		name    string
		plan    Plan
		wantErr string
	}{
		{
			"overlapping selection",
			Plan{Source: "big.go", Move: true, Splits: []PlanSplit{
				{Sink: "a.go", Regex: "^Filter"},
				{Sink: "b.go", Regex: "FilterA"},
			}},
			"both select FilterA",
		},
		{
			"duplicate sink",
			Plan{Source: "big.go", Move: true, Splits: []PlanSplit{
				{Sink: "a.go", Keys: []string{"FilterA"}},
				{Sink: "a.go", Keys: []string{"FilterB"}},
			}},
			"target the same sink",
		},
		{
			"sink is source",
			Plan{Source: "big.go", Move: true, Splits: []PlanSplit{
				{Sink: "big.go", Keys: []string{"FilterA"}},
			}},
			"same file as the source",
		},
		{
			"unknown key",
			Plan{Source: "big.go", Move: true, Splits: []PlanSplit{
				{Sink: "a.go", Keys: []string{"Nope"}},
			}},
			`unknown key "Nope"`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			planWrite(t, dir, "big.go", `package p

func FilterA() {}

func FilterB() {}
`)
			t.Chdir(dir)
			_, err := runPlan(tc.plan, 0, discardLogger(), nil)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("runPlan = %v, want substring %q", err, tc.wantErr)
			}
			// Nothing written: the sinks must not exist.
			if _, statErr := os.Stat(filepath.Join(dir, "a.go")); statErr == nil {
				t.Errorf("a.go was written despite validation failure")
			}
		})
	}
}

// TestRunPlan_DisjointExitCodes pins overlap/duplicate-sink/sink==source as
// usage errors (exit 2 per ADR-0002), distinct from unknown-key (operation).
func TestRunPlan_DisjointExitCodes(t *testing.T) {
	dir := t.TempDir()
	planWrite(t, dir, "big.go", "package p\n\nfunc FilterA() {}\n\nfunc FilterB() {}\n")
	t.Chdir(dir)
	plan := Plan{Source: "big.go", Move: true, Splits: []PlanSplit{
		{Sink: "a.go", Regex: "^Filter"},
		{Sink: "b.go", Regex: "FilterA"},
	}}
	_, err := runPlan(plan, 0, discardLogger(), nil)
	var ue UsageError
	if !errors.As(err, &ue) {
		t.Fatalf("overlap should be usage error (exit 2), got %T: %v", err, err)
	}
}

// TestValidatePlanSinks_CaseAliasedNewSinks pins the up-front usage error
// (exit 2) when two entries target case-aliased spellings of one
// not-yet-existing sink (Box.go vs box.go) — a plan-authoring mistake that
// would otherwise clobber one inode at commit on a case-insensitive volume.
// The fold lives in the comparison key, so no case-insensitive FS is needed.
func TestValidatePlanSinks_CaseAliasedNewSinks(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "big.go")
	plan := Plan{Source: src, Move: true, Splits: []PlanSplit{
		{Sink: filepath.Join(dir, "new", "Box.go"), Keys: []string{"FilterA"}},
		{Sink: filepath.Join(dir, "new", "box.go"), Keys: []string{"FilterB"}},
	}}
	err := validatePlanSinks(plan)
	if err == nil || !strings.Contains(err.Error(), "target the same sink") {
		t.Fatalf("validatePlanSinks = %v, want same-sink rejection for case-aliased new sinks", err)
	}
	var ue UsageError
	if !errors.As(err, &ue) {
		t.Fatalf("case-aliased duplicate sink should be a usage error (exit 2), got %T: %v", err, err)
	}
}

// TestDirIdentity_CaseAliasedNewDir pins that two aliased spellings of one
// not-yet-created package directory (new/ vs New/) yield the same identity, so
// two sinks the user intends as one new package group together and a
// cross-reference between them is not falsely flagged stranded. The remainder
// is case-folded, so this needs no case-insensitive filesystem.
func TestDirIdentity_CaseAliasedNewDir(t *testing.T) {
	dir := t.TempDir()
	a := dirIdentity(filepath.Join(dir, "new", "box.go"))
	b := dirIdentity(filepath.Join(dir, "New", "crate.go"))
	if a != b {
		t.Fatalf("dirIdentity differs for case-aliased new dir: %q vs %q", a, b)
	}
}

// TestDirIdentity_DistinctNewDirs is the negative control: two genuinely
// different new directories must not group together.
func TestDirIdentity_DistinctNewDirs(t *testing.T) {
	dir := t.TempDir()
	a := dirIdentity(filepath.Join(dir, "alpha", "box.go"))
	b := dirIdentity(filepath.Join(dir, "beta", "box.go"))
	if a == b {
		t.Fatalf("dirIdentity equal for distinct new dirs: %q", a)
	}
}

// TestRunPlan_ConflictRetry: a sibling write between render and commit forces
// the whole plan to re-run against fresh content (ADR-0002 optimistic txn).
func TestRunPlan_ConflictRetry(t *testing.T) {
	dir := t.TempDir()
	planWrite(t, dir, "big.go", `package p

func FilterA() {}

func Other() {}
`)
	planWrite(t, dir, "a.go", "package p\n")
	t.Chdir(dir)

	var fired bool
	hook := func() {
		if fired {
			return
		}
		fired = true
		// Change a participating sink after render, before commit: the
		// pre-image hash no longer matches and the commit conflicts.
		if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("package p\n\nvar x = 1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	plan := Plan{Source: "big.go", Move: true, Splits: []PlanSplit{{Sink: "a.go", Keys: []string{"FilterA"}}}}
	res, err := runPlan(plan, 0, discardLogger(), hook)
	if err != nil {
		t.Fatalf("runPlan: %v", err)
	}
	if res.Attempts < 2 {
		t.Errorf("attempts = %d, want >= 2 (a conflict should have retried)", res.Attempts)
	}
	if a := planRead(t, dir, "a.go"); !strings.Contains(a, "func FilterA()") || !strings.Contains(a, "var x = 1") {
		t.Errorf("a.go missing merged content after retry:\n%s", a)
	}
}

// TestRunPlan_CopyCrossDir: copy mode writes only the sinks, leaves the source
// intact, and verifies the source lock-free.
func TestRunPlan_CopyCrossDir(t *testing.T) {
	dir := t.TempDir()
	planWrite(t, dir, "big.go", `package p

func Shared() int { return 1 }
`)
	t.Chdir(dir)
	plan := Plan{Source: "big.go", Move: false, Splits: []PlanSplit{
		{Sink: "other/shared.go", Keys: []string{"Shared"}},
	}}
	res, err := runPlan(plan, 0, discardLogger(), nil)
	if err != nil {
		t.Fatalf("runPlan: %v", err)
	}
	if res.Move {
		t.Errorf("res.Move = true, want false")
	}
	if big := planRead(t, dir, "big.go"); !strings.Contains(big, "func Shared()") {
		t.Errorf("copy must keep source intact:\n%s", big)
	}
	if s := planRead(t, dir, "other/shared.go"); !strings.Contains(s, "func Shared()") {
		t.Errorf("sink missing copied decl:\n%s", s)
	}
}
