package mover

import (
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"testing"
)

// fuzzTypeCheck is the compile oracle for FuzzSplit. It mirrors TypeCheckFiles
// but uses importer.Default() (gc export data) instead of the "source"
// importer: the latter recompiles each imported package from source (~250ms
// for a file importing "fmt"), which starves the parallel fuzz workers. Export
// data is ~500x faster and equally faithful for type checking; an import with
// no available export data simply fails here and the input is skipped, the
// same outcome the source importer would produce for an unresolvable package.
func fuzzTypeCheck(paths ...string) error {
	fset := token.NewFileSet()
	files := make([]*ast.File, 0, len(paths))
	for _, p := range paths {
		f, err := parser.ParseFile(fset, filepath.Clean(p), nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		files = append(files, f)
	}
	conf := types.Config{Importer: importer.Default()}
	_, err := conf.Check(files[0].Name.Name, fset, files, nil)
	return err
}

// FuzzSplit drives the move/copy pipeline over generated source files and
// asserts the two correctness oracles on every successful split:
//
//   - fuzzTypeCheck: the surviving files still form a valid package (imports
//     resolved, no duplicate or stranded identifiers).
//   - SemEqual: the multiset of gofmt-normalized top-level decls is conserved
//     across the split, so no declaration was lost, duplicated, or corrupted
//     (move only; copy deliberately duplicates) — see semeq.go.
//
// The invariant is conditional: many generated programs do not compile before
// the split, or hit a documented validation refusal (stranded refs, same-dir
// copy, init/iota/multi-name-spec narrowing, build-constraint mismatch,
// cgo/dot-import/generated files). Those are uninteresting — the fuzzer
// pre-filters with fuzzTypeCheck on the input and treats any Run error as
// "return", not "fail". A failure means Run reported success yet an oracle
// rejected the result.
//
// Filenames are held fixed (a.go / b.go), so the filename-suffix build
// constraints (_GOOS/_GOARCH/_test) are exercised by the edge_cases table
// tests, not here; the //go:build-line path is covered via the seed corpus.
func FuzzSplit(f *testing.F) {
	addSplitSeeds(f)

	f.Fuzz(func(t *testing.T, src, regex string, move bool) {
		// Cheap guards: an empty selector is a usage error, and very large
		// inputs only slow the fuzzer without adding coverage.
		if regex == "" || len(src) > 8<<10 {
			return
		}

		dir := t.TempDir()
		srcPath := filepath.Join(dir, "a.go")
		if err := os.WriteFile(srcPath, []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}

		// Pre-filter: only programs that compile before the split can have a
		// meaningful "still compiles after" invariant.
		if err := fuzzTypeCheck(srcPath); err != nil {
			return
		}

		// Move writes both files in one package dir; copy never rewrites the
		// source and is rejected same-dir, so its sink lives in a sibling
		// package directory.
		var sinkPath string
		if move {
			sinkPath = filepath.Join(dir, "b.go")
		} else {
			sub := filepath.Join(dir, "sub")
			if err := os.Mkdir(sub, 0o750); err != nil {
				t.Fatal(err)
			}
			sinkPath = filepath.Join(sub, "b.go")
		}

		cfg := Config{Source: srcPath, Sink: sinkPath, Regex: regex, Move: move}
		if _, err := Run(cfg); err != nil {
			return // legitimate refusal or no match — uninteresting
		}

		if move {
			// Source and sink together must conserve the program and compile.
			if err := SemEqual(
				[]string{src},
				[]string{readBack(t, srcPath), readBack(t, sinkPath)},
			); err != nil {
				t.Fatalf("move broke decl conservation\nregex=%q\nsource:\n%s\n%v", regex, src, err)
			}
			if err := fuzzTypeCheck(srcPath, sinkPath); err != nil {
				t.Fatalf("move output does not type-check\nregex=%q\nsource:\n%s\n%v", regex, src, err)
			}
			return
		}

		// Copy: the source file is never written, so it must be byte-identical
		// to the input, and the new-package sink must compile on its own (a
		// stranded reference would have been refused by Run).
		if got := readBack(t, srcPath); got != src {
			t.Fatalf(
				"copy rewrote the source\nregex=%q\n-- before --\n%s\n-- after --\n%s",
				regex,
				src,
				got,
			)
		}
		if err := fuzzTypeCheck(sinkPath); err != nil {
			t.Fatalf("copy sink does not type-check\nregex=%q\nsource:\n%s\n%v", regex, src, err)
		}
	})
}

// addSplitSeeds registers the corpus. Each seed is (source, name regex, move),
// covering the historically bug-prone shapes called out in the FuzzSplit TODO
// entry plus the everyday move/copy paths. Seeds need not produce a successful
// split — several deliberately drive a documented refusal to exercise that
// validation path.
func addSplitSeeds(f *testing.F) {
	f.Helper()
	seeds := []struct {
		src   string
		regex string
		move  bool
	}{
		// Plain func move — the bread-and-butter path.
		{
			src: `package p

import "fmt"

// FilterA prints a.
func FilterA() { fmt.Println("a") }

func Other() int { return 1 }
`,
			regex: "^FilterA$",
			move:  true,
		},
		// Copy a self-contained func into a new package directory.
		{
			src: `package p

func Pure(n int) int { return n * 2 }

func Other() int { return Pure(3) }
`,
			regex: "^Pure$",
			move:  false,
		},
		// Method + its receiver type travelling together.
		{
			src: `package p

type Keeper struct{ n int }

func (k Keeper) Count() int { return k.n }

func Other() int { return Keeper{n: 1}.Count() }
`,
			regex: "^(Keeper|Count)$",
			move:  true,
		},
		// Grouped var, partial narrowing: one spec leaves, sibling stays.
		{
			src: `package p

var (
	// limit caps things.
	limit = 8
	name  = "x" // inline note
)

func Other() int { return limit + len(name) }
`,
			regex: "^limit$",
			move:  true,
		},
		// Multi-name ValueSpec moved whole (both names match).
		{
			src: `package p

var a, b = 1, 2

func Other() int { return a + b }
`,
			regex: "^(a|b)$",
			move:  true,
		},
		// Multi-name ValueSpec partial — a documented refusal path.
		{
			src: `package p

var a, b = 1, 2

func Other() int { return a + b }
`,
			regex: "^a$",
			move:  true,
		},
		// Embedded directive (//go:linkname): the blank import must travel.
		{
			src: `package p

import _ "unsafe"

//go:linkname now runtime.nanotime
func now() int64

func Other() int64 { return now() }
`,
			regex: "^now$",
			move:  true,
		},
		// Build-constrained file: a new sink inherits the //go:build line.
		{
			src: `//go:build linux

package p

func Linuxy() int { return 1 }

func Other() int { return Linuxy() }
`,
			regex: "^Linuxy$",
			move:  true,
		},
		// Aliased import the renderer must carry into the sink.
		{
			src: `package p

import f "fmt"

func FilterA() { f.Println("a") }

func Other() { f.Println("o") }
`,
			regex: "^FilterA$",
			move:  true,
		},
		// Const block move.
		{
			src: `package p

const (
	X = 1
	Y = 2
)

func Other() int { return X + Y }
`,
			regex: "^X$",
			move:  true,
		},
	}
	for _, s := range seeds {
		f.Add(s.src, s.regex, s.move)
	}
}
