// imports.go — owns the import-binding predicate (what local name an import binds, explicitly or guessed).

package mover

import (
	"fmt"
	"go/ast"
	"path"
	"strconv"
	"strings"
	"unicode"
)

type importBinding struct {
	name     string
	path     string
	explicit bool
}

// importBindings returns the local binding of every non-blank, non-dot import
// in f. An import path that fails to unquote — impossible for a successfully
// parsed file — is skipped rather than erroring, so callers stay error-free.
func importBindings(f *ast.File) []importBinding {
	bindings := make([]importBinding, 0, len(f.Imports))
	for _, imp := range f.Imports {
		if imp.Name != nil && (imp.Name.Name == "_" || imp.Name.Name == ".") {
			continue
		}
		p, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		b := importBinding{path: p}
		if imp.Name != nil {
			b.name = imp.Name.Name
			b.explicit = true
		} else {
			b.name = implicitImportName(p)
		}
		if b.name == "" {
			continue
		}
		bindings = append(bindings, b)
	}
	return bindings
}

func describeImport(b importBinding) string {
	if b.explicit {
		return fmt.Sprintf("imports %q as %s", b.path, b.name)
	}
	return fmt.Sprintf("imports %q (whose package name is assumed to be %s)", b.path, b.name)
}

// implicitImportName guesses the local name an unaliased import binds, with no
// type information available at parse level. It mirrors goimports'
// ImportPathToAssumedName heuristic (golang.org/x/tools/internal/imports, BSD
// license): path.Base, hop over a trailing version element ("…/v3"), strip a
// leading "go-", then truncate at the first character that cannot appear in an
// identifier (so "yaml.v3" → "yaml"). The guess is wrong when a package's name
// differs from its import-path base (a "go-foo" repo whose package is "foo" is
// handled; one whose package is "bar" is not); validateImportAliases accepts
// the resulting rare false rejection — the escape hatch is an explicit alias.
func implicitImportName(importPath string) string {
	base := path.Base(importPath)
	if strings.HasPrefix(base, "v") {
		if _, err := strconv.Atoi(base[len("v"):]); err == nil {
			if dir := path.Dir(importPath); dir != "." {
				base = path.Base(dir)
			}
		}
	}
	base = strings.TrimPrefix(base, "go-")
	if i := strings.IndexFunc(base, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_'
	}); i >= 0 {
		base = base[:i]
	}
	return base
}
