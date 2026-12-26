package jed

// ExecutionPath summarizes a physical kernel or dispatch boundary. Counts
// other than Calls are -1 when unavailable. Stages can see the same input.
// Unlike PlanNode, these diagnostics depend on the implementation.
type ExecutionPath struct {
	Path                                        string
	Calls, Rows, MaterializedRows, DecodedBytes int64
}

// Only the frozen statement engine and its Rows own these counters. They
// never live in a plan, follow a meter rewind, or participate in dispatch.
// The slice grows only with the fixed vocabulary, in first-use order.
type pathCapture struct {
	entries []ExecutionPath
}

func (p *pathCapture) snapshot(complete bool) []ExecutionPath {
	if p == nil || !complete {
		return nil
	}
	return append([]ExecutionPath(nil), p.entries...)
}

func pathSum(a, b int64) int64 {
	if a < 0 || b < 0 {
		return -1
	}
	return satAddInt64(a, b)
}

func (p *pathCapture) add(path string, rows, materialized, decoded int64) {
	p.merge(path, 1, rows, materialized, decoded)
}

func (p *pathCapture) merge(path string, calls, rows, materialized, decoded int64) {
	if p == nil {
		return
	}
	for i := range p.entries {
		e := &p.entries[i]
		if e.Path == path {
			e.Calls = satAddInt64(e.Calls, calls)
			e.Rows = pathSum(e.Rows, rows)
			e.MaterializedRows = pathSum(e.MaterializedRows, materialized)
			e.DecodedBytes = pathSum(e.DecodedBytes, decoded)
			return
		}
	}
	p.entries = append(p.entries, ExecutionPath{path, calls, rows, materialized, decoded})
}

func (p *pathCapture) stream(c *streamingCursor) {
	prof := c.profile
	path := "scan/stream"
	if c.point != nil {
		path = "scan/point"
	} else if bounds := c.plan.phys.relBounds; len(bounds) > 0 && bounds[0] != nil && bounds[0].pk != nil {
		path = "scan/range"
	}
	// A direct cursor can start on the ordinary row path and switch
	// kernels after its first pull. Count only batches actually consumed.
	materialized := prof.scanned - prof.batched
	if c.point != nil {
		// A prefetched value might be borrowed from a decoded leaf.
		if c.point.prefetched && prof.scanned != 0 {
			materialized = -1
		} else if !c.point.materialized {
			materialized = 0
		}
	} else if c.input == nil && materialized > 0 {
		materialized = -1
	}
	p.add(path, prof.scanned, materialized, -1)
	if prof.batched > 0 {
		if c.typed != nil || c.selection == nil {
			p.add("project/typed", prof.batched, 0, -1)
			if c.plan.filter != nil {
				p.add("filter/typed", prof.batched, 0, -1)
			}
		} else {
			p.add("filter/column", prof.batched, 0, -1)
		}
	}
	if n := prof.scanned - prof.batched; n > 0 && c.plan.filter != nil {
		p.add("filter/row", n, 0, 0)
	}
}

func (p *pathCapture) join(hash, index bool, probes int64) {
	if p == nil {
		return
	}
	path := "join/nested"
	if hash {
		path = "join/hash"
	} else if index {
		path = "join/index"
	}
	p.add(path, probes, -1, -1)
}

func (p *pathCapture) rowAggregate(grouped bool, n int64) {
	if p == nil {
		return
	}
	if grouped {
		p.add("group/row", n, -1, -1)
	} else {
		p.add("aggregate/row", n, -1, -1)
	}
}

func (p *pathCapture) fallback(grouped bool) {
	if p == nil {
		return
	}
	if grouped {
		p.add("fallback/group", -1, -1, -1)
	} else {
		p.add("fallback/aggregate", -1, -1, -1)
	}
}

// A packed callback can return a prefix and hand its tail back to the
// ordinary visitor. Wrap only the enabled case and count that exact split.
type leafCoverage struct {
	path                 string
	calls, packed        int64
	runs, decoded, bytes int64
	decodeFirst          bool
}

func (p *pathCapture) newLeafCoverage() *leafCoverage {
	if p == nil {
		return nil
	}
	return &leafCoverage{}
}

// A typed input is loaded once per window, before any of its consumers.
// A patched run or a reconstructed key has no single payload width.
func (c *leafCoverage) integerWindow(r *paxRegion, rows int) {
	c.runs++
	c.decoded += int64(rows)
	if r.elided || r.exc != nil {
		c.bytes = -1
	} else if c.bytes >= 0 {
		width := r.width
		if r.isFOR {
			width = int(r.forBW)
		}
		c.bytes += int64(rows * width)
	}
}

func (c *leafCoverage) measure(f leafFold, path string) leafFold {
	if c == nil || f == nil {
		return f
	}
	c.path = path
	return func(n *pnode, first, last int) (int, error) {
		done, err := f(n, first, last)
		if done > 0 {
			if c.calls == 0 {
				c.decodeFirst = c.runs > 0
			}
			c.calls++
			c.packed += int64(done)
		}
		return done, err
	}
}

// Merge once per scan in first-use order. A nullable leaf can run the
// packed kernel before a later leaf reaches the dense integer decoder.
func (c *leafCoverage) publish(p *pathCapture) {
	if c == nil {
		return
	}
	if c.runs > 0 && c.decodeFirst {
		p.merge("decode/integer", c.runs, c.decoded, 0, c.bytes)
	}
	if c.calls > 0 {
		p.merge(c.path, c.calls, c.packed, 0, -1)
	}
	if c.runs > 0 && !c.decodeFirst {
		p.merge("decode/integer", c.runs, c.decoded, 0, c.bytes)
	}
}

func (p *pathCapture) remainder(c *leafCoverage, rows int, path, fallback string, materializes bool) {
	if p == nil {
		return
	}
	n := int64(rows)
	if c != nil && c.path != "" {
		n -= c.packed
		if n == 0 {
			return
		}
		p.add(fallback, n, 0, 0)
	}
	materialized := int64(-1)
	if materializes {
		materialized = n
	}
	p.add(path, n, materialized, -1)
}
