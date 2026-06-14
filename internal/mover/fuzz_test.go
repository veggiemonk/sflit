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

// fuzzTypeCheck is the compile oracle for FuzzSplit. It uses importer.Default()
// (gc export data) rather than the "source" importer, which recompiles each
// import from source (~250ms for "fmt") and starves the parallel fuzz workers;
// export data is ~500x faster and equally faithful for type checking.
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
// asserts two correctness oracles on every successful split:
//
//   - fuzzTypeCheck: the surviving files still form a valid package.
//   - SemEqual: the multiset of gofmt-normalized top-level decls is conserved
//     across a move (copy deliberately duplicates) — see semeq.go.
//
// The invariant is conditional: many inputs do not compile pre-split or hit a
// documented validation refusal, so the fuzzer pre-filters with fuzzTypeCheck
// and treats any Run error as "return", not "fail". A failure means Run
// reported success yet an oracle rejected the result.
//
// Filenames are fixed (a.go / b.go), so filename-suffix build constraints are
// covered by the edge_cases table tests, not here.
func FuzzSplit(f *testing.F) {
	addSplitSeeds(f)

	f.Fuzz(func(t *testing.T, src, regex string, move bool) {
		if regex == "" || len(src) > 8<<10 {
			return
		}

		dir := t.TempDir()
		srcPath := filepath.Join(dir, "a.go")
		if err := os.WriteFile(srcPath, []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}

		// Only programs that compile before the split can have a meaningful
		// "still compiles after" invariant.
		if err := fuzzTypeCheck(srcPath); err != nil {
			return
		}

		// Copy is rejected same-dir, so its sink lives in a sibling package dir.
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

		// Copy never writes the source, so it must be byte-identical to the
		// input, and the new-package sink must compile on its own.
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

// addSplitSeeds registers the corpus of (source, name regex, move) seeds.
// Several deliberately drive a documented refusal to exercise that path.
func addSplitSeeds(f *testing.F) {
	f.Helper()
	seeds := []struct {
		src   string
		regex string
		move  bool
	}{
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
		{
			src: `package p

func Pure(n int) int { return n * 2 }

func Other() int { return Pure(3) }
`,
			regex: "^Pure$",
			move:  false,
		},
		{
			src: `package p

type Keeper struct{ n int }

func (k Keeper) Count() int { return k.n }

func Other() int { return Keeper{n: 1}.Count() }
`,
			regex: "^(Keeper|Count)$",
			move:  true,
		},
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
		{
			src: `package p

import f "fmt"

func FilterA() { f.Println("a") }

func Other() { f.Println("o") }
`,
			regex: "^FilterA$",
			move:  true,
		},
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
