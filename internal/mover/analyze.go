// analyze.go — owns the read-only structural map (ADR-0003), the read
// primitive that feeds ADR-0002's plan. It parses one Go file (no locks, no
// commit, no go/types — orthogonal to the write atom) and renders a dense
// go-api-style Markdown map: every top-level declaration (exported and
// unexported) with its @line span, the package-level names it references
// (refs:, the cohesion signal), the imports it uses (uses:, advisory), a
// Receivers list, the move-blocking Constraints (iota/init/build), and the
// mutual-recursion Cycles (SCCs, see cycles.go).
//
// The output is a published contract beside --tool-schema: keys round-trip
// to sflit's selector vocabulary (signature → key via "strip receiver *, drop
// params"), so an LLM turns the map directly into a plan.
//
// refs/uses are resolved syntactically against the file's object set, so they
// carry the same documented edge caveats as validateNoStrandedRefs, in two
// directions: a shadowing local can produce a *false* edge, and — because
// without a type checker only bare-name references and receiver-self method
// calls (a.method) resolve — a method reached through a non-receiver value
// (b.Next() where b is a field/param/local) produces *no* edge at all. The
// missing-edge direction means cross-type method coupling, and any Cycles
// that run through it, are under-reported: "## Cycles" lists the cycles
// analyze can see, not a proof that no others exist. refs/cycles inform
// clustering, not correctness. Package (directory) mode is not yet
// implemented — see TODO.md.
package mover

import (
	"fmt"
	"go/ast"
	"go/printer"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
)

// analyzeArg recognises the -analyze invocation in args[0], in both -analyze
// and --analyze spellings. For Go's equals form (-analyze=target) it returns
// the value as eqTarget; for the space form it returns eqTarget="" and the
// trailing tokens as rest, leaving the caller to separate the positional
// target from the optional -json flag. ok reports whether args[0] is an
// analyze flag at all. Done here, before flag parsing, because the equals form
// would otherwise reach the move-mode flag set as an undefined flag and dump
// the wrong help.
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
		// Space form: the value is among rest, not pre-committed as args[1].
		// Returning the trailing tokens lets the caller separate the optional
		// -json flag from the positional target uniformly, so `-analyze -json
		// file.go` (flag before target) and a missing target are classified
		// correctly rather than swallowing `-json` as the filename.
		return "", args[1:], true
	}
	return "", nil, false
}

// analyzeTarget dispatches an -analyze target to single-file mode. A
// directory (package mode) is a documented-but-unimplemented shape and is
// reported as a usage error rather than silently treated as a file.
func analyzeTarget(target string) (string, error) {
	info, err := os.Stat(filepath.Clean(target))
	if err != nil {
		return "", fmt.Errorf("analyze %s: %w", target, err)
	}
	if info.IsDir() {
		return "", usageError(fmt.Errorf(
			"analyze %s: package (directory) mode is not yet implemented; pass a single .go file",
			target,
		))
	}
	return analyzeFile(target)
}

// analyzeFile parses path and renders its structural map. parseGoFile keeps
// object resolution on (parse.go), which refsOf relies on to resolve idents
// to the file's top-level declarations.
func analyzeFile(path string) (string, error) {
	fset, file, _, err := parseGoFile(path)
	if err != nil {
		return "", err
	}
	return renderAnalysis(fset, filepath.Base(path), file), nil
}

// declFact is the single neutral declaration record both -analyze renderers
// project from: one per func/method, one per type spec, and one per declared
// name of a value spec (so the fact set is 1:1 with the declKeys/selector
// vocabulary). It carries the union of what the Markdown map and the JSON
// builder each need, so neither re-walks file.Decls and the two cannot drift
// in their facts (ADR-0003 Amendment 1). nodeID is the collision-key form
// (bare name, or Recv.Method for methods) and is the load-bearing join key:
// it is the refs/cycle node identity and round-trips to the -plan/-move
// selector. sig is the Markdown-only displayed signature; iotaGroup is the
// Markdown-only const-block grouping (JSON surfaces iota under Constraints).
type declFact struct {
	nodeID    string
	kind      string // "func", "method", "type", "var", or "const"
	name      string
	recvType  string // receiver base type for methods, "" otherwise
	sig       string
	uses      []string
	refs      []string
	iotaGroup []string
	startLn   int
	endLn     int
	exported  bool
}

// key returns the declKey / -plan selector string for this fact. Funcs and
// methods key on the bare nodeID; type/var/const carry their keyword prefix
// (the form the published JSON contract and the selector vocabulary use).
func (f *declFact) key() string {
	switch f.kind {
	case "type", "var", "const":
		return f.kind + " " + f.name
	default:
		return f.nodeID
	}
}

// declFacts is the output of the shared declaration walk: the source-order
// fact slice plus the receiver bookkeeping (recvOrder preserves first-
// appearance order for the Markdown Receivers section; methodsByRecv maps a
// receiver type to its methods in source order, used by both renderers).
type declFacts struct {
	methodsByRecv map[string][]string
	decls         []declFact
	recvOrder     []string
}

// fileFacts holds the per-file lookups refsOf and usesOf resolve against.
type fileFacts struct {
	topLevel     map[any]bool               // FuncDecl and spec nodes (Obj.Decl targets)
	methodSet    map[string]map[string]bool // receiver type -> method-name set
	importLocals map[string]bool            // import local names (alias or path base)
}

func collectFacts(file *ast.File) fileFacts {
	f := fileFacts{
		topLevel:     make(map[any]bool),
		methodSet:    make(map[string]map[string]bool),
		importLocals: make(map[string]bool),
	}
	for _, imp := range file.Imports {
		if imp.Name != nil && (imp.Name.Name == "_" || imp.Name.Name == ".") {
			continue
		}
		local := ""
		if imp.Name != nil {
			local = imp.Name.Name
		} else if p, err := strconv.Unquote(imp.Path.Value); err == nil {
			local = path.Base(p)
		}
		if local != "" {
			f.importLocals[local] = true
		}
	}
	for _, d := range file.Decls {
		switch x := d.(type) {
		case *ast.FuncDecl:
			f.topLevel[x] = true
			if x.Recv != nil && len(x.Recv.List) > 0 {
				recv := receiverBaseName(x.Recv.List[0].Type)
				if recv != "" {
					if f.methodSet[recv] == nil {
						f.methodSet[recv] = make(map[string]bool)
					}
					f.methodSet[recv][x.Name.Name] = true
				}
			}
		case *ast.GenDecl:
			if x.Tok == token.IMPORT {
				continue
			}
			for _, s := range x.Specs {
				f.topLevel[s] = true
			}
		}
	}
	return f
}

// refCtx carries the per-decl inputs of the syntactic reference walk.
type refCtx struct {
	facts    fileFacts
	skip     map[*ast.Ident]bool
	recvVar  string
	recvType string
	selfID   string
}

// refsOf returns, in first-appearance order, the package-level node-ids node
// references: bare names resolved via the parser's object table against the
// file's top-level set, plus receiver-self method calls (a.method →
// Recv.method) resolved syntactically from the receiver var. A method never
// references its own receiver type (it is part of the signature, not a
// cohesion edge); a decl never references itself. False edges from shadowing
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
			return // a method does not ref its own receiver type
		}
		seen[id] = true
		out = append(out, id)
	}
	ast.Inspect(node, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.SelectorExpr:
			// Receiver-self method call (a.method): resolved syntactically.
			// Descent continues — base/sel idents carry no top-level Obj, so
			// they are not double-counted as bare refs below.
			if c.recvVar != "" {
				if base, ok := x.X.(*ast.Ident); ok && base.Name == c.recvVar {
					if c.facts.methodSet[c.recvType][x.Sel.Name] {
						add(c.recvType + "." + x.Sel.Name)
					}
				}
			}
		case *ast.Ident:
			if c.skip[x] {
				return false
			}
			if x.Obj != nil && c.facts.topLevel[x.Obj.Decl] {
				add(x.Obj.Name)
			}
		}
		return true
	})
	return out
}

// usesOf returns, in first-appearance order, the import local names node
// selects through (pkg.X). Requiring the qualifier's Obj to be nil skips
// local variables that shadow an import name. Advisory only — the executor
// computes carried imports at commit (ADR-0003).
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

// collectDeclFacts is the single declaration walk both renderers share. It
// traverses file.Decls in source order — emitting one declFact per
// func/method, type spec, and declared value name — and threads the receiver
// bookkeeping the Receivers section needs. renderAnalysis projects the facts
// to Markdown; buildAnalyzeJSON projects them to the JSON contract. Keeping
// this the only walk is what makes ADR-0003 Amendment 1 ("the two outputs
// cannot drift in their facts") an invariant rather than a copy-paste promise.
func collectDeclFacts(fset *token.FileSet, file *ast.File, facts fileFacts) declFacts {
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
					// refs/uses are spec-level (values may be shared); each
					// declared name gets its own fact so the fact set matches
					// the declKeys vocabulary, with self filtered per name.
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

// renderAnalysis assembles the full Markdown map for one file by projecting
// the shared declFacts to text.
func renderAnalysis(fset *token.FileSet, fileName string, file *ast.File) string {
	facts := collectFacts(file)
	df := collectDeclFacts(fset, file, facts)

	var b strings.Builder
	sections := []string{
		header(fileName, file, fset, df.decls),
		declarationsSection(fileName, df.decls),
	}
	if s := receiversSection(df.recvOrder, df.methodsByRecv); s != "" {
		sections = append(sections, s)
	}
	if s := constraintsSection(collectConstraints(fset, file)); s != "" {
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

func declarationsSection(fileName string, lines []declFact) string {
	var b strings.Builder
	b.WriteString("## Declarations\n")
	for i := range lines {
		l := &lines[i]
		b.WriteString("\n")
		b.WriteString(fileName)
		b.WriteString(", ")
		b.WriteString(l.sig)
		fmt.Fprintf(&b, "  @%d,%d", l.startLn, l.endLn)
		if len(l.uses) > 0 {
			b.WriteString("  uses:" + strings.Join(l.uses, ","))
		}
		if len(l.refs) > 0 {
			b.WriteString("  refs:" + strings.Join(l.refs, ","))
		}
		if len(l.iotaGroup) > 0 {
			b.WriteString("  iota-group:" + strings.Join(l.iotaGroup, ","))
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

// constraintsSection projects the shared []analyzeConstraint (collected once
// by collectConstraints) into the Markdown move-blocking list. The neutral
// fact slice is the same one buildAnalyzeJSON emits as JSON, so the two cannot
// disagree on which constraints exist.
func constraintsSection(cs []analyzeConstraint) string {
	var entries []string
	for i := range cs {
		c := &cs[i]
		switch c.Kind {
		case "iota":
			entries = append(entries, fmt.Sprintf(
				"iota   %s @%d,%d  splitting the const block changes iota values",
				strings.Join(c.Names, ","), c.Start, c.End,
			))
		case "init":
			// "init   init" is kind column + decl name, not a dupe word.
			entries = append(entries, fmt.Sprintf(
				"init   init @%d,%d  runs in file+source order; moving reorders package init", //nolint:dupword
				c.Start,
				c.End,
			))
		case "build":
			entries = append(entries, fmt.Sprintf(
				"build  %s @%d  whole file carries this constraint; any sink must carry it too",
				c.Text, c.Start,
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
		b.WriteString("\n" + strings.Join(comp, " ↔ "))
	}
	return b.String()
}

// funcSignature renders a func or method signature with type-only parameter
// and result lists (go tool api style), the receiver shown as its base type.
func funcSignature(fset *token.FileSet, fn *ast.FuncDecl) string {
	var b strings.Builder
	if fn.Recv != nil && len(fn.Recv.List) > 0 {
		// The receiver carries any type parameters (Go forbids method-level
		// type params), so render the receiver type itself — e.g. Repo[T] —
		// rather than the bare base, otherwise T is undeclared in the params.
		b.WriteString("method (" + receiverString(fset, fn.Recv.List[0].Type) + ") " + fn.Name.Name)
	} else {
		b.WriteString("func " + fn.Name.Name + typeParamsString(fset, fn.Type.TypeParams))
	}
	b.WriteString("(" + strings.Join(fieldTypes(fset, fn.Type.Params), ", ") + ")")
	results := fieldTypes(fset, fn.Type.Results)
	switch len(results) {
	case 0:
	case 1:
		b.WriteString(" " + results[0])
	default:
		b.WriteString(" (" + strings.Join(results, ", ") + ")")
	}
	return b.String()
}

// fieldTypes flattens a field list to one type string per declared name
// (an unnamed field contributes one), dropping parameter names.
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

// typeParamsString renders a type-parameter list as written in source —
// "[T, U any]" — or "" when there are none. go/printer would re-emit the
// brackets and constraints; building it here keeps the one-line form.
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

// receiverString renders a method receiver type for display: the base type
// with its type arguments preserved (Repo[T]) but the pointer star and
// receiver variable dropped, matching the receiver-base key vocabulary while
// keeping any type parameters in scope for the signature.
func receiverString(fset *token.FileSet, expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.StarExpr:
		return receiverString(fset, t.X)
	case *ast.ParenExpr:
		return receiverString(fset, t.X)
	case *ast.IndexExpr: // Repo[T]
		return receiverString(fset, t.X) + "[" + oneLine(exprString(fset, t.Index)) + "]"
	case *ast.IndexListExpr: // Repo[T, U]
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

// oneLine collapses internal whitespace runs (including the newlines
// go/printer may emit for inline struct/interface types) to single spaces so
// every declaration stays on one line.
func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// genDeclValueNames returns every non-blank declared name across a value
// GenDecl's specs, in source order.
func genDeclValueNames(gd *ast.GenDecl) []string {
	var names []string
	for _, s := range gd.Specs {
		if vs, ok := s.(*ast.ValueSpec); ok {
			for _, n := range vs.Names {
				if n.Name != "_" {
					names = append(names, n.Name)
				}
			}
		}
	}
	return names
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
