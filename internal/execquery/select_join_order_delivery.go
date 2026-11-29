package execquery

import (
	"strings"

	"github.com/pijalu/frigolite/internal/sql"
)

// joinDeliveryStatementEligible checks the whole-statement shapes the
// delivery walk cannot claim: joins/ORDER BY must exist, and UNION, GROUP BY,
// HAVING, DISTINCT, a derived base and reverse-unordered statements stay with
// the sorter.
func (e *SelectEngine) joinDeliveryStatementEligible(s *sql.SelectStmt) bool {
	return len(s.Joins) > 0 && len(s.OrderBy) > 0 && s.Union == nil &&
		len(s.GroupBy) == 0 && s.Having == nil && !s.Distinct &&
		s.From.Subquery == nil && s.From.Name != "" && !e.ctx.ReverseUnordered()
}

// joinDeliveryJoinsEligible restricts the claim to all-inner plain joins:
// outer-join NULL padding and USING/NATURAL merges are outside the walk.
func joinDeliveryJoinsEligible(s *sql.SelectStmt) bool {
	for i := range s.Joins {
		join := &s.Joins[i]
		jt := strings.ToUpper(join.JoinType)
		if strings.Contains(jt, "LEFT") || strings.Contains(jt, "RIGHT") || strings.Contains(jt, "FULL") {
			return false
		}
		if len(join.Using) > 0 || isNaturalJoinType(join.JoinType) {
			return false
		}
	}
	return true
}

// joinDeliveryPlanInputs resolves operands, the WHERE/ON pool and the ORDER
// BY terms. A nil from any resolution declines the claim.
func (e *SelectEngine) joinDeliveryPlanInputs(s *sql.SelectStmt, baseDefs []sql.ColumnDef) ([]joinDeliveryOperand, []joinPoolEntry, []joinOrderTerm, bool) {
	ops := e.joinDeliveryOperands(s, baseDefs)
	if ops == nil {
		return nil, nil, nil, false
	}
	pool := e.joinDeliveryPool(s, ops)
	if pool == nil {
		return nil, nil, nil, false
	}
	terms := e.joinDeliveryTerms(s, s.OrderBy, ops)
	if terms == nil {
		return nil, nil, nil, false
	}
	return ops, pool, terms, true
}

// joinDeliveryBaseLoop builds loop 0 from the executor's recorded base pick.
// A statement that never reached joinBaseScanRows (empty-base short-circuit
// shapes) records nothing — the plain table scan shape.
func (e *SelectEngine) joinDeliveryBaseLoop(s *sql.SelectStmt, ops []joinDeliveryOperand) joinDeliveryLoop {
	var loop joinDeliveryLoop
	if e.joinBaseLoop != nil {
		loop = *e.joinBaseLoop
	} else {
		loop = joinDeliveryLoop{kind: loopNone, withoutRowid: e.operandIsWithoutRowid(s.From.Name)}
	}
	loop.operand = 0
	loop.token = strings.ToLower(ops[0].tokens[0])
	if loop.real == "" {
		loop.real = s.From.Name
	}
	return loop
}

// joinDeliveryInnerLoop builds one inner loop and its delivery pick. A
// derived/view/vtab operand or an OR-branch row source carries no b-tree order
// the walk can name, so it is marked orLoop; C's walk gives up when it reaches
// such a loop.
func (e *SelectEngine) joinDeliveryInnerLoop(s *sql.SelectStmt, i int, op *joinDeliveryOperand, terms []joinOrderTerm, pool []joinPoolEntry, ops []joinDeliveryOperand) (joinDeliveryLoop, *joinInnerPick) {
	loop := joinDeliveryLoop{operand: i + 1, token: strings.ToLower(op.tokens[0]), real: op.real}
	if op.real == "" {
		loop.orLoop = true
		return loop, nil
	}
	loop.withoutRowid = e.operandIsWithoutRowid(op.real)
	if e.joinOrArmConjunctForClaim(s, i, ops) != nil {
		loop.orLoop = true
		return loop, nil
	}
	loop.idx, loop.kind = e.joinInnerOrderPick(s, i+1, op, terms, pool, ops)
	if loop.kind != loopIndex {
		return loop, nil
	}
	return loop, &joinInnerPick{idxName: loop.idx}
}

// joinDeliveryLoops builds the base loop followed by one loop per join and
// collects the inner index picks in join order.
func (e *SelectEngine) joinDeliveryLoops(s *sql.SelectStmt, ops []joinDeliveryOperand, terms []joinOrderTerm, pool []joinPoolEntry) ([]joinDeliveryLoop, []*joinInnerPick) {
	loops := make([]joinDeliveryLoop, 0, len(s.Joins)+1)
	loops = append(loops, e.joinDeliveryBaseLoop(s, ops))
	picks := make([]*joinInnerPick, len(s.Joins))
	for i := range s.Joins {
		loop, pick := e.joinDeliveryInnerLoop(s, i, &ops[i+1], terms, pool, ops)
		loops = append(loops, loop)
		picks[i] = pick
	}
	return loops, picks
}

// joinDeliveryFinish runs the order walk, rejects a backward-delivering base
// (the executor has no reverse machinery) and fixes each inner pick's
// direction from the walk that consumed the ORDER BY terms.
func (e *SelectEngine) joinDeliveryFinish(loops []joinDeliveryLoop, picks []*joinInnerPick, terms []joinOrderTerm, pool []joinPoolEntry, ops []joinDeliveryOperand) *joinDeliveryPlan {
	delivered := e.joinWalkOrder(loops, terms, pool, ops)
	if delivered && loops[0].backward {
		delivered = false
	}
	if !delivered {
		return nil
	}
	for i := range loops[1:] {
		if picks[i] != nil {
			picks[i].backward = loops[i+1].backward
		}
	}
	return &joinDeliveryPlan{delivered: true, picks: picks}
}
