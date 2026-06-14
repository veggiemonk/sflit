package mover

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// pkgFixture is a two-file package exercising every package-mode-specific fact:
// a cross-file cohesion edge (App -> Store, newApp -> Store), a cross-file
// cycle (alpha <-> beta), per-file constraints (build/iota/init all on
// store.go), and a receiver whose methods stay in one file.
var pkgFixtureFiles = map[string]string{
	"model.go": `package demo

import "fmt"

type App struct {
	store *Store
}

func (a *App) Init() string { return a.greet() }

func (a *App) greet() string { return fmt.Sprintf("hi") }

func newApp(s *Store) *App { return &App{store: s} }

func alpha() { beta() }
`,
	"store.go": `//go:build linux

package demo

import "strings"

type Store struct{ label string }

func beta() { alpha() }

var prefix = strings.Repeat("-", 3)

const (
	A = iota
	B
)

func init() { _ = prefix }
`,
	// A test file must be excluded from package mode.
	"model_test.go": `package demo

func TestApp() { _ = newApp(nil) }
`,
}

// writePkgFixture writes pkgFixtureFiles into a temp dir, chdir's into it, and
// returns "." so output (header + JSON top-level file) is machine-independent.
func writePkgFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for name, src := range pkgFixtureFiles {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(dir)
	return "."
}

func TestAnalyzePkg_CrossFileRefs(t *testing.T) {
	out, err := analyzePkg(writePkgFixture(t))
	if err != nil {
		t.Fatalf("analyzePkg: %v", err)
	}
	// App (model.go) references Store (store.go): a cross-file cohesion edge the
	// per-file parser cannot resolve via ast.Object — only the package-wide name
	// set recovers it.
	for _, want := range []string{
		"model.go, type App struct  @5,7  refs:Store",
		"model.go, func newApp(*Store) *App  @13,13  refs:Store,App",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing cross-file ref line %q in:\n%s", want, out)
		}
	}
}

func TestAnalyzePkg_CrossFileCycle(t *testing.T) {
	out, err := analyzePkg(writePkgFixture(t))
	if err != nil {
		t.Fatalf("analyzePkg: %v", err)
	}
	if !strings.Contains(out, "alpha ↔ beta") {
		t.Errorf("cross-file cycle alpha↔beta missing in:\n%s", out)
	}
}

func TestAnalyzePkg_Subsections(t *testing.T) {
	out, err := analyzePkg(writePkgFixture(t))
	if err != nil {
		t.Fatalf("analyzePkg: %v", err)
	}
	for _, want := range []string{"### model.go\n", "### store.go\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing per-file subsection %q in:\n%s", want, out)
		}
	}
	if i, j := strings.Index(out, "### model.go"), strings.Index(out, "### store.go"); i < 0 || j < 0 || i > j {
		t.Errorf("subsections out of sorted file order in:\n%s", out)
	}
}

func TestAnalyzePkg_ConstraintsCarryFile(t *testing.T) {
	out, err := analyzePkg(writePkgFixture(t))
	if err != nil {
		t.Fatalf("analyzePkg: %v", err)
	}
	for _, want := range []string{
		"iota   store.go A,B @",
		"init   store.go init @",
		"build  store.go //go:build linux @1",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("constraint missing file attribution %q in:\n%s", want, out)
		}
	}
}

func TestAnalyzePkg_Header(t *testing.T) {
	out, err := analyzePkg(writePkgFixture(t))
	if err != nil {
		t.Fatalf("analyzePkg: %v", err)
	}
	if !strings.HasPrefix(out, "# analyze .\n") {
		t.Errorf("header should start with the directory target, got:\n%s", out)
	}
	// 2 files, not 3: model_test.go is excluded.
	if !strings.Contains(out, "demo — 2 files,") {
		t.Errorf("header should report 2 (non-test) files, got:\n%s", out)
	}
}

func TestAnalyzePkg_ExcludesTestFiles(t *testing.T) {
	got, _ := analyzePkgJSONHelper(t, writePkgFixture(t))
	for _, d := range got.Declarations {
		if d.Name == "TestApp" {
			t.Errorf("test-file decl TestApp leaked into the package map")
		}
		if strings.HasSuffix(d.File, "_test.go") {
			t.Errorf("decl %q sourced from an excluded test file %q", d.Name, d.File)
		}
	}
}

func TestAnalyzePkg_MultiPackageIsUsageError(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "a.go"), "package foo\n\nfunc A() {}\n")
	mustWrite(t, filepath.Join(dir, "b.go"), "package main\n\nfunc main() {}\n")
	_, err := analyzePkg(dir)
	if err == nil {
		t.Fatal("want usage error for a directory with two packages")
	}
	if !asUsageError(err) {
		t.Errorf("want UsageError, got %T: %v", err, err)
	}
	if !strings.Contains(err.Error(), "multiple packages") {
		t.Errorf("error should name the conflict: %v", err)
	}
}

func TestAnalyzePkg_EmptyDirIsUsageError(t *testing.T) {
	_, err := analyzePkg(t.TempDir())
	if err == nil || !asUsageError(err) {
		t.Fatalf("want usage error for an empty directory, got %v", err)
	}
}

func TestAnalyzePkgJSON_PerDeclFile(t *testing.T) {
	got, _ := analyzePkgJSONHelper(t, writePkgFixture(t))
	if got.File != "." {
		t.Errorf("top-level file = %q, want the analyzed target %q", got.File, ".")
	}
	byName := map[string]analyzeDecl{}
	for _, d := range got.Declarations {
		byName[d.Name] = d
	}
	if byName["App"].File != "model.go" {
		t.Errorf("App.file = %q, want model.go", byName["App"].File)
	}
	if byName["Store"].File != "store.go" {
		t.Errorf("Store.file = %q, want store.go", byName["Store"].File)
	}
}

func TestGoldenAnalyzePkg(t *testing.T) {
	out, err := analyzePkg(writePkgFixture(t))
	if err != nil {
		t.Fatalf("analyzePkg: %v", err)
	}
	checkGolden(t, "analyze_pkg.md", []byte(out))
}

func TestGoldenAnalyzePkgJSON(t *testing.T) {
	raw, err := analyzePkgJSON(writePkgFixture(t))
	if err != nil {
		t.Fatalf("analyzePkgJSON: %v", err)
	}
	checkGolden(t, "analyze_pkg.json", []byte(raw))
}

func analyzePkgJSONHelper(t *testing.T, target string) (analyzeJSON, string) {
	t.Helper()
	raw, err := analyzePkgJSON(target)
	if err != nil {
		t.Fatalf("analyzePkgJSON: %v", err)
	}
	var got analyzeJSON
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, raw)
	}
	return got, raw
}

func mustWrite(t *testing.T, path, src string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
}

func asUsageError(err error) bool {
	_, ok := errors.AsType[UsageError](err)
	return ok
}
