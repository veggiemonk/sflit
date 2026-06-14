// analyze_json.go — JSON renderer for the structural map (ADR-0003).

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

// analyzeJSON is the published JSON contract documented in schema.go.
type analyzeJSON struct {
	Receivers    map[string][]string `json:"receivers,omitempty"`
	File         string              `json:"file"`
	Package      string              `json:"package"`
	Declarations []analyzeDecl       `json:"declarations"`
	Constraints  []analyzeConstraint `json:"constraints,omitempty"`
	Cycles       [][]string          `json:"cycles,omitempty"`
	Lines        int                 `json:"lines"`
}

// analyzeDecl is one Declarations entry. Key is byte-identical to the
// declKey/-plan selector vocabulary (e.g. "type commitEntry", "var errConflict").
// File is the source-file basename, emitted only in package (directory) mode.
type analyzeDecl struct {
	Key      string   `json:"key"`
	Kind     string   `json:"kind"`
	Name     string   `json:"name"`
	Receiver string   `json:"receiver,omitempty"`
	File     string   `json:"file,omitempty"`
	Refs     []string `json:"refs,omitempty"`
	Uses     []string `json:"uses,omitempty"`
	Start    int      `json:"start"`
	End      int      `json:"end"`
	Exported bool     `json:"exported"`
}

// analyzeConstraint is one Constraints entry. Kind is "iota", "init", or
// "build"; Names carries the identifier(s); Text carries the raw build-constraint
// directive for kind=="build". File is the source-file basename, emitted only in
// package (directory) mode.
type analyzeConstraint struct {
	Kind  string   `json:"kind"`
	Text  string   `json:"text,omitempty"`
	File  string   `json:"file,omitempty"`
	Names []string `json:"names,omitempty"`
	Start int      `json:"start"`
	End   int      `json:"end,omitempty"`
}

// analyzeTargetJSON returns 2-space-indented JSON with no trailing newline;
// callers add "\n".
func analyzeTargetJSON(target string) (string, error) {
	info, err := os.Stat(filepath.Clean(target))
	if err != nil {
		return "", fmt.Errorf("analyze %s: %w", target, err)
	}
	if info.IsDir() {
		return analyzePkgJSON(target)
	}
	return analyzeFileJSON(target)
}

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

func buildAnalyzeJSON(fset *token.FileSet, fileName string, file *ast.File) analyzeJSON {
	facts := collectFacts(file)
	df := collectDeclFacts(fset, file, facts, fileName)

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
	// deterministic without a pre-sort; method names keep their source order.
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
		Constraints:  collectConstraints(fset, file, ""),
		Cycles:       buildCyclesJSON(df.decls),
	}
}

// collectConstraints extracts move-blocking constraints in source-category
// order — iota blocks, then init functions, then file-level build constraints.
// The single walk both renderers project from, so neither can drift. fileName
// is stamped on each constraint in package mode (and left "" in single-file
// mode, where the whole map is one file).
func collectConstraints(fset *token.FileSet, file *ast.File, fileName string) []analyzeConstraint {
	var out []analyzeConstraint

	for _, d := range file.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok == token.IMPORT || !isIotaConstBlock(gd) {
			continue
		}
		out = append(out, analyzeConstraint{
			Kind:  "iota",
			File:  fileName,
			Names: genDeclValueNames(gd),
			Start: fset.Position(gd.Pos()).Line,
			End:   fset.Position(gd.End()).Line,
		})
	}

	for _, d := range file.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Recv != nil || fn.Name == nil || fn.Name.Name != "init" {
			continue
		}
		out = append(out, analyzeConstraint{
			Kind:  "init",
			File:  fileName,
			Names: []string{"init"},
			Start: fset.Position(fn.Pos()).Line,
			End:   fset.Position(fn.End()).Line,
		})
	}

	for c := range buildConstraintComments(file) {
		out = append(out, analyzeConstraint{
			Kind:  "build",
			File:  fileName,
			Text:  strings.TrimSpace(c.Text),
			Start: fset.Position(c.Pos()).Line,
		})
	}

	return out
}

// buildCyclesJSON builds the graph on nodeIDs (the form refs emit) so edges
// resolve, then maps component members back to declKey strings for output.
func buildCyclesJSON(decls []declFact) [][]string {
	nodes := make([]string, len(decls))
	keyForNode := make(map[string]string, len(decls))
	edges := make(map[string][]string, len(decls))
	for i := range decls {
		d := &decls[i]
		nodes[i] = d.nodeID
		keyForNode[d.nodeID] = d.key()
		edges[d.nodeID] = d.refs
	}
	comps := stronglyConnected(nodes, edges)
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
