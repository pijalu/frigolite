package execddl

import (
	"strings"

	"github.com/pijalu/frigolite/internal/sql"
)

// renameSourceTokens tokenizes a CREATE TABLE source for the rename range
// scan. EOF and error tokens terminate the scan, matching the original walk.
func renameSourceTokens(source string) []sql.Token {
	tokenizer := sql.NewTokenizer(source)
	var tokens []sql.Token
	for {
		token := tokenizer.Next()
		if token.Type == sql.TokenEOF || token.Type == sql.TokenError {
			break
		}
		tokens = append(tokens, token)
	}
	return tokens
}

// isConstraintColumnListStart reports whether token i begins a constraint
// whose following parentheses hold column names: UNIQUE, PRIMARY KEY or
// FOREIGN KEY.
func isConstraintColumnListStart(tokens []sql.Token, i int) bool {
	if strings.EqualFold(tokens[i].Value, "UNIQUE") {
		return true
	}
	if !strings.EqualFold(tokens[i].Value, "PRIMARY") && !strings.EqualFold(tokens[i].Value, "FOREIGN") {
		return false
	}
	return i+1 < len(tokens) && strings.EqualFold(tokens[i+1].Value, "KEY")
}

// constraintColumnListOpen finds the opening parenthesis of the column list
// following a UNIQUE/PRIMARY KEY/FOREIGN KEY token. -1 means the scan met a
// comma, a closing parenthesis or the end of the token stream first.
func constraintColumnListOpen(tokens []sql.Token, i int) int {
	open := i + 1
	if strings.EqualFold(tokens[i].Value, "PRIMARY") || strings.EqualFold(tokens[i].Value, "FOREIGN") {
		open = i + 2
	}
	for open < len(tokens) && tokens[open].Type != sql.TokenLParen && tokens[open].Type != sql.TokenComma && tokens[open].Type != sql.TokenRParen {
		open++
	}
	if open >= len(tokens) || tokens[open].Type != sql.TokenLParen {
		return -1
	}
	return open
}

// appendConstraintColumnRangesInParens walks the constraint's parenthesized
// column list and appends rename ranges for depth-1 tokens matching the old
// name. Nested parentheses are skipped, as in the original scan.
func appendConstraintColumnRangesInParens(source string, tokens []sql.Token, open int, ctx *RenameContext, ranges []RenameRange) []RenameRange {
	depth := 1
	for j := open + 1; j < len(tokens) && depth > 0; j++ {
		switch tokens[j].Type {
		case sql.TokenLParen:
			depth++
		case sql.TokenRParen:
			depth--
		default:
			if depth == 1 && (tokens[j].Type == sql.TokenIdentifier || tokens[j].Type == sql.TokenString) && strings.EqualFold(tokens[j].Value, ctx.OldName) {
				ranges = append(ranges, RenameRange{Start: tokens[j].Pos, End: renameTokenEnd(source, tokens[j])})
			}
		}
	}
	return ranges
}

// renameDefinitionStart returns the first opening parenthesis, which begins
// the CREATE TABLE definition list. -1 means no list was found.
func renameDefinitionStart(tokens []sql.Token) int {
	for i, token := range tokens {
		if token.Type == sql.TokenLParen {
			return i
		}
	}
	return -1
}

// renameDefinitionSpan walks one top-level definition. next is the token
// after a separating comma; done=true means the closing parenthesis or the
// end of the token stream terminated the scan.
func renameDefinitionSpan(tokens []sql.Token, start int) (next int, done bool) {
	depth := 1
	i := start
	for i < len(tokens) && depth > 0 {
		switch tokens[i].Type {
		case sql.TokenLParen:
			depth++
		case sql.TokenRParen:
			depth--
		case sql.TokenComma:
			if depth == 1 {
				return i + 1, false
			}
		}
		if depth > 0 {
			i++
		}
	}
	return i, true
}

// appendRenameRangeForToken appends the rename range when the token at index
// is an identifier or string matching the old column name.
func appendRenameRangeForToken(source string, tokens []sql.Token, index int, ctx *RenameContext, ranges []RenameRange) []RenameRange {
	if index >= len(tokens) {
		return ranges
	}
	token := tokens[index]
	if (token.Type != sql.TokenIdentifier && token.Type != sql.TokenString) || !strings.EqualFold(token.Value, ctx.OldName) {
		return ranges
	}
	return append(ranges, RenameRange{Start: token.Pos, End: renameTokenEnd(source, token)})
}
