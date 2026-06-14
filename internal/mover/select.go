package mover

import (
	"errors"
	"fmt"
	"go/ast"
	"go/token"
	"regexp"
	"slices"
)

type match struct {
	Decl      ast.Decl
	Origin    *specOrigin
	Synthetic bool
}

type specOrigin struct {
	Decl  *ast.GenDecl
	Spec  ast.Spec
	Names []int
}

// Prior versions of this function skipped methods silently when
// cfg.Regex was set without cfg.Receiver, forcing callers to issue a
// follow-up invocation. The single-name-namespace semantic is
// backwards-incompatible but collapses the common agent workflow
// (move everything named X) into one call.
func selectDecls(file *ast.File, cfg Config) ([]match, error) {
	var re *regexp.Regexp
	if cfg.Regex != "" {
		r, err := regexp.Compile(cfg.Regex)
		if err != nil {
			return nil, err
		}
		re = r
	}
	var out []match
	for _, d := range file.Decls {
		switch x := d.(type) {
		case *ast.FuncDecl:
			isMethod := x.Recv != nil
			switch {
			case cfg.Receiver == "" && re != nil:
				if re.MatchString(x.Name.Name) {
					if err := rejectInitSplit(x); err != nil {
						return nil, err
					}
					out = append(out, match{Decl: x})
				}
			case cfg.Receiver != "" && re == nil:
				if isMethod && receiverBaseName(x.Recv.List[0].Type) == cfg.Receiver {
					out = append(out, match{Decl: x})
				}
			case cfg.Receiver != "" && re != nil:
				if isMethod && receiverBaseName(x.Recv.List[0].Type) == cfg.Receiver &&
					re.MatchString(x.Name.Name) {
					out = append(out, match{Decl: x})
				}
			}
		case *ast.GenDecl:
			matches, err := selectGenDecl(x, cfg, re)
			if err != nil {
				return nil, err
			}
			out = append(out, matches...)
		}
	}
	return out, nil
}

// rejectInitSplit applies in both copy and move mode: moving init may change
// package initialization order, and copying duplicates it — Go allows
// multiple init funcs, so the package compiles but runs init twice.
func rejectInitSplit(fn *ast.FuncDecl) error {
	if fn.Recv == nil && fn.Name != nil && fn.Name.Name == "init" {
		return errors.New(
			"cannot move or copy init function: copying duplicates it and moving may change init order; refactor the init body into a named function and select that instead",
		)
	}
	return nil
}

func selectGenDecl(gd *ast.GenDecl, cfg Config, re *regexp.Regexp) ([]match, error) {
	switch gd.Tok {
	case token.TYPE:
		return selectTypeSpecs(gd, cfg, re), nil
	case token.VAR, token.CONST:
		if re == nil {
			return nil, nil
		}
		return selectValueSpecs(gd, re)
	}
	return nil, nil
}

func selectTypeSpecs(gd *ast.GenDecl, cfg Config, re *regexp.Regexp) []match {
	var out []match
	matchIdx := make([]int, 0, len(gd.Specs))
	for i, s := range gd.Specs {
		ts, ok := s.(*ast.TypeSpec)
		if !ok {
			continue
		}
		switch {
		case cfg.Receiver != "" && re == nil:
			if ts.Name.Name == cfg.Receiver {
				matchIdx = append(matchIdx, i)
			}
		case cfg.Receiver == "" && re != nil:
			if re.MatchString(ts.Name.Name) {
				matchIdx = append(matchIdx, i)
			}
		case cfg.Receiver != "" && re != nil:
			return nil
		}
	}
	if len(matchIdx) == 0 {
		return nil
	}
	if len(matchIdx) == len(gd.Specs) {
		out = append(out, match{Decl: gd})
		return out
	}
	for _, i := range matchIdx {
		s := gd.Specs[i]
		syn := syntheticGenDecl(gd, s)
		out = append(out, match{
			Decl:      syn,
			Synthetic: true,
			Origin:    &specOrigin{Decl: gd, Spec: s},
		})
	}
	return out
}

func selectValueSpecs(gd *ast.GenDecl, re *regexp.Regexp) ([]match, error) {
	// The guards below apply in both copy and move mode: they protect the
	// sink's validity (a partially copied implicit spec renders as invalid
	// Go) and package semantics, not just the source.
	if isIotaConstBlock(gd) {
		if err := rejectPartialIotaConstSplit(gd, re); err != nil {
			return nil, err
		}
	}
	if err := rejectPartialImplicitConstSplit(gd, re); err != nil {
		return nil, err
	}
	if err := rejectUnsafePartialMultiNameValueSpec(gd, re); err != nil {
		return nil, err
	}
	type specMatch struct {
		spec    *ast.ValueSpec
		names   []int
		fullyIn bool
	}
	var per []specMatch
	anyMatch := false
	allMatch := true
	for _, s := range gd.Specs {
		vs, ok := s.(*ast.ValueSpec)
		if !ok {
			allMatch = false
			per = append(per, specMatch{})
			continue
		}
		var nameIdx []int
		for j, n := range vs.Names {
			if re.MatchString(n.Name) {
				nameIdx = append(nameIdx, j)
			}
		}
		if len(nameIdx) > 0 {
			anyMatch = true
		}
		fullyIn := len(nameIdx) == len(vs.Names) && len(nameIdx) > 0
		if !fullyIn {
			allMatch = false
		}
		per = append(per, specMatch{spec: vs, names: nameIdx, fullyIn: fullyIn})
	}
	if !anyMatch {
		return nil, nil
	}
	if allMatch {
		return []match{{Decl: gd}}, nil
	}

	var out []match
	for _, pm := range per {
		if pm.spec == nil || len(pm.names) == 0 {
			continue
		}
		if pm.fullyIn {
			syn := syntheticGenDecl(gd, pm.spec)
			out = append(out, match{
				Decl:      syn,
				Synthetic: true,
				Origin:    &specOrigin{Decl: gd, Spec: pm.spec},
			})
			continue
		}
		for _, j := range pm.names {
			split := &ast.ValueSpec{
				Names: []*ast.Ident{pm.spec.Names[j]},
				Type:  pm.spec.Type,
			}
			if j < len(pm.spec.Values) {
				split.Values = []ast.Expr{pm.spec.Values[j]}
			}
			syn := syntheticGenDecl(gd, split)
			out = append(out, match{
				Decl:      syn,
				Synthetic: true,
				Origin:    &specOrigin{Decl: gd, Spec: pm.spec, Names: []int{j}},
			})
		}
	}
	return out, nil
}

// syntheticGenDecl wraps one spec split out of gd into its own synthetic
// decl. TokPos anchors the keyword immediately before the spec: go/printer
// interleaves comment groups by position, so a zero TokPos sorts before
// every comment in the file and a doc comment travelling with the spec
// would print between the keyword and the spec, producing non-gofmt output
// and demoting the doc comment to a floating comment.
func syntheticGenDecl(gd *ast.GenDecl, s ast.Spec) *ast.GenDecl {
	return &ast.GenDecl{Tok: gd.Tok, TokPos: s.Pos() - 1, Specs: []ast.Spec{s}}
}

func rejectUnsafePartialMultiNameValueSpec(gd *ast.GenDecl, re *regexp.Regexp) error {
	for _, s := range gd.Specs {
		vs, ok := s.(*ast.ValueSpec)
		if !ok || len(vs.Names) <= 1 {
			continue
		}
		matched := valueSpecMatchedNameCount(vs, re)
		if matched == 0 || matched == len(vs.Names) {
			continue
		}
		if len(vs.Values) != len(vs.Names) {
			return fmt.Errorf(
				"cannot narrow multi-name value spec: %d names share %d values; rewrite the declaration with one value per name first",
				len(vs.Names),
				len(vs.Values),
			)
		}
	}
	return nil
}

func valueSpecMatchedNameCount(vs *ast.ValueSpec, re *regexp.Regexp) int {
	count := 0
	for _, n := range vs.Names {
		if re.MatchString(n.Name) {
			count++
		}
	}
	return count
}

func valueSpecFullyMatched(vs *ast.ValueSpec, re *regexp.Regexp) bool {
	return len(vs.Names) > 0 && valueSpecMatchedNameCount(vs, re) == len(vs.Names)
}

func valueSpecPartiallyMatched(vs *ast.ValueSpec, re *regexp.Regexp) bool {
	count := valueSpecMatchedNameCount(vs, re)
	return count > 0 && count < len(vs.Names)
}

// isIotaConstBlock reports true for a const block whose value expressions
// reference iota: subsequent specs may implicitly inherit the iota chain, so
// narrowing is rejected; callers must select the whole block or refactor.
func isIotaConstBlock(gd *ast.GenDecl) bool {
	if gd.Tok != token.CONST || len(gd.Specs) == 0 {
		return false
	}
	for _, s := range gd.Specs {
		vs, ok := s.(*ast.ValueSpec)
		if !ok {
			continue
		}
		if slices.ContainsFunc(vs.Values, exprContainsIota) {
			return true
		}
	}
	return false
}

func exprContainsIota(expr ast.Expr) bool {
	contains := false
	ast.Inspect(expr, func(n ast.Node) bool {
		if contains {
			return false
		}
		id, ok := n.(*ast.Ident)
		if ok && id.Name == "iota" {
			contains = true
			return false
		}
		return true
	})
	return contains
}

func rejectPartialIotaConstSplit(gd *ast.GenDecl, re *regexp.Regexp) error {
	totalNames := 0
	matchedNames := 0
	for _, s := range gd.Specs {
		vs, ok := s.(*ast.ValueSpec)
		if !ok {
			continue
		}
		for _, n := range vs.Names {
			totalNames++
			if re.MatchString(n.Name) {
				matchedNames++
			}
		}
	}
	if matchedNames == 0 || matchedNames == totalNames {
		return nil
	}
	return fmt.Errorf(
		"cannot narrow iota const block: selection matches %d of %d names; select the whole block or refactor it manually",
		matchedNames,
		totalNames,
	)
}

func rejectPartialImplicitConstSplit(gd *ast.GenDecl, re *regexp.Regexp) error {
	if gd.Tok != token.CONST || len(gd.Specs) == 0 {
		return nil
	}

	totalSpecs := 0
	matchedSpecs := 0
	hasImplicit := false
	hasPartialSpec := false
	for _, s := range gd.Specs {
		vs, ok := s.(*ast.ValueSpec)
		if !ok {
			continue
		}
		totalSpecs++
		if len(vs.Values) == 0 {
			hasImplicit = true
		}
		if valueSpecFullyMatched(vs, re) {
			matchedSpecs++
		} else if valueSpecPartiallyMatched(vs, re) {
			matchedSpecs++
			hasPartialSpec = true
		}
	}

	if !hasImplicit || matchedSpecs == 0 || (matchedSpecs == totalSpecs && !hasPartialSpec) {
		return nil
	}
	return errors.New(
		"cannot narrow const block with implicit expressions: select the whole block or make each const expression explicit",
	)
}
