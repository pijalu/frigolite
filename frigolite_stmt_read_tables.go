package frigolite

import (
	"strings"

	"github.com/pijalu/frigolite/internal/sql"
)

// stmtReadTableCollector gathers the lower-cased FROM table names a prepared
// statement's cursors open (the same-connection DDL lock's read set).
type stmtReadTableCollector struct {
	out  []string
	seen map[string]bool
}

// add records a table name, stripping a schema qualifier and deduplicating.
func (c *stmtReadTableCollector) add(name string) {
	if name == "" {
		return
	}
	lower := strings.ToLower(name)
	if dot := strings.LastIndexByte(lower, '.'); dot >= 0 {
		lower = lower[dot+1:]
	}
	if !c.seen[lower] {
		c.seen[lower] = true
		c.out = append(c.out, lower)
	}
}

// walkExpr visits the expression kinds that can embed a SELECT cursor.
func (c *stmtReadTableCollector) walkExpr(expr sql.Expr) {
	switch v := expr.(type) {
	case *sql.Subquery:
		c.walkSelect(v.Select)
	case *sql.ExistsExpr:
		c.walkSelect(v.Select)
	case *sql.InList:
		c.walkExpr(v.Operand)
		for _, item := range v.List {
			c.walkExpr(item)
		}
	case *sql.BinaryOp:
		c.walkExpr(v.Left)
		c.walkExpr(v.Right)
	case *sql.UnaryOp:
		c.walkExpr(v.Operand)
	}
}

// walkTableRef records a FROM/JOIN term and recurses into its subquery.
func (c *stmtReadTableCollector) walkTableRef(ref sql.TableRef) {
	c.add(ref.Name)
	if ref.Subquery != nil {
		c.walkSelect(ref.Subquery)
	}
}

// walkSelect records the select's tables, its joins and the nested selects in
// its WHERE (or ON) expression.
func (c *stmtReadTableCollector) walkSelect(sel *sql.SelectStmt) {
	if sel == nil {
		return
	}
	c.walkTableRef(sel.From)
	for _, join := range sel.Joins {
		c.walkTableRef(join.Table)
	}
	if sel.Where != nil {
		c.walkExpr(sel.Where)
	}
}
