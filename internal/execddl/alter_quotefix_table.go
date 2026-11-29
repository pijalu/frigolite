package execddl

import (
	"strings"

	"github.com/pijalu/frigolite/internal/parse"
	"github.com/pijalu/frigolite/internal/sql"
)

// renameTableSQLPreamble resolves the shared rename ranges and the CREATE
// TABLE shape. done=true means the caller must return result/err directly:
// an error, a non-single/non-CREATE statement, or a different table name whose
// ordinary rename ranges already settle the rewrite.
func renameTableSQLPreamble(source, oldName, newName, tableName, objectName, quotedName string) (ranges []RenameRange, result string, done bool, err error) {
	ctx := &RenameContext{OldName: oldName, NewName: newName, QuotedNew: quotedName, TableName: tableName}
	ranges, err = FindRenameTokens(source, ctx)
	if err != nil {
		return nil, "", true, err
	}
	statements, err := parse.ParseSQL(source)
	if err != nil || len(statements) != 1 {
		return nil, "", true, err
	}
	create, ok := statements[0].(*sql.CreateTableStmt)
	if !ok {
		return nil, "", true, nil
	}
	ranges = append(ranges, findForeignKeyColumnRanges(source, tableName, oldName)...)
	if !strings.EqualFold(create.Name, objectName) {
		return nil, ApplyRenames(source, ranges, quotedName), true, nil
	}
	return ranges, "", false, nil
}

// renameTableDefinitionToken locates the token starting the requested column
// definition. Depth 1 commas separate definitions; the first definition
// starts just after the opening parenthesis.
func renameTableDefinitionToken(tokens []sql.Token, column int) int {
	depth, columnIndex := 0, 0
	inDefinitions := false
	target := -1
	for i, token := range tokens {
		switch token.Type {
		case sql.TokenLParen:
			depth, inDefinitions, target = renameTableParenEnter(tokens, i, depth, inDefinitions, target)
		case sql.TokenRParen:
			depth, inDefinitions = renameTableParenLeave(depth, inDefinitions)
		case sql.TokenComma:
			if inDefinitions && depth == 1 {
				columnIndex, target = renameTableCommaTarget(tokens, i, columnIndex, column, target)
			}
		}
	}
	return target
}

// renameTableParenEnter opens a definition list at depth 1 and points the
// target at its first token.
func renameTableParenEnter(tokens []sql.Token, i, depth int, inDefinitions bool, target int) (int, bool, int) {
	depth++
	if depth == 1 {
		inDefinitions = true
		if i+1 < len(tokens) {
			target = i + 1
		}
	}
	return depth, inDefinitions, target
}

// renameTableParenLeave closes the definition list when depth returns to 0.
func renameTableParenLeave(depth int, inDefinitions bool) (int, bool) {
	depth--
	if depth == 0 {
		inDefinitions = false
	}
	return depth, inDefinitions
}

// renameTableCommaTarget advances the definition index and points the target
// at the token after the separator when the requested column is reached.
func renameTableCommaTarget(tokens []sql.Token, i, columnIndex, column, target int) (int, int) {
	columnIndex++
	if columnIndex == column && i+1 < len(tokens) {
		target = i + 1
	}
	return columnIndex, target
}
