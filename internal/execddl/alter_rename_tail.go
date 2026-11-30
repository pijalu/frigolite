// ALTER TABLE RENAME operations: table rename, column rename, and the
// per-schema rewrites (views, triggers, indexes, foreign keys, sequences).
package execddl

import (
	"regexp"
	"strings"

	"github.com/pijalu/frigolite/internal/schema"
	"github.com/pijalu/frigolite/internal/sql"
)

func (e *DDLExecutor) renameUpdateRelatedEntriesInSchema(schemaMgr *schema.Manager, ownerSchema, targetSchema, oldName, newName, quotedNew string, ctx *RenameContext) {
	entries, err := schemaMgr.GetEntries("")
	if err != nil {
		return
	}
	for _, entry := range entries {
		// Auto-generated indexes (sqlite_autoindex_*) store no SQL; they must
		// still be processed when their table is renamed (the autoindex name
		// follows the table: auth3-3.0 TempTable→DoNotRead renames
		// sqlite_autoindex_TempTable_1 to sqlite_autoindex_DoNotRead_1).
		if entry.SQL == "" && !strings.HasPrefix(entry.Name, "sqlite_autoindex_") {
			continue
		}
		if !entryReferencesTable(entry, oldName) {
			continue
		}
		if !e.entryRenameAllowed(schemaMgr, ownerSchema, targetSchema, entry, oldName, newName) {
			continue
		}
		if e.entrySQLRenamed(schemaMgr, entry, oldName, newName, quotedNew, ctx) {
			delete(e.ctx.ColCache(), entry.Name)
			e.ctx.DeleteTcCacheTable(entry.Name)
		}
	}
}

// entryReferencesTable reports whether an entry's SQL or TblName references the
// old table name. TblName is compared against the unqualified old name (SQLite
// stores tbl_name without a schema prefix, alterlegacy-11.x).
func entryReferencesTable(entry *schema.Entry, oldName string) bool {
	baseOld := baseTableName(oldName)
	return strings.Contains(entry.SQL, oldName) ||
		strings.Contains(strings.ToUpper(entry.SQL), strings.ToUpper(oldName)) ||
		strings.EqualFold(entry.TblName, baseOld)
}

// baseTableName strips a schema prefix ("aux.t1" → "t1").
func baseTableName(name string) string {
	if dotIdx := strings.LastIndex(name, "."); dotIdx >= 0 {
		return name[dotIdx+1:]
	}
	return name
}

// entryRenameAllowed applies per-type rename rules (TblName updates, legacy
// mode skips) and reports whether the entry's SQL should be rewritten.
func (e *DDLExecutor) entryRenameAllowed(schemaMgr *schema.Manager, ownerSchema, targetSchema string, entry *schema.Entry, oldName, newName string) bool {
	switch entry.Type {
	case schema.TypeView:
		return !e.ctx.LegacyAlterTable()
	case schema.TypeTrigger:
		return e.triggerEntryRenameAllowed(schemaMgr, ownerSchema, targetSchema, entry, oldName, newName)
	case schema.TypeIndex:
		return e.indexEntryRenameAllowed(schemaMgr, entry, oldName, newName)
	case schema.TypeTable:
		return !(e.ctx.LegacyAlterTable() && !e.ctx.ForeignKeys())
	default:
		return false
	}
}

// triggerEntryRenameAllowed retargets a trigger whose TblName is the renamed
// table and reports whether its SQL should be rewritten. In legacy mode the
// ON-table token is still rewritten (quoted) before skipping the rewrite.
func (e *DDLExecutor) triggerEntryRenameAllowed(schemaMgr *schema.Manager, ownerSchema, targetSchema string, entry *schema.Entry, oldName, newName string) bool {
	if strings.EqualFold(ownerSchema, "temp") && !strings.EqualFold(triggerTargetSchema(entry.SQL), targetSchema) {
		return false
	}
	legacy := e.ctx.LegacyAlterTable()
	onRenamedTable := strings.EqualFold(entry.TblName, baseTableName(oldName))
	if onRenamedTable {
		entry.TblName = newName
		// alter.c renameTableFunc finds the trigger's own ON-table token in
		// BOTH legacy and modern modes — only the body walk is gated on
		// isLegacy — and renameEditSql's bQuote=1 substitutes the double-
		// quoted new name. So `ALTER TABLE t1 RENAME TO t11` under
		// legacy_alter_table=1 rewrites the stored SQL's ON clause to
		// ON "t11" while leaving the body untouched (alterlegacy-4.2).
		if legacy {
			if newSQL := renameTriggerTargetToken(entry.SQL, oldName, newName); newSQL != entry.SQL {
				entry.SQL = newSQL
			}
		}
		_ = schemaMgr.RemoveEntryOfType(entry.Name, entry.Type)
		_ = schemaMgr.AddEntry(entry)
	}
	return !legacy
}
func triggerTargetSchema(sqlText string) string {
	re := regexp.MustCompile(`(?is)\bON\s+(?:((?:"[^"]*"|\[[^]]*\]|` + "`[^`]*`" + `|[A-Za-z_][A-Za-z0-9_$]*))\s*\.\s*)?`)
	match := re.FindStringSubmatch(sqlText)
	if len(match) < 2 || strings.TrimSpace(match[1]) == "" {
		return "main"
	}
	return dequoteSQLToken(strings.TrimSpace(match[1]))
}

// renameTriggerTargetToken rewrites the ON-table name of a trigger's stored
// CREATE TRIGGER SQL to the double-quoted new table name, leaving the trigger
// body byte-identical (alter.c legacy rename path). The ON clause sits between
// the trigger declaration and BEGIN; the parser does not carry token
// positions for the trigger's table, so the name is located textually.
func renameTriggerTargetToken(sqlText, oldName, newName string) string {
	beginIdx := indexSQLKeyword(sqlText, "BEGIN")
	head := sqlText
	if beginIdx >= 0 {
		head = sqlText[:beginIdx]
	}
	// Optional schema prefix, then the table token (quoted or bare).
	re := regexp.MustCompile(`(?is)\bON\s+(?:(?:"[^"]*"|\[[^]]*\]|` + "`[^`]*`" + `|[A-Za-z_][A-Za-z0-9_$]*)\s*\.\s*)?("[^"]*"|\[[^]]*\]|` + "`[^`]*`" + `|[A-Za-z_][A-Za-z0-9_$]*)`)
	loc := re.FindStringSubmatchIndex(head)
	if loc == nil || loc[2] < 0 {
		return sqlText
	}
	table := dequoteSQLToken(sqlText[loc[2]:loc[3]])
	if !strings.EqualFold(table, baseTableName(oldName)) {
		return sqlText
	}
	return sqlText[:loc[2]] + `"` + newName + `"` + sqlText[loc[3]:]
}

// indexSQLKeyword finds the first case-insensitive whole-word occurrence of
// the given keyword, or -1.
func indexSQLKeyword(sqlText, keyword string) int {
	re := regexp.MustCompile(`(?i)\b` + keyword + `\b`)
	loc := re.FindStringIndex(sqlText)
	if loc == nil {
		return -1
	}
	return loc[0]
}

// dequoteSQLToken removes surrounding double quotes, brackets, or backticks
// and undoes doubled inner quotes.
func dequoteSQLToken(tok string) string {
	if len(tok) >= 2 {
		switch {
		case tok[0] == '"' && tok[len(tok)-1] == '"':
			return strings.ReplaceAll(tok[1:len(tok)-1], `""`, `"`)
		case tok[0] == '[' && tok[len(tok)-1] == ']':
			return tok[1 : len(tok)-1]
		case tok[0] == '`' && tok[len(tok)-1] == '`':
			return strings.ReplaceAll(tok[1:len(tok)-1], "``", "`")
		}
	}
	return tok
}

// indexEntryRenameAllowed retargets an index whose TblName is the renamed
// table, renames auto-generated indexes with their table, and reports whether
// the index's SQL should be rewritten.
func (e *DDLExecutor) indexEntryRenameAllowed(schemaMgr *schema.Manager, entry *schema.Entry, oldName, newName string) bool {
	if strings.EqualFold(entry.TblName, baseTableName(oldName)) {
		entry.TblName = newName
	}
	// An auto-generated index (sqlite_autoindex_<table>_N) is renamed to
	// sqlite_autoindex_<newtable>_N when its table is renamed, matching
	// SQLite (auth3-3.0: ALTER TABLE TempTable RENAME TO DoNotRead makes
	// sqlite_autoindex_DoNotRead_1).
	if strings.HasPrefix(entry.Name, "sqlite_autoindex_") {
		if idx := strings.LastIndex(entry.Name, "_"); idx > len("sqlite_autoindex_") {
			e.renameAutoIndexEntry(schemaMgr, entry, oldName, newName, idx)
		}
	}
	return !e.ctx.LegacyAlterTable()
}

// renameAutoIndexEntry re-adds the autoindex under its new
// sqlite_autoindex_<newtable>_N name with its tbl_name updated to the
// renamed table. RemoveEntryOfType + AddEntry preserves the entry's type,
// root page and SQL; the rowid may shift (acceptable for autoindexes).
// AddEntry's error does not change the verdict: the caller reports the SQL
// rewritable whether the re-add succeeded or not.
func (e *DDLExecutor) renameAutoIndexEntry(schemaMgr *schema.Manager, entry *schema.Entry, oldName, newName string, idx int) {
	prefix := entry.Name[len("sqlite_autoindex_"):idx]
	if !strings.EqualFold(prefix, oldName) {
		return
	}
	newIndexName := "sqlite_autoindex_" + newName + entry.Name[idx:]
	if schemaMgr.RemoveEntryOfType(entry.Name, entry.Type) == nil {
		entry.Name = newIndexName
		entry.TblName = newName
		_ = schemaMgr.AddEntry(entry)
	}
}

// currentEntrySQL returns the sql text of one schema object as the FILE
// currently stores it, and pins it on the entry so the rest of the statement
// chains from the row text (see schema.Manager.StoredSQL). SQLite's ALTER TABLE
// SQL functions receive the `sql` column of the row they rewrite
// (alter.c: UPDATE sqlite_master SET sql = sqlite_rename_table(..., sql, ...)),
// so a rewrite always operates on the stored text — never on a text cached
// before a PRAGMA writable_schema edit (which leaves the parsed schema
// untouched but changes the row; pragma-3.20/3.23). Falls back to the cached
// text when the row cannot be read.
func currentEntrySQL(schemaMgr *schema.Manager, entry *schema.Entry) string {
	if schemaMgr == nil || entry == nil {
		return ""
	}
	stored, found, err := schemaMgr.StoredSQL(entry)
	if err != nil || !found {
		return entry.SQL
	}
	entry.SQL = stored
	return stored
}

// entrySQLRenamed rewrites one entry's SQL (token-level plus string-regex
// complement, with a string-only fallback) and persists the change.
func (e *DDLExecutor) entrySQLRenamed(schemaMgr *schema.Manager, entry *schema.Entry, oldName, newName, quotedNew string, ctx *RenameContext) bool {
	ranges, rErr := FindRenameTokens(entry.SQL, ctx)
	if rErr == nil && len(ranges) > 0 {
		newSQL := ApplyRenames(entry.SQL, ranges, quotedNew)
		if newSQL != entry.SQL && newSQL != "" {
			newSQL = replaceTableNameInSQL(newSQL, oldName, newName)
			if newSQL != entry.SQL {
				saveRenamedEntry(schemaMgr, entry, newSQL)
				return true
			}
		}
	}
	newSQL := replaceTableNameInSQL(entry.SQL, oldName, newName)
	if newSQL != entry.SQL && newSQL != "" {
		saveRenamedEntry(schemaMgr, entry, newSQL)
		return true
	}
	return false
}

func saveRenamedEntry(schemaMgr *schema.Manager, entry *schema.Entry, newSQL string) {
	entry.SQL = newSQL
	_ = schemaMgr.RemoveEntryOfType(entry.Name, entry.Type)
	_ = schemaMgr.AddEntry(entry)
}

// replaceTableNameInSQL replaces occurrences of oldName with the quoted new
// name in SQL text, using word-boundary matching; empty-IN operands,
// references to other schemas' tables, and occurrences inside quoted spans
// (string literals or quoted identifiers) are left untouched. Skipping quoted
// spans matters when newName CONTAINS oldName as an ASCII prefix (RENAME xyz
// TO "xyzሴabc"): the quote character ends the Go \b match (U+1234 is not an
// ASCII word character), so the bare-name pass would otherwise re-replace the
// old name INSIDE the already-substituted quoted new name and corrupt the
// stored schema SQL ("malformed database schema" on the next parse).
func replaceTableNameInSQL(sql, oldName, newName string) string {
	// Quote newName for SQL only when it needs it; a name containing a
	// double quote is stored doubled inside the identifier (SQLite stores
	// the literal characters and prints them via %w with embedded quotes
	// DOUBLED, e.g. ALTER t5 RENAME TO 'raisara "one"'''). The regexp below
	// therefore matches the SQL-text form first; otherwise fall back to the
	// doubled-quote form used by rtreesql-produced identifiers.
	quotedNew := sqlQuoteIdentifier(newName)
	quotedOld := regexp.QuoteMeta(sqlQuoteIdentifier(oldName))
	re := regexp.MustCompile(`(?i)` + quotedOld)
	if re.MatchString(sql) {
		return re.ReplaceAllString(sql, quotedNew)
	}
	quotedOldBare := regexp.QuoteMeta(oldName)
	re2 := regexp.MustCompile(`(?i)"` + quotedOldBare + `"`)
	if re2.MatchString(sql) {
		return re2.ReplaceAllString(sql, quotedNew)
	}
	// Single-quoted identifier form: SQLite accepts '...' as an identifier
	// in CREATE TABLE / REFERENCES positions, and stores it verbatim
	// (e_fkey-56.x: CREATE TABLE 'p 1 "parent one"'(...) renames the stored
	// SQL to CREATE TABLE "p"(...) — the replacement is the quoted new
	// name, renameEditSql bQuote=1 semantics).
	re3 := regexp.MustCompile(`(?i)'` + quotedOldBare + `'`)
	if re3.MatchString(sql) {
		return re3.ReplaceAllString(sql, quotedNew)
	}
	emptyInSpans := emptyINOperandSpans(sql)
	quotedSpans := quotedSpansOf(sql)
	re = regexp.MustCompile(`\b` + regexp.QuoteMeta(oldName) + `\b`)
	idxs := re.FindAllStringIndex(sql, -1)
	if len(idxs) == 0 {
		return sql
	}
	var b strings.Builder
	last := 0
	changed := false
	for _, idx := range idxs {
		if tableNameInEmptyIN(sql, idx[0], emptyInSpans) {
			continue
		}
		if otherSchemaQualifiedRef(sql, idx[0]) {
			continue
		}
		if inQuotedSpan(quotedSpans, idx[0]) {
			continue
		}
		b.WriteString(sql[last:idx[0]])
		b.WriteString(quotedNew)
		last = idx[1]
		changed = true
	}
	if !changed {
		return sql
	}
	b.WriteString(sql[last:])
	return b.String()
}

func tableNameInEmptyIN(sql string, pos int, emptyInSpans [][2]int) bool {
	for _, sp := range emptyInSpans {
		if pos >= sp[0] && pos < sp[1] {
			return true
		}
	}
	return false
}

// otherSchemaQualifiedRef reports whether a match is the tail of a
// schema-qualified name whose qualifier is not "main" (SQLite keeps
// "aux.t2"/"temp.t2" references untouched when renaming "main.t2").
func otherSchemaQualifiedRef(sql string, pos int) bool {
	if pos <= 0 {
		return false
	}
	p := pos - 1
	for p >= 0 && (sql[p] == ' ' || sql[p] == '\t') {
		p--
	}
	if p < 0 || sql[p] != '.' {
		return false
	}
	q := p - 1
	for q >= 0 && isIdentByte(sql[q]) {
		q--
	}
	qual := strings.ToUpper(sql[q+1 : p])
	return qual != "MAIN"
}

func createTableTypeQuoteOffsets(source string) map[int]bool {
	tokens := renameSourceTokens(source)
	open := renameDefinitionStart(tokens)
	if open < 0 {
		return nil
	}
	preserve := make(map[int]bool)
	start, depth := open+1, 1
	for i := open + 1; i < len(tokens); i++ {
		switch tokens[i].Type {
		case sql.TokenLParen:
			depth++
		case sql.TokenRParen:
			depth--
			if depth == 0 {
				preserveQuotedTypeIdents(tokens[start:i], preserve)
				return preserve
			}
		case sql.TokenComma:
			if depth == 1 {
				preserveQuotedTypeIdents(tokens[start:i], preserve)
				start = i + 1
			}
		}
	}
	return preserve
}

// preserveQuotedTypeIdents records quoted identifiers in a column definition
// before its constraint keywords. Tokens after a constraint start belong to
// the constraint, and nested parentheses are walked without preserving their
// inner quoted tokens.
func preserveQuotedTypeIdents(segment []sql.Token, preserve map[int]bool) {
	if len(segment) < 2 || tableConstraintKeyword(segment[0].Value) {
		return
	}
	localDepth := 0
	for _, tok := range segment[1:] {
		if localDepth == 0 && tableConstraintKeyword(tok.Value) {
			break
		}
		switch tok.Type {
		case sql.TokenLParen:
			localDepth++
		case sql.TokenRParen:
			localDepth--
		default:
			if tok.QuotedIdent {
				preserve[tok.Pos] = true
			}
		}
	}
}

func tableConstraintKeyword(value string) bool {
	switch strings.ToUpper(value) {
	case "CONSTRAINT", "PRIMARY", "NOT", "UNIQUE", "CHECK", "DEFAULT", "COLLATE", "REFERENCES", "GENERATED", "AS", "AUTOINCREMENT":
		return true
	default:
		return false
	}
}

// quoteFixSQLWithColumns rewrites double-quoted tokens that are not valid
// identifiers into single-quoted string literals, preserving genuine
// double-quoted identifiers (optionally restricted to the given column set).
func quoteFixSQLWithColumns(sqlStr string, colSet map[string]bool) string {
	var preserve map[int]bool
	if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(sqlStr)), "CREATE TABLE") {
		preserve = createTableTypeQuoteOffsets(sqlStr)
	}
	var b strings.Builder
	b.Grow(len(sqlStr))
	for i := 0; i < len(sqlStr); i++ {
		// Comments, string literals and non-double-quoted identifiers are
		// opaque: SQLite's quotefix walks parse tokens, so a double quote
		// inside a comment or literal must never be rewritten.
		if end, ok := sqlOpaqueSpanEnd(sqlStr, i); ok {
			b.WriteString(sqlStr[i:end])
			i = end - 1
			continue
		}
		if sqlStr[i] != '"' {
			b.WriteByte(sqlStr[i])
			continue
		}
		if preserve[i] {
			end := quotedTokenEnd(sqlStr, i)
			b.WriteString(sqlStr[i : end+1])
			i = end
			continue
		}
		end := quotedTokenEnd(sqlStr, i)
		if end >= len(sqlStr) {
			b.WriteString(sqlStr[i:])
			break
		}
		token, next := quoteFixToken(sqlStr, i, end, colSet)
		b.WriteString(token)
		i = next
	}
	return b.String()
}

// sqlOpaqueSpanEnd returns the exclusive end of an opaque span starting at i:
// a line comment, a block comment, a single-quoted string literal, or a
// backtick/bracket-quoted identifier. The bool is false when sqlStr[i] starts
// none of those, so callers keep their own token handling.
func sqlOpaqueSpanEnd(sqlStr string, i int) (int, bool) {
	switch sqlStr[i] {
	case '\'':
		return quotedSpanEndWith(sqlStr, i, '\''), true
	case '`':
		return quotedSpanEndWith(sqlStr, i, '`'), true
	case '[':
		if end := strings.IndexByte(sqlStr[i+1:], ']'); end >= 0 {
			return i + 1 + end + 1, true
		}
		return len(sqlStr), true
	}
	return sqlCommentSpanEnd(sqlStr, i)
}

// sqlCommentSpanEnd returns the exclusive end of the line or block comment
// starting at i. The bool is false when sqlStr[i] starts no comment.
func sqlCommentSpanEnd(sqlStr string, i int) (int, bool) {
	switch sqlStr[i] {
	case '-':
		if i+1 < len(sqlStr) && sqlStr[i+1] == '-' {
			if end := strings.IndexByte(sqlStr[i+2:], '\n'); end >= 0 {
				return i + 2 + end + 1, true
			}
			return len(sqlStr), true
		}
	case '/':
		if i+1 < len(sqlStr) && sqlStr[i+1] == '*' {
			if end := strings.Index(sqlStr[i+2:], "*/"); end >= 0 {
				return i + 2 + end + 2, true
			}
			return len(sqlStr), true
		}
	}
	return i, false
}

// quotedSpanEndWith returns the exclusive end of a <q>...<q> span whose
// opening quote is at i, honouring the doubled-quote escape.
func quotedSpanEndWith(sqlStr string, i int, q byte) int {
	end := i + 1
	for end < len(sqlStr) {
		if sqlStr[end] == q {
			if end+1 < len(sqlStr) && sqlStr[end+1] == q {
				end += 2
				continue
			}
			return end + 1
		}
		end++
	}
	return len(sqlStr)
}

// quotedTokenEnd finds the closing double quote starting at i, treating "" as
// an escaped quote.
func quotedTokenEnd(sqlStr string, i int) int {
	end := i + 1
	for end < len(sqlStr) {
		if sqlStr[end] == '"' {
			if end+1 < len(sqlStr) && sqlStr[end+1] == '"' {
				end += 2
				continue
			}
			break
		}
		end++
	}
	return end
}

// quoteFixToken renders the replacement for a double-quoted token at
// [i, end]: kept as an identifier when valid, rewritten as a string literal
// otherwise (with a space separator before an adjacent token).
func quoteFixToken(sqlStr string, i, end int, colSet map[string]bool) (string, int) {
	content := sqlStr[i+1 : end]
	content = strings.ReplaceAll(content, `""`, `"`)
	resolvedColumn := colSet != nil && colSet[strings.ToUpper(content)]
	if resolvedColumn || colSet == nil && isSQLIdentifier(content) {
		return sqlStr[i : end+1], end
	}
	var b strings.Builder
	b.WriteByte('\'')
	b.WriteString(strings.ReplaceAll(content, "'", "''"))
	b.WriteByte('\'')
	if end+1 < len(sqlStr) && (sqlStr[end+1] == '\'' || sqlStr[end+1] == '"') {
		b.WriteByte(' ')
	}
	return b.String(), end
}

// sqlQuoteIdentifier renders a name as a double-quoted SQL identifier with
// embedded quotes doubled (SQLite %w semantics).
func sqlQuoteIdentifier(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// quotedSpansOf returns the [start, end) byte offsets of every quoted span in
// sql: single-quoted string literals (” escape), double-quoted identifiers
// ("" escape), backtick-quoted and bracket-quoted identifiers. Callers use it
// to keep string-replacement passes out of quoted text (a bare old-name match
// inside a quoted identifier or literal must never be rewritten).
func quotedSpansOf(sql string) [][2]int {
	var spans [][2]int
	i := 0
	for i < len(sql) {
		switch c := sql[i]; {
		case c == '\'' || c == '"' || c == '`':
			// A doubled closing quote ("") is an escape, not the span end; an
			// unterminated literal swallows the rest of the text.
			end, closed := quotedSpanEnd(sql, i, c)
			if closed {
				spans = append(spans, [2]int{i, end})
			}
			i = end
		case c == '[':
			end, closed := bracketSpanEnd(sql, i)
			if closed {
				spans = append(spans, [2]int{i, end})
			}
			i = end
		default:
			i++
		}
	}
	return spans
}

// quotedSpanEnd scans a quote-delimited span whose opening quote sits at open
// and returns the offset just past the closing quote (treating a doubled
// close as an escaped quote). closed reports whether a closing quote was
// found; when it was not, end is len(sql).
func quotedSpanEnd(sql string, open int, close byte) (end int, closed bool) {
	j := open + 1
	for j < len(sql) {
		if sql[j] == close {
			if j+1 < len(sql) && sql[j+1] == close {
				j += 2
				continue
			}
			return j + 1, true
		}
		j++
	}
	return j, false
}

// bracketSpanEnd scans a [bracket-quoted] identifier whose opening bracket
// sits at open and returns the offset just past the closing bracket. closed
// reports whether the closing bracket was found; when it was not, end is
// len(sql).
func bracketSpanEnd(sql string, open int) (end int, closed bool) {
	j := open + 1
	for j < len(sql) && sql[j] != ']' {
		j++
	}
	if j < len(sql) {
		return j + 1, true
	}
	return j, false
}

// inQuotedSpan reports whether byte offset off falls inside one of the quoted
// spans produced by quotedSpansOf.
func inQuotedSpan(spans [][2]int, off int) bool {
	for _, s := range spans {
		if off >= s[0] && off < s[1] {
			return true
		}
	}
	return false
}
