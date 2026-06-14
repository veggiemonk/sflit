package mover

import (
	"go/ast"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestSameFile_CaseAliasedNewSinks pins sameFile catching two case-aliased
// spellings of one NOT-YET-EXISTING sink (Box.go vs box.go). os.Stat of a
// missing sink fails, so the pre-stat case-fold key (pathFoldKey) must report
// them as one file up front — otherwise validatePlanSinks lets both through
// and they clobber one inode at commit. The fold is in the key, so this needs
// no case-insensitive filesystem.
func TestSameFile_CaseAliasedNewSinks(t *testing.T) {
	dir := t.TempDir()
	same, err := sameFile(filepath.Join(dir, "new", "Box.go"), filepath.Join(dir, "new", "box.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !same {
		t.Fatal("sameFile = false for case-aliased not-yet-existing sinks, want true")
	}
}

// TestSameFile_DistinctNewSinksNotEqual is the negative control: two genuinely
// different not-yet-existing sinks must not fold together.
func TestSameFile_DistinctNewSinksNotEqual(t *testing.T) {
	dir := t.TempDir()
	same, err := sameFile(filepath.Join(dir, "new", "box.go"), filepath.Join(dir, "new", "crate.go"))
	if err != nil {
		t.Fatal(err)
	}
	if same {
		t.Fatal("sameFile = true for distinct new sinks, want false")
	}
}

// TestSameFile_DistinctExistingCaseAliasedFiles pins that two GENUINELY
// distinct files whose names differ only in case (Handler.go vs handler.go)
// are reported as different when both exist on a case-sensitive volume. The
// inode (os.SameFile) is ground truth once the sink exists; the pre-stat
// case-fold key must not short-circuit and conflate them, or a legitimate
// same-directory move between two such files is wrongly rejected on Linux.
// Skipped on case-insensitive volumes, where the two names are one file.
func TestSameFile_DistinctExistingCaseAliasedFiles(t *testing.T) {
	dir := t.TempDir()
	lower := filepath.Join(dir, "handler.go")
	upper := filepath.Join(dir, "Handler.go")
	if err := os.WriteFile(lower, []byte("package p\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(upper, []byte("package p\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Probe case-sensitivity: if both names resolve to one inode, the volume
	// is case-insensitive and the scenario under test cannot exist here.
	li, err := os.Stat(lower)
	if err != nil {
		t.Fatal(err)
	}
	ui, err := os.Stat(upper)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(li, ui) {
		t.Skip("case-insensitive volume: Handler.go and handler.go are one file")
	}
	same, err := sameFile(lower, upper)
	if err != nil {
		t.Fatal(err)
	}
	if same {
		t.Fatal("sameFile = true for two distinct existing case-aliased files, want false")
	}
}

// TestSameFile_ExistingSourceNewCaseAliasedSink pins HIGH #2: an EXISTING
// source (Handler.go) and a NOT-YET-EXISTING sink whose name folds to the same
// key (handler.go) in the same directory must be reported as different on a
// case-sensitive volume. The volume would have resolved the sink spelling to
// the source's inode if they aliased (os.Stat would succeed); that the stat
// fails proves they are distinct files, so a same-directory move to a new
// case/normalization-variant name is legitimate and must not be rejected as
// "a file cannot be its own sink." Skipped on case-insensitive volumes, where
// the two names genuinely name one file and os.Stat(sink) resolves to it.
func TestSameFile_ExistingSourceNewCaseAliasedSink(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "Handler.go")
	snk := filepath.Join(dir, "handler.go")
	if err := os.WriteFile(src, []byte("package p\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Probe case-sensitivity: if the sink spelling already resolves to the
	// source's inode, the volume is case-insensitive and the scenario cannot
	// exist here.
	if _, err := os.Stat(snk); err == nil {
		t.Skip("case-insensitive volume: Handler.go and handler.go are one file")
	}
	same, err := sameFile(src, snk)
	if err != nil {
		t.Fatal(err)
	}
	if same {
		t.Fatal(
			"sameFile = true for existing source and new case-aliased sink on a case-sensitive volume, want false (legitimate same-dir move)",
		)
	}
}

func TestValidate_EmptySelection(t *testing.T) {
	fset, src := mustParse(t, "package p\nfunc Foo(){}\n")
	op := buildRenderOp(fset, nil, "src.go", "sink.go", src, nil, nil, false)
	if err := validateRenderOp(
		op,
		nil,
		src,
	); err == nil ||
		!strings.Contains(err.Error(), "no declarations matched in src.go") {
		t.Fatalf("want empty-selection err, got %v", err)
	}
}

func TestValidate_PackageMismatch(t *testing.T) {
	fset, src := mustParse(t, "package p\nfunc Foo(){}\n")
	_, sink := mustParse(t, "package q\nfunc Bar(){}\n")
	ms, _ := selectDecls(src, Config{Regex: "^Foo"})
	ex := extractMatches(fset, src, ms)
	op := buildRenderOp(fset, nil, "src.go", "sink.go", src, sink, ex, false)
	if err := validateRenderOp(op, sink, src); err == nil ||
		!strings.Contains(err.Error(), `sink sink.go has package "q", but source src.go has package "p"`) {
		t.Fatalf("want package mismatch err, got %v", err)
	}
}

// TestValidate_NewSinkInheritsBuildConstrainedSource pins the decided behavior
// change: a new sink inherits the source's explicit //go:build lines (rendering
// carries them in) instead of being rejected. The rejection branch now fires
// only for *existing* sinks whose constraints differ.
func TestValidate_NewSinkInheritsBuildConstrainedSource(t *testing.T) {
	fset, src := mustParse(t, "//go:build linux\n\npackage p\nfunc Foo(){}\n")
	ms, _ := selectDecls(src, Config{Regex: "^Foo", Move: true})
	ex := extractMatches(fset, src, ms)
	op := buildRenderOp(fset, nil, "src.go", "sub/sink.go", src, nil, ex, true)
	if err := validateRenderOp(op, nil, src); err != nil {
		t.Fatalf("new sink should inherit the source's build constraints, got %v", err)
	}
}

// TestValidate_FilenameImpliedConstraints covers the silent hole: a file's
// build constraints can come from its _GOOS/_GOARCH/_test filename suffix, not
// just a //go:build line. The sink filename is fixed (we cannot rename it), so
// a filename-implied mismatch is rejected for both new and existing sinks, in
// either direction.
func TestValidate_FilenameImpliedConstraints(t *testing.T) {
	const body = "package p\n\nfunc Foo(){}\n"
	cases := []struct {
		name     string
		srcPath  string
		sinkPath string
		wantErr  string
		newSink  bool
	}{
		{
			name:     "constrained source into unconstrained new sink rejected",
			srcPath:  "foo_linux.go",
			sinkPath: "sub/bar.go",
			newSink:  true,
			wantErr:  "filename",
		},
		{
			name:     "unconstrained source into constrained new sink rejected",
			srcPath:  "foo.go",
			sinkPath: "sub/bar_linux.go",
			newSink:  true,
			wantErr:  "filename",
		},
		{
			name:     "matching filename constraints into new sink ok",
			srcPath:  "foo_linux.go",
			sinkPath: "sub/bar_linux.go",
			newSink:  true,
		},
		{
			name:     "constrained source into unconstrained existing sink rejected",
			srcPath:  "foo_linux.go",
			sinkPath: "sub/bar.go",
			wantErr:  "filename",
		},
		{
			name:     "test source into non-test sink rejected",
			srcPath:  "foo_test.go",
			sinkPath: "sub/bar.go",
			newSink:  true,
			wantErr:  "filename",
		},
		{
			name:     "non-constraint suffix not treated as constraint",
			srcPath:  "foo_handler.go",
			sinkPath: "sub/bar.go",
			newSink:  true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fset, src := mustParse(t, body)
			ms, _ := selectDecls(src, Config{Regex: "^Foo", Move: true})
			ex := extractMatches(fset, src, ms)
			var sinkFset *token.FileSet
			var sink *ast.File
			if !tc.newSink {
				sinkFset, sink = mustParse(t, "package p\n\nfunc Bar(){}\n")
			}
			op := buildRenderOp(fset, sinkFset, tc.srcPath, tc.sinkPath, src, sink, ex, true)
			err := validateRenderOp(op, sink, src)
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("want valid, got %v", err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("want error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestValidate_ImportAliasCollision(t *testing.T) {
	fset, src := mustParse(t, "package p\n\nimport f \"fmt\"\n\nfunc Foo() { f.Println() }\n")
	sinkFset, sink := mustParse(t, "package p\n\nimport f \"flag\"\n\nfunc Bar() { f.Arg(0) }\n")
	ms, _ := selectDecls(src, Config{Regex: "^Foo"})
	ex := extractMatches(fset, src, ms)
	op := buildRenderOp(fset, sinkFset, "src.go", filepath.Join("other", "sink.go"), src, sink, ex, true)
	err := validateRenderOp(op, sink, src)
	if err == nil || !strings.Contains(err.Error(), "both bind") {
		t.Fatalf("want alias-collision err (sink output could not compile), got %v", err)
	}
	if !strings.Contains(err.Error(), `"fmt"`) || !strings.Contains(err.Error(), `"flag"`) {
		t.Fatalf("error should name both paths bound to the alias: %v", err)
	}
}

func TestValidate_ImportAliasSamePathOK(t *testing.T) {
	fset, src := mustParse(t, "package p\n\nimport f \"fmt\"\n\nfunc Foo() { f.Println() }\n")
	sinkFset, sink := mustParse(t, "package p\n\nimport f \"fmt\"\n\nfunc Bar() { f.Println() }\n")
	ms, _ := selectDecls(src, Config{Regex: "^Foo"})
	ex := extractMatches(fset, src, ms)
	op := buildRenderOp(fset, sinkFset, "src.go", filepath.Join("other", "sink.go"), src, sink, ex, true)
	if err := validateRenderOp(op, sink, src); err != nil {
		t.Fatalf("same alias for the same path is not a collision: %v", err)
	}
}

// TestValidate_StrandedRefs covers the cross-directory stranding hole: the
// sink is a different package instance, so a moved declaration referencing
// a name that stays behind — or, on move, a remaining declaration
// referencing a name that leaves — yields output that cannot compile.
func TestValidate_StrandedRefs(t *testing.T) {
	crossDirSink := filepath.Join("otherdir", "sink.go")
	cases := []struct {
		name    string
		src     string
		regex   string
		sink    string
		wantErr string // empty = valid
		move    bool
	}{
		{
			name:    "moved func references staying helper",
			src:     "package p\n\nfunc helper() int { return 1 }\n\nfunc Foo() int { return helper() }\n",
			regex:   "^Foo$",
			sink:    crossDirSink,
			move:    true,
			wantErr: "helper",
		},
		{
			name:    "copy also strands sink references",
			src:     "package p\n\nfunc helper() int { return 1 }\n\nfunc Foo() int { return helper() }\n",
			regex:   "^Foo$",
			sink:    crossDirSink,
			move:    false,
			wantErr: "helper",
		},
		{
			name:    "remaining func references moved decl",
			src:     "package p\n\nfunc Moved() int { return 1 }\n\nfunc stays() int { return Moved() }\n",
			regex:   "^Moved$",
			sink:    crossDirSink,
			move:    true,
			wantErr: "Moved",
		},
		{
			name:  "self-contained move is fine",
			src:   "package p\n\nfunc helper() int { return 1 }\n\nfunc Foo() int { return 2 }\n",
			regex: "^Foo$",
			sink:  crossDirSink,
			move:  true,
		},
		{
			name:  "same-directory move keeps the package together",
			src:   "package p\n\nfunc helper() int { return 1 }\n\nfunc Foo() int { return helper() }\n",
			regex: "^Foo$",
			sink:  "sink.go",
			move:  true,
		},
		{
			name:  "local shadowing a top-level name is not a reference",
			src:   "package p\n\nfunc helper() int { return 1 }\n\nfunc Foo() int { helper := 2; return helper }\n",
			regex: "^Foo$",
			sink:  crossDirSink,
			move:  true,
		},
		{
			name:  "references travelling together are fine",
			src:   "package p\n\nfunc FooHelper() int { return 1 }\n\nfunc Foo() int { return FooHelper() }\n",
			regex: "^Foo",
			sink:  crossDirSink,
			move:  true,
		},
		{
			name:    "moved var references staying const",
			src:     "package p\n\nconst base = 10\n\nvar Limit = base * 2\n",
			regex:   "^Limit$",
			sink:    crossDirSink,
			move:    true,
			wantErr: "base",
		},
		// The parser resolves composite-literal keys against file scope even
		// when they are struct field names (go.dev/issue/45160). Field keys
		// must not count as references…
		{
			name:  "struct literal field key is not a reference",
			src:   "package p\n\nfunc helper() int { return 1 }\n\ntype T struct{ helper int }\n\nfunc Foo() T { return T{helper: 1} }\n",
			regex: "^(Foo|T)$",
			sink:  crossDirSink,
			move:  true,
		},
		{
			name:  "nested elided struct literal key is not a reference",
			src:   "package p\n\nfunc helper() int { return 1 }\n\ntype T struct{ helper int }\n\nfunc Foo() []T { return []T{{helper: 1}} }\n",
			regex: "^(Foo|T)$",
			sink:  crossDirSink,
			move:  true,
		},
		{
			name:  "imported-type struct literal key is not a reference",
			src:   "package p\n\nimport \"example.com/q\"\n\nfunc helper() int { return 1 }\n\nfunc Foo() q.T { return q.T{helper: 1} }\n",
			regex: "^Foo$",
			sink:  crossDirSink,
			move:  true,
		},
		// …while map keys and array indices are expressions and must keep
		// counting as references.
		{
			name:    "map literal key referencing a staying const is a reference",
			src:     "package p\n\nconst key = \"k\"\n\nfunc Foo() map[string]int { return map[string]int{key: 1} }\n",
			regex:   "^Foo$",
			sink:    crossDirSink,
			move:    true,
			wantErr: "key",
		},
		{
			name:    "array index key referencing a staying const is a reference",
			src:     "package p\n\nconst idx = 0\n\nfunc Foo() [4]int { return [4]int{idx: 1} }\n",
			regex:   "^Foo$",
			sink:    crossDirSink,
			move:    true,
			wantErr: "idx",
		},
		{
			name:    "file-local named map type key is a reference",
			src:     "package p\n\nconst key = \"k\"\n\ntype M map[string]int\n\nfunc Foo() M { return M{key: 1} }\n",
			regex:   "^(Foo|M)$",
			sink:    crossDirSink,
			move:    true,
			wantErr: "key",
		},
		{
			name:    "instantiated generic local map type key is a reference",
			src:     "package p\n\nconst key = \"k\"\n\ntype M[K comparable, V any] map[K]V\n\nfunc Foo() M[string, int] { return M[string, int]{key: 1} }\n",
			regex:   "^(Foo|M)$",
			sink:    crossDirSink,
			move:    true,
			wantErr: "key",
		},
		{
			name:    "elided pointer-to-map element key is a reference",
			src:     "package p\n\nconst key = \"k\"\n\ntype M map[string]int\n\nfunc Foo() []*M { return []*M{{key: 1}} }\n",
			regex:   "^(Foo|M)$",
			sink:    crossDirSink,
			move:    true,
			wantErr: "key",
		},
		{
			name:  "instantiated generic struct literal key is not a reference",
			src:   "package p\n\nfunc helper() int { return 1 }\n\ntype S[T any] struct{ helper T }\n\nfunc Foo() S[int] { return S[int]{helper: 1} }\n",
			regex: "^(Foo|S)$",
			sink:  crossDirSink,
			move:  true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fset, src := mustParse(t, tc.src)
			ms, err := selectDecls(src, Config{Regex: tc.regex})
			if err != nil {
				t.Fatal(err)
			}
			ex := extractMatches(fset, src, ms)
			op := buildRenderOp(fset, nil, "src.go", tc.sink, src, nil, ex, tc.move)
			err = validateRenderOp(op, nil, src)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("want valid op, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("want stranded-reference err naming %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestValidate_Collision(t *testing.T) {
	fset, src := mustParse(t, "package p\nfunc Foo(){}\n")
	_, sink := mustParse(t, "package p\nfunc Foo(){}\n")
	ms, _ := selectDecls(src, Config{Regex: "^Foo"})
	ex := extractMatches(fset, src, ms)
	op := buildRenderOp(fset, nil, "src.go", "sub/sink.go", src, sink, ex, false)
	if err := validateRenderOp(
		op,
		sink,
		src,
	); err == nil ||
		!strings.Contains(err.Error(), "declaration Foo already exists in sink") {
		t.Fatalf("want collision err, got %v", err)
	}
}

func TestValidate_BlankIdentifierDoesNotCollide(t *testing.T) {
	fset, src := mustParse(t, "package p\nvar _ interface{} = nil\n")
	_, sink := mustParse(t, "package p\nvar _ interface{} = nil\n")
	ms, _ := selectDecls(src, Config{Regex: "^_$"})
	ex := extractMatches(fset, src, ms)
	op := buildRenderOp(fset, nil, "src.go", "sub/sink.go", src, sink, ex, false)
	if err := validateRenderOp(op, sink, src); err != nil {
		t.Fatalf("blank identifiers should not collide, got %v", err)
	}
}

func TestCollisionKeys_ParenthesizedReceiver(t *testing.T) {
	// Legal but rare: a parenthesized receiver type must still produce a
	// collision key, or duplicate methods slip past validateRenderOp.
	_, f := mustParse(t, "package p\nfunc (r (*T)) M() {}\n")
	got := collisionKeys(f.Decls[0])
	want := []string{"T.M"}
	if !slices.Equal(got, want) {
		t.Fatalf("collisionKeys: got %v want %v", got, want)
	}
}

func TestValidate_CollisionUsesGoPackageNamespace(t *testing.T) {
	tests := []struct {
		name string
		src  string
		sink string
	}{
		{name: "func collides with var", src: "package p\nfunc Foo(){}\n", sink: "package p\nvar Foo = 1\n"},
		{
			name: "func collides with const",
			src:  "package p\nfunc Foo(){}\n",
			sink: "package p\nconst Foo = 1\n",
		},
		{
			name: "func collides with type",
			src:  "package p\nfunc Foo(){}\n",
			sink: "package p\ntype Foo struct{}\n",
		},
		{
			name: "type collides with func",
			src:  "package p\ntype Foo struct{}\n",
			sink: "package p\nfunc Foo(){}\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fset, src := mustParse(t, tt.src)
			_, sink := mustParse(t, tt.sink)
			ms, _ := selectDecls(src, Config{Regex: "^Foo"})
			ex := extractMatches(fset, src, ms)
			op := buildRenderOp(fset, nil, "src.go", "sub/sink.go", src, sink, ex, false)
			if err := validateRenderOp(op, sink, src); err == nil ||
				!strings.Contains(err.Error(), "declaration Foo already exists in sink") {
				t.Fatalf("want package namespace collision err, got %v", err)
			}
		})
	}
}

func TestSelectionSummary(t *testing.T) {
	tests := []struct {
		name string
		want string
		cfg  Config
	}{
		{name: "regex", cfg: Config{Regex: "Nope"}, want: `-regex "Nope"`},
		{name: "receiver", cfg: Config{Receiver: "App"}, want: `-receiver "App"`},
		{
			name: "receiver regex",
			cfg:  Config{Receiver: "App", Regex: "^Init$"},
			want: `-receiver "App" -regex "^Init$"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := selectionSummary(tt.cfg); got != tt.want {
				t.Fatalf("selectionSummary() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestValidate_OK(t *testing.T) {
	fset, src := mustParse(t, "package p\nfunc Foo(){}\n")
	_, sink := mustParse(t, "package p\nfunc Bar(){}\n")
	ms, _ := selectDecls(src, Config{Regex: "^Foo"})
	ex := extractMatches(fset, src, ms)
	op := buildRenderOp(fset, nil, "src.go", "sub/sink.go", src, sink, ex, false)
	if err := validateRenderOp(op, sink, src); err != nil {
		t.Fatalf("want nil, got %v", err)
	}
}

func TestValidate_SameDirCopyRejected(t *testing.T) {
	fset, src := mustParse(t, "package p\nfunc Foo(){}\n")
	ms, _ := selectDecls(src, Config{Regex: "^Foo"})
	ex := extractMatches(fset, src, ms)
	op := buildRenderOp(fset, nil, "src.go", "sink.go", src, nil, ex, false)
	err := validateRenderOp(op, nil, src)
	if err == nil {
		t.Fatal("want same-directory copy err, got nil")
	}
	for _, want := range []string{"cannot copy within the same directory", "-move"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q missing %q", err, want)
		}
	}
}

func TestValidate_SameDirCopyRejected_RelativeVsAbsoluteSpelling(t *testing.T) {
	fset, src := mustParse(t, "package p\nfunc Foo(){}\n")
	ms, _ := selectDecls(src, Config{Regex: "^Foo"})
	ex := extractMatches(fset, src, ms)
	abs, err := filepath.Abs("sink.go")
	if err != nil {
		t.Fatal(err)
	}
	op := buildRenderOp(fset, nil, "./src.go", abs, src, nil, ex, false)
	if err := validateRenderOp(op, nil, src); err == nil ||
		!strings.Contains(err.Error(), "cannot copy within the same directory") {
		t.Fatalf("want same-directory copy err for mixed path spellings, got %v", err)
	}
}

func TestValidate_SameDirMoveAllowed(t *testing.T) {
	fset, src := mustParse(t, "package p\nfunc Foo(){}\nfunc Bar(){}\n")
	ms, _ := selectDecls(src, Config{Regex: "^Foo"})
	ex := extractMatches(fset, src, ms)
	op := buildRenderOp(fset, nil, "src.go", "sink.go", src, nil, ex, true)
	if err := validateRenderOp(op, nil, src); err != nil {
		t.Fatalf("same-directory move should be allowed, got %v", err)
	}
}

func TestValidate_CrossDirCopyAllowed(t *testing.T) {
	fset, src := mustParse(t, "package p\nfunc Foo(){}\n")
	ms, _ := selectDecls(src, Config{Regex: "^Foo"})
	ex := extractMatches(fset, src, ms)
	op := buildRenderOp(fset, nil, "src.go", "sub/sink.go", src, nil, ex, false)
	if err := validateRenderOp(op, nil, src); err != nil {
		t.Fatalf("cross-directory copy should be allowed, got %v", err)
	}
}

// A validation failure must leave the parsed source AST exactly as parsed:
// no decl drops, no spec splices, no comment consumption. This pins the
// pipeline ordering (select/extract/buildRenderOp are read-only; mutation only
// happens in applyMove, which Run calls after validateRenderOp succeeds).
func TestValidate_FailureLeavesSourceUntouched(t *testing.T) {
	fset, src := mustParse(t, `package p

type (
	Helper struct{}
	Target struct{} // travels with Target
)
`)
	_, sink := mustParse(t, "package p\ntype Target struct{}\n")
	ms, err := selectDecls(src, Config{Regex: "^Target$", Move: true})
	if err != nil {
		t.Fatal(err)
	}
	ex := extractMatches(fset, src, ms)
	op := buildRenderOp(fset, nil, "src.go", "sink.go", src, sink, ex, true)
	if err := validateRenderOp(op, sink, src); err == nil ||
		!strings.Contains(err.Error(), "already exists in sink") {
		t.Fatalf("want collision err, got %v", err)
	}
	// Validation failed before applyMove: source must be pristine.
	gd := src.Decls[0].(*ast.GenDecl)
	if len(gd.Specs) != 2 {
		t.Fatalf("failed validation left source group spliced: %d specs", len(gd.Specs))
	}
	if len(src.Comments) != 1 {
		t.Fatalf("failed validation consumed source comments: %d groups remain, want 1", len(src.Comments))
	}
}

// Sink-side mirrors of the source file-class guards: a generated sink must
// not be appended to, and a dot-import sink defeats parse-level collision
// detection (a moved Pi would collide with math's dot-imported Pi only at
// compile time).
func TestValidate_GeneratedSinkRejected(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.go")
	b := filepath.Join(dir, "b.go")
	writeFile(t, a, "package p\n\nfunc Foo() {}\n")
	writeFile(t, b, "// Code generated by stub. DO NOT EDIT.\n\npackage p\n\nfunc Existing() {}\n")
	_, err := Run(Config{Source: a, Sink: b, Regex: "^Foo$", Move: true})
	if err == nil || !strings.Contains(err.Error(), "generated") {
		t.Fatalf("want generated-sink rejection, got %v", err)
	}
}

func TestValidate_DotImportSinkRejected(t *testing.T) {
	fset, src := mustParse(t, "package p\n\nfunc Pi() float64 { return 3.14 }\n")
	sinkFset, sink := mustParse(t, "package p\n\nimport . \"math\"\n\nfunc Tau() float64 { return Pi * 2 }\n")
	ms, _ := selectDecls(src, Config{Regex: "^Pi$", Move: true})
	ex := extractMatches(fset, src, ms)
	op := buildRenderOp(fset, sinkFset, "src.go", "sink.go", src, sink, ex, true)
	err := validateRenderOp(op, sink, src)
	if err == nil || !strings.Contains(err.Error(), "dot import") {
		t.Fatalf("want sink dot-import rejection, got %v", err)
	}
}

func TestValidate_CgoSinkRejected(t *testing.T) {
	fset, src := mustParse(t, "package p\nfunc Foo() {}\n")
	sinkFset, sink := mustParse(t, "package p\nimport \"C\"\nfunc Bar() {}\n")
	ms, _ := selectDecls(src, Config{Regex: "^Foo"})
	ex := extractMatches(fset, src, ms)
	op := buildRenderOp(fset, sinkFset, "src.go", "sink/sink.go", src, sink, ex, true)
	err := validateRenderOp(op, sink, src)
	if err == nil || !strings.Contains(err.Error(), "cannot write to cgo file") {
		t.Fatalf("want cgo-sink rejection, got %v", err)
	}
}

func TestValidate_GeneratedMarkerPastLine20(t *testing.T) {
	// Marker after 20+ comment lines — old checker accepted, ast.IsGenerated should reject
	var b strings.Builder
	for range 25 {
		b.WriteString("// comment line\n")
	}
	b.WriteString("// Code generated by stub. DO NOT EDIT.\n\n")
	src := b.String() + "package p\n\nfunc Generated() {}\n"
	fset, file := mustParse(t, src)
	ms, _ := selectDecls(file, Config{Regex: "^Generated"})
	ex := extractMatches(fset, file, ms)
	op := buildRenderOp(fset, nil, "src.go", "sub/sink.go", file, nil, ex, true)
	err := validateRenderOp(op, nil, file)
	if err == nil || !strings.Contains(err.Error(), "generated") {
		t.Fatalf("want generated-file rejection for late marker, got %v", err)
	}
}

func TestValidate_GeneratedMidSentenceNotRejected(t *testing.T) {
	// Contains "Code generated" and "DO NOT EDIT" but not as anchored marker
	src := "// Note: Code generated tools must add DO NOT EDIT. markers themselves\n\npackage p\n\nfunc Foo() {}\n"
	fset, file := mustParse(t, src)
	ms, _ := selectDecls(file, Config{Regex: "^Foo"})
	ex := extractMatches(fset, file, ms)
	op := buildRenderOp(fset, nil, "src.go", "sub/sink.go", file, nil, ex, true)
	if err := validateRenderOp(op, nil, file); err != nil {
		t.Fatalf("mid-sentence mention should not trigger generated rejection, got %v", err)
	}
}

func TestValidate_ImportAlias_SourceAliasVsSinkDecl(t *testing.T) {
	// Direction A: source aliases "fmt" as f, sink declares var f = 1
	fset, src := mustParse(t, "package p\n\nimport f \"fmt\"\n\nfunc Foo() { f.Println() }\n")
	sinkFset, sink := mustParse(t, "package p\n\nvar f = 1\n\nfunc Bar() {}\n")
	ms, _ := selectDecls(src, Config{Regex: "^Foo"})
	ex := extractMatches(fset, src, ms)
	op := buildRenderOp(fset, sinkFset, "src.go", filepath.Join("other", "sink.go"), src, sink, ex, true)
	err := validateRenderOp(op, sink, src)
	if err == nil || !strings.Contains(err.Error(), "package level") {
		t.Fatalf("want alias-vs-decl collision err, got %v", err)
	}
}

func TestValidate_ImportAlias_MovedDeclVsSinkAlias(t *testing.T) {
	// Direction B: sink imports "fmt" as foo, moved decl is func foo()
	fset, src := mustParse(t, "package p\n\nfunc foo() {}\n\nfunc Foo() { foo() }\n")
	sinkFset, sink := mustParse(t, "package p\n\nimport foo \"fmt\"\n\nfunc Bar() { foo.Println() }\n")
	ms, _ := selectDecls(src, Config{Regex: "^foo$"})
	ex := extractMatches(fset, src, ms)
	op := buildRenderOp(fset, sinkFset, "src.go", filepath.Join("other", "sink.go"), src, sink, ex, true)
	err := validateRenderOp(op, sink, src)
	if err == nil || !strings.Contains(err.Error(), "shadow") {
		t.Fatalf("want moved-decl-vs-sink-alias err, got %v", err)
	}
}

// The four tests below close the implicit-name (unaliased) import holes that
// the alias-only checks above miss: an unaliased import's package name must be
// guessed at parse level (implicitImportName), so a collision against it was
// previously invisible and the sink was written broken or miscompiled. Each is
// a cross-directory split (the only configuration where these holes write
// non-compiling output; same-dir pre-states don't compile).

// Hole 1: sink unaliased `import "fmt"` vs source `import fmt "other/path"`.
// carryNamedImports re-adds the source's `fmt` alias, redeclaring the sink's
// own `fmt` binding — the written sink would not compile.
func TestValidate_ImportImplicit_SinkUnaliasedVsSourceAlias(t *testing.T) {
	fset, src := mustParse(t, "package p\n\nimport fmt \"example.com/other\"\n\nfunc Foo() { fmt.X() }\n")
	sinkFset, sink := mustParse(t, "package p\n\nimport \"fmt\"\n\nfunc Bar() { fmt.Println() }\n")
	ms, _ := selectDecls(src, Config{Regex: "^Foo"})
	ex := extractMatches(fset, src, ms)
	op := buildRenderOp(fset, sinkFset, "src.go", filepath.Join("other", "sink.go"), src, sink, ex, true)
	err := validateRenderOp(op, sink, src)
	if err == nil || !strings.Contains(err.Error(), "both bind") {
		t.Fatalf("want unaliased-sink-vs-source-alias collision err, got %v", err)
	}
	if !strings.Contains(err.Error(), `"fmt"`) || !strings.Contains(err.Error(), `"example.com/other"`) {
		t.Fatalf("error should name both paths bound to fmt: %v", err)
	}
}

// Hole 2: source unaliased `import "fmt"` vs sink alias `fmt "other/path"`.
// The moved code's `fmt.Println` silently resolves to the sink's other/path —
// a wrong-package miscompile, because goimports sees `fmt` already bound.
func TestValidate_ImportImplicit_SourceUnaliasedVsSinkAlias(t *testing.T) {
	fset, src := mustParse(t, "package p\n\nimport \"fmt\"\n\nfunc Foo() { fmt.Println() }\n")
	sinkFset, sink := mustParse(t, "package p\n\nimport fmt \"example.com/other\"\n\nfunc Bar() { fmt.X() }\n")
	ms, _ := selectDecls(src, Config{Regex: "^Foo"})
	ex := extractMatches(fset, src, ms)
	op := buildRenderOp(fset, sinkFset, "src.go", filepath.Join("other", "sink.go"), src, sink, ex, true)
	err := validateRenderOp(op, sink, src)
	if err == nil || !strings.Contains(err.Error(), "both bind") {
		t.Fatalf("want source-unaliased-vs-sink-alias collision err, got %v", err)
	}
}

// Hole 3: a moved declaration named like a sink unaliased import's package
// (`func fmt` into a sink using `fmt.Println`). goimports prunes the now
// shadowed import and the written sink does not compile, exit 0.
func TestValidate_ImportImplicit_MovedDeclVsSinkUnaliasedImport(t *testing.T) {
	fset, src := mustParse(t, "package p\n\nfunc fmt() int { return 0 }\n")
	sinkFset, sink := mustParse(t, "package p\n\nimport \"fmt\"\n\nfunc Bar() { fmt.Println() }\n")
	ms, _ := selectDecls(src, Config{Regex: "^fmt$"})
	ex := extractMatches(fset, src, ms)
	op := buildRenderOp(fset, sinkFset, "src.go", filepath.Join("other", "sink.go"), src, sink, ex, true)
	err := validateRenderOp(op, sink, src)
	if err == nil || !strings.Contains(err.Error(), "shadow") {
		t.Fatalf("want moved-decl-vs-sink-unaliased-import err, got %v", err)
	}
}

// Hole 4: a sink declaration shadows the moved code's unaliased-import usage
// (sink `func fmt` vs source `import "fmt"; fmt.Println`). The moved `fmt.X`
// resolves to the sink's declaration instead of the package.
func TestValidate_ImportImplicit_SinkDeclVsSourceUnaliasedImport(t *testing.T) {
	fset, src := mustParse(t, "package p\n\nimport \"fmt\"\n\nfunc Foo() { fmt.Println() }\n")
	sinkFset, sink := mustParse(t, "package p\n\nfunc fmt() int { return 0 }\n\nfunc Bar() {}\n")
	ms, _ := selectDecls(src, Config{Regex: "^Foo"})
	ex := extractMatches(fset, src, ms)
	op := buildRenderOp(fset, sinkFset, "src.go", filepath.Join("other", "sink.go"), src, sink, ex, true)
	err := validateRenderOp(op, sink, src)
	if err == nil || !strings.Contains(err.Error(), "package level") {
		t.Fatalf("want sink-decl-vs-source-unaliased-import err, got %v", err)
	}
}

// TestImplicitImportName pins the goimports-style heuristic used to guess an
// unaliased import's local binding. The last group is the accepted
// false-positive class: the guess differs from the real package name, so a
// collision check keyed on it can over-reject (escape hatch: explicit alias).
func TestImplicitImportName(t *testing.T) {
	cases := []struct {
		path, want string
	}{
		{"fmt", "fmt"},
		{"net/http", "http"},
		{"example.com/foo/bar", "bar"},
		{"github.com/foo/bar/v2", "bar"},    // hop over the /vN element
		{"gopkg.in/yaml.v3", "yaml"},        // truncate at the dot before .vN
		{"github.com/foo/go-cmp", "cmp"},    // strip the go- prefix
		{"example.com/v3", "example"},       // hop to parent, then truncate at the dot
		{"v3", "v3"},                        // a bare vN element has no parent dir
		{"github.com/go-yaml/yaml", "yaml"}, // real package name == base; correct
	}
	for _, c := range cases {
		if got := implicitImportName(c.path); got != c.want {
			t.Errorf("implicitImportName(%q) = %q, want %q", c.path, got, c.want)
		}
	}
}

// skipUnlessCaseInsensitive probes whether dir's filesystem aliases case
// (writes "probe.go", stats "PROBE.GO": SameFile iff case-insensitive) and
// skips the test on case-sensitive volumes. Same idiom as
// TestLockAllCaseInsensitiveDedup in write_test.go.
func skipUnlessCaseInsensitive(t *testing.T, dir string) {
	t.Helper()
	probe := filepath.Join(dir, "probe.go")
	if err := os.WriteFile(probe, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	infoA, err := os.Stat(probe)
	if err != nil {
		t.Fatal(err)
	}
	probeUpper := filepath.Join(dir, "PROBE.GO")
	infoB, err := os.Stat(probeUpper)
	if err != nil {
		// ENOENT on a case-sensitive FS — skip.
		t.Skipf("FS is case-sensitive (stat %q: %v) — case-insensitive volumes only", probeUpper, err)
	}
	if !os.SameFile(infoA, infoB) {
		t.Skip("FS is case-sensitive — case-insensitive volumes only")
	}
}

// TestValidate_SourceIsSinkRejected pins the identity guard: a file cannot
// be its own sink. Without it, a move renders the source without the
// selected declarations and rename-overwrites the just-written sink, so a
// blank-identifier declaration (no collision key to save it accidentally)
// silently vanishes while the run exits 0.
func TestValidate_SourceIsSinkRejected(t *testing.T) {
	for _, tc := range []struct {
		name string
		move bool
	}{
		{name: "move", move: true},
		{name: "copy", move: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			a := filepath.Join(dir, "a.go")
			const content = "package p\n\nvar _ error = nil\n"
			writeFile(t, a, content)
			_, err := Run(Config{Source: a, Sink: a, Regex: "^_$", Move: tc.move})
			if err == nil || !strings.Contains(err.Error(), "are the same file") {
				t.Fatalf("want same-file rejection, got %v", err)
			}
			got, readErr := os.ReadFile(a)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if string(got) != content {
				t.Fatalf("rejected run modified the file:\n%s", got)
			}
		})
	}
}

// TestValidate_SourceIsSinkRejected_CaseAlias covers the same identity
// guard reached through a case-aliased sink spelling: on a case-insensitive
// volume (macOS APFS default) "a.go" and "A.go" are one file, so a
// byte-compare of the paths alone misses the identity.
func TestValidate_SourceIsSinkRejected_CaseAlias(t *testing.T) {
	dir := t.TempDir()
	skipUnlessCaseInsensitive(t, dir)
	a := filepath.Join(dir, "a.go")
	const content = "package p\n\nvar _ error = nil\n"
	writeFile(t, a, content)
	_, err := Run(Config{Source: a, Sink: filepath.Join(dir, "A.go"), Regex: "^_$", Move: true})
	if err == nil || !strings.Contains(err.Error(), "are the same file") {
		t.Fatalf("want same-file rejection for case-aliased sink, got %v", err)
	}
	got, readErr := os.ReadFile(a)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(got) != content {
		t.Fatalf("rejected run modified the file:\n%s", got)
	}
}

// TestValidate_SameDirCopyRejected_CaseAliasedDir covers sameDir against
// case-variant directory spellings: on a case-insensitive volume pkg/ and
// PKG/ are one directory, so a copy into "PKG/b.go" would write a duplicate
// declaration into the source's own package.
func TestValidate_SameDirCopyRejected_CaseAliasedDir(t *testing.T) {
	dir := t.TempDir()
	skipUnlessCaseInsensitive(t, dir)
	pkg := filepath.Join(dir, "pkg")
	if err := os.MkdirAll(pkg, 0o750); err != nil {
		t.Fatal(err)
	}
	a := filepath.Join(pkg, "a.go")
	writeFile(t, a, "package p\n\nfunc Filter() {}\n")
	sink := filepath.Join(dir, "PKG", "b.go")
	_, err := Run(Config{Source: a, Sink: sink, Regex: "^Filter$"})
	if err == nil || !strings.Contains(err.Error(), "cannot copy within the same directory") {
		t.Fatalf("want same-directory copy rejection for case-aliased dir, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(pkg, "b.go")); statErr == nil {
		t.Fatal("rejected copy still wrote b.go into the source directory")
	}
}
