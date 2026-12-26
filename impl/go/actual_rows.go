package jed

import (
	"maps"
	"strings"
)

// A completed columnar projection consists of one scan and, optionally,
// a Filter. It has no ordering, deduplication or window that could change
// the number of rows between the filter and a fully drained cursor.
type projectionCounts struct {
	read, scanCost int64
	complete       bool
}

func (g projectionCounts) apply(plan []PlanNode, total, delivered int64) {
	for i := range plan {
		n := &plan[i]
		n.clearCounts()
		n.ActualCost = g.scanCost
		n.InputRows, n.ActualRows, n.RowsRemoved, n.Loops = g.read, g.read, 0, 1
	}
	root := &plan[0]
	root.ActualCost = total
	root.ActualRows, root.RowsRemoved = delivered, g.read-delivered
}

// Row observations follow the same query frames and physical order as
// inclusive costs. Keep repeated lookups by relation ordinal until a frame
// closes, since self-joins can render several scans with the same name.
type rowObservation struct {
	in, out, loops int64
	probes         int64
	skippedBuild   bool
}

type observedRows struct {
	plan  *selectPlan
	scans []rowObservation
	nodes map[actualCostKey][]rowObservation
}

func (r observedRows) clone() observedRows {
	r.scans = append([]rowObservation(nil), r.scans...)
	r.nodes = maps.Clone(r.nodes)
	return r
}

func (p *actualCostProfile) observations() *observedRows {
	if n := len(p.frames); n > 0 {
		return &p.frames[n-1].rows
	}
	return &p.rows
}

func (p *actualCostProfile) startSelect(s *selectPlan) {
	if p == nil {
		return
	}
	r := p.observations()
	r.plan = s
	r.scans = make([]rowObservation, len(s.rels))
	if len(s.rels) == 0 {
		p.output("Result", 1)
	}
}

func (p *actualCostProfile) scan(ordinal int, in, out int64) {
	if p == nil {
		return
	}
	r := p.observations()
	if ordinal >= len(r.scans) {
		return
	}
	s := &r.scans[ordinal]
	s.loops++
	s.in += in
	s.out += out
}

// Mutation scans do not run in a SELECT frame. Append in execution
// order so multiple write-CTEs can target the same table.
func (p *actualCostProfile) mutationScan(table string, filter *rExpr, scanCost, filterCost int64, read, matched int) {
	if p == nil {
		return
	}
	r := p.observations()
	if r.nodes == nil {
		r.nodes = make(map[actualCostKey][]rowObservation)
	}
	k := p.key("Scan " + table)
	p.record(k.node, scanCost)
	r.nodes[k] = append(r.nodes[k], rowObservation{in: int64(read), out: int64(read), loops: 1})
	if filter != nil {
		k = p.key("Filter")
		p.record(k.node, filterCost)
		r.nodes[k] = append(r.nodes[k], rowObservation{in: int64(read), out: int64(matched), loops: 1})
	}
}

// unobserved records a node's cost with no row counts. A later mutation in the same WITH can use the
// same node name, so the entry keeps its cost and row queues in step.
func (p *actualCostProfile) unobserved(node string, cost int64) {
	if p == nil {
		return
	}
	r := p.observations()
	if r.nodes == nil {
		r.nodes = make(map[actualCostKey][]rowObservation)
	}
	p.record(node, cost)
	k := p.key(node)
	r.nodes[k] = append(r.nodes[k], rowObservation{in: -1, out: -1, loops: 1, probes: -1})
}

func (p *actualCostProfile) rejected(ordinal int, n int64) {
	if p == nil {
		return
	}
	r := p.observations()
	if ordinal < len(r.scans) {
		r.scans[ordinal].in += n
	}
}

func (p *actualCostProfile) selection(read, kept int64) {
	if p == nil {
		return
	}
	p.scan(0, read, read)
	if s := p.observations().plan; s != nil && s.postJoinFilter() != nil {
		p.output("Filter", kept)
	}
}

func (p *actualCostProfile) output(node string, n int64) {
	if p == nil {
		return
	}
	r := p.observations()
	if r.nodes == nil {
		r.nodes = make(map[actualCostKey][]rowObservation)
	}
	k := p.key(node)
	r.nodes[k] = append([]rowObservation{{in: -1, out: n, loops: 1, probes: -1}}, r.nodes[k]...)
}

func (p *actualCostProfile) join(hash bool, n int64) {
	if p == nil {
		return
	}
	if hash {
		p.output("Hash Join", n)
	} else {
		p.output("Nested Loop", n)
	}
}

// Intermediate join checkpoints exclude input scans preloaded for later
// joins. The caller accounts for the final join once its output is consumed.
func (p *actualCostProfile) joinStep(s *selectPlan, pos int, hash bool, rows, through int64, work []int64) {
	if p == nil {
		return
	}
	node := "Nested Loop"
	if hash {
		node = "Hash Join"
	}
	p.output(node, rows)
	if pos+2 < len(work) {
		for i := pos + 2; i < len(work); i++ {
			through -= work[physicalRelOrdinal(s, i)]
		}
		p.recordMeter(node, through)
	}
}

// The displayed Sort is the parent of plain DISTINCT even when the executor
// sorts source rows first. Defer its checkpoint until membership is complete.
func (p *actualCostProfile) sorted(s *selectPlan, before, through int64) int64 {
	if p != nil && selectActualSort(s) {
		if s.distinct {
			return through - before
		}
		if selectActualRootNode(s) != "Sort" {
			p.recordMeter("Sort", through)
		}
	}
	return -1
}

func (p *actualCostProfile) plainDistinct(s *selectPlan, rows, through, earlySort int64) {
	if p == nil {
		return
	}
	p.output("Distinct", rows)
	root := selectActualRootNode(s)
	if root != "Distinct" {
		p.recordMeter("Distinct", through-max(earlySort, 0))
	}
	if earlySort >= 0 && root != "Sort" {
		p.recordMeter("Sort", through)
	}
}

// An ordered join can stop after probing only a prefix of its input.
// With LIMIT 0 the right side can be materialized but never hashed.
func (p *actualCostProfile) streamJoin(hash, built bool, probes, joined, passed int64) {
	if p == nil {
		return
	}
	p.join(hash, joined)
	r := p.observations()
	if hash {
		x := &r.nodes[p.key("Hash Join")][0]
		x.probes = probes
		x.skippedBuild = !built
	}
	if r.plan != nil && r.plan.postJoinFilter() != nil {
		p.output("Filter", passed)
	}
}

// Finish scan queues in rendered order. A dynamic input gets one
// invocation per lookup, including misses, and zero for no outer rows.
func (p *actualCostProfile) finishScans() {
	r := p.observations()
	s := r.plan
	if s == nil {
		return
	}
	if r.nodes == nil {
		r.nodes = make(map[actualCostKey][]rowObservation)
	}
	for i := range s.rels {
		j := physicalRelOrdinal(s, i)
		x := r.scans[j]
		if x.loops == 0 && !s.rels[j].lateral && (len(s.phys.relINLBounds) <= j || s.phys.relINLBounds[j] == nil) {
			x = rowObservation{in: -1, out: -1, loops: -1}
		}
		k := p.key(selectActualRelNode(s.rels[j]))
		r.nodes[k] = append(r.nodes[k], x)
	}
	if selectActualSort(s) {
		// A Sort consumes the whole input even when it passes at most
		// k rows to Limit. Resolve that cap from observed input at EOF.
		capRows := int64(-1)
		if s.phys.topK != nil {
			capRows = *s.phys.topK
		}
		p.output("Sort", capRows)
	}
}

func (n *PlanNode) clearCounts() {
	n.ActualRows, n.InputRows, n.RowsRemoved = -1, -1, -1
	n.Loops, n.HashBuildRows, n.HashProbeRows = -1, -1, -1
}

func (n *PlanNode) observe(x rowObservation) {
	n.InputRows, n.ActualRows, n.Loops = x.in, x.out, x.loops
	if n.Node == "Hash Join" {
		n.HashProbeRows = x.probes
		if x.skippedBuild {
			n.HashBuildRows = 0
		}
	}
}

// Derive counts only from visible child observations, never estimates
// or metered work. The stack holds completed subtrees in reverse order.
func finishCounts(plan []PlanNode, delivered int64) {
	if len(plan) == 0 {
		return
	}
	plan[0].ActualRows = delivered
	stack := make([]int, 0, 4)
	for i := len(plan) - 1; i >= 0; i-- {
		n := &plan[i]
		start := len(stack)
		for start > 0 && plan[stack[start-1]].Depth > n.Depth {
			start--
		}
		children := stack[start:]
		stack = stack[:start]
		if k := len(children); k > 0 {
			left := plan[children[k-1]].ActualRows
			switch n.Node {
			case "Hash Join", "Nested Loop", "Union", "Intersect", "Except":
				if k == 2 {
					right := plan[children[0]].ActualRows
					if left >= 0 && right >= 0 {
						n.InputRows = left + right
					}
					if n.Node == "Hash Join" {
						if n.HashBuildRows < 0 {
							n.HashBuildRows = right
						}
						if n.HashProbeRows < 0 {
							n.HashProbeRows = left
						}
					}
				}
			case "Filter", "Aggregate", "Sort", "Distinct", "Window", "Limit":
				n.InputRows = left
				if n.Node == "Window" || n.Node == "Sort" {
					if n.ActualRows < 0 {
						n.ActualRows = left
					} else if i != 0 && n.Node == "Sort" {
						n.ActualRows = min(n.ActualRows, left)
					}
				}
			case "WITH":
				n.InputRows = plan[children[0]].ActualRows
				if n.ActualRows < 0 {
					n.ActualRows = n.InputRows
				}
			}
		}
		if n.Loops < 0 && (n.ActualRows >= 0 || n.InputRows >= 0) {
			n.Loops = 1
		}
		if n.InputRows >= 0 && n.ActualRows >= 0 && (n.Node == "Filter" ||
			strings.HasPrefix(n.Node, "Scan ") || strings.HasPrefix(n.Node, "CTE Scan ") ||
			strings.HasPrefix(n.Node, "Catalog Scan ") || strings.HasPrefix(n.Node, "SRF ") ||
			strings.HasPrefix(n.Node, "Subquery")) {
			n.RowsRemoved = n.InputRows - n.ActualRows
		}
		stack = append(stack, i)
	}
}
