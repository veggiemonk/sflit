package mover

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// analyzeFixture exercises every annotation the analyze map emits:
// receiver-self method refs, a mutual-recursion cycle, a package-level ref
// (newApp → App) whose composite-literal field name (name:) must NOT become a
// false ref, two distinct import uses, an iota const block, init, and a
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
	if !strings.Contains(out, "App.Update ↔ App.handleKey") {
		t.Errorf("expected Update↔handleKey cycle in:\n%s", out)
	}
	if strings.Contains(out, "App.Init ↔") || strings.Contains(out, "↔ App.greet") {
		t.Errorf("acyclic methods reported as a cycle in:\n%s", out)
	}
}

// The optional sections are omitted entirely when a file has no methods, no
// constraints, and no cycles.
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

// The declared names of a multi-name var/const spec must NOT be treated as
// references to one another, which previously fabricated a bogus sibling cycle.
func TestAnalyze_MultiNameValueSpecNoPhantomRefs(t *testing.T) {
	out := analyzeSrc(t, "m.go", "package demo\n\nvar a, b int\n\nfunc f() {}\n")
	for _, bad := range []string{"refs:a", "refs:b", "↔", "## Cycles"} {
		if strings.Contains(out, bad) {
			t.Errorf("multi-name spec leaked %q into:\n%s", bad, out)
		}
	}
	// b's value is `a`, so b → a is a real edge; a → b must not appear.
	out2 := analyzeSrc(t, "m.go", "package demo\n\nvar a, b = 1, a\n")
	if !strings.Contains(out2, "var b int") && !strings.Contains(out2, "var b  @3,3  refs:a") {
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

// Generic type parameters must be preserved in signatures: dropping them
// leaves undeclared identifiers in the published map and collapses Repo[T]
// with a non-generic Repo.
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

func analyzeTargetJSONHelper(t *testing.T, name, src string) (analyzeJSON, string) {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	raw, err := analyzeTargetJSON(p)
	if err != nil {
		t.Fatalf("analyzeTargetJSON: %v", err)
	}
	var got analyzeJSON
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatalf("json.Unmarshal: %v\nraw:\n%s", err, raw)
	}
	return got, raw
}

// Verifies the contract facts an orchestrator consumes when piping
// analyze→plan, run against write.go (a real source file in this package).
func TestAnalyzeJSON_WriteGo(t *testing.T) {
	raw, err := analyzeTargetJSON("write.go")
	if err != nil {
		t.Fatalf("analyzeTargetJSON(write.go): %v", err)
	}
	var got analyzeJSON
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatalf("json.Unmarshal: %v\nraw:\n%s", err, raw)
	}

	if got.Package != "mover" {
		t.Errorf("package = %q, want %q", got.Package, "mover")
	}
	if len(got.Declarations) != 10 {
		t.Errorf("declaration count = %d, want 10", len(got.Declarations))
	}
	var lockAll *analyzeDecl
	for i := range got.Declarations {
		if got.Declarations[i].Key == "commit.lockAll" {
			lockAll = &got.Declarations[i]
			break
		}
	}
	if lockAll == nil {
		t.Fatalf("declaration commit.lockAll not found; keys: %v", declKeySlice(got.Declarations))
	}
	if lockAll.Kind != "method" {
		t.Errorf("commit.lockAll kind = %q, want %q", lockAll.Kind, "method")
	}
	if lockAll.Receiver != "commit" {
		t.Errorf("commit.lockAll receiver = %q, want %q", lockAll.Receiver, "commit")
	}
	if !containsStr(lockAll.Refs, "canonicalLockOrder") {
		t.Errorf("commit.lockAll refs missing canonicalLockOrder; refs: %v", lockAll.Refs)
	}
	if !containsStr(lockAll.Refs, "commit.lockSnaps") {
		t.Errorf("commit.lockAll refs missing commit.lockSnaps; refs: %v", lockAll.Refs)
	}

	mdOut, err := analyzeTarget("write.go")
	if err != nil {
		t.Fatalf("analyzeTarget(write.go): %v", err)
	}
	assertSameDeclKeys(t, got, mdOut, "write.go")
}

// assertSameDeclKeys asserts the JSON map (got) and the Markdown map (md) name
// the exact same set of declaration keys — both directions, so a dropped JSON
// decl is caught even when a spurious add keeps the count equal. fileName is
// the per-line prefix the Markdown decl lines carry ("<file>, <sig>  @s,e …").
func assertSameDeclKeys(t *testing.T, got analyzeJSON, md, fileName string) {
	t.Helper()
	jsonKeys := make(map[string]bool, len(got.Declarations))
	for i := range got.Declarations {
		jsonKeys[got.Declarations[i].Key] = true
	}
	mdKeys := markdownDeclKeys(md, fileName)
	if !maps.Equal(jsonKeys, mdKeys) {
		t.Errorf(
			"declaration key sets differ between JSON and Markdown:\n  in JSON only:     %v\n  in Markdown only: %v\nMarkdown:\n%s",
			keysOnlyIn(jsonKeys, mdKeys),
			keysOnlyIn(mdKeys, jsonKeys),
			md,
		)
	}
}

// markdownDeclKeys parses the "<file>, <sig>  @s,e …" declaration lines of the
// Markdown map into the same key vocabulary the JSON `key` field uses, so the
// two projections can be compared as sets. Lines that do not start with the
// file prefix (the Receivers/Constraints/Cycles sections, headers) are skipped.
func markdownDeclKeys(md, fileName string) map[string]bool {
	prefix := fileName + ", "
	keys := map[string]bool{}
	for line := range strings.SplitSeq(md, "\n") {
		rest, ok := strings.CutPrefix(line, prefix)
		if !ok {
			continue
		}
		sig, _, _ := strings.Cut(rest, "  @")
		keys[markdownDeclKey(sig)] = true
	}
	return keys
}

// markdownDeclKey maps a rendered Markdown signature back to the JSON `key`,
// mirroring declFact.key() in reverse. The receiver and func/type names carry
// type params in the Markdown ("(Repo[T]) Add", "func Map[T any]", "type
// Box[T] struct") but the JSON key uses the base name ("Repo.Add", "Map",
// "type Box"); leadingIdent stops at the first '[' so both sides agree.
func markdownDeclKey(sig string) string {
	switch {
	case strings.HasPrefix(sig, "method ("):
		rest := sig[len("method ("):]
		i := strings.IndexByte(rest, ')')
		recv := leadingIdent(rest[:i])
		name := leadingIdent(strings.TrimSpace(rest[i+1:]))
		return recv + "." + name
	case strings.HasPrefix(sig, "func "):
		return leadingIdent(sig[len("func "):])
	case strings.HasPrefix(sig, "type "):
		return "type " + leadingIdent(sig[len("type "):])
	case strings.HasPrefix(sig, "var "):
		return "var " + leadingIdent(sig[len("var "):])
	case strings.HasPrefix(sig, "const "):
		return "const " + leadingIdent(sig[len("const "):])
	}
	return sig
}

// leadingIdent returns the identifier at the start of s, stopping at the first
// space, '(' or '[': "Box[T any] struct" → "Box"; "newApp(string) App" →
// "newApp"; "init()" → "init"; "App struct" → "App".
func leadingIdent(s string) string {
	if i := strings.IndexAny(s, " (["); i >= 0 {
		return s[:i]
	}
	return s
}

// keysOnlyIn returns the keys present in a but not b, sorted for stable test
// diagnostics.
func keysOnlyIn(a, b map[string]bool) []string {
	var only []string
	for k := range a {
		if !b[k] {
			only = append(only, k)
		}
	}
	slices.Sort(only)
	return only
}

func TestAnalyzeJSON_FixtureAllFacts(t *testing.T) {
	got, _ := analyzeTargetJSONHelper(t, "app.go", analyzeFixture)

	if got.Package != "demo" {
		t.Errorf("package = %q, want demo", got.Package)
	}
	if len(got.Declarations) != 11 {
		t.Errorf("declaration count = %d, want 11", len(got.Declarations))
	}

	appMethods, ok := got.Receivers["App"]
	if !ok {
		t.Fatalf("receivers missing App; got %v", got.Receivers)
	}
	if len(appMethods) != 4 {
		t.Errorf("App receiver methods count = %d, want 4; methods: %v", len(appMethods), appMethods)
	}

	kindsFound := map[string]bool{}
	for _, c := range got.Constraints {
		kindsFound[c.Kind] = true
	}
	for _, wantKind := range []string{"iota", "init", "build"} {
		if !kindsFound[wantKind] {
			t.Errorf("constraints missing kind %q; constraints: %v", wantKind, got.Constraints)
		}
	}

	cycleFound := false
	for _, cyc := range got.Cycles {
		if containsStr(cyc, "App.Update") && containsStr(cyc, "App.handleKey") {
			cycleFound = true
		}
	}
	if !cycleFound {
		t.Errorf("App.Update↔App.handleKey cycle not found; cycles: %v", got.Cycles)
	}
}

func TestAnalyzeJSON_DeclKeysMatchMarkdown(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "app.go")
	if err := os.WriteFile(p, []byte(analyzeFixture), 0o600); err != nil {
		t.Fatal(err)
	}
	raw, err := analyzeTargetJSON(p)
	if err != nil {
		t.Fatalf("analyzeTargetJSON: %v", err)
	}
	var got analyzeJSON
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	mdOut, err := analyzeTarget(p)
	if err != nil {
		t.Fatalf("analyzeTarget: %v", err)
	}
	assertSameDeclKeys(t, got, mdOut, "app.go")
}

// analyzeGenericFixture exercises generic-receiver methods (value and pointer)
// and a generic func, where the Markdown renders the type params ("(Repo[T])
// Add") but the JSON key uses the base name ("Repo.Add").
const analyzeGenericFixture = `package demo

type Repo[T any] struct{ items []T }

func (r Repo[T]) Add(x T) { r.items = append(r.items, x) }

func (r *Repo[T]) Len() int { return len(r.items) }

func Map[T, U any](xs []T, f func(T) U) []U { return nil }
`

func TestAnalyzeJSON_GenericReceiverRoundTrip(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "repo.go")
	if err := os.WriteFile(p, []byte(analyzeGenericFixture), 0o600); err != nil {
		t.Fatal(err)
	}
	raw, err := analyzeTargetJSON(p)
	if err != nil {
		t.Fatalf("analyzeTargetJSON: %v", err)
	}
	var got analyzeJSON
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	mdOut, err := analyzeTarget(p)
	if err != nil {
		t.Fatalf("analyzeTarget: %v", err)
	}
	assertSameDeclKeys(t, got, mdOut, "repo.go")
}

// A directory target must return a UsageError (maps to exit 2).
func TestAnalyzeJSON_DirectoryReturnsUsageError(t *testing.T) {
	dir := t.TempDir()
	_, err := analyzeTargetJSON(dir)
	if err == nil {
		t.Fatal("expected error for directory target, got nil")
	}
	var usageErr UsageError
	if !errors.As(err, &usageErr) {
		t.Errorf("expected UsageError, got %T: %v", err, err)
	}
}

func TestAnalyzeJSON_MissingFileReturnsError(t *testing.T) {
	_, err := analyzeTargetJSON(filepath.Join(t.TempDir(), "no_such_file.go"))
	if err == nil {
		t.Fatal("expected error for missing file, got nil")
	}
}

func TestAnalyzeJSON_PrettyPrinted(t *testing.T) {
	got, raw := analyzeTargetJSONHelper(t, "p.go", "package p\n\nfunc F() {}\n")
	_ = got
	if !strings.Contains(raw, "\n  ") {
		t.Errorf("JSON output does not appear to be 2-space indented:\n%s", raw)
	}
}

func TestAnalyzeJSON_GoldenWriteGo(t *testing.T) {
	raw, err := analyzeTargetJSON("write.go")
	if err != nil {
		t.Fatalf("analyzeTargetJSON(write.go): %v", err)
	}
	checkGolden(t, "analyze_write.json", []byte(raw+"\n"))
}

func declKeySlice(decls []analyzeDecl) []string {
	out := make([]string, len(decls))
	for i := range decls {
		out[i] = decls[i].Key
	}
	return out
}

func containsStr(slice []string, s string) bool {
	return slices.Contains(slice, s)
}

func TestRunCLI_Analyze(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.go")
	if err := os.WriteFile(path, []byte(analyzeFixture), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("success", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		if code := RunCLI([]string{"analyze", path}, nil, &stdout, &stderr); code != 0 {
			t.Fatalf("exit %d, stderr:\n%s", code, stderr.String())
		}
		if !strings.HasPrefix(stdout.String(), "# analyze app.go") {
			t.Errorf("stdout = %q", stdout.String())
		}
	})

	t.Run("json flag after target", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		if code := RunCLI([]string{"analyze", path, "-json"}, nil, &stdout, &stderr); code != 0 {
			t.Fatalf("exit %d, stderr:\n%s", code, stderr.String())
		}
		if !strings.HasPrefix(stdout.String(), "{") {
			t.Errorf("analyze <file> -json stdout = %q", stdout.String())
		}
	})

	t.Run("missing target", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		if code := RunCLI([]string{"analyze"}, nil, &stdout, &stderr); code != 2 {
			t.Fatalf("exit %d, want 2", code)
		}
	})

	t.Run("missing file", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		if code := RunCLI(
			[]string{"analyze", filepath.Join(dir, "nope.go")},
			nil,
			&stdout,
			&stderr,
		); code != 1 {
			t.Fatalf("exit %d, want 1; stderr:\n%s", code, stderr.String())
		}
	})

	t.Run("directory is package mode", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		if code := RunCLI([]string{"analyze", dir}, nil, &stdout, &stderr); code != 0 {
			t.Fatalf("exit %d, want 0; stderr:\n%s", code, stderr.String())
		}
		if !strings.HasPrefix(stdout.String(), "# analyze "+dir+"\n") {
			t.Errorf("stdout = %q", stdout.String())
		}
		if !strings.Contains(stdout.String(), "demo — 1 files,") {
			t.Errorf("package header missing file count: %q", stdout.String())
		}
	})
}
