package mover

import (
	"strings"
	"testing"
)

// renderFiles renders both halves of one op — a test convenience around
// renderSource + renderSink. Production renders them separately in runSplit
// (and never renders the source on copy), so this lives with the tests.
func renderFiles(op renderOp) ([]byte, []byte, error) {
	srcBytes, err := renderSource(op)
	if err != nil {
		return nil, nil, err
	}
	sinkBytes, err := renderSink(op)
	if err != nil {
		return nil, nil, err
	}
	return srcBytes, sinkBytes, nil
}

func TestRender_AddsImportToNewSink(t *testing.T) {
	fset, src := mustParse(t, `package p

import "fmt"

func Foo() { fmt.Println("hi") }
func Bar() {}
`)
	ms, _ := selectDecls(src, Config{Regex: "^Foo"})
	ex := extractMatches(fset, src, ms)
	op := buildRenderOp(fset, nil, "src.go", "sink.go", src, nil, ex, false)
	srcBytes, sinkBytes, err := renderFiles(op)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if !strings.Contains(string(sinkBytes), `"fmt"`) {
		t.Fatalf("sink missing fmt import:\n%s", sinkBytes)
	}
	if !strings.Contains(string(sinkBytes), "Foo") {
		t.Fatalf("sink missing Foo:\n%s", sinkBytes)
	}
	if !strings.Contains(string(srcBytes), "Foo") {
		t.Fatalf("copy must leave src with Foo:\n%s", srcBytes)
	}
}

// TestRender_NewSinkInheritsBuildConstraint pins the carry side of the decided
// behavior change: a new sink rendered from a build-constrained source receives
// the source's //go:build line, placed before the package clause.
func TestRender_NewSinkInheritsBuildConstraint(t *testing.T) {
	fset, src := mustParse(t, "//go:build linux\n\npackage p\n\nfunc Foo() {}\nfunc Bar() {}\n")
	ms, _ := selectDecls(src, Config{Regex: "^Foo", Move: true})
	ex := extractMatches(fset, src, ms)
	op := buildRenderOp(fset, nil, "src_linux.go", "sink_linux.go", src, nil, ex, true)
	_, sinkBytes, err := renderFiles(op)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	got := string(sinkBytes)
	if !strings.Contains(got, "//go:build linux") {
		t.Fatalf("new sink missing inherited build constraint:\n%s", got)
	}
	constraintIdx := strings.Index(got, "//go:build linux")
	pkgIdx := strings.Index(got, "package p")
	if constraintIdx < 0 || pkgIdx < 0 || constraintIdx > pkgIdx {
		t.Fatalf("build constraint must precede the package clause:\n%s", got)
	}
}

func TestStripPackageClause_StripsClause(t *testing.T) {
	body, err := stripPackageClause([]byte("package p\n\nfunc Foo() {}\n"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.Contains(string(body), "package p") {
		t.Fatalf("package clause not stripped:\n%s", body)
	}
	if !strings.Contains(string(body), "func Foo") {
		t.Fatalf("moved body content lost:\n%s", body)
	}
}

func TestStripPackageClause_NoNewlineErrorsNotDrops(t *testing.T) {
	// A printed *ast.File always terminates its package clause with a newline.
	// A "package X" with no trailing newline is an impossible state; it must
	// fail loud rather than return nil, which would silently drop every moved
	// declaration and report success (HIGH #1).
	body, err := stripPackageClause([]byte("package p"))
	if err == nil {
		t.Fatalf("expected error for package clause without newline, got body %q", body)
	}
}

func TestStripPackageClause_NoClauseErrorsNotDrops(t *testing.T) {
	// printNode always emits a package clause for a valid *ast.File; its
	// absence is an impossible state that must fail loud, not pass content
	// through (or drop it) silently.
	body, err := stripPackageClause([]byte("func Foo() {}\n"))
	if err == nil {
		t.Fatalf("expected error for bytes without package clause, got body %q", body)
	}
}

func TestRender_RemovesUnusedImportOnMove(t *testing.T) {
	fset, src := mustParse(t, `package p

import "fmt"

func Foo() { fmt.Println("hi") }
func Bar() {}
`)
	ms, _ := selectDecls(src, Config{Regex: "^Foo"})
	ex := extractMatches(fset, src, ms)
	op := buildRenderOp(fset, nil, "src.go", "sink.go", src, nil, ex, true /*move*/)
	op.applyMove()
	srcBytes, _, err := renderFiles(op)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if strings.Contains(string(srcBytes), `"fmt"`) {
		t.Fatalf("src still imports fmt after moving its only user:\n%s", srcBytes)
	}
	if strings.Contains(string(srcBytes), "Foo") {
		t.Fatalf("src still has Foo after move:\n%s", srcBytes)
	}
}
