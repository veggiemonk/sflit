package mover

import (
	"strings"
	"testing"
)

func TestSemEqual_SameDeclSet(t *testing.T) {
	a := []string{"package p\nfunc Foo(){}\nfunc Bar(){}\n"}
	b := []string{"package p\nfunc Foo(){}\n", "package p\nfunc Bar(){}\n"}
	if err := SemEqual(a, b); err != nil {
		t.Fatalf("want equal, got %v", err)
	}
}

func TestSemEqual_DiffDeclSet(t *testing.T) {
	a := []string{"package p\nfunc Foo(){}\n"}
	b := []string{"package p\nfunc Bar(){}\n"}
	if err := SemEqual(a, b); err == nil {
		t.Fatal("want inequality")
	}
}

func TestSemEqual_Methods(t *testing.T) {
	a := []string{"package p\ntype R struct{}\nfunc (r R) Foo() {}\n"}
	b := []string{"package p\ntype R struct{}\n", "package p\nfunc (r R) Foo() {}\n"}
	if err := SemEqual(a, b); err != nil {
		t.Fatalf("want equal, got %v", err)
	}
}

// A decl landing in BOTH files after a move must be rejected by the multiset
// comparison even though the key set is equal.
func TestSemEqual_DuplicateDecl(t *testing.T) {
	a := []string{"package p\nfunc Foo(){}\nfunc Bar(){}\n"}
	b := []string{"package p\nfunc Foo(){}\nfunc Bar(){}\n", "package p\nfunc Foo(){}\n"}
	err := SemEqual(a, b)
	if err == nil {
		t.Fatal("want duplicate-decl inequality")
	}
	if !strings.Contains(err.Error(), "Foo") {
		t.Fatalf("error should name the duplicated decl, got: %v", err)
	}
}

func TestSemEqual_ChangedBody(t *testing.T) {
	a := []string{"package p\nfunc Foo() int { return 1 }\n"}
	b := []string{"package p\nfunc Foo() int { return 2 }\n"}
	err := SemEqual(a, b)
	if err == nil {
		t.Fatal("want changed-body inequality")
	}
	if !strings.Contains(err.Error(), "Foo") {
		t.Fatalf("error should name the changed decl, got: %v", err)
	}
}

func TestSemEqual_ChangedSignature(t *testing.T) {
	a := []string{"package p\nfunc Foo(n int) {}\n"}
	b := []string{"package p\nfunc Foo(n string) {}\n"}
	if err := SemEqual(a, b); err == nil {
		t.Fatal("want changed-signature inequality")
	}
}

func TestSemEqual_LostDocComment(t *testing.T) {
	a := []string{"package p\n\n// Foo does foo.\nfunc Foo() {}\n"}
	b := []string{"package p\n\nfunc Foo() {}\n"}
	err := SemEqual(a, b)
	if err == nil {
		t.Fatal("want lost-doc-comment inequality")
	}
	if !strings.Contains(err.Error(), "Foo") {
		t.Fatalf("error should name the decl, got: %v", err)
	}
}

func TestSemEqual_LostInBodyComment(t *testing.T) {
	a := []string{"package p\nfunc Foo() {\n\t// load-bearing note\n\t_ = 1\n}\n"}
	b := []string{"package p\nfunc Foo() {\n\t_ = 1\n}\n"}
	if err := SemEqual(a, b); err == nil {
		t.Fatal("want lost-in-body-comment inequality")
	}
}

func TestSemEqual_PackageRenamed(t *testing.T) {
	a := []string{"package p\nfunc Foo() {}\n"}
	b := []string{"package q\nfunc Foo() {}\n"}
	if err := SemEqual(a, b); err == nil {
		t.Fatal("want package-name inequality")
	}
}

// Grouping changes must NOT be inequality: specs travel intact between
// groups and standalone decls.
func TestSemEqual_PartialGroupSplit(t *testing.T) {
	a := []string{"package p\n\nvar (\n\t// a is a.\n\ta = 1\n\tb = 2\n)\n"}
	b := []string{
		"package p\n\nvar b = 2\n",
		"package p\n\n// a is a.\nvar a = 1\n",
	}
	if err := SemEqual(a, b); err != nil {
		t.Fatalf("want equal across group split, got %v", err)
	}
}

func TestSemEqual_GroupedConstSplit(t *testing.T) {
	a := []string{"package p\n\nconst (\n\tA = \"a\" // inline a\n\tB = \"b\"\n)\n"}
	b := []string{
		"package p\n\nconst B = \"b\"\n",
		"package p\n\nconst A = \"a\" // inline a\n",
	}
	if err := SemEqual(a, b); err != nil {
		t.Fatalf("want equal across const group split, got %v", err)
	}
}

// A one-to-one multi-name ValueSpec (`var a, b = 1, 2`) narrowed into
// per-name specs across two files must stay EQUAL: the split loses nothing.
func TestSemEqual_MultiNameOneToOneSplit(t *testing.T) {
	before := []string{"package p\n\nvar a, b = 1, 2\n"}
	after := []string{
		"package p\n\nvar a = 1\n",
		"package p\n\nvar b = 2\n",
	}
	if err := SemEqual(before, after); err != nil {
		t.Fatalf("want equal across one-to-one multi-name split, got %v", err)
	}
}

// A shared-value spec (`var a, b = f()`) travels whole; equality holds for
// the whole-spec move, but one name vanishing must still be caught.
func TestSemEqual_MultiNameSharedValueWhole(t *testing.T) {
	src := "package p\n\nfunc f() (int, int) { return 1, 2 }\n"
	before := []string{src + "\nvar a, b = f()\n"}
	after := []string{src + "\nvar a, b = f()\n"}
	if err := SemEqual(before, after); err != nil {
		t.Fatalf("want equal for whole shared-value spec, got %v", err)
	}
	dropped := []string{src + "\nvar a = 1\n"}
	if err := SemEqual(before, dropped); err == nil {
		t.Fatal("want inequality: shared-value spec lost a name")
	}
}

func TestSemEqual_FormatAndImportChurn(t *testing.T) {
	a := []string{"package p\n\nimport \"fmt\"\n\nfunc Foo()    {fmt.Println( \"x\" )}\n"}
	b := []string{
		"package p\n",
		"package p\n\nimport \"fmt\"\n\nfunc Foo() { fmt.Println(\"x\") }\n",
	}
	if err := SemEqual(a, b); err != nil {
		t.Fatalf("want equal under gofmt drift and import move, got %v", err)
	}
}

// Group-level doc on a var/const/type block must participate in equality;
// the oracle was blind to a dropped block-level doc before the fix.
func TestSemEqual_LostGroupDocComment(t *testing.T) {
	before := []string{"package p\n// Block doc.\nvar (\n\ta = 1\n)\n"}
	after := []string{"package p\nvar (\n\ta = 1\n)\n"}
	err := SemEqual(before, after)
	if err == nil {
		t.Fatal("want inequality: group-level doc was dropped")
	}
	if !strings.Contains(err.Error(), "a") {
		t.Fatalf("error should name the affected unit, got: %v", err)
	}
}

func TestSemEqual_AddedGroupDocComment(t *testing.T) {
	before := []string{"package p\nvar (\n\ta = 1\n)\n"}
	after := []string{"package p\n// Block doc.\nvar (\n\ta = 1\n)\n"}
	err := SemEqual(before, after)
	if err == nil {
		t.Fatal("want inequality: group-level doc was added")
	}
	if !strings.Contains(err.Error(), "a") {
		t.Fatalf("error should name the affected unit, got: %v", err)
	}
}

// Ungrouped spelling with doc vs grouped spelling with the same doc must be
// EQUAL — the oracle deliberately allows regrouping.
func TestSemEqual_RegroupingWithDocIsEqual(t *testing.T) {
	ungrouped := []string{"package p\n// D\nvar a = 1\n"}
	grouped := []string{"package p\n// D\nvar (\n\ta = 1\n)\n"}
	if err := SemEqual(ungrouped, grouped); err != nil {
		t.Fatalf("want equal: ungrouped vs grouped with same doc; got %v", err)
	}
}

func TestSemEqual_ParseError(t *testing.T) {
	if err := SemEqual([]string{"package p\nfunc {"}, []string{"package p\n"}); err == nil ||
		!strings.Contains(err.Error(), "before") {
		t.Fatal("want before-side parse error")
	}
	if err := SemEqual([]string{"package p\n"}, []string{"package p\nfunc {"}); err == nil ||
		!strings.Contains(err.Error(), "after") {
		t.Fatal("want after-side parse error")
	}
}
