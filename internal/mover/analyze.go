// analyze.go — owns the read-only structural map (ADR-0003).

package mover

import (
	"fmt"
	"go/ast"
	"go/printer"
	"go/token"
	"os"
	"path/filepath"
	"strings"
)

// analyzeArg recognises the -analyze invocation in args[0]. Done before flag
// parsing because the equals form would otherwise reach the move-mode flag set
// as an undefined flag and dump the wrong help.
func analyzeArg(args []string) (eqTarget string, rest []string, ok bool) {
	if len(args) == 0 {
		return "", nil, false
	}
	if t, found := strings.CutPrefix(args[0], "-analyze="); found {
		return t, args[1:], true
	}
	if t, found := strings.CutPrefix(args[0], "--analyze="); found {
		return t, args[1:], true
	}
	if args[0] == "-analyze" || args[0] == "--analyze" {
		return "", args[1:], true
	}
	return "", nil, false
}

func analyzeTarget(target string) (string, error) {
	info, err := os.Stat(filepath.Clean(target))
	if err != nil {
		return "", fmt.Errorf("analyze %s: %w", target, err)
	}
	if info.IsDir() {
		return analyzePkg(target)
	}
	return analyzeFile(target)
}

func analyzeFile(path string) (string, error) {
	fset, file, _, err := parseGoFile(path)
	if err != nil {
		return "", err
	}
	return renderAnalysis(fset, filepath.Base(path), file), nil
}

type declFact struct {
	nodeID    string
	kind      string
	name      string
	recvType  string
	sig       string
	file      string
	uses      []string
	refs      []string
	iotaGroup []string
	startLn   int
	endLn     int
	exported  bool
}

func (f *declFact) key() string {
	switch f.kind {
	case "type", "var", "const":
		return f.kind + " " + f.name
	default:
		return f.nodeID
	}
}

type declFacts struct {
	methodsByRecv map[string][]string
	decls         []declFact
	recvOrder     []string
}

type fileFacts struct {
	topLevel     map[any]bool
	methodSet    map[string]map[string]bool
	importLocals map[string]bool
	// pkgNames is the package-wide top-level name set, set only in package
	// (directory) mode. nil in single-file mode, where cross-file edges do not
	// exist and ast.Object resolution alone is precise. When set, refsOf
	// resolves an unresolved (Obj==nil) ident by name against it to recover
	// cross-file cohesion edges the per-file parser cannot (ADR-0003).
	pkgNames map[string]bool
}

func collectFacts(file *ast.File) fileFacts {
	f := fileFacts{
		topLevel:     make(map[any]bool),
		methodSet:    make(map[string]map[string]bool),
		importLocals: make(map[string]bool),
	}
	for _, b := range importBindings(file) {
		f.importLocals[b.name] = true
	}
	for _, n := range topLevelNodes(file) {
		f.topLevel[n] = true
		fn, ok := n.(*ast.FuncDecl)
		if !ok || fn.Recv == nil || len(fn.Recv.List) == 0 {
			continue
		}
		recv := receiverBaseName(fn.Recv.List[0].Type)
		if recv == "" {
			continue
		}
		if f.methodSet[recv] == nil {
			f.methodSet[recv] = make(map[string]bool)
		}
		f.methodSet[recv][fn.Name.Name] = true
	}
	return f
}

type refCtx struct {
	facts    fileFacts
	skip     map[*ast.Ident]bool
	recvVar  string
	recvType string
	selfID   string
}

// refsOf returns, in first-appearance order, the package-level node-ids node
// references. A method never references its own receiver type (signature, not
// a cohesion edge); a decl never references itself. False edges from shadowing
// locals or unresolved selectors are accepted — refs drive clustering, not
// correctness (ADR-0003).
func refsOf(node ast.Node, c refCtx) []string {
	var out []string
	seen := make(map[string]bool)
	add := func(id string) {
		if id == "" || id == c.selfID || seen[id] {
			return
		}
		if c.recvType != "" && id == c.recvType {
			return
		}
		seen[id] = true
		out = append(out, id)
	}
	var visit func(n ast.Node) bool
	visit = func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.SelectorExpr:
			if c.recvVar != "" {
				if base, ok := x.X.(*ast.Ident); ok && base.Name == c.recvVar {
					if c.facts.methodSet[c.recvType][x.Sel.Name] {
						add(c.recvType + "." + x.Sel.Name)
					}
				}
			}
			// A selector's Sel is a field/method name, never a package-level
			// bare reference — only its base (X) can be one. Recurse into X
			// alone and skip Sel, so package-mode name-matching never mistakes a
			// struct field or method selector for a top-level decl.
			ast.Inspect(x.X, visit)
			return false
		case *ast.Ident:
			if c.skip[x] {
				return false
			}
			if x.Obj != nil {
				if c.facts.topLevel[x.Obj.Decl] {
					add(x.Obj.Name)
				}
				return true
			}
			// Obj==nil: unresolved within this file. In package mode pkgNames is
			// non-nil and may name a top-level decl in a sibling file (the
			// cross-file cohesion edge the per-file parser cannot resolve). In
			// single-file mode pkgNames is nil, so this is a no-op.
			if c.facts.pkgNames[x.Name] {
				add(x.Name)
			}
		}
		return true
	}
	ast.Inspect(node, visit)
	return out
}

// usesOf returns, in first-appearance order, the import local names node
// selects through (pkg.X). Requiring the qualifier's Obj to be nil skips
// local variables that shadow an import name.
func usesOf(node ast.Node, importLocals map[string]bool) []string {
	var out []string
	seen := make(map[string]bool)
	ast.Inspect(node, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok {
			if id, ok := sel.X.(*ast.Ident); ok &&
				id.Obj == nil && importLocals[id.Name] && !seen[id.Name] {
				seen[id.Name] = true
				out = append(out, id.Name)
			}
		}
		return true
	})
	return out
}

// collectDeclFacts is the single declaration walk both renderers share, so the
// two outputs cannot drift in their facts (ADR-0003 Amendment 1). fileName is
// stamped on every fact (the source-file basename), load-bearing in package
// mode and the per-line prefix in single-file mode.
func collectDeclFacts(fset *token.FileSet, file *ast.File, facts fileFacts, fileName string) declFacts {
	var decls []declFact
	var recvOrder []string
	methodsByRecv := make(map[string][]string)
	seenMethod := make(map[string]map[string]bool)
	addMethod := func(recv, name string) {
		if seenMethod[recv] == nil {
			seenMethod[recv] = make(map[string]bool)
			recvOrder = append(recvOrder, recv)
		}
		if !seenMethod[recv][name] {
			seenMethod[recv][name] = true
			methodsByRecv[recv] = append(methodsByRecv[recv], name)
		}
	}

	for _, d := range file.Decls {
		switch x := d.(type) {
		case *ast.FuncDecl:
			recvType, recvVar, nodeID := "", "", x.Name.Name
			kind := "func"
			if x.Recv != nil && len(x.Recv.List) > 0 {
				kind = "method"
				recvType = receiverBaseName(x.Recv.List[0].Type)
				if len(x.Recv.List[0].Names) > 0 {
					recvVar = x.Recv.List[0].Names[0].Name
				}
				nodeID = recvType + "." + x.Name.Name
				if recvType != "" {
					addMethod(recvType, x.Name.Name)
				}
			}
			decls = append(decls, declFact{
				nodeID:   nodeID,
				kind:     kind,
				name:     x.Name.Name,
				recvType: recvType,
				sig:      funcSignature(fset, x),
				file:     fileName,
				startLn:  fset.Position(x.Pos()).Line,
				endLn:    fset.Position(x.End()).Line,
				uses:     usesOf(x, facts.importLocals),
				refs: refsOf(
					x,
					refCtx{
						facts:    facts,
						skip:     fieldNameKeys(x),
						recvVar:  recvVar,
						recvType: recvType,
						selfID:   nodeID,
					},
				),
				exported: ast.IsExported(x.Name.Name),
			})
		case *ast.GenDecl:
			if x.Tok == token.IMPORT {
				continue
			}
			var iotaNames []string
			if isIotaConstBlock(x) {
				iotaNames = genDeclValueNames(x)
			}
			for _, s := range x.Specs {
				switch ss := s.(type) {
				case *ast.TypeSpec:
					nodeID := ss.Name.Name
					decls = append(decls, declFact{
						nodeID:  nodeID,
						kind:    "type",
						name:    nodeID,
						sig:     typeSignature(fset, ss),
						file:    fileName,
						startLn: fset.Position(ss.Pos()).Line,
						endLn:   fset.Position(ss.End()).Line,
						uses:    usesOf(ss, facts.importLocals),
						refs: refsOf(
							ss,
							refCtx{facts: facts, skip: fieldNameKeys(ss), selfID: nodeID},
						),
						exported: ast.IsExported(nodeID),
					})
				case *ast.ValueSpec:
					// The spec's own defining-name idents resolve (via Obj) to
					// this spec in topLevel, so they must be skipped — else a
					// sibling name (`var a, b`) reads as a phantom ref and
					// fabricates an a↔b cycle. A genuine sibling use (`var b =
					// a`) lives in Values, not Names, and is still resolved.
					kind := "var"
					if x.Tok == token.CONST {
						kind = "const"
					}
					skip := fieldNameKeys(ss)
					for _, n := range ss.Names {
						skip[n] = true
					}
					specRefs := refsOf(ss, refCtx{facts: facts, skip: skip})
					specUses := usesOf(ss, facts.importLocals)
					start := fset.Position(ss.Pos()).Line
					end := fset.Position(ss.End()).Line
					for _, n := range ss.Names {
						if n.Name == "_" {
							continue
						}
						decls = append(decls, declFact{
							nodeID:    n.Name,
							kind:      kind,
							name:      n.Name,
							sig:       valueSignature(fset, x.Tok, n.Name, ss.Type),
							file:      fileName,
							startLn:   start,
							endLn:     end,
							uses:      specUses,
							refs:      filterOut(specRefs, n.Name),
							iotaGroup: iotaNames,
							exported:  ast.IsExported(n.Name),
						})
					}
				}
			}
		}
	}

	return declFacts{decls: decls, recvOrder: recvOrder, methodsByRecv: methodsByRecv}
}

func renderAnalysis(fset *token.FileSet, fileName string, file *ast.File) string {
	facts := collectFacts(file)
	df := collectDeclFacts(fset, file, facts, fileName)

	var b strings.Builder
	sections := []string{
		header(fileName, file, fset, df.decls),
		declarationsSection(df.decls, false),
	}
	if s := receiversSection(df.recvOrder, df.methodsByRecv); s != "" {
		sections = append(sections, s)
	}
	if s := constraintsSection(collectConstraints(fset, file, "")); s != "" {
		sections = append(sections, s)
	}
	if s := cyclesSection(df.decls); s != "" {
		sections = append(sections, s)
	}
	b.WriteString(strings.Join(sections, "\n\n"))
	b.WriteString("\n")
	return b.String()
}

func header(fileName string, file *ast.File, fset *token.FileSet, lines []declFact) string {
	exported := 0
	for i := range lines {
		if lines[i].exported {
			exported++
		}
	}
	total := len(lines)
	nLines := fset.File(file.Pos()).LineCount()
	return fmt.Sprintf("# analyze %s\n\n%s — %d lines, %d decls (%d exported, %d unexported)",
		fileName, file.Name.Name, nLines, total, exported, total-exported)
}

// declarationsSection renders the one-line-per-decl map. With subsections
// (package mode) it groups lines under a "### <file>" header per source file;
// lines must already be ordered by file. Each line keeps its "<file>, " prefix
// in both modes — the ADR's load-bearing file grammar — so a line is
// self-identifying even copied out of its subsection.
func declarationsSection(lines []declFact, subsections bool) string {
	var b strings.Builder
	b.WriteString("## Declarations")
	if !subsections {
		b.WriteString("\n")
	}
	curFile := ""
	for i := range lines {
		l := &lines[i]
		if subsections && l.file != curFile {
			curFile = l.file
			fmt.Fprintf(&b, "\n\n### %s\n", curFile)
		}
		b.WriteString("\n")
		b.WriteString(l.file)
		b.WriteString(", ")
		b.WriteString(l.sig)
		fmt.Fprintf(&b, "  @%d,%d", l.startLn, l.endLn)
		if len(l.uses) > 0 {
			b.WriteString("  uses:")
			b.WriteString(strings.Join(l.uses, ","))
		}
		if len(l.refs) > 0 {
			b.WriteString("  refs:")
			b.WriteString(strings.Join(l.refs, ","))
		}
		if len(l.iotaGroup) > 0 {
			b.WriteString("  iota-group:")
			b.WriteString(strings.Join(l.iotaGroup, ","))
		}
	}
	return b.String()
}

func receiversSection(recvOrder []string, methodsByRecv map[string][]string) string {
	if len(recvOrder) == 0 {
		return ""
	}
	width := 0
	for _, r := range recvOrder {
		if len(r) > width {
			width = len(r)
		}
	}
	var b strings.Builder
	b.WriteString("## Receivers\n")
	for _, r := range recvOrder {
		ms := methodsByRecv[r]
		fmt.Fprintf(&b, "\n%-*s  %s (%d)", width, r, strings.Join(ms, " "), len(ms))
	}
	return b.String()
}

func constraintsSection(cs []analyzeConstraint) string {
	// loc prefixes the originating file in package mode (File set); empty in
	// single-file mode, where the whole map is one file.
	loc := func(c *analyzeConstraint) string {
		if c.File == "" {
			return ""
		}
		return c.File + " "
	}
	var entries []string
	for i := range cs {
		c := &cs[i]
		switch c.Kind {
		case "iota":
			entries = append(entries, fmt.Sprintf(
				"iota   %s%s @%d,%d  splitting the const block changes iota values",
				loc(c), strings.Join(c.Names, ","), c.Start, c.End,
			))
		case "init":
			// "init   init" is kind column + decl name, not a dupe word.
			entries = append(entries, fmt.Sprintf(
				"init   %sinit @%d,%d  runs in file+source order; moving reorders package init", //nolint:dupword
				loc(c),
				c.Start,
				c.End,
			))
		case "build":
			entries = append(entries, fmt.Sprintf(
				"build  %s%s @%d  whole file carries this constraint; any sink must carry it too",
				loc(c), c.Text, c.Start,
			))
		}
	}
	if len(entries) == 0 {
		return ""
	}
	return "## Constraints\n\n" + strings.Join(entries, "\n")
}

func cyclesSection(lines []declFact) string {
	nodes := make([]string, len(lines))
	edges := make(map[string][]string, len(lines))
	for i := range lines {
		nodes[i] = lines[i].nodeID
		edges[lines[i].nodeID] = lines[i].refs
	}
	comps := stronglyConnected(nodes, edges)
	if len(comps) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("## Cycles (cannot be separated)\n")
	for _, comp := range comps {
		b.WriteString("\n")
		b.WriteString(strings.Join(comp, " ↔ "))
	}
	return b.String()
}

func funcSignature(fset *token.FileSet, fn *ast.FuncDecl) string {
	var b strings.Builder
	if fn.Recv != nil && len(fn.Recv.List) > 0 {
		// Render the receiver type itself — e.g. Repo[T] — not the bare base,
		// otherwise T is undeclared in the params.
		b.WriteString("method (")
		b.WriteString(receiverString(fset, fn.Recv.List[0].Type))
		b.WriteString(") ")
		b.WriteString(fn.Name.Name)
	} else {
		b.WriteString("func ")
		b.WriteString(fn.Name.Name)
		b.WriteString(typeParamsString(fset, fn.Type.TypeParams))
	}
	b.WriteString("(")
	b.WriteString(strings.Join(fieldTypes(fset, fn.Type.Params), ", "))
	b.WriteString(")")
	results := fieldTypes(fset, fn.Type.Results)
	switch len(results) {
	case 0:
	case 1:
		b.WriteString(" ")
		b.WriteString(results[0])
	default:
		b.WriteString(" (")
		b.WriteString(strings.Join(results, ", "))
		b.WriteString(")")
	}
	return b.String()
}

func fieldTypes(fset *token.FileSet, fl *ast.FieldList) []string {
	if fl == nil {
		return nil
	}
	var out []string
	for _, f := range fl.List {
		t := oneLine(exprString(fset, f.Type))
		n := len(f.Names)
		if n == 0 {
			n = 1
		}
		for range n {
			out = append(out, t)
		}
	}
	return out
}

func typeSignature(fset *token.FileSet, ts *ast.TypeSpec) string {
	head := "type " + ts.Name.Name + typeParamsString(fset, ts.TypeParams)
	if ts.Assign != 0 {
		return head + " = " + oneLine(exprString(fset, ts.Type))
	}
	switch ts.Type.(type) {
	case *ast.StructType:
		return head + " struct"
	case *ast.InterfaceType:
		return head + " interface"
	}
	return head + " " + oneLine(exprString(fset, ts.Type))
}

func typeParamsString(fset *token.FileSet, tp *ast.FieldList) string {
	if tp == nil || len(tp.List) == 0 {
		return ""
	}
	parts := make([]string, 0, len(tp.List))
	for _, f := range tp.List {
		names := make([]string, len(f.Names))
		for i, n := range f.Names {
			names[i] = n.Name
		}
		parts = append(parts, strings.Join(names, ", ")+" "+oneLine(exprString(fset, f.Type)))
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

func receiverString(fset *token.FileSet, expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.StarExpr:
		return receiverString(fset, t.X)
	case *ast.ParenExpr:
		return receiverString(fset, t.X)
	case *ast.IndexExpr:
		return receiverString(fset, t.X) + "[" + oneLine(exprString(fset, t.Index)) + "]"
	case *ast.IndexListExpr:
		args := make([]string, len(t.Indices))
		for i, ix := range t.Indices {
			args[i] = oneLine(exprString(fset, ix))
		}
		return receiverString(fset, t.X) + "[" + strings.Join(args, ", ") + "]"
	}
	return receiverBaseName(expr)
}

func valueSignature(fset *token.FileSet, tok token.Token, name string, typ ast.Expr) string {
	kw := "var"
	if tok == token.CONST {
		kw = "const"
	}
	if typ != nil {
		return kw + " " + name + " " + oneLine(exprString(fset, typ))
	}
	return kw + " " + name
}

func exprString(fset *token.FileSet, e ast.Expr) string {
	var b strings.Builder
	_ = printer.Fprint(&b, fset, e)
	return b.String()
}

// oneLine collapses whitespace runs (including the newlines go/printer emits
// for inline struct/interface types) to single spaces.
func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func genDeclValueNames(gd *ast.GenDecl) []string {
	return collisionKeys(gd)
}

func filterOut(s []string, drop string) []string {
	out := s[:0:0]
	for _, v := range s {
		if v != drop {
			out = append(out, v)
		}
	}
	return out
}
