// imports.go — owns the one import-binding predicate shared by collision
// validation (validate.go), import carrying (render.go), and the read-only
// structural map (analyze.go). It answers a single question per import: what
// local name does it bind, and was that name written explicitly? Aliased
// imports bind their alias; unaliased ones bind a name that — with no type
// information at parse level — must be *guessed* from the path
// (implicitImportName). Keeping the guess in one place keeps validation,
// carrying, and analysis from drifting apart.
package mover

import (
	"fmt"
	"go/ast"
	"path"
	"strconv"
	"strings"
	"unicode"
)

// importBinding is the effective local binding of one import in a file. name
// is the alias if one was written, otherwise implicitImportName(path). explicit
// records whether the alias was written, which lets carryNamedImports carry
// only the explicit ones (goimports re-derives the rest from identifiers) while
// validation reasons over the full set.
type importBinding struct {
	name     string
	path     string
	explicit bool
}

// importBindings returns the effective local binding of every non-blank,
// non-dot import in f (those two bind no ordinary package name). It is the
// single named-imports/implicit-name predicate the package shares; an import
// path that fails to unquote — impossible for a successfully parsed file — is
// skipped rather than erroring, so every caller stays error-free.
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

// describeImport renders one binding for an error message, distinguishing a
// written alias from a guessed implicit name so the reader knows which import
// to disambiguate.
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
