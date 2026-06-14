package mover

import (
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"strings"

	"golang.org/x/tools/go/ast/astutil"
	"golang.org/x/tools/imports"
)

// renderedFile pairs a file's pre-image snapshot with the bytes rendered from
// it, so the verified snapshot and the written bytes cannot drift between
// render and commit. The bytes-empty value (only snap set) is the copy-mode
// source: verified lock-free, never written (ADR-0001 Amendment 2).
type renderedFile struct {
	bytes []byte
	snap  fileSnapshot
}

// renderSource prints the post-applyMove source AST through goimports. The
// sink is rendered separately, each with its own FileSet, so go/printer's
// per-file line-gap heuristics don't bleed across the boundary — that bleed
// landed moved-decl comments before existing sink decls in the shared-fset
// prototype.
func renderSource(op renderOp) ([]byte, error) {
	srcBytes, err := printAndFormat(op.Fset, op.SrcFile, op.SrcPath)
	if err != nil {
		return nil, fmt.Errorf("render source: %w", err)
	}
	return srcBytes, nil
}

// renderSink prints one sink: the moved-decls segment concatenated after any
// pre-existing sink content, with the source's named imports carried in and
// goimports run. It never reads the post-move source AST, so a batch caller may
// render every sink before or after renderSource without ordering hazard.
func renderSink(op renderOp) ([]byte, error) {
	movedBytes, err := printNode(op.Fset, op.MovedFile)
	if err != nil {
		return nil, fmt.Errorf("render moved decls: %w", err)
	}

	var combined []byte
	if op.SinkIsNew {
		combined = movedBytes
		if op.Header != "" {
			combined = injectFileHeader(op.Header, combined)
		}
		// Build constraints go above any file header, else gofmt reads them as
		// a package doc comment rather than file-level build constraints.
		if constraints := buildConstraintLinesFromAST(op.SrcFile); len(constraints) > 0 {
			combined = prependBuildConstraints(constraints, combined)
		}
	} else {
		existing, err := printNode(op.SinkFset, op.OrigSink)
		if err != nil {
			return nil, fmt.Errorf("render sink: %w", err)
		}
		movedBody, err := stripPackageClause(movedBytes)
		if err != nil {
			return nil, fmt.Errorf("render sink: %w", err)
		}
		combined = make([]byte, 0, len(existing)+1+len(movedBody))
		combined = append(combined, existing...)
		combined = append(combined, '\n')
		combined = append(combined, movedBody...)
	}

	combined, err = carryNamedImports(op.SinkPath, combined, op.SrcFile, requiredBlankImports(op.extracted))
	if err != nil {
		return nil, err
	}

	sinkBytes, err := imports.Process(op.SinkPath, combined, nil)
	if err != nil {
		return nil, fmt.Errorf("imports.Process sink: %w", err)
	}
	return sinkBytes, nil
}

func injectFileHeader(header string, b []byte) []byte {
	found := bytes.Contains(b, []byte("package "))
	if !found {
		return b
	}
	prefix := []byte("// " + header + "\n\n")
	out := make([]byte, 0, len(prefix)+len(b))
	out = append(out, prefix...)
	out = append(out, b...)
	return out
}

// prependBuildConstraints inserts the build lines at the top followed by a
// blank line, so goimports recognizes them as file-level build constraints
// and synchronizes the two forms.
func prependBuildConstraints(lines []string, b []byte) []byte {
	prefix := []byte(strings.Join(lines, "\n") + "\n\n")
	out := make([]byte, 0, len(prefix)+len(b))
	out = append(out, prefix...)
	out = append(out, b...)
	return out
}

// carryNamedImports re-adds the source's named imports — plus any
// directive-required blank imports — before goimports runs. goimports resolves
// unaliased imports from the identifier, but a named import landing in a
// directory with no siblings is unrecoverable from the identifier alone —
// `f.Println` says nothing about "fmt". Unused ones are pruned by the
// imports.Process that follows. Blanks are excluded because goimports never
// prunes them; the blanks parameter is the exception — paths a travelling
// //go: directive requires, added as `_ "path"`.
func carryNamedImports(filename string, combined []byte, src *ast.File, blanks []string) ([]byte, error) {
	type aliased struct{ name, path string }
	var named []aliased
	for _, b := range importBindings(src) {
		// goimports re-derives unaliased imports from the moved identifiers.
		if b.explicit {
			named = append(named, aliased{b.name, b.path})
		}
	}
	for _, path := range blanks {
		named = append(named, aliased{"_", path})
	}
	if len(named) == 0 {
		return combined, nil
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, filename, combined, parser.ParseComments)
	if err != nil {
		return nil, fmt.Errorf("parse combined sink: %w", err)
	}
	for _, ni := range named {
		astutil.AddNamedImport(fset, f, ni.name, ni.path)
	}
	out, err := printNode(fset, f)
	if err != nil {
		return nil, fmt.Errorf("render sink with named imports: %w", err)
	}
	return out, nil
}

// requiredBlankImports returns the blank-import paths the travelling directives
// require: //go:embed needs `_ "embed"`, //go:linkname needs `_ "unsafe"`.
// goimports cannot infer either from a directive comment.
func requiredBlankImports(extracted []extraction) []string {
	embed, linkname := travellingDirectives(extracted)
	var paths []string
	if embed {
		paths = append(paths, "embed")
	}
	if linkname {
		paths = append(paths, "unsafe")
	}
	return paths
}

func printAndFormat(fset *token.FileSet, file *ast.File, path string) ([]byte, error) {
	out, err := printNode(fset, file)
	if err != nil {
		return nil, err
	}
	return imports.Process(path, out, nil)
}

func printNode(fset *token.FileSet, file *ast.File) ([]byte, error) {
	var buf bytes.Buffer
	cfg := &printer.Config{Mode: printer.UseSpaces | printer.TabIndent, Tabwidth: 8}
	if err := cfg.Fprint(&buf, fset, file); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// stripPackageClause removes the leading `package X` line from a printed Go
// file before the moved-decls segment is concatenated after an existing sink.
//
// printNode always emits a `package X\n` clause, so a missing clause is an
// impossible state. It is an error rather than a no-op: returning the input
// unchanged would duplicate the clause, returning nil would silently drop
// every moved declaration yet report success (content loss, not a no-op).
func stripPackageClause(b []byte) ([]byte, error) {
	i := bytes.Index(b, []byte("package "))
	if i < 0 {
		return nil, errors.New("rendered moved segment has no package clause")
	}
	nl := bytes.IndexByte(b[i:], '\n')
	if nl < 0 {
		return nil, errors.New("rendered moved segment has a package clause with no terminating newline")
	}
	rest := b[i+nl+1:]
	for len(rest) > 0 && rest[0] == '\n' {
		rest = rest[1:]
	}
	return rest, nil
}
