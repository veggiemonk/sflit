package mover

import (
	"go/ast"
	"go/build/constraint"
	"iter"
	"strings"
)

// buildConstraintComments yields each //go:build or "// +build" comment that
// precedes the package clause — the file-level build constraints. It is the one
// walk behind both the validation path (buildConstraintLinesFromAST, text only)
// and analyze's constraint collector (collectConstraints, which also needs each
// comment's line via fset), so the two cannot disagree on which lines count.
func buildConstraintComments(file *ast.File) iter.Seq[*ast.Comment] {
	return func(yield func(*ast.Comment) bool) {
		if file == nil {
			return
		}
		for _, group := range file.Comments {
			if group.Pos() > file.Package {
				break
			}
			for _, comment := range group.List {
				if isBuildConstraintLine(strings.TrimSpace(comment.Text)) {
					if !yield(comment) {
						return
					}
				}
			}
		}
	}
}

func buildConstraintLinesFromAST(file *ast.File) []string {
	var lines []string
	for comment := range buildConstraintComments(file) {
		lines = append(lines, strings.TrimSpace(comment.Text))
	}
	return lines
}

func sameStringSlice(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func isBuildConstraintLine(line string) bool {
	return constraint.IsGoBuild(line) || constraint.IsPlusBuild(line)
}

func fileImportsC(file *ast.File) bool {
	for _, imp := range file.Imports {
		if imp.Path != nil && imp.Path.Value == "\"C\"" {
			return true
		}
	}
	return false
}

// travellingDirectives reports whether any comment group travelling with
// the extracted declarations carries a //go:embed or //go:linkname
// directive. Both are file-sensitive: each requires a file-scoped blank
// import in the file carrying it (`_ "embed"` / `_ "unsafe"`), embed
// patterns resolve relative to the file's directory, and linkname binds a
// symbol of the file's package.
func travellingDirectives(extracted []extraction) (embed, linkname bool) {
	for _, e := range extracted {
		for _, cg := range e.LeadComms {
			for _, c := range cg.List {
				switch {
				case isDirective(c.Text, "embed"):
					embed = true
				case isDirective(c.Text, "linkname"):
					linkname = true
				}
			}
		}
	}
	return embed, linkname
}

// isDirective reports whether text is the //go:<name> compiler directive —
// exact name match, so "//go:embedded" does not read as embed.
func isDirective(text, name string) bool {
	rest, ok := strings.CutPrefix(text, "//go:"+name)
	return ok && (rest == "" || rest[0] == ' ' || rest[0] == '\t')
}

func fileHasDotImport(file *ast.File) bool {
	for _, imp := range file.Imports {
		if imp.Name != nil && imp.Name.Name == "." {
			return true
		}
	}
	return false
}
