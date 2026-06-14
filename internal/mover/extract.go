package mover

import (
	"go/ast"
	"go/token"
)

type extraction struct {
	Decl      ast.Decl
	Origin    *specOrigin
	LeadComms []*ast.CommentGroup
}

// extractMatches is read-only on file: captured comments are removed from
// file.Comments by renderOp.applyMove (move only, after validation) so they
// never print twice from a moved-from source.
func extractMatches(fset *token.FileSet, file *ast.File, matches []match) []extraction {
	if len(matches) == 0 {
		return nil
	}
	matchSet := make(map[ast.Decl]bool, len(matches))
	consumed := make(map[*ast.CommentGroup]bool)

	syntheticLeadComms := make(map[ast.Decl][]*ast.CommentGroup)
	for _, m := range matches {
		if m.Synthetic {
			cs := commentsOfDecl(m.Decl)
			for _, cg := range cs {
				consumed[cg] = true
			}
			syntheticLeadComms[m.Decl] = cs
		} else {
			matchSet[m.Decl] = true
		}
	}

	prevEnd := make(map[ast.Decl]token.Pos, len(file.Decls))
	prev := file.Package
	for _, d := range file.Decls {
		prevEnd[d] = prev
		prev = d.End()
	}

	perDecl := make(map[ast.Decl][]*ast.CommentGroup, len(matchSet))
	for _, d := range file.Decls {
		if !matchSet[d] {
			continue
		}
		lower := prevEnd[d]
		upper := d.End()
		// PositionFor with adjusted=false: layout decisions are about bytes
		// on disk, and //line directives renumber the adjusted view, making
		// physically distinct lines compare equal.
		lowerLine := fset.PositionFor(lower, false).Line
		upperLine := fset.PositionFor(upper, false).Line
		var owned []*ast.CommentGroup
		for _, cg := range file.Comments {
			if consumed[cg] {
				continue
			}
			if cg.End() <= lower {
				continue
			}
			cgLine := fset.PositionFor(cg.Pos(), false).Line
			if cgLine == lowerLine {
				// Same-line trailing comment of the previous boundary stays behind.
				continue
			}
			if cg.End() <= upper || cgLine == upperLine {
				owned = append(owned, cg)
				consumed[cg] = true
			}
		}
		perDecl[d] = owned
	}

	if lastMatched, ok := lastMatchedTailDecl(file.Decls, matchSet); ok {
		trailStart := lastMatched.End()
		for _, cg := range file.Comments {
			if consumed[cg] {
				continue
			}
			if cg.Pos() > trailStart {
				perDecl[lastMatched] = append(perDecl[lastMatched], cg)
				consumed[cg] = true
			}
		}
	}

	out := make([]extraction, 0, len(matches))
	for _, m := range matches {
		if m.Synthetic {
			out = append(out, extraction{
				Decl:      m.Decl,
				LeadComms: syntheticLeadComms[m.Decl],
				Origin:    m.Origin,
			})
		}
	}
	for _, d := range file.Decls {
		if matchSet[d] {
			out = append(out, extraction{Decl: d, LeadComms: perDecl[d]})
		}
	}
	return out
}

func commentsOfDecl(d ast.Decl) []*ast.CommentGroup {
	var out []*ast.CommentGroup
	switch x := d.(type) {
	case *ast.FuncDecl:
		if x.Doc != nil {
			out = append(out, x.Doc)
		}
	case *ast.GenDecl:
		if x.Doc != nil {
			out = append(out, x.Doc)
		}
		for _, s := range x.Specs {
			switch ss := s.(type) {
			case *ast.ValueSpec:
				if ss.Doc != nil {
					out = append(out, ss.Doc)
				}
				if ss.Comment != nil {
					out = append(out, ss.Comment)
				}
			case *ast.TypeSpec:
				if ss.Doc != nil {
					out = append(out, ss.Doc)
				}
				if ss.Comment != nil {
					out = append(out, ss.Comment)
				}
			case *ast.ImportSpec:
				if ss.Doc != nil {
					out = append(out, ss.Doc)
				}
				if ss.Comment != nil {
					out = append(out, ss.Comment)
				}
			}
		}
	}
	return out
}

func lastMatchedTailDecl(decls []ast.Decl, matchSet map[ast.Decl]bool) (ast.Decl, bool) {
	if len(decls) == 0 {
		return nil, false
	}
	last := decls[len(decls)-1]
	if !matchSet[last] {
		return nil, false
	}
	return last, true
}

func removeDecls(all []ast.Decl, drop map[ast.Decl]bool) []ast.Decl {
	out := make([]ast.Decl, 0, len(all))
	for _, d := range all {
		if !drop[d] {
			out = append(out, d)
		}
	}
	return out
}
