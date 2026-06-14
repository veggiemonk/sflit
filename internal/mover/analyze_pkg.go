// analyze_pkg.go — owns package (directory) mode for the analyze map (ADR-0003).
// Single-file mode lives in analyze.go / analyze_json.go; this file parses a
// whole package, resolves refs: package-wide (the cross-file cohesion edges the
// per-file parser misses), and projects the same shared declFacts into the
// Markdown and JSON renderers.

package mover

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// parsedFile is one source file of the analyzed package, kept with its own
// FileSet. Per-file parsing keeps ast.Object resolution file-local, which
// refsOf depends on to tell a same-file edge (resolved Obj) from a cross-file
// edge (unresolved Obj, recovered by name against pkgNames).
type parsedFile struct {
	fset  *token.FileSet
	file  *ast.File
	name  string
	lines int
}

// pkgData is the analyzed package: files sorted by name, the aggregated
// declaration facts (decls in file-then-source order, each stamped with its
// source file), per-file constraints, and package totals.
type pkgData struct {
	pkgName     string
	df          declFacts
	files       []parsedFile
	constraints []analyzeConstraint
	totalLines  int
}

func analyzePkg(target string) (string, error) {
	pd, err := loadPackage(target)
	if err != nil {
		return "", err
	}
	sections := []string{
		pkgHeader(target, pd),
		declarationsSection(pd.df.decls, true),
	}
	if s := receiversSection(pd.df.recvOrder, pd.df.methodsByRecv); s != "" {
		sections = append(sections, s)
	}
	if s := constraintsSection(pd.constraints); s != "" {
		sections = append(sections, s)
	}
	if s := cyclesSection(pd.df.decls); s != "" {
		sections = append(sections, s)
	}
	return strings.Join(sections, "\n\n") + "\n", nil
}

func analyzePkgJSON(target string) (string, error) {
	pd, err := loadPackage(target)
	if err != nil {
		return "", err
	}
	b, err := json.MarshalIndent(buildPkgJSON(target, pd), "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal analyze JSON: %w", err)
	}
	return string(b), nil
}

// loadPackage parses every non-test .go file in target, resolves the package's
// declaration facts package-wide, and aggregates them. Read-only — no locks, no
// commit (ADR-0003). Test files are excluded: they keep the analyzed map to the
// buildable package an agent rebalances and sidestep the foo/foo_test node-id
// collision.
func loadPackage(target string) (*pkgData, error) {
	dir := filepath.Clean(target)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("analyze %s: %w", target, err)
	}

	var names []string
	for _, e := range entries {
		n := e.Name()
		if e.IsDir() || !strings.HasSuffix(n, ".go") || strings.HasSuffix(n, "_test.go") {
			continue
		}
		names = append(names, n)
	}
	slices.Sort(names)
	if len(names) == 0 {
		return nil, usageError(fmt.Errorf("analyze %s: no non-test .go files in directory", target))
	}

	files := make([]parsedFile, 0, len(names))
	for _, n := range names {
		fset, file, _, err := parseGoFile(filepath.Join(dir, n))
		if err != nil {
			return nil, err
		}
		files = append(files, parsedFile{
			fset:  fset,
			file:  file,
			name:  n,
			lines: fset.File(file.Pos()).LineCount(),
		})
	}

	// One directory must hold one non-test package; a mix (e.g. a stray
	// package main beside package foo) does not build, so refuse rather than
	// conflate two packages' name sets and node-ids into one map.
	nameSet := make(map[string]bool)
	for i := range files {
		nameSet[files[i].file.Name.Name] = true
	}
	if len(nameSet) > 1 {
		distinct := make([]string, 0, len(nameSet))
		for n := range nameSet {
			distinct = append(distinct, n)
		}
		slices.Sort(distinct)
		return nil, usageError(fmt.Errorf(
			"analyze %s: directory contains multiple packages (%s); analyze a single package",
			target, strings.Join(distinct, ", "),
		))
	}

	pkgNames := make(map[string]bool)
	methodSet := make(map[string]map[string]bool)
	facts := make([]fileFacts, len(files))
	for i := range files {
		facts[i] = collectFacts(files[i].file)
		for recv, ms := range facts[i].methodSet {
			if methodSet[recv] == nil {
				methodSet[recv] = make(map[string]bool)
			}
			for m := range ms {
				methodSet[recv][m] = true
			}
		}
		addTopLevelNames(pkgNames, files[i].file)
	}

	parts := make([]declFacts, 0, len(files))
	var constraints []analyzeConstraint
	totalLines := 0
	for i := range files {
		// methodSet and pkgNames go package-wide so refsOf resolves cross-file
		// method calls and bare-name references; topLevel/importLocals stay
		// per-file (Obj resolution and imports are file-local).
		facts[i].methodSet = methodSet
		facts[i].pkgNames = pkgNames
		parts = append(parts, collectDeclFacts(files[i].fset, files[i].file, facts[i], files[i].name))
		constraints = append(constraints, collectConstraints(files[i].fset, files[i].file, files[i].name)...)
		totalLines += files[i].lines
	}

	return &pkgData{
		pkgName:     files[0].file.Name.Name,
		df:          mergeDeclFacts(parts),
		files:       files,
		constraints: constraints,
		totalLines:  totalLines,
	}, nil
}

// addTopLevelNames adds a file's top-level bare names (funcs, types, vars,
// consts — not methods, which are referenced through a selector) to the
// package-wide set refsOf matches unresolved idents against.
func addTopLevelNames(names map[string]bool, file *ast.File) {
	for _, d := range file.Decls {
		switch x := d.(type) {
		case *ast.FuncDecl:
			if x.Recv == nil || len(x.Recv.List) == 0 {
				names[x.Name.Name] = true
			}
		case *ast.GenDecl:
			if x.Tok == token.IMPORT {
				continue
			}
			for _, s := range x.Specs {
				switch ss := s.(type) {
				case *ast.TypeSpec:
					names[ss.Name.Name] = true
				case *ast.ValueSpec:
					for _, n := range ss.Names {
						if n.Name != "_" {
							names[n.Name] = true
						}
					}
				}
			}
		}
	}
}

// mergeDeclFacts concatenates per-file declaration facts in file order. Decls
// keep their file-then-source order; methodsByRecv accumulates each receiver's
// methods across files (receiver first-seen order, source order within).
func mergeDeclFacts(parts []declFacts) declFacts {
	merged := declFacts{methodsByRecv: make(map[string][]string)}
	seen := make(map[string]map[string]bool)
	for _, p := range parts {
		merged.decls = append(merged.decls, p.decls...)
		for _, recv := range p.recvOrder {
			for _, m := range p.methodsByRecv[recv] {
				if seen[recv] == nil {
					seen[recv] = make(map[string]bool)
					merged.recvOrder = append(merged.recvOrder, recv)
				}
				if !seen[recv][m] {
					seen[recv][m] = true
					merged.methodsByRecv[recv] = append(merged.methodsByRecv[recv], m)
				}
			}
		}
	}
	return merged
}

func pkgHeader(target string, pd *pkgData) string {
	exported := 0
	for i := range pd.df.decls {
		if pd.df.decls[i].exported {
			exported++
		}
	}
	total := len(pd.df.decls)
	return fmt.Sprintf(
		"# analyze %s\n\n%s — %d files, %d lines, %d decls (%d exported, %d unexported)",
		target, pd.pkgName, len(pd.files), pd.totalLines, total, exported, total-exported,
	)
}

// buildPkgJSON projects the aggregated facts into the published JSON contract.
// Top-level "file" is the analyzed target (the directory); each declaration and
// constraint carries its own source-file basename.
func buildPkgJSON(target string, pd *pkgData) analyzeJSON {
	decls := make([]analyzeDecl, len(pd.df.decls))
	for i := range pd.df.decls {
		f := &pd.df.decls[i]
		decls[i] = analyzeDecl{
			Key:      f.key(),
			Kind:     f.kind,
			Name:     f.name,
			Receiver: f.recvType,
			File:     f.file,
			Refs:     f.refs,
			Uses:     f.uses,
			Start:    f.startLn,
			End:      f.endLn,
			Exported: f.exported,
		}
	}

	var receiversMap map[string][]string
	if len(pd.df.methodsByRecv) > 0 {
		receiversMap = pd.df.methodsByRecv
	}

	return analyzeJSON{
		File:         target,
		Package:      pd.pkgName,
		Lines:        pd.totalLines,
		Declarations: decls,
		Receivers:    receiversMap,
		Constraints:  pd.constraints,
		Cycles:       buildCyclesJSON(pd.df.decls),
	}
}
