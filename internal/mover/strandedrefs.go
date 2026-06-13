// strandedrefs.go — owns the cross-directory stranded-reference guard: a moved
// declaration must not reference a top-level name that stays behind (and, on
// move, vice versa), since the sink is a different package instance.
// Resolution is parser-level and file-local; the composite-literal field-name
// helpers (fieldNameKeys, markFieldNameKeys, underlyingLocalType) exist to keep
// struct field keys from masquerading as references (go.dev/issue/45160).

package mover

import (
	"fmt"
	"go/ast"
	"strings"
)

// validateNoStrandedRefs rejects cross-directory splits that would tear
// package-internal references apart: the sink lives in a different
// directory, hence a different package instance, so a moved declaration
// referencing a top-level name that stays behind — or, on move, a staying
// declaration referencing a name that leaves — produces files that cannot
// compile. Resolution is parser-level and file-local: locals that shadow a
// top-level name resolve to the local and are not flagged, and references
// from or to sibling files of the source package are invisible to this
// check (non-goal: whole-package analysis needs go/types and the full
// directory).
// sameDirHint is the precomputed sameDir result from validateRenderOp.
func validateNoStrandedRefs(op renderOp, sameDirHint bool) error {
	if sameDirHint || len(op.extracted) == 0 {
		return nil
	}

	// Top-level declaration nodes of the source file; idents resolve to
	// these via ast.Object.Decl. ImportSpecs are excluded by topLevelNodes —
	// imports are carried and re-resolved by goimports, never stranded.
	topLevel := make(map[any]bool)
	for _, n := range topLevelNodes(op.SrcFile) {
		topLevel[n] = true
	}

	// What travels with the selection: whole funcs, whole specs, or single
	// names of a narrowed multi-name spec (mirrors applyMove's classification).
	travelling, travellingNames := op.travelSet()

	// classify reports whether id resolves to a top-level name of the
	// source file, and whether that name travels with the selection.
	classify := func(id *ast.Ident) (isTopLevel, travels bool) {
		if id.Obj == nil || id.Obj.Decl == nil {
			return false, false
		}
		decl := id.Obj.Decl
		if !topLevel[decl] {
			return false, false
		}
		if travelling[decl] {
			return true, true
		}
		if vs, ok := decl.(*ast.ValueSpec); ok && travellingNames[vs] != nil {
			return true, travellingNames[vs][id.Name]
		}
		return true, false
	}

	// refs collects, deduplicated, the top-level names n references whose
	// travel direction matches travels.
	refs := func(n ast.Node, travels bool) []string {
		var out []string
		seen := make(map[string]bool)
		skip := fieldNameKeys(n)
		ast.Inspect(n, func(node ast.Node) bool {
			id, ok := node.(*ast.Ident)
			if !ok || skip[id] {
				return true
			}
			if isTop, t := classify(id); isTop && t == travels && !seen[id.Name] {
				seen[id.Name] = true
				out = append(out, id.Name)
			}
			return true
		})
		return out
	}

	// Forward: a moved declaration must not reference names staying behind.
	for _, e := range op.extracted {
		if stranded := refs(e.Decl, false); len(stranded) > 0 {
			return fmt.Errorf(
				"cannot %s declarations from %s into a different directory %s: %s references %s, which stays behind in the source package; move them together or refactor first",
				op.opVerb(),
				op.SrcPath,
				op.SinkPath,
				strings.Join(declKeys(e.Decl), ", "),
				strings.Join(stranded, ", "),
			)
		}
	}

	// Reverse, move only (a copy removes nothing): a staying declaration
	// must not reference names that leave.
	if !op.Move {
		return nil
	}
	torn := func(n ast.Node, keys []string) error {
		if away := refs(n, true); len(away) > 0 {
			return fmt.Errorf(
				"cannot move out of %s into different directory %s: remaining declaration %s references %s, which would move away; move them together or refactor first",
				op.SrcPath,
				op.SinkPath,
				strings.Join(keys, ", "),
				strings.Join(away, ", "),
			)
		}
		return nil
	}
	for tok, n := range topLevelNodes(op.SrcFile) {
		if travelling[n] {
			continue
		}
		switch x := n.(type) {
		case *ast.FuncDecl:
			if err := torn(x, declKeys(x)); err != nil {
				return err
			}
		case *ast.ValueSpec:
			if travellingNames[x] != nil {
				// Narrowed spec: only the kept names' values
				// (1:1 with names — the shared-value case is rejected
				// upstream) and the shared type stay behind.
				if x.Type != nil {
					if err := torn(x.Type, specKeys(tok, x)); err != nil {
						return err
					}
				}
				for j, nm := range x.Names {
					if travellingNames[x][nm.Name] || j >= len(x.Values) {
						continue
					}
					if err := torn(x.Values[j], []string{nm.Name}); err != nil {
						return err
					}
				}
				continue
			}
			if err := torn(x, specKeys(tok, x)); err != nil {
				return err
			}
		case *ast.TypeSpec:
			if err := torn(x, specKeys(tok, x)); err != nil {
				return err
			}
		}
	}
	return nil
}

// fieldNameKeys returns the bare-ident composite-literal keys under n that
// are struct field names, not expressions: the parser resolves T{helper: 1}
// keys against file scope (go.dev/issue/45160), so without skipping them the
// reference walk sees phantom references to same-file top-level names. Keys
// of map and array literals ARE expressions and are not collected. A
// literal's kind is judged syntactically, chasing file-local type
// declarations; types this file cannot resolve (imported, sibling-file) are
// treated as structs — phantom rejections are the worse failure here, and
// an unjudgeable map key joins the documented file-local blind spots.
func fieldNameKeys(n ast.Node) map[*ast.Ident]bool {
	skip := make(map[*ast.Ident]bool)
	ast.Inspect(n, func(node ast.Node) bool {
		// Nil-typed nested literals are reached through their typed
		// ancestor, which knows their element type.
		if lit, ok := node.(*ast.CompositeLit); ok && lit.Type != nil {
			markFieldNameKeys(lit, lit.Type, skip)
		}
		return true
	})
	return skip
}

// markFieldNameKeys records lit's field-name keys into skip, recursing into
// nil-typed (elided) nested literals with the key/element type inherited
// from typ.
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
// and type declarations resolvable in this file (including aliases) to the
// syntactic underlying type; anything it cannot resolve file-locally is
// returned as-is. Pointers occur only as inherited element types of elided
// literals ([]*M{{…}}); a spelled literal type is never a pointer. Bounded
// because parser objects can be cyclic on invalid input.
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
