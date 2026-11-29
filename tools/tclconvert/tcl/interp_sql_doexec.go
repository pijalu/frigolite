package tcl

import "strings"

// doExecSQLComparePrefix detects a runtime-comparison expectation before word
// substitution so the inner query is not run offline and its stale TCL result
// never becomes the expectation.
func (i *Interp) doExecSQLComparePrefix(rawWords []rawWord, localVars map[string]string) ([]rawWord, string, bool) {
	wordList := rawWords[1:]
	if len(wordList) < 3 {
		return wordList, "", false
	}
	aux, ok := i.runtimeCompareSQL(wordList[len(wordList)-1], localVars)
	if !ok {
		return wordList, "", false
	}
	return wordList[:len(wordList)-1], aux, true
}

// doExecSQLHeader consumes the optional -db flag and the name/SQL words,
// returning the word indices the expectation switch needs. ok=false means the
// command had no name word and emits no statement.
func doExecSQLHeader(words []string) (database, name, sql string, idx, sqlRawIdx int, ok bool) {
	idx = 0
	if idx+1 < len(words) && words[idx] == "-db" {
		database = words[idx+1]
		idx += 2
	}
	if idx >= len(words) {
		return "", "", "", 0, 0, false
	}
	name = words[idx]
	idx++
	sqlRawIdx = idx
	if idx < len(words) {
		sql = words[idx]
		idx++
	}
	return database, name, sql, idx, sqlRawIdx, true
}

// doExecSQLExpectation resolves the expected value for the statement. A query
// comparison uses "ok" plus the auxiliary SQL; a non-query comparison keeps
// the TCL substitution value and drops the compare flag. A dynamic variable
// expectation is deferred to run time via ExpectedExpr.
func (i *Interp) doExecSQLExpectation(rawWords []rawWord, words []string, idx, sqlRawIdx int, sql string, compare bool, auxSQL string, localVars map[string]string) (expected, expectedExpr string, compareOut bool) {
	compareOut = compare
	switch {
	case compare && isQueryStmt(lastStatement(sql)):
		expected = "ok"
	case compare:
		expected, _ = i.evalWord(rawWords[len(rawWords)-1], localVars)
		compareOut = false
	case idx < len(words):
		expected = words[idx]
		if name, ok := runtimeVarRef(strings.TrimSpace(rawWords[idx+1].Text)); ok && i.dynamicVars[name] {
			expectedExpr = "$" + name
			expected = ""
		} else {
			expected = stripRuntimeValues(expected)
		}
	}
	return expected, expectedExpr, compareOut
}

// doExecSQLBindParams binds named parameters for a braced or bracketed SQL
// word. Brackets stay verbatim so JSON arrays are preserved.
func (i *Interp) doExecSQLBindParams(rawWords []rawWord, sqlRawIdx int, sql string, localVars map[string]string) string {
	if sqlRawIdx+1 >= len(rawWords) || sql == "" {
		return sql
	}
	w := rawWords[sqlRawIdx+1]
	if w.Braced || strings.HasPrefix(strings.TrimSpace(w.Text), "[") {
		return i.bindSQLParams(sql, localVars)
	}
	return sql
}

// doExecSQLStmtType classifies the statement for the harness. Tcl's {{}} is a
// one-element list containing empty text, distinct from {} (empty result), so
// it gets its own type instead of being flattened to the empty JSON string.
func doExecSQLStmtType(sql string, rawWords []rawWord, compare bool, auxSQL string) (stmtType, aux string) {
	sqlType := "exec"
	if isQueryStmt(lastStatement(sql)) {
		sqlType = "query"
	}
	if sqlType == "query" && len(rawWords) > 1 && rawWords[len(rawWords)-1].Braced && rawWords[len(rawWords)-1].Text == "{}" {
		sqlType = "emptytext"
	}
	if compare && sqlType == "query" {
		return "compare_query", auxSQL
	}
	return sqlType, ""
}

// appendExecSQLStmt appends the statement while scoping curTest to this
// command. Leaving it set split e_expr's parameter_test trio and left the
// prepared statement open, blocking later writes.
func (i *Interp) appendExecSQLStmt(name, database, stmtType, sql, expected, expectedExpr, aux string) {
	previous := i.curTest
	i.curTest = name
	i.stmts = append(i.stmts, Stmt{
		Type:         stmtType,
		SQL:          sql,
		Expected:     expected,
		ExpectedExpr: expectedExpr,
		AuxSQL:       aux,
		TestName:     name,
		Database:     database,
		SearchCount:  i.searchCountLabeled,
		SearchStyle:  i.searchCountStyle(),
	})
	i.curTest = previous
}
