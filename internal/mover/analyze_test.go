package mover

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// analyzeFixture is the canonical input for the analyze contract tests: it
// exercises every annotation the map emits — receiver-self method refs, a
// mutual-recursion cycle, a package-level ref (newApp → App) whose
// composite-literal field name (name:) must NOT become a false ref, uses:
// for two distinct imports, an iota const block, an init function, and a
// file-level build constraint.
const analyzeFixture = `//go:build linux

package demo

import (
	"fmt"
	"strings"
)

// App is the root model.
type App struct {
	name string
}

func (a App) Init() string { return a.greet() }

func (a App) Update() App { a.handleKey(); return a }

func (a App) handleKey() { a.Update() }

func (a App) greet() string { return fmt.Sprintf("hi %s", a.name) }

func newApp(n string) App { return App{name: n} }

type keyMap struct{}

var prefix = strings.Repeat("-", 3)

const (
	A = iota
	B
)

func init() { fmt.Println(prefix) }
`

// analyzeFixtureFile writes analyzeFixture to a temp app.go and returns its
// rendered map.
func analyzeFixtureFile(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "app.go")
	if err := os.WriteFile(path, []byte(analyzeFixture), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := analyzeFile(path)
	if err != nil {
		t.Fatalf("analyzeFile: %v", err)
	}
	return out
}

func TestAnalyze_DeclarationLines(t *testing.T) {
	out := analyzeFixtureFile(t)
	// Receiver-self method calls resolve to Recv.method; the receiver type is
	// never a self-ref; a method's own receiver type is excluded from refs.
	for _, want := range []string{
		"app.go, type App struct  @11,13",
		"app.go, method (App) Init() string  @15,15  refs:App.greet",
		"app.go, method (App) Update() App  @17,17  refs:App.handleKey",
		"app.go, method (App) handleKey()  @19,19  refs:App.Update",
		"app.go, method (App) greet() string  @21,21  uses:fmt",
		"app.go, func newApp(string) App  @23,23  refs:App",
		"app.go, var prefix  @27,27  uses:strings",
		"app.go, const A  @30,30  iota-group:A,B",
		"app.go, const B  @31,31  iota-group:A,B",
		"app.go, func init()  @34,34  uses:fmt  refs:prefix",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing line:\n  %s\nfull output:\n%s", want, out)
		}
	}
}

func TestAnalyze_FieldNameNotAFalseRef(t *testing.T) {
	out := analyzeFixtureFile(t)
	// newApp builds App{name: n}; "name" is a struct field key, not a
	// package-level reference, so it must not appear as a ref. (There is no
	// top-level "name" here, but the field-key skip is what guarantees it.)
	for line := range strings.SplitSeq(out, "\n") {
		if strings.HasPrefix(line, "app.go, func newApp") {
			if strings.Contains(line, "name") {
				t.Errorf("newApp line leaked field-name ref: %s", line)
			}
		}
	}
}

func TestAnalyze_Header(t *testing.T) {
	out := analyzeFixtureFile(t)
	want := "demo — 34 lines, 11 decls (5 exported, 6 unexported)"
	if !strings.Contains(out, want) {
		t.Errorf("header missing %q in:\n%s", want, out)
	}
	if !strings.HasPrefix(out, "# analyze app.go\n") {
		t.Errorf("output should start with the analyze header, got:\n%s", out)
	}
}

func TestAnalyze_Receivers(t *testing.T) {
	out := analyzeFixtureFile(t)
	if !strings.Contains(out, "## Receivers") {
		t.Fatalf("missing Receivers section:\n%s", out)
	}
	// Methods listed in source order with a count.
	if !strings.Contains(out, "App  Init Update handleKey greet (4)") {
		t.Errorf("Receivers line wrong in:\n%s", out)
	}
}

func TestAnalyze_Constraints(t *testing.T) {
	out := analyzeFixtureFile(t)
	for _, want := range []string{
		"## Constraints",
		"iota   A,B @29,32  splitting the const block changes iota values",
		"init   init @34,34  runs in file+source order; moving reorders package init",
		"build  //go:build linux @1  whole file carries this constraint; any sink must carry it too",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("Constraints missing %q in:\n%s", want, out)
		}
	}
}

func TestAnalyze_Cycles(t *testing.T) {
	out := analyzeFixtureFile(t)
	if !strings.Contains(out, "## Cycles (cannot be separated)") {
		t.Fatalf("missing Cycles section:\n%s", out)
	}
	// Update and handleKey are mutually recursive; members in source order.
	if !strings.Contains(out, "App.Update ↔ App.handleKey") {
		t.Errorf("expected Update↔handleKey cycle in:\n%s", out)
	}
	// Init/greet/newApp are acyclic and must not appear as a cycle line.
	if strings.Contains(out, "App.Init ↔") || strings.Contains(out, "↔ App.greet") {
		t.Errorf("acyclic methods reported as a cycle in:\n%s", out)
	}
}

// TestAnalyze_NoSpuriousSectionsWhenClean pins that the optional sections are
// omitted entirely when a file has no methods, no constraints, and no cycles.
func TestAnalyze_NoSpuriousSectionsWhenClean(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "clean.go")
	src := "package clean\n\nfunc A() int { return B() }\n\nfunc B() int { return 1 }\n"
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := analyzeFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, absent := range []string{"## Receivers", "## Constraints", "## Cycles"} {
		if strings.Contains(out, absent) {
			t.Errorf("clean file should omit %q, got:\n%s", absent, out)
		}
	}
	if !strings.Contains(out, "app.go") && !strings.Contains(out, "clean.go, func A() int  @3,3  refs:B") {
		t.Errorf("expected A→B ref line, got:\n%s", out)
	}
}

// analyzeSrc writes src to a temp .go file and returns its rendered map.
func analyzeSrc(t *testing.T, name, src string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := analyzeFile(path)
	if err != nil {
		t.Fatalf("analyzeFile: %v", err)
	}
	return out
}

// TestAnalyze_MultiNameValueSpecNoPhantomRefs pins that the declared names of
// a multi-name var/const spec are NOT treated as references to one another
// (which previously fabricated a bogus cycle between siblings).
func TestAnalyze_MultiNameValueSpecNoPhantomRefs(t *testing.T) {
	out := analyzeSrc(t, "m.go", "package demo\n\nvar a, b int\n\nfunc f() {}\n")
	for _, bad := range []string{"refs:a", "refs:b", "↔", "## Cycles"} {
		if strings.Contains(out, bad) {
			t.Errorf("multi-name spec leaked %q into:\n%s", bad, out)
		}
	}
	// A genuine sibling reference (b initialised from a) IS a real edge.
	out2 := analyzeSrc(t, "m.go", "package demo\n\nvar a, b = 1, a\n")
	if !strings.Contains(out2, "var b int") && !strings.Contains(out2, "var b  @3,3  refs:a") {
		// b's value is `a`, so b → a is a real ref; a → b must not appear.
		if !strings.Contains(out2, "refs:a") {
			t.Errorf("expected b→a ref, got:\n%s", out2)
		}
	}
	for line := range strings.SplitSeq(out2, "\n") {
		if strings.HasPrefix(line, "m.go, var a ") && strings.Contains(line, "refs:b") {
			t.Errorf("a must not reference sibling b: %s", line)
		}
	}
}

// TestAnalyze_GenericsRenderTypeParams pins that generic type parameters are
// preserved in signatures: dropping them leaves undeclared identifiers in the
// published map and collapses Repo[T] with a non-generic Repo.
func TestAnalyze_GenericsRenderTypeParams(t *testing.T) {
	src := "package demo\n\n" +
		"func Map[T, U any](xs []T, fn func(T) U) []U { return nil }\n\n" +
		"type Repo[T any] struct{ items []T }\n\n" +
		"func (r Repo[T]) Add(x T) {}\n"
	out := analyzeSrc(t, "g.go", src)
	for _, want := range []string{
		"func Map[T, U any]([]T, func(T) U) []U",
		"type Repo[T any] struct",
		"method (Repo[T]) Add(T)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("generics: missing %q in:\n%s", want, out)
		}
	}
}

func TestGoldenAnalyze(t *testing.T) {
	out := analyzeFixtureFile(t)
	checkGolden(t, "analyze.md", []byte(out))
}

// TestRunCLI_Analyze drives the real CLI: the structural map prints to
// stdout with exit 0, a missing target is a usage error (exit 2), a missing
// file is an operation error (exit 1), and a directory is a usage error
// (package mode unimplemented).
func TestRunCLI_Analyze(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.go")
	if err := os.WriteFile(path, []byte(analyzeFixture), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("success", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		if code := RunCLI([]string{"-analyze", path}, nil, &stdout, &stderr); code != 0 {
			t.Fatalf("exit %d, stderr:\n%s", code, stderr.String())
		}
		if !strings.HasPrefix(stdout.String(), "# analyze app.go") {
			t.Errorf("stdout = %q", stdout.String())
		}
	})

	t.Run("equals form", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		if code := RunCLI([]string{"-analyze=" + path}, nil, &stdout, &stderr); code != 0 {
			t.Fatalf("exit %d, stderr:\n%s", code, stderr.String())
		}
		if !strings.HasPrefix(stdout.String(), "# analyze app.go") {
			t.Errorf("-analyze=<file> stdout = %q", stdout.String())
		}
	})

	t.Run("missing target", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		if code := RunCLI([]string{"-analyze"}, nil, &stdout, &stderr); code != 2 {
			t.Fatalf("exit %d, want 2", code)
		}
	})

	t.Run("missing file", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		if code := RunCLI([]string{"-analyze", filepath.Join(dir, "nope.go")}, nil, &stdout, &stderr); code != 1 {
			t.Fatalf("exit %d, want 1; stderr:\n%s", code, stderr.String())
		}
	})

	t.Run("directory is usage error", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		if code := RunCLI([]string{"-analyze", dir}, nil, &stdout, &stderr); code != 2 {
			t.Fatalf("exit %d, want 2; stderr:\n%s", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "package (directory) mode is not yet implemented") {
			t.Errorf("stderr = %q", stderr.String())
		}
	})
}
