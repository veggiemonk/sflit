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
	"strings"
)

// analyzeJSON is the top-level JSON structural map for one Go file.
// Field names and tags are the published contract; the orchestrator documents
// them in help.go/schema.go.
type analyzeJSON struct {
	Receivers    map[string][]string `json:"receivers,omitempty"`
	File         string              `json:"file"`
	Package      string              `json:"package"`
	Declarations []analyzeDecl       `json:"declarations"`
	Constraints  []analyzeConstraint `json:"constraints,omitempty"`
	Cycles       [][]string          `json:"cycles,omitempty"`
	Lines        int                 `json:"lines"`
}

// analyzeDecl is one entry in the Declarations list.  Key is byte-identical
// to the declKey/-plan selector vocabulary (e.g. "commit.lockAll",
// "type commitEntry", "var errConflict", "canonicalLockOrder").
type analyzeDecl struct {
	Key      string   `json:"key"`
	Kind     string   `json:"kind"`
	Name     string   `json:"name"`
	Receiver string   `json:"receiver,omitempty"`
	Refs     []string `json:"refs,omitempty"`
	Uses     []string `json:"uses,omitempty"`
	Start    int      `json:"start"`
	End      int      `json:"end"`
	Exported bool     `json:"exported"`
}

// analyzeConstraint is one entry in the Constraints list.  Kind is "iota",
// "init", or "build".  Name/Names carry the relevant identifier(s); Text
// carries the raw build-constraint directive for kind=="build".
type analyzeConstraint struct {
	Kind  string   `json:"kind"`
	Text  string   `json:"text,omitempty"`
	Names []string `json:"names,omitempty"`
	Start int      `json:"start"`
	End   int      `json:"end,omitempty"`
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

// buildAnalyzeJSON assembles the analyzeJSON struct by projecting the shared
// declFacts (collectDeclFacts) into the published JSON contract. Sharing the
// walk with renderAnalysis is what guarantees the Markdown and JSON facts
// stay identical (ADR-0003 Amendment 1).
func buildAnalyzeJSON(fset *token.FileSet, fileName string, file *ast.File) analyzeJSON {
	facts := collectFacts(file)
	df := collectDeclFacts(fset, file, facts)

	decls := make([]analyzeDecl, len(df.decls))
	for i := range df.decls {
		f := &df.decls[i]
		decls[i] = analyzeDecl{
			Key:      f.key(),
			Kind:     f.kind,
			Name:     f.name,
			Receiver: f.recvType,
			Refs:     f.refs,
			Uses:     f.uses,
			Start:    f.startLn,
			End:      f.endLn,
			Exported: f.exported,
		}
	}

	// encoding/json marshals map keys in sorted order, so the receivers map is
	// already deterministic without a pre-sort; method names within each
	// receiver keep their source-order appends.
	var receiversMap map[string][]string
	if len(df.methodsByRecv) > 0 {
		receiversMap = df.methodsByRecv
	}

	return analyzeJSON{
		File:         fileName,
		Package:      file.Name.Name,
		Lines:        fset.File(file.Pos()).LineCount(),
		Declarations: decls,
		Receivers:    receiversMap,
		Constraints:  collectConstraints(fset, file),
		Cycles:       buildCyclesJSON(df.decls),
	}
}

// collectConstraints extracts move-blocking constraints in source-category
// order — iota blocks first, then init functions, then file-level build
// constraints. It is the single constraint walk both renderers project from:
// buildAnalyzeJSON returns the slice verbatim, constraintsSection formats it
// into the Markdown list, so neither can drift from the other.
func collectConstraints(fset *token.FileSet, file *ast.File) []analyzeConstraint {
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

// buildCyclesJSON converts the cycles section to [][]string using the same
// stronglyConnected pass as cyclesSection.  The graph is built on the facts'
// nodeIDs (the form refs emit) so edges resolve correctly; the resulting
// component members are then mapped back to their declKey strings for output.
func buildCyclesJSON(decls []declFact) [][]string {
	// nodeID → declKey, and nodeID list in source order.
	nodes := make([]string, len(decls))
	keyForNode := make(map[string]string, len(decls))
	edges := make(map[string][]string, len(decls))
	for i := range decls {
		d := &decls[i]
		nodes[i] = d.nodeID
		keyForNode[d.nodeID] = d.key()
		edges[d.nodeID] = d.refs // refs already use nodeID form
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
