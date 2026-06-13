// analyze_json.go — JSON renderer for the structural map (ADR-0003).
// Mirrors every fact the Markdown renderer emits but in a machine-readable
// form so tooling can pipe analyze→plan without hand-transcribing declKeys.
//
// Entry point: analyzeTargetJSON. It shares the same fact-collection path as
// analyzeTarget (collectFacts / renderAnalysis internals) via analyzeFileJSON
// and reuses the identical UsageError class and single-file scope constraint.
package mover

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// analyzeJSON is the top-level JSON structural map for one Go file.
// Field names and tags are the published contract; the orchestrator documents
// them in help.go/schema.go.
type analyzeJSON struct {
	File         string              `json:"file"`
	Package      string              `json:"package"`
	Lines        int                 `json:"lines"`
	Declarations []analyzeDecl       `json:"declarations"`
	Receivers    map[string][]string `json:"receivers,omitempty"`
	Constraints  []analyzeConstraint `json:"constraints,omitempty"`
	Cycles       [][]string          `json:"cycles,omitempty"`
}

// analyzeDecl is one entry in the Declarations list.  Key is byte-identical
// to the declKey/-plan selector vocabulary (e.g. "commit.lockAll",
// "type commitEntry", "var errConflict", "canonicalLockOrder").
type analyzeDecl struct {
	Key      string   `json:"key"`
	Kind     string   `json:"kind"` // "func" | "method" | "type" | "var" | "const"
	Name     string   `json:"name"`
	Receiver string   `json:"receiver,omitempty"` // set only for methods
	Start    int      `json:"start"`
	End      int      `json:"end"`
	Exported bool     `json:"exported"`
	Refs     []string `json:"refs,omitempty"`
	Uses     []string `json:"uses,omitempty"`
}

// analyzeConstraint is one entry in the Constraints list.  Kind is "iota",
// "init", or "build".  Name/Names carry the relevant identifier(s); Text
// carries the raw build-constraint directive for kind=="build".
type analyzeConstraint struct {
	Kind  string   `json:"kind"`
	Names []string `json:"names,omitempty"` // iota: all names in the const block; init: ["init"]
	Text  string   `json:"text,omitempty"`  // build: the //go:build line verbatim
	Start int      `json:"start"`
	End   int      `json:"end,omitempty"` // omitted (zero) for single-line build constraints
}

// analyzeTargetJSON is the JSON counterpart of analyzeTarget.  It shares the
// same dispatch logic — a directory returns the same UsageError as the
// Markdown path, and a missing file returns a wrapped os error.  The returned
// string is 2-space-indented JSON (no trailing newline); callers add "\n" as
// needed.
func analyzeTargetJSON(target string) (string, error) {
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
	return analyzeFileJSON(target)
}

// analyzeFileJSON parses path and renders its structural map as JSON.
func analyzeFileJSON(path string) (string, error) {
	fset, file, _, err := parseGoFile(path)
	if err != nil {
		return "", err
	}
	result := buildAnalyzeJSON(fset, filepath.Base(path), file)
	b, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal analyze JSON: %w", err)
	}
	return string(b), nil
}

// buildAnalyzeJSON assembles the analyzeJSON struct from the parsed AST.
// It follows the same traversal order as renderAnalysis so declarations are
// in source order and receivers/constraints/cycles are derived identically.
func buildAnalyzeJSON(fset *token.FileSet, fileName string, file *ast.File) analyzeJSON {
	facts := collectFacts(file)

	var decls []analyzeDecl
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
			if x.Recv != nil && len(x.Recv.List) > 0 {
				recvType = receiverBaseName(x.Recv.List[0].Type)
				if len(x.Recv.List[0].Names) > 0 {
					recvVar = x.Recv.List[0].Names[0].Name
				}
				nodeID = recvType + "." + x.Name.Name
				if recvType != "" {
					addMethod(recvType, x.Name.Name)
				}
			}
			kind := "func"
			if x.Recv != nil {
				kind = "method"
			}
			decls = append(decls, analyzeDecl{
				Key:      nodeID, // plain func key == name; method key == Recv.Method
				Kind:     kind,
				Name:     x.Name.Name,
				Receiver: recvType,
				Start:    fset.Position(x.Pos()).Line,
				End:      fset.Position(x.End()).Line,
				Exported: ast.IsExported(x.Name.Name),
				Refs:     refsOf(x, refCtx{facts, recvVar, recvType, nodeID, fieldNameKeys(x)}),
				Uses:     usesOf(x, facts.importLocals),
			})

		case *ast.GenDecl:
			if x.Tok == token.IMPORT {
				continue
			}
			for _, s := range x.Specs {
				switch ss := s.(type) {
				case *ast.TypeSpec:
					nodeID := ss.Name.Name
					decls = append(decls, analyzeDecl{
						Key:      "type " + nodeID,
						Kind:     "type",
						Name:     nodeID,
						Start:    fset.Position(ss.Pos()).Line,
						End:      fset.Position(ss.End()).Line,
						Exported: ast.IsExported(nodeID),
						Refs:     refsOf(ss, refCtx{facts, "", "", nodeID, fieldNameKeys(ss)}),
						Uses:     usesOf(ss, facts.importLocals),
					})
				case *ast.ValueSpec:
					kind := "var"
					if x.Tok == token.CONST {
						kind = "const"
					}
					skip := fieldNameKeys(ss)
					for _, n := range ss.Names {
						skip[n] = true
					}
					specRefs := refsOf(ss, refCtx{facts, "", "", "", skip})
					specUses := usesOf(ss, facts.importLocals)
					start := fset.Position(ss.Pos()).Line
					end := fset.Position(ss.End()).Line
					for _, n := range ss.Names {
						if n.Name == "_" {
							continue
						}
						decls = append(decls, analyzeDecl{
							Key:      kind + " " + n.Name,
							Kind:     kind,
							Name:     n.Name,
							Start:    start,
							End:      end,
							Exported: ast.IsExported(n.Name),
							Refs:     filterOut(specRefs, n.Name),
							Uses:     specUses,
						})
					}
				}
			}
		}
	}

	// Build receivers map (sorted keys for determinism).
	var receiversMap map[string][]string
	if len(recvOrder) > 0 {
		receiversMap = make(map[string][]string, len(recvOrder))
		// recvOrder already gives insertion order (source order); sort the map
		// keys alphabetically so JSON output is deterministic across runs.
		sortedRecvs := make([]string, len(recvOrder))
		copy(sortedRecvs, recvOrder)
		sort.Strings(sortedRecvs)
		for _, r := range sortedRecvs {
			receiversMap[r] = methodsByRecv[r]
		}
	}

	return analyzeJSON{
		File:         fileName,
		Package:      file.Name.Name,
		Lines:        fset.File(file.Pos()).LineCount(),
		Declarations: decls,
		Receivers:    receiversMap,
		Constraints:  buildConstraintsJSON(fset, file),
		Cycles:       buildCyclesJSON(decls),
	}
}

// buildConstraintsJSON extracts move-blocking constraints in the same order
// as constraintsSection: iota blocks first, then init functions, then
// file-level build constraints.
func buildConstraintsJSON(fset *token.FileSet, file *ast.File) []analyzeConstraint {
	var out []analyzeConstraint

	// iota const blocks.
	for _, d := range file.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok == token.IMPORT || !isIotaConstBlock(gd) {
			continue
		}
		out = append(out, analyzeConstraint{
			Kind:  "iota",
			Names: genDeclValueNames(gd),
			Start: fset.Position(gd.Pos()).Line,
			End:   fset.Position(gd.End()).Line,
		})
	}

	// init functions.
	for _, d := range file.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Recv != nil || fn.Name == nil || fn.Name.Name != "init" {
			continue
		}
		out = append(out, analyzeConstraint{
			Kind:  "init",
			Names: []string{"init"},
			Start: fset.Position(fn.Pos()).Line,
			End:   fset.Position(fn.End()).Line,
		})
	}

	// File-level build constraints (before the package keyword).
	for _, group := range file.Comments {
		if group.Pos() > file.Package {
			break
		}
		for _, c := range group.List {
			text := strings.TrimSpace(c.Text)
			if isBuildConstraintLine(text) {
				out = append(out, analyzeConstraint{
					Kind:  "build",
					Text:  text,
					Start: fset.Position(c.Pos()).Line,
				})
			}
		}
	}

	return out
}

// nodeIDForDecl returns the nodeID form used in the refs graph — the same
// string that refsOf emits as a reference target.  For funcs/methods the
// nodeID equals the key; for type/var/const the key carries a keyword prefix
// that refs do not, so we strip it back to the bare name.
func nodeIDForDecl(d analyzeDecl) string {
	switch d.Kind {
	case "type":
		return strings.TrimPrefix(d.Key, "type ")
	case "var":
		return strings.TrimPrefix(d.Key, "var ")
	case "const":
		return strings.TrimPrefix(d.Key, "const ")
	default:
		return d.Key // "func" and "method" keys already equal the nodeID
	}
}

// buildCyclesJSON converts the cycles section to [][]string using the same
// stronglyConnected pass as cyclesSection.  The graph is built on nodeIDs
// (the form refs emit) so edges resolve correctly; the resulting component
// members are then mapped back to their declKey strings for the output.
func buildCyclesJSON(decls []analyzeDecl) [][]string {
	// nodeID → declKey, and nodeID list in source order.
	nodes := make([]string, len(decls))
	keyForNode := make(map[string]string, len(decls))
	edges := make(map[string][]string, len(decls))
	for i, d := range decls {
		nid := nodeIDForDecl(d)
		nodes[i] = nid
		keyForNode[nid] = d.Key
		edges[nid] = d.Refs // refs already use nodeID form
	}
	comps := stronglyConnected(nodes, edges)
	// Translate nodeIDs back to declKeys for the published output.
	out := make([][]string, len(comps))
	for i, comp := range comps {
		translated := make([]string, len(comp))
		for j, nid := range comp {
			if k, ok := keyForNode[nid]; ok {
				translated[j] = k
			} else {
				translated[j] = nid
			}
		}
		out[i] = translated
	}
	return out
}
