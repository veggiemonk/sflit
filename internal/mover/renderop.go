package mover

import (
	"go/ast"
	"go/token"
	"sort"
)

// renderOp holds the inputs of one split operation, ready to render.
//
// SrcFile is the source AST exactly as parsed. buildRenderOp never mutates it;
// on move, matched decls/specs and travelling comments are spliced out by
// [renderOp.applyMove], which Run calls only after validateRenderOp succeeds — a
// validation failure therefore leaves the parsed source untouched, and a
// copy never mutates the source at all. SrcFile is rendered through Fset.
//
// MovedFile is a synthetic *ast.File containing only the extracted decls
// and the comment groups travelling with them. It is rendered through Fset
// (matching the source). The package clause is stripped during rendering
// when the sink already exists, so the moved decls append cleanly after
// OrigSink's content.
//
// OrigSink is the sink AST as parsed from disk (nil when SinkIsNew). It
// keeps its own SinkFset because go/printer's line-gap heuristics are
// per-file: rendering OrigSink and MovedFile through different FileSets
// avoids the cross-file misordering that arises when both share one fset.
type renderOp struct {
	Fset              *token.FileSet
	SinkFset          *token.FileSet
	SrcFile           *ast.File
	OrigSink          *ast.File
	MovedFile         *ast.File
	SinkFile          *ast.File
	SrcPath           string
	SinkPath          string
	Selection         string
	Header            string // optional file-comment for new sinks (F5)
	extracted         []extraction
	OrigSinkDeclCount int
	SinkIsNew         bool
	Move              bool
}

func buildRenderOp(
	fset *token.FileSet,
	sinkFset *token.FileSet,
	srcPath, sinkPath string,
	src *ast.File,
	sink *ast.File, // may be nil when sink file does not yet exist
	extracted []extraction,
	move bool,
) renderOp {
	sinkIsNew := sink == nil

	moved := &ast.File{Name: ast.NewIdent(src.Name.Name)}
	for _, e := range extracted {
		moved.Decls = append(moved.Decls, e.Decl)
		if len(e.LeadComms) > 0 {
			moved.Comments = append(moved.Comments, e.LeadComms...)
		}
	}
	// go/printer interleaves comments with nodes strictly by position, so
	// decls must be in source position order like the comments below —
	// extraction emits synthetic (group-narrowed) matches first regardless
	// of where their group sits in the source. syntheticGenDecl anchors its
	// TokPos at spec.Pos()-1, so position sort is well-defined.
	if len(moved.Decls) > 1 {
		sort.SliceStable(moved.Decls, func(i, j int) bool {
			return moved.Decls[i].Pos() < moved.Decls[j].Pos()
		})
	}
	if len(moved.Comments) > 1 {
		sort.SliceStable(moved.Comments, func(i, j int) bool {
			return moved.Comments[i].Pos() < moved.Comments[j].Pos()
		})
	}

	// SinkFile is the merged view used only for validation (collision /
	// empty-selection checks). The renderer never consumes it.
	var sinkFile *ast.File
	origCount := 0
	if sinkIsNew {
		sinkFile = &ast.File{Name: ast.NewIdent(src.Name.Name)}
	} else {
		sinkFile = &ast.File{
			Name:  sink.Name,
			Decls: append([]ast.Decl(nil), sink.Decls...),
		}
		origCount = len(sink.Decls)
	}
	sinkFile.Decls = append(sinkFile.Decls, moved.Decls...)

	return renderOp{
		Fset:              fset,
		SinkFset:          sinkFset,
		SrcPath:           srcPath,
		SinkPath:          sinkPath,
		SrcFile:           src,
		OrigSink:          sink,
		MovedFile:         moved,
		SinkFile:          sinkFile,
		SinkIsNew:         sinkIsNew,
		Move:              move,
		OrigSinkDeclCount: origCount,
		extracted:         extracted,
	}
}

// opVerb names the operation for user-facing messages: move or copy, the
// glossary's only operation verbs (UBIQUITOUS_LANGUAGE.md).
func (p renderOp) opVerb() string {
	if p.Move {
		return "move"
	}
	return "copy"
}

// applyMove commits the move to the source AST. It is the only place in
// the pipeline that mutates the parsed source:
//
//   - whole matched decls are removed from SrcFile.Decls;
//   - synthetic matches are spliced out of their origin group: the spec is
//     dropped, or — for a partially matched multi-name ValueSpec — only the
//     matched names (and their 1:1 values) are trimmed;
//   - comment groups travelling to the sink are removed from
//     SrcFile.Comments so they never print twice.
//
// No-op on copy: the sink still receives the synthetic split-out specs,
// but the source AST handed to rendering keeps everything. Run calls
// applyMove after validateRenderOp, so a validation failure leaves the parsed
// source untouched.
func (p *renderOp) applyMove() {
	if !p.Move {
		return
	}
	tc := p.classifyTravel()

	// tc.decls already holds the whole-decl drops (e.Origin == nil); emptied
	// narrowed groups join them below. tc is locally owned, so reusing its
	// decls set as the drop set is safe.
	for gd := range tc.groups {
		kept := gd.Specs[:0]
		for _, s := range gd.Specs {
			if tc.specs[s] {
				continue
			}
			if vs, ok := s.(*ast.ValueSpec); ok && tc.names[vs] != nil {
				trimValueSpec(vs, tc.names[vs])
			}
			kept = append(kept, s)
		}
		gd.Specs = kept
		if len(gd.Specs) == 0 {
			// Defensive: selection emits a whole-decl match when every
			// spec matches, so a narrowed group always keeps >= 1 spec.
			tc.decls[gd] = true
		}
	}

	if len(tc.decls) > 0 {
		p.SrcFile.Decls = removeDecls(p.SrcFile.Decls, tc.decls)
	}
	if len(tc.comments) > 0 {
		kept := p.SrcFile.Comments[:0]
		for _, cg := range p.SrcFile.Comments {
			if !tc.comments[cg] {
				kept = append(kept, cg)
			}
		}
		p.SrcFile.Comments = kept
	}
}

// travelClass is the one classification of p.extracted: which whole decls,
// whole specs, and narrowed ValueSpec name-indices travel with the selection.
// Both [renderOp.applyMove] (source-AST mutation) and [renderOp.travelSet]
// (reference tracking for validateNoStrandedRefs) derive their views from a
// single classifyTravel pass, so the e.Origin/o.Names switch lives in exactly
// one place. Indices — not names — are the canonical narrowed key, because
// applyMove's trimValueSpec aligns ValueSpec.Values to Names by position;
// names are cheap to derive (vs.Names[j].Name) for the reference walk.
//
// comments is the set of comment groups travelling with the selection;
// applyMove removes them from SrcFile.Comments so they never print twice.
// It is collected in the same pass — everything derived from p.extracted is
// classified here exactly once.
type travelClass struct {
	decls    map[ast.Decl]bool               // e.Origin == nil: whole decl travels
	specs    map[ast.Spec]bool               // e.Origin.Names == nil: whole spec travels
	names    map[*ast.ValueSpec]map[int]bool // narrowed: matched name indices travel
	groups   map[*ast.GenDecl]bool           // GenDecls touched by a spec-level edit
	comments map[*ast.CommentGroup]bool      // comment groups travelling with the selection
}

// classifyTravel runs the single classification pass over p.extracted.
func (p renderOp) classifyTravel() travelClass {
	tc := travelClass{
		decls:    make(map[ast.Decl]bool, len(p.extracted)),
		specs:    make(map[ast.Spec]bool),
		names:    make(map[*ast.ValueSpec]map[int]bool),
		groups:   make(map[*ast.GenDecl]bool),
		comments: make(map[*ast.CommentGroup]bool),
	}
	for _, e := range p.extracted {
		for _, cg := range e.LeadComms {
			tc.comments[cg] = true
		}
		o := e.Origin
		switch {
		case o == nil:
			tc.decls[e.Decl] = true
		case o.Names == nil:
			tc.groups[o.Decl] = true
			tc.specs[o.Spec] = true
		default:
			tc.groups[o.Decl] = true
			vs, ok := o.Spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			if tc.names[vs] == nil {
				tc.names[vs] = make(map[int]bool, len(o.Names))
			}
			for _, j := range o.Names {
				tc.names[vs][j] = true
			}
		}
	}
	return tc
}

// travelSet adapts classifyTravel for validateNoStrandedRefs, which tracks
// references at the spec level via ast.Object: it returns the set of
// declarations/specs that travel and the per-ValueSpec name maps for narrowed
// specs. A whole-decl match on a GenDecl expands to each spec individually
// (spec-level granularity, unlike applyMove which drops the whole GenDecl).
func (p renderOp) travelSet() (travelling map[any]bool, travellingNames map[*ast.ValueSpec]map[string]bool) {
	tc := p.classifyTravel()
	travelling = make(map[any]bool, len(tc.decls)+len(tc.specs))
	travellingNames = make(map[*ast.ValueSpec]map[string]bool, len(tc.names))
	for d := range tc.decls {
		if gd, ok := d.(*ast.GenDecl); ok {
			for _, s := range gd.Specs {
				travelling[s] = true
			}
			continue
		}
		travelling[d] = true
	}
	for s := range tc.specs {
		travelling[s] = true
	}
	for vs, idx := range tc.names {
		travellingNames[vs] = make(map[string]bool, len(idx))
		for j := range idx {
			travellingNames[vs][vs.Names[j].Name] = true
		}
	}
	return travelling, travellingNames
}

// trimValueSpec removes the names at the given indices from vs, keeping
// values aligned 1:1 with surviving names. Selection guarantees the unsafe
// shared-value case (len(Values) != len(Names)) is rejected before a move
// reaches this point.
func trimValueSpec(vs *ast.ValueSpec, drop map[int]bool) {
	keptNames := vs.Names[:0]
	var keptValues []ast.Expr
	for j, n := range vs.Names {
		if drop[j] {
			continue
		}
		keptNames = append(keptNames, n)
		if j < len(vs.Values) {
			keptValues = append(keptValues, vs.Values[j])
		}
	}
	vs.Names = keptNames
	vs.Values = keptValues
}
