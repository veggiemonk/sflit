package mover

import (
	"strings"
	"testing"
)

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
	// "package X" with no trailing newline is impossible from a printed
	// *ast.File; it must fail loud, not return nil and drop every moved
	// declaration while reporting success (HIGH #1).
	body, err := stripPackageClause([]byte("package p"))
	if err == nil {
		t.Fatalf("expected error for package clause without newline, got body %q", body)
	}
}

func TestStripPackageClause_NoClauseErrorsNotDrops(t *testing.T) {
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
