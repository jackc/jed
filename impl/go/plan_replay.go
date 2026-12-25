package jed

import (
	"strconv"
	"strings"
	"unicode/utf8"
)

// Plan requests describe physical choices, never executable expressions or
// index bounds. See spec/design/plan-replay.md for the cross-core format.
const (
	maxPlanSources = 64
	maxPlanBytes   = 16384
)

type planDecision struct {
	ordinal int // zero-based authored FROM position
	method  string
	access  string
}

// PrepareWithPlan prepares a read SELECT with a strict physical plan request.
// Pass the PlanChoices of a captured read to replay it, or edit the choices
// before preparing. The session checks availability when it plans the query.
// An unavailable choice fails before execution, even with CapturePlan off.
func (s *Session) PrepareWithPlan(sql string, request []string) (*PreparedStatement, error) {
	stmt, err := s.Prepare(sql)
	if err != nil {
		return nil, err
	}
	sel := stmt.ast.Select
	if sel == nil || !stmt.sc.astRead || sel.From != nil && sel.From.Values != nil {
		s.engine.failOpenBlock()
		return nil, unsupportedReplay()
	}
	choices := parsePlanRequest(request)
	if choices == nil {
		s.engine.failOpenBlock()
		return nil, newError(InvalidParameterValue, "invalid plan request")
	}
	sel.request = choices
	return stmt, nil
}

func unsupportedReplay() error {
	return newError(FeatureNotSupported, "plan replay requires a supported base-table SELECT")
}

func planOrdinal(s string, limit int) int {
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || n > limit || strconv.Itoa(n) != s {
		return -1
	}
	return n - 1
}

func validPlanMethod(method string) bool {
	switch method {
	case "*", "scan", "reverse", "hash", "nested", "inl", "inl@where":
		return true
	}
	n, ok := strings.CutPrefix(method, "inl@")
	return ok && planOrdinal(n, maxPlanSources-1) >= 0
}

func validPlanAccess(access string) bool {
	switch access {
	case "*", "pk", "full", "pk_interval":
		return true
	}
	kind, name, _ := strings.Cut(access, ":")
	switch kind {
	case "btree", "gin", "gist", "index_interval":
		return name != ""
	}
	return false
}

func parsePlanRequest(request []string) []planDecision {
	if len(request) < 2 || len(request) > maxPlanSources+1 || request[0] != "v1" {
		return nil
	}
	choices := make([]planDecision, len(request)-1)
	var seen [maxPlanSources]bool
	remaining := maxPlanBytes - len(request[0])
	for i, entry := range request[1:] {
		if len(entry) > remaining || !utf8.ValidString(entry) || strings.IndexByte(entry, 0) >= 0 {
			return nil
		}
		remaining -= len(entry)
		source, tail, _ := strings.Cut(entry, " ")
		method, access, _ := strings.Cut(tail, " ")
		ordinal := planOrdinal(source, maxPlanSources)
		if ordinal < 0 || seen[ordinal] || !validPlanMethod(method) || !validPlanAccess(access) {
			return nil
		}
		seen[ordinal] = true
		choices[i] = planDecision{ordinal, method, access}
	}
	return choices
}

func (p *selectPlan) supportsReplay() bool {
	if len(p.rels) < 1 || len(p.rels) > maxPlanSources || len(p.joins)+1 != len(p.rels) || p.phys.nearest != nil {
		return false
	}
	for i := range p.rels {
		rel := &p.rels[i]
		if rel.lateral || rel.srf != nil || rel.derived != nil || rel.cte != nil {
			return false
		}
		if i > 0 && p.joins[i-1].kind != joinInner && p.joins[i-1].kind != joinCross {
			return false
		}
	}
	if len(p.rels) == 1 && len(p.phys.relBounds) == 1 {
		b := p.phys.relBounds[0]
		if b != nil && b.index != nil && b.index.endpoint != nil {
			return false
		}
	}
	return true
}

func planScanMethod(reverse bool, order *indexOrderPlan) string {
	if reverse || order != nil && order.reverse {
		return "reverse"
	}
	return "scan"
}

func planJoinMethod(algorithm joinAlgorithm, nway bool, onIndex int) string {
	switch algorithm {
	case joinAlgorithmHash:
		return "hash"
	case joinAlgorithmINL:
		if !nway {
			return "inl"
		}
		if onIndex < 0 {
			return "inl@where"
		}
		return "inl@" + strconv.Itoa(onIndex+1)
	default:
		return "nested"
	}
}

// Read the installed physical fields, independently of the request or the
// rendered EXPLAIN tree. The same extraction verifies unprofiled execution.
func (p *selectPlan) decision(position int) planDecision {
	phys := &p.phys
	ordinal := physicalRelOrdinal(p, position)
	bound := phys.relBounds[ordinal]
	method := planScanMethod(phys.pkReverse, phys.indexOrder)
	if position > 0 {
		hash, onIndex := phys.hashJoin, -1
		nway := len(p.rels) > 2
		if nway {
			step := phys.joinSteps[position-1]
			hash, onIndex = step.hashJoin, step.probeOn
		}
		algo := joinAlgorithmNested
		if probe := phys.relINLBounds[ordinal]; probe != nil {
			algo, bound = joinAlgorithmINL, probe
		} else if hash != nil {
			algo = joinAlgorithmHash
		}
		method = planJoinMethod(algo, nway, onIndex)
	}
	identity := scanCandidateForBound(bound, nil).identity
	if bound == nil && phys.indexOrder != nil {
		identity = scanCandidateIdentity{kind: scanCandidateBtree, indexName: phys.indexOrder.nameKey}
	}
	return planDecision{ordinal, method, identity.String()}
}

func (r *Rows) snapshotChoices() []string {
	if len(r.plan) == 0 {
		return nil
	}
	var p *selectPlan
	if r.direct != nil {
		p = r.direct.plan
	} else if c, ok := r.cursor.(*bufferedScanCursor); ok {
		p = c.plan
	}
	if p == nil || !p.supportsReplay() {
		return nil
	}
	out := make([]string, 1+len(p.rels))
	out[0] = "v1"
	remaining := maxPlanBytes - len(out[0])
	for i := range p.rels {
		step := p.decision(i)
		out[i+1] = strconv.Itoa(step.ordinal+1) + " " + step.method + " " + step.access
		remaining -= len(out[i+1])
		if remaining < 0 {
			return nil
		}
	}
	return out
}

func (want planDecision) matches(got planDecision) bool {
	return want.ordinal == got.ordinal && (want.access == "*" || want.access == got.access) &&
		(want.method == "*" || want.method == got.method || want.method == "inl" && strings.HasPrefix(got.method, "inl@"))
}

// Each planning invocation has its own progress, including concurrent
// sessions executing the same immutable prepared statement.
type planReplay struct {
	request []planDecision
	matched int
}

func (r *planReplay) accept(position, ordinal int, method string, id scanCandidateIdentity) bool {
	if position >= len(r.request) {
		return true
	}
	if !r.request[position].matches(planDecision{ordinal, method, id.String()}) {
		return false
	}
	r.matched = max(r.matched, position+1)
	return true
}

func (r *planReplay) verify(plan *selectPlan) error {
	if !plan.supportsReplay() {
		return unsupportedReplay()
	}
	// A failed search leaves only estimation scratch. Never interpret
	// that partial state as an installed plan.
	if r.matched < len(r.request) {
		return newError(InvalidParameterValue, "plan request unavailable at step "+strconv.Itoa(r.matched+1))
	}
	for i, choice := range r.request {
		if i >= len(plan.rels) || !choice.matches(plan.decision(i)) {
			return newError(InvalidParameterValue, "plan request unavailable at step "+strconv.Itoa(i+1))
		}
	}
	return nil
}
