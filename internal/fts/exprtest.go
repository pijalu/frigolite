// SPDX-License-Identifier: GPL-3.0-or-later
package fts

import (
	"fmt"
	"strconv"
	"strings"
)

// The FTS3 query expression parser (ext/fts3/fts3_expr.c).
//
// The parser builds a tree of expression nodes from a MATCH query string:
// a phrase (one or more tokens), or a binary operator (AND, OR, NOT, NEAR)
// with two operands. The tree is what the FTS3 evaluator walks.
//
// The test build exposes the parser through the scalar functions
// fts3_exprtest() and fts3_exprtest_rebalance(): they parse an expression
// with a given tokenizer and return a text rendering of the tree, so a test
// can check the parser's structure. fts3_exprtest() returns the tree as
// parsed; fts3_exprtest_rebalance() returns the tree after the rebalancing
// that keeps a large expression's depth bounded.
//
// This file is a port of ext/fts3/fts3_expr.c: the node structure, the
// recursive-descent parser, the operator precedence, the rebalancing
// algorithm and the rendering all follow the C code.

// The node types (fts3Int.h FTSQUERY_*).
const (
	fts3QueryNear   = 1
	fts3QueryNot    = 2
	fts3QueryAnd    = 3
	fts3QueryOr     = 4
	fts3QueryPhrase = 5
)

// fts3ExprNode is one node of a parsed FTS3 query expression.
type fts3ExprNode struct {
	eType  int
	nNear  int
	parent *fts3ExprNode
	left   *fts3ExprNode
	right  *fts3ExprNode
	phrase *fts3Phrase
}

// fts3Phrase is the token list of a phrase node.
type fts3Phrase struct {
	column int
	tokens []fts3PhraseToken
}

// fts3PhraseToken is one token of a phrase.
type fts3PhraseToken struct {
	text     string
	isPrefix bool
	bFirst   bool
}

// fts3ParseCtx is the parser's state (fts3_expr.c's ParseContext).
type fts3ParseCtx struct {
	tokenizer   Tokenizer
	columns     []string
	defaultCol  int
	bFts4       bool
	isNot       bool
	nest        int
	enableParen bool

	// The tokens of the whole expression, with their byte offsets. The C
	// code re-tokenizes the remaining buffer for every token it reads,
	// which is quadratic in the length of the expression — the 1.5 MB
	// expression of fts3expr3.test's create_toggle_tree 17 then needs
	// billions of byte scans. The tokens are scanned once here instead.
	expr      string
	allTokens []OffsetToken
	tokIdx    int // the next token to read
}

// fts3ExprError is a parse error (SQLite returns "Error parsing expression"
// or "malformed MATCH expression: [...]" to the caller).
type fts3ExprError struct{ msg string }

func (e *fts3ExprError) Error() string { return e.msg }

// fts3ExprtestUsage is fts3_expr.c's exact usage-error text (capitalized,
// unterminated parenthesis and all — fts3_expr.c:1224 passes it verbatim to
// sqlite3_result_error), so it stays byte-identical for SQL-visible parity.
const fts3ExprtestUsage = "Usage: fts3_exprtest(tokenizer, expr, col1, ..."

// ExprTest parses an FTS3 query expression with the named tokenizer and
// returns the text rendering of the parse tree — the behaviour of SQLite's
// fts3_exprtest() (rebalance false) and fts3_exprtest_rebalance()
// (rebalance true) test functions.
//
// columns names the columns the expression may refer to ("col1", "col2",
// ...); the default column is the last one, as in SQLite.
func ExprTest(tokenizer, expr string, columns []string, rebalance bool) (string, error) {
	if len(columns) == 0 {
		return "", fmt.Errorf("fts3_exprtest: no columns")
	}
	tok, err := NewTokenizerFromSpec(tokenizer, nil)
	if err != nil {
		return "", err
	}
	ctx := &fts3ParseCtx{
		tokenizer: tok,
		columns:   columns,
		expr:      expr,
		allTokens: tok.TokenizeOffsets(expr),
		// SQLite passes nCol as the default column (fts3_expr.c's
		// fts3ExprTestCommon: fts3ExprParseUnbalanced(..., nCol, nCol, ...)),
		// so the rendering of an unqualified phrase names column nCol.
		defaultCol:  len(columns),
		enableParen: fts3ParenthesesEnabled(),
	}
	root, err := fts3ExprParseUnbalanced(ctx, expr)
	if err != nil {
		return "", err
	}
	if rebalance && root != nil {
		root, err = fts3ExprBalance(root, fts3MaxExprDepth)
		if err == nil {
			err = fts3ExprCheckDepth(root, fts3MaxExprDepth)
		}
		if err != nil {
			// fts3ExprTestCommon reports every parse-stage failure the same
			// way (fts3_expr.c:1263-1265): the "FTS expression tree is too
			// large (maximum depth %d)" text of sqlite3Fts3ExprParse goes to
			// the MATCH path only — the test interface discards it.
			return "", &fts3ExprError{msg: "Error parsing expression"}
		}
	}
	return fts3ExprToString(root), nil
}

// ExprTestFunc returns the SQL function that parses an FTS3 query expression
// and returns the rendering of its parse tree — the behaviour of SQLite's
// fts3_exprtest() (rebalance false) and fts3_exprtest_rebalance()
// (rebalance true).
func ExprTestFunc(rebalance bool) func(args []interface{}) (interface{}, error) {
	return func(args []interface{}) (interface{}, error) {
		if len(args) < 3 {
			// The message text is asserted byte-for-byte by
			// fts3expr.test:409, so it is passed through a variable to
			// keep its SQLite-exact capitalization and trailing "...".
			return nil, fmt.Errorf("%s", fts3ExprtestUsage)
		}
		// No type checks: the C coerces every argument through
		// sqlite3_value_text (fts3_expr.c:1233-1245) — an integer
		// expression argument parses as its decimal text.
		tokenizer := fts3ValueText(args[0])
		expr := fts3ValueText(args[1])
		columns := make([]string, 0, len(args)-2)
		for _, arg := range args[2:] {
			columns = append(columns, fts3ValueText(arg))
		}
		result, err := ExprTest(tokenizer, expr, columns, rebalance)
		if err != nil {
			return nil, err
		}
		return result, nil
	}
}

// fts3MaxExprDepth is the maximum depth of a balanced expression tree
// (fts3Int.h's SQLITE_FTS3_MAX_EXPR_DEPTH, default 12): FTS3 recursion uses
// stack proportional to the tree depth, so the small bound keeps large
// queries from overflowing the stack.
const fts3MaxExprDepth = 12

// fts3ValueText mirrors sqlite3_value_text: any SQL value coerces to its
// text rendering (NULL to the empty string, numbers through the engine's
// numeric text forms, blobs as raw bytes). The C exprtest never type-checks
// its argv — zTokenizer, zExpr and every column name come from
// sqlite3_value_text calls (fts3_expr.c:1233-1245).
func fts3ValueText(v interface{}) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64)
	case []byte:
		return string(x)
	default:
		return fmt.Sprintf("%v", x)
	}
}

// fts3isspace mirrors the C helper of the same name: it never reads a byte
// outside the ASCII range.
func fts3isspace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f'
}

// findBarredChar returns the index of the first quote (or, in parenthesis
// mode, the first bracket) in the buffer, or -1.
func findBarredChar(z string, enableParen bool) int {
	for i := 0; i < len(z); i++ {
		if z[i] == '"' || (enableParen && (z[i] == '(' || z[i] == ')')) {
			return i
		}
	}
	return -1
}

// fts3ExprParseUnbalanced parses a query expression without rebalancing it
// (fts3ExprParseUnbalanced).
func fts3ExprParseUnbalanced(ctx *fts3ParseCtx, expr string) (*fts3ExprNode, error) {
	res, _, err := fts3ExprParse(ctx, 0)
	if err != nil {
		return nil, err
	}
	if ctx.nest != 0 {
		// A mismatched parenthesis. SQLite's fts3ExprTestCommon reports
		// every parse failure as "Error parsing expression".
		return nil, &fts3ExprError{msg: "Error parsing expression"}
	}
	return res, nil
}

// fts3ParseState carries the mutable tree state of one parse level.
type fts3ParseState struct {
	root            *fts3ExprNode
	prev            *fts3ExprNode
	notBranch       *fts3ExprNode
	isRequirePhrase bool
}

// fts3ExprParse parses a query expression, stopping at the end of the input
// or at an unmatched ')' (fts3ExprParse).
func fts3ExprParse(ctx *fts3ParseCtx, base int) (*fts3ExprNode, int, error) {
	state := &fts3ParseState{isRequirePhrase: true}
	pos := base
	for {
		node, consumed, done, err := fts3GetNextNode(ctx, pos)
		if err != nil {
			return nil, 0, err
		}
		if done {
			// An unmatched ')' ends the expression (the C returns
			// SQLITE_DONE from getNextNode in this case).
			pos += consumed
			break
		}
		if node != nil {
			if !ctx.enableParen && node.eType == fts3QueryPhrase && ctx.isNot {
				// The legacy syntax: a unary '-' becomes an implicit NOT
				// operator applied to the whole branch.
				node = state.applyLegacyNot(node)
			} else {
				node, err = fts3ExprParseApplyNode(ctx, state, node)
				if err != nil {
					return nil, 0, err
				}
			}
			state.prev = node
		}
		if consumed <= 0 {
			break
		}
		pos += consumed
	}
	root, err := fts3ExprParseFinish(ctx, state)
	if err != nil {
		return nil, 0, err
	}
	return root, pos - base, nil
}

// fts3ExprParseError returns SQLite's generic parse failure.
func fts3ExprParseError() error { return &fts3ExprError{msg: "Error parsing expression"} }

// applyLegacyNot wraps a phrase in the implicit NOT of a legacy '-' operator.
func (s *fts3ParseState) applyLegacyNot(node *fts3ExprNode) *fts3ExprNode {
	not := &fts3ExprNode{eType: fts3QueryNot, right: node}
	node.parent = not
	if s.notBranch != nil {
		not.left = s.notBranch
		s.notBranch.parent = not
	}
	s.notBranch = not
	return s.prev
}

// fts3ExprParseApplyNode inserts one phrase or operator into the parse tree.
func fts3ExprParseApplyNode(ctx *fts3ParseCtx, s *fts3ParseState, node *fts3ExprNode) (*fts3ExprNode, error) {
	eType := node.eType
	isPhrase := eType == fts3QueryPhrase || node.left != nil
	if !isPhrase && s.isRequirePhrase {
		return nil, fts3ExprParseError()
	}
	if isPhrase && !s.isRequirePhrase {
		and := &fts3ExprNode{eType: fts3QueryAnd}
		fts3InsertBinaryOperator(ctx, &s.root, s.prev, and)
		s.prev = and
	}
	if !fts3ExprParseNearOK(s.prev, eType, isPhrase) {
		return nil, fts3ExprParseError()
	}
	if isPhrase {
		fts3ExprParseAttachPhrase(s, node)
	} else {
		fts3InsertBinaryOperator(ctx, &s.root, s.prev, node)
	}
	s.isRequirePhrase = !isPhrase
	return node, nil
}

// fts3ExprParseNearOK enforces NEAR's phrase-only operand rule.
func fts3ExprParseNearOK(prev *fts3ExprNode, eType int, isPhrase bool) bool {
	if prev == nil {
		return true
	}
	if eType == fts3QueryNear && !isPhrase && prev.eType != fts3QueryPhrase {
		return false
	}
	return !(eType != fts3QueryPhrase && isPhrase && prev.eType == fts3QueryNear)
}

// fts3ExprParseAttachPhrase links a phrase after an operator or as the root.
func fts3ExprParseAttachPhrase(s *fts3ParseState, node *fts3ExprNode) {
	if s.root == nil {
		s.root = node
		return
	}
	s.prev.right = node
	node.parent = s.prev
}

// fts3ExprParseFinish validates the completed level and attaches legacy NOT branches.
func fts3ExprParseFinish(ctx *fts3ParseCtx, s *fts3ParseState) (*fts3ExprNode, error) {
	if s.root != nil && s.isRequirePhrase {
		return nil, fts3ExprParseError()
	}
	if !ctx.enableParen && s.notBranch != nil {
		if s.root == nil {
			return nil, fts3ExprParseError()
		}
		iter := s.notBranch
		for iter.left != nil {
			iter = iter.left
		}
		iter.left = s.root
		s.root.parent = iter
		s.root = s.notBranch
	}
	return s.root, nil
}

// fts3KeywordSpec is one FTS3 operator keyword recognized by getNextNode.
type fts3KeywordSpec struct {
	text      string
	parenOnly bool
	eType     int
}

// fts3Keywords is C's keyword order, which decides prefix matches.
var fts3Keywords = []fts3KeywordSpec{
	{"OR", false, fts3QueryOr},
	{"AND", true, fts3QueryAnd},
	{"NOT", true, fts3QueryNot},
	{"NEAR", false, fts3QueryNear},
}

// fts3GetNextNode reads the next node of the expression (getNextNode). The
// position is an absolute offset into the expression.
func fts3GetNextNode(ctx *fts3ParseCtx, base int) (*fts3ExprNode, int, bool, error) {
	ctx.isNot = false
	expr := ctx.expr
	skip := base
	for skip < len(expr) && fts3isspace(expr[skip]) {
		skip++
	}
	if skip >= len(expr) {
		return nil, 0, false, nil
	}
	z := expr[skip:]
	if node, consumed, ok := fts3GetNextKeyword(ctx, z, skip, base); ok {
		return node, consumed, false, nil
	}
	if z[0] == '"' {
		node, consumed, err := fts3GetNextQuoted(ctx, z, skip, base)
		return node, consumed, false, err
	}
	if ctx.enableParen && z[0] == '(' {
		node, consumed, err := fts3GetNextParen(ctx, skip, base)
		return node, consumed, false, err
	}
	if ctx.enableParen && z[0] == ')' {
		ctx.nest--
		return nil, skip + 1 - base, true, nil
	}
	node, consumed, err := fts3GetNextRegularToken(ctx, z, skip, base)
	return node, consumed, false, err
}

// fts3GetNextKeyword matches an operator keyword at the current position.
func fts3GetNextKeyword(ctx *fts3ParseCtx, z string, skip, base int) (*fts3ExprNode, int, bool) {
	for _, kw := range fts3Keywords {
		if kw.parenOnly && !ctx.enableParen {
			continue
		}
		if !strings.HasPrefix(z, kw.text) {
			continue
		}
		nKey := len(kw.text)
		nNear := 10 // SQLITE_FTS3_DEFAULT_NEAR_PARAM
		if kw.eType == fts3QueryNear {
			nNear, nKey = fts3NearParam(z, nKey)
		}
		if !fts3KeywordBoundaryOK(z, nKey) {
			continue
		}
		return &fts3ExprNode{eType: kw.eType, nNear: nNear}, skip + nKey - base, true
	}
	return nil, 0, false
}

// fts3NearParam parses NEAR's optional /N parameter.
func fts3NearParam(z string, nKey int) (int, int) {
	const defaultNear = 10
	if len(z) > nKey+1 && z[nKey] == '/' && z[nKey+1] >= '0' && z[nKey+1] <= '9' {
		digits := nKey + 1
		for digits < len(z) && z[digits] >= '0' && z[digits] <= '9' {
			digits++
		}
		if v, err := strconv.Atoi(z[nKey+1 : digits]); err == nil {
			return v, digits
		}
	}
	return defaultNear, nKey
}

// fts3KeywordBoundaryOK checks the delimiter after a matched keyword.
func fts3KeywordBoundaryOK(z string, nKey int) bool {
	if nKey >= len(z) {
		return true
	}
	cNext := z[nKey]
	return fts3isspace(cNext) || cNext == '"' || cNext == '(' || cNext == ')'
}

// fts3GetNextQuoted reads a double-quoted phrase node.
func fts3GetNextQuoted(ctx *fts3ParseCtx, z string, skip, base int) (*fts3ExprNode, int, error) {
	end := strings.IndexByte(z[1:], '"')
	if end < 0 {
		return nil, 0, fts3ExprParseError()
	}
	node, err := fts3GetNextString(ctx, skip+1, skip+1+end)
	if err != nil {
		return nil, 0, err
	}
	return node, skip + end + 2 - base, nil
}

// fts3GetNextParen parses a parenthesized subexpression.
func fts3GetNextParen(ctx *fts3ParseCtx, skip, base int) (*fts3ExprNode, int, error) {
	ctx.nest++
	if ctx.nest > 1000 {
		return nil, 0, fts3ExprParseError()
	}
	node, consumed, err := fts3ExprParse(ctx, skip+1)
	if err != nil {
		return nil, 0, err
	}
	return node, skip + 1 + consumed - base, nil
}

// fts3GetNextRegularToken reads a bare token with an optional column prefix.
func fts3GetNextRegularToken(ctx *fts3ParseCtx, z string, skip, base int) (*fts3ExprNode, int, error) {
	iCol := ctx.defaultCol
	pos := skip
	for ii, col := range ctx.columns {
		if len(z) > len(col) && z[len(col)] == ':' && strings.EqualFold(z[:len(col)], col) {
			iCol = ii
			pos = skip + len(col) + 1
			break
		}
	}
	node, consumed, err := fts3GetNextToken(ctx, iCol, pos)
	if err != nil {
		return nil, 0, err
	}
	return node, consumed - base, nil
}

// fts3GetNextToken reads one token at the given position and builds the
// phrase node for it (getNextToken). The position is an absolute offset into
// the expression; the returned offset is the end of the token.
func fts3GetNextToken(ctx *fts3ParseCtx, iCol, pos int) (*fts3ExprNode, int, error) {
	expr := ctx.expr
	tok, ok, stop := fts3NextToken(ctx, pos)
	if !ok {
		return nil, stop, nil
	}
	// The tokenizer must not have swallowed a quote or a bracket.
	end := tok.End
	if barred := findBarredChar(expr[tok.Start:end], ctx.enableParen); barred >= 0 {
		end = tok.Start + barred
	}
	return fts3BuildPhraseNode(ctx, iCol, tok, end)
}

// fts3NextToken advances to the first token at or after pos. ok=false returns
// the offset to consume instead: either a barred delimiter (quote/paren) before
// the next token, or the end of the input when none remains.
func fts3NextToken(ctx *fts3ParseCtx, pos int) (tok OffsetToken, ok bool, stop int) {
	expr := ctx.expr
	for ctx.tokIdx < len(ctx.allTokens) && ctx.allTokens[ctx.tokIdx].Start < pos {
		ctx.tokIdx++
	}
	if ctx.tokIdx >= len(ctx.allTokens) {
		if barred := findBarredChar(expr[pos:], ctx.enableParen); barred >= 0 {
			return tok, false, pos + barred
		}
		return tok, false, len(expr)
	}
	tok = ctx.allTokens[ctx.tokIdx]
	// SQLite retries tokenization on input truncated at the first quote or
	// parenthesis: consume only the prefix and leave the token for the next
	// parser segment.
	if barred := findBarredChar(expr[pos:tok.Start], ctx.enableParen); barred >= 0 {
		return tok, false, pos + barred
	}
	ctx.tokIdx++
	return tok, true, 0
}

// fts3BuildPhraseNode builds the phrase node for a token, applying a trailing
// '*' prefix marker and the '-' / '^' term modifiers.
func fts3BuildPhraseNode(ctx *fts3ParseCtx, iCol int, tok OffsetToken, end int) (*fts3ExprNode, int, error) {
	expr := ctx.expr
	phrase := &fts3Phrase{column: iCol}
	// The phrase text is the tokenizer's (case-folded) term (C's aToken[i].z):
	// a demoted keyword renders lowercased ("NEAR//" -> "near", fts3expr.test
	// 3.14). Only a delimiter-truncated token falls back to the raw slice.
	tokenText := tok.Term
	if end != tok.End {
		tokenText = expr[tok.Start:end]
	}
	phrase.tokens = append(phrase.tokens, fts3PhraseToken{text: tokenText})
	if end < len(expr) && expr[end] == '*' {
		phrase.tokens[0].isPrefix = true
		end++
	}
	start := tok.Start
	for {
		if !ctx.enableParen && start > 0 && expr[start-1] == '-' {
			ctx.isNot = true
			start--
			continue
		}
		if ctx.bFts4 && start > 0 && expr[start-1] == '^' {
			phrase.tokens[0].bFirst = true
			start--
			continue
		}
		break
	}
	return &fts3ExprNode{eType: fts3QueryPhrase, phrase: phrase}, end, nil
}

// fts3GetNextString builds a phrase node from a quoted string (getNextString).
// The range is the content of the quotes, as absolute offsets.
func fts3GetNextString(ctx *fts3ParseCtx, start, end int) (*fts3ExprNode, error) {
	phrase := &fts3Phrase{column: ctx.defaultCol}
	for ctx.tokIdx < len(ctx.allTokens) {
		tok := ctx.allTokens[ctx.tokIdx]
		if tok.Start >= end {
			break
		}
		ctx.tokIdx++
		if tok.Start < start {
			continue
		}
		tokEnd := tok.End
		if tokEnd > end {
			tokEnd = end
		}
		// The phrase text is the TOKENIZER's term (case-folded — the C
		// phrase stores aToken[i].z from the tokenizer, so a demoted
		// keyword renders lowercased: "(two NEAR// three)" renders
		// "{AND two near}", fts3expr.test 3.14), not the raw input slice.
		text := tok.Term
		if tokEnd != tok.End {
			text = ctx.expr[tok.Start:tokEnd]
		}
		phrase.tokens = append(phrase.tokens, fts3PhraseToken{
			text:     text,
			isPrefix: tokEnd < end && ctx.expr[tokEnd] == '*',
			bFirst:   tok.Start > 0 && ctx.expr[tok.Start-1] == '^',
		})
	}
	return &fts3ExprNode{eType: fts3QueryPhrase, phrase: phrase}, nil
}

// fts3OpPrecedence returns the precedence of a binary operator: lower values
// group more tightly (opPrecedence).
func fts3OpPrecedence(ctx *fts3ParseCtx, node *fts3ExprNode) int {
	if ctx.enableParen {
		return node.eType
	}
	switch node.eType {
	case fts3QueryNear:
		return 1
	case fts3QueryOr:
		return 2
	}
	return 3
}

// fts3InsertBinaryOperator inserts a binary operator into the tree, honouring
// the operator precedence (insertBinaryOperator).
func fts3InsertBinaryOperator(ctx *fts3ParseCtx, head **fts3ExprNode, prev, new *fts3ExprNode) {
	split := prev
	for split.parent != nil && fts3OpPrecedence(ctx, split.parent) <= fts3OpPrecedence(ctx, new) {
		split = split.parent
	}
	if split.parent != nil {
		split.parent.right = new
		new.parent = split.parent
	} else {
		*head = new
	}
	new.left = split
	split.parent = new
}

// fts3ExprCheckDepth reports an error when the tree is deeper than the limit
// (fts3ExprCheckDepth).
func fts3ExprCheckDepth(node *fts3ExprNode, maxDepth int) error {
	if node == nil {
		return nil
	}
	if maxDepth < 0 {
		return &fts3ExprError{msg: "FTS expression tree is too large"}
	}
	if err := fts3ExprCheckDepth(node.left, maxDepth-1); err != nil {
		return err
	}
	return fts3ExprCheckDepth(node.right, maxDepth-1)
}

// fts3ExprBalance transforms the tree into an equivalent but more balanced
// form, in place (fts3ExprBalance).
func fts3ExprBalance(root *fts3ExprNode, maxDepth int) (*fts3ExprNode, error) {
	if maxDepth == 0 {
		return nil, &fts3ExprError{msg: "FTS expression tree is too large"}
	}
	switch root.eType {
	case fts3QueryAnd, fts3QueryOr:
		return fts3ExprBalanceBranch(root, root.eType, maxDepth)
	case fts3QueryNot:
		return fts3ExprBalanceNot(root, maxDepth)
	default:
		return root, nil
	}
}

// fts3ExprBalanceBranch rebuilds an AND/OR tree by pairing leaves by level.
func fts3ExprBalanceBranch(root *fts3ExprNode, eType, maxDepth int) (*fts3ExprNode, error) {
	leaves := make([]*fts3ExprNode, maxDepth)
	p := fts3ExprBalanceLeftLeaf(root, eType)
	for {
		parent := p.parent
		p.parent = nil
		if parent != nil {
			parent.left = nil
		}
		balanced, err := fts3ExprBalance(p, maxDepth-1)
		if err != nil {
			return nil, err
		}
		p, err = fts3ExprBalancePairLeaves(leaves, eType, balanced, maxDepth)
		if err != nil {
			return nil, err
		}
		if parent == nil {
			break
		}
		p = fts3ExprBalanceLeftLeaf(parent.right, eType)
		fts3ExprBalanceDetachParent(parent)
	}
	return fts3ExprBalanceRebuild(leaves, eType), nil
}

// fts3ExprBalanceLeftLeaf descends to the left-most leaf of an operator tree.
func fts3ExprBalanceLeftLeaf(p *fts3ExprNode, eType int) *fts3ExprNode {
	for p.eType == eType {
		p = p.left
	}
	return p
}

// fts3ExprBalancePairLeaves inserts a balanced subtree into the level list.
func fts3ExprBalancePairLeaves(leaves []*fts3ExprNode, eType int, p *fts3ExprNode, maxDepth int) (*fts3ExprNode, error) {
	for level := 0; p != nil && level < maxDepth; level++ {
		if leaves[level] == nil {
			leaves[level] = p
			return nil, nil
		}
		free := &fts3ExprNode{eType: eType}
		free.left = leaves[level]
		free.right = p
		free.left.parent = free
		free.right.parent = free
		p = free
		leaves[level] = nil
	}
	if p != nil {
		return nil, &fts3ExprError{msg: "FTS expression tree is too large"}
	}
	return nil, nil
}

// fts3ExprBalanceDetachParent removes a consumed parent from the old tree.
func fts3ExprBalanceDetachParent(parent *fts3ExprNode) {
	parent.right.parent = parent.parent
	if parent.parent != nil {
		parent.parent.left = parent.right
	}
	parent.parent = nil
}

// fts3ExprBalanceRebuild assembles the final tree from the level list.
func fts3ExprBalanceRebuild(leaves []*fts3ExprNode, eType int) *fts3ExprNode {
	var result *fts3ExprNode
	for _, leaf := range leaves {
		if leaf == nil {
			continue
		}
		if result == nil {
			result = leaf
			result.parent = nil
			continue
		}
		free := &fts3ExprNode{eType: eType}
		free.right = result
		free.left = leaf
		free.left.parent = free
		free.right.parent = free
		result = free
		result.parent = nil
	}
	return result
}

// fts3ExprBalanceNot rebalances the two operands of a NOT node.
func fts3ExprBalanceNot(root *fts3ExprNode, maxDepth int) (*fts3ExprNode, error) {
	left, right := root.left, root.right
	root.left, root.right = nil, nil
	left.parent, right.parent = nil, nil
	var err error
	left, err = fts3ExprBalance(left, maxDepth-1)
	if err == nil {
		right, err = fts3ExprBalance(right, maxDepth-1)
	}
	if err != nil {
		return nil, err
	}
	root.left = left
	left.parent = root
	root.right = right
	right.parent = root
	return root, nil
}

// fts3ExprBinary renders a binary operator node: "<OP> {<left>} {<right>}".
func fts3ExprBinary(op string, node *fts3ExprNode) string {
	return op + " {" + fts3ExprToString(node.left) + "} {" + fts3ExprToString(node.right) + "}"
}

// fts3ExprToString renders a parsed expression the way SQLite's exprToString
// does: a phrase as "PHRASE <column> 0 <token>...", a binary operator as
// "<OP> {<left>} {<right>}".
func fts3ExprToString(node *fts3ExprNode) string {
	if node == nil {
		return ""
	}
	switch node.eType {
	case fts3QueryPhrase:
		var b strings.Builder
		b.WriteString("PHRASE ")
		b.WriteString(strconv.Itoa(node.phrase.column))
		b.WriteString(" 0")
		for _, tok := range node.phrase.tokens {
			b.WriteString(" ")
			b.WriteString(tok.text)
			if tok.isPrefix {
				b.WriteString("+")
			}
		}
		return b.String()
	case fts3QueryNear:
		return fts3ExprBinary("NEAR/"+strconv.Itoa(node.nNear), node)
	case fts3QueryNot:
		return fts3ExprBinary("NOT", node)
	case fts3QueryAnd:
		return fts3ExprBinary("AND", node)
	case fts3QueryOr:
		return fts3ExprBinary("OR", node)
	}
	return ""
}
