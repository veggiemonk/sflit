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

// renderFiles produces the final source and sink bytes.
// The source is printed through op.Fset and post-processed by goimports.
// The sink is rendered as two segments: any pre-existing sink content
// (printed through op.SinkFset) followed by the moved-decls segment
// (printed through op.Fset). Each segment is printed with its own
// FileSet so go/printer's per-file line-gap heuristics don't bleed across
// boundaries — that bleed is what made comments from a moved decl land
// before existing sink decls in the shared-fset prototype.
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

// renderSource prints the (post-applyMove) source AST through goimports. In
// batch mode this is called once after every split's drops are applied to the
// single shared source AST; in single-shot it is one of the two renderFiles
// halves.
func renderSource(op renderOp) ([]byte, error) {
	srcBytes, err := printAndFormat(op.Fset, op.SrcFile, op.SrcPath)
	if err != nil {
		return nil, fmt.Errorf("render source: %w", err)
	}
	return srcBytes, nil
}

// renderSink prints one sink: the moved-decls segment (op.MovedFile, op.Fset)
// concatenated after any pre-existing sink content (op.OrigSink, op.SinkFset),
// with the source's named imports carried in and goimports run. It reads only
// op's MovedFile/OrigSink/extracted and never the post-move source AST, so a
// batch caller may render every sink before or after renderSource without
// ordering hazard (the source mutation touches neither MovedFile nor OrigSink).
//
// When op.SinkIsNew and op.Header is non-empty, a one-line file comment
// (`// <header>`) is prepended before the package clause.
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
		// A new sink inherits the source's explicit //go:build lines (validation
		// allows the move precisely because rendering carries them in). They go
		// at the very top — above any file header — so gofmt reads them as
		// file-level build constraints rather than a package doc comment.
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

// injectFileHeader prepends `// <header>\n\n` before the `package` clause in
// the rendered bytes. If no package clause is found the bytes are returned
// unchanged (defensive; printNode always emits one for a valid *ast.File).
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

// prependBuildConstraints inserts the given //go:build / "// +build" lines at
// the top of the rendered bytes, followed by a blank line. goimports (gofmt)
// then recognizes them as file-level build constraints and synchronizes the
// two forms. Used only for new sinks, which inherit the source's constraints.
func prependBuildConstraints(lines []string, b []byte) []byte {
	prefix := []byte(strings.Join(lines, "\n") + "\n\n")
	out := make([]byte, 0, len(prefix)+len(b))
	out = append(out, prefix...)
	out = append(out, b...)
	return out
}

// carryNamedImports re-adds the source's named imports — plus any
// directive-required blank imports — to the combined sink bytes before
// goimports runs. goimports resolves unaliased imports from the identifier
// (and learns aliases from sibling files in the sink's directory), but a
// named import landing in a directory with no siblings is unrecoverable
// from the identifier alone — `f.Println` says nothing about "fmt". Unused
// ones are pruned by the imports.Process call that follows. Blank imports
// are excluded: goimports never prunes them, so carrying them would
// duplicate side-effect imports into every sink. The blanks parameter is
// the one exception — import paths a travelling //go: directive requires
// in the carrying file (requiredBlankImports), added as `_ "path"`. Dot
// imports and alias collisions with the sink's own imports (source and
// sink side) are rejected upstream by validation.
func carryNamedImports(filename string, combined []byte, src *ast.File, blanks []string) ([]byte, error) {
	type aliased struct{ name, path string }
	var named []aliased
	for _, b := range importBindings(src) {
		// Only explicitly-aliased imports are carried: goimports re-derives
		// unaliased ones from the moved identifiers.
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

// requiredBlankImports returns the import paths the sink must blank-import
// for the directives travelling with the extracted declarations: //go:embed
// requires `_ "embed"` and //go:linkname requires `_ "unsafe"` in the file
// carrying the directive. goimports cannot infer either from a directive
// comment. Validation already restricted directive-carrying operations to
// the source's own directory, where the carried import preserves semantics.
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

// stripPackageClause removes the leading `package X` line from a printed
// Go file. The moved-decls segment is rendered as a standalone *ast.File
// to preserve its associated comments; when concatenated after an
// existing sink, the duplicate package clause must be stripped.
//
// printNode always emits a `package X\n` clause for a valid *ast.File, so a
// missing clause or a clause with no terminating newline is an impossible
// state. It is reported as an error rather than returning the input
// unchanged or nil: the former would duplicate a package clause into the
// sink, the latter would silently drop every moved declaration yet report
// success (a content-loss bug, not a no-op).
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
