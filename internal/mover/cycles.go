// cycles.go — owns the strongly-connected-component pass over the refs graph
// (ADR-0003 "## Cycles"). A component of size > 1 is a set of mutually
// recursive declarations that cannot be cleanly separated by a split; it is
// reported as a neutral structural fact, never a suggestion.
package mover

import "sort"

// stronglyConnected returns the strongly-connected components of size > 1 of
// the directed graph whose vertices are nodes (in source order) and whose
// edges are edges[v] (the names v references). Edges to names not in nodes
// are ignored. Members within a component and components themselves are
// ordered by earliest source position, so output is deterministic. Recursion
// depth is bounded by the declaration count, comfortably within stack limits
// at source-file scale.
//
// Implements Tarjan's strongly-connected-components algorithm (R. Tarjan,
// "Depth-first search and linear graph algorithms", SIAM J. Comput. 1(2),
// 1972), written from the standard index/lowlink/stack formulation — no
// implementation was copied.
func stronglyConnected(nodes []string, edges map[string][]string) [][]string {
	order := make(map[string]int, len(nodes))
	known := make(map[string]bool, len(nodes))
	for i, n := range nodes {
		order[n] = i
		known[n] = true
	}

	index := make(map[string]int, len(nodes))
	low := make(map[string]int, len(nodes))
	onStack := make(map[string]bool, len(nodes))
	var stack []string
	next := 0
	var comps [][]string

	var connect func(v string)
	connect = func(v string) {
		index[v] = next
		low[v] = next
		next++
		stack = append(stack, v)
		onStack[v] = true

		for _, w := range edges[v] {
			if !known[w] {
				continue
			}
			if _, seen := index[w]; !seen {
				connect(w)
				if low[w] < low[v] {
					low[v] = low[w]
				}
			} else if onStack[w] {
				if index[w] < low[v] {
					low[v] = index[w]
				}
			}
		}

		if low[v] == index[v] {
			var comp []string
			for {
				w := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				onStack[w] = false
				comp = append(comp, w)
				if w == v {
					break
				}
			}
			if len(comp) > 1 {
				sort.Slice(comp, func(i, j int) bool { return order[comp[i]] < order[comp[j]] })
				comps = append(comps, comp)
			}
		}
	}

	for _, n := range nodes {
		if _, seen := index[n]; !seen {
			connect(n)
		}
	}

	sort.SliceStable(comps, func(i, j int) bool { return order[comps[i][0]] < order[comps[j][0]] })
	return comps
}
