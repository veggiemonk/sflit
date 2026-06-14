// strandedrefs.go — owns the cross-directory stranded-reference guard.
//
// Destination-package model (one model for both single-shot N=1 and batch N):
// every top-level declaration is assigned a destination directory — the source
// dir, or the sink dir of the entry that moves it — and a reference X→Y is
// stranded iff X and Y land in different dirs. Two sinks sharing one new package
// are not stranded. Resolution is parser-level and file-local (ast.Object):
// locals that shadow a top-level name resolve to the local, and sibling files
// of the source package are invisible (non-goal: whole-package analysis needs
// go/types). The composite-literal field-name helpers keep struct field keys
// from masquerading as references (go.dev/issue/45160).

package mover

import (
	"fmt"
	"go/ast"
	"path/filepath"
	"strings"
)

// dirIdentity returns a stable key for the directory of path; two paths share a
// destination package iff their identities are equal. pathFoldKey folds the
// not-yet-created remainder so two aliased spellings of one new package dir
// (new/ vs New/) group as ONE destination and a cross-ref between them is not
// falsely flagged stranded.
func dirIdentity(path string) string {
	return pathFoldKey(filepath.Dir(filepath.Clean(path)))
}

// validateStrandedRefs rejects splits that would tear package-internal
// references across destination packages, checking both directions (see the
// file header for the model). attrib attributes a forward (per-entry) error to
// its index and sink; the reverse error is source-level and never attributed.
func validateStrandedRefs(src *ast.File, srcPath string, move bool, entries []splitEntry, attrib entryErrFunc) error {
	pd := buildPlanDest(src, srcPath, entries)

	// Forward (both modes): a declaration moved to dir d must not reference a
	// top-level name whose destination differs from d.
	for i := range entries {
		ent := &entries[i]
		homeDir := pd.entryDirs[i]
		for _, e := range ent.extracted {
			stranded := pd.crossDirRefs(e.Decl, homeDir)
			if len(stranded) > 0 {
				return attrib(i, ent.op.SinkPath, fmt.Errorf(
					"cannot %s declarations into a different package: %s references %s, which does not land in the same package; move them together or refactor first",
					ent.op.opVerb(),
					joinKeys(declKeys(e.Decl)),
					joinKeys(stranded),
				))
			}
		}
	}

	// Reverse (move only): a declaration staying in the source must not
	// reference a name that moves away.
	if !move {
		return nil
	}
	srcDir := pd.srcDir
	for tok, n := range topLevelNodes(src) {
		switch x := n.(type) {
		case *ast.FuncDecl:
			if pd.declDest[x] != srcDir {
				continue // moves away; handled by the forward pass
			}
			if away := pd.crossDirRefs(x, srcDir); len(away) > 0 {
				return strandedReverseErr(srcPath, declKeys(x), away)
			}
		case *ast.ValueSpec:
			if pd.declDest[x] != srcDir && pd.declDest[x] != "" {
				continue // whole spec moves away
			}
			if pd.nameDest[x] != nil {
				// Narrowed spec: the shared type and the kept names' values
				// stay in the source; check only those.
				if x.Type != nil {
					if away := pd.crossDirRefs(x.Type, srcDir); len(away) > 0 {
						return strandedReverseErr(srcPath, specKeys(tok, x), away)
					}
				}
				for j, nm := range x.Names {
					if pd.nameDest[x][nm.Name] != "" && pd.nameDest[x][nm.Name] != srcDir {
						continue // this name moves away
					}
					if j >= len(x.Values) {
						continue
					}
					if away := pd.crossDirRefs(x.Values[j], srcDir); len(away) > 0 {
						return strandedReverseErr(srcPath, []string{nm.Name}, away)
					}
				}
				continue
			}
			if away := pd.crossDirRefs(x, srcDir); len(away) > 0 {
				return strandedReverseErr(srcPath, specKeys(tok, x), away)
			}
		case *ast.TypeSpec:
			if pd.declDest[x] != srcDir && pd.declDest[x] != "" {
				continue // whole spec moves away
			}
			if away := pd.crossDirRefs(x, srcDir); len(away) > 0 {
				return strandedReverseErr(srcPath, specKeys(tok, x), away)
			}
		}
	}
	return nil
}

func strandedReverseErr(srcPath string, keys, away []string) error {
	return fmt.Errorf(
		"cannot move out of %s: remaining declaration %s references %s, which moves to a different package; move them together or refactor first",
		srcPath,
		joinKeys(keys),
		joinKeys(away),
	)
}

// planDest maps each top-level declaration (and each narrowed value-spec name)
// to the directory identity it ends up in after the split applies. Everything
// defaults to the source directory; an entry overrides its selection.
type planDest struct {
	declDest  map[any]string
	nameDest  map[*ast.ValueSpec]map[string]string
	srcDir    string
	entryDirs []string // index-aligned with entries
}

func buildPlanDest(src *ast.File, srcPath string, entries []splitEntry) planDest {
	srcDir := dirIdentity(srcPath)
	pd := planDest{
		srcDir:    srcDir,
		declDest:  make(map[any]string),
		nameDest:  make(map[*ast.ValueSpec]map[string]string),
		entryDirs: make([]string, len(entries)),
	}
	for _, n := range topLevelNodes(src) {
		pd.declDest[n] = srcDir
	}
	for i := range entries {
		ent := &entries[i]
		dir := dirIdentity(ent.op.SinkPath)
		pd.entryDirs[i] = dir
		tc := renderOp{extracted: ent.extracted}.classifyTravel()
		for d := range tc.decls {
			if gd, ok := d.(*ast.GenDecl); ok {
				for _, s := range gd.Specs {
					pd.declDest[s] = dir
				}
				continue
			}
			pd.declDest[d] = dir
		}
		for s := range tc.specs {
			pd.declDest[s] = dir
		}
		for vs, idx := range tc.names {
			if pd.nameDest[vs] == nil {
				pd.nameDest[vs] = make(map[string]string)
			}
			for j := range idx {
				pd.nameDest[vs][vs.Names[j].Name] = dir
			}
		}
	}
	return pd
}

// crossDirRefs returns, deduplicated in first-appearance order, the top-level
// names referenced by node whose destination differs from homeDir.
// Struct-literal field-name keys are skipped (they resolve to file scope,
// go.dev/issue/45160).
func (pd planDest) crossDirRefs(node ast.Node, homeDir string) []string {
	var out []string
	seen := make(map[string]bool)
	skip := fieldNameKeys(node)
	ast.Inspect(node, func(n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		if !ok || skip[id] {
			return true
		}
		if id.Obj == nil || id.Obj.Decl == nil {
			return true
		}
		dir, isTop := pd.destOf(id)
		if isTop && dir != homeDir && !seen[id.Name] {
			seen[id.Name] = true
			out = append(out, id.Name)
		}
		return true
	})
	return out
}

// destOf resolves the destination directory of the top-level declaration id
// refers to. isTop is false when id does not resolve to a top-level
// declaration of the source file.
func (pd planDest) destOf(id *ast.Ident) (dir string, isTop bool) {
	decl := id.Obj.Decl
	if vs, ok := decl.(*ast.ValueSpec); ok {
		if m := pd.nameDest[vs]; m != nil {
			if d, ok := m[id.Name]; ok {
				return d, true
			}
		}
	}
	if d, ok := pd.declDest[decl]; ok {
		return d, true
	}
	return "", false
}

func joinKeys(keys []string) string {
	return strings.Join(keys, ", ")
}

// fieldNameKeys returns the bare-ident composite-literal keys under n that are
// struct field names, not expressions: the parser resolves T{helper: 1} keys
// against file scope (go.dev/issue/45160), so without skipping them the
// reference walk sees phantom references. Map/array literal keys ARE
// expressions and are not collected. A type this file cannot resolve is treated
// as a struct (a phantom rejection is the worse failure).
func fieldNameKeys(n ast.Node) map[*ast.Ident]bool {
	skip := make(map[*ast.Ident]bool)
	ast.Inspect(n, func(node ast.Node) bool {
		// Nil-typed nested literals are reached through their typed ancestor.
		if lit, ok := node.(*ast.CompositeLit); ok && lit.Type != nil {
			markFieldNameKeys(lit, lit.Type, skip)
		}
		return true
	})
	return skip
}

// markFieldNameKeys records lit's field-name keys into skip, recursing into
// nil-typed (elided) nested literals with the key/element type inherited from
// typ.
func markFieldNameKeys(lit *ast.CompositeLit, typ ast.Expr, skip map[*ast.Ident]bool) {
	var keyType, elemType ast.Expr
	structLike := false
	switch t := underlyingLocalType(typ).(type) {
	case *ast.MapType:
		keyType, elemType = t.Key, t.Value
	case *ast.ArrayType:
		elemType = t.Elt
	default:
		structLike = true
	}
	for _, el := range lit.Elts {
		val := el
		if kv, ok := el.(*ast.KeyValueExpr); ok {
			val = kv.Value
			switch {
			case structLike:
				if id, ok := kv.Key.(*ast.Ident); ok {
					skip[id] = true
				}
			default:
				if klit, ok := kv.Key.(*ast.CompositeLit); ok && klit.Type == nil {
					markFieldNameKeys(klit, keyType, skip)
				}
			}
		}
		if vlit, ok := val.(*ast.CompositeLit); ok && vlit.Type == nil {
			markFieldNameKeys(vlit, elemType, skip)
		}
	}
}

// underlyingLocalType chases parentheses, generic instantiations, pointers,
// and file-local type declarations (including aliases) to the syntactic
// underlying type; anything not resolvable file-locally is returned as-is.
// Pointers occur only as inherited element types of elided literals ([]*M{{…}}).
// Bounded because parser objects can be cyclic on invalid input.
func underlyingLocalType(typ ast.Expr) ast.Expr {
	for range 64 {
		switch t := typ.(type) {
		case *ast.ParenExpr:
			typ = t.X
		case *ast.StarExpr:
			typ = t.X
		case *ast.IndexExpr: // M[T]
			typ = t.X
		case *ast.IndexListExpr: // M[T, U]
			typ = t.X
		case *ast.Ident:
			if t.Obj == nil {
				return typ
			}
			ts, ok := t.Obj.Decl.(*ast.TypeSpec)
			if !ok {
				return typ
			}
			typ = ts.Type
		default:
			return typ
		}
	}
	return typ
}
