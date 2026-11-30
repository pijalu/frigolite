// Package main implements the tcl2go tool.
//
// This file collects TCL variable/function metadata from parsed command
// trees (sqlite3 targets, set vars, incr-only vars, proc values).
package main

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/pijalu/frigolite/tools/tclconvert/tcl"
)

// (imports managed by goimports)

// sqlite3TargetOf returns the Go variable name when cmd opens a `sqlite3
// FILE VAR` connection, or "" otherwise. Dynamic targets ($con) hold
// connection NAMES (strings), not handles — they must stay plain string
// variables.
func sqlite3TargetOf(cmd []tcl.RawWord) string {
	if cmd[0].Text != "sqlite3" || len(cmd) < 2 {
		return ""
	}
	if strings.HasPrefix(cmd[1].Text, "$") {
		return ""
	}
	return tclVarToGo(cmd[1].Text)
}

// setSqlite3OpenTarget returns the Go variable name when cmd is the legacy
// `set VAR [sqlite3_open FILE]` form used by tableapi.test and similar C-API
// suites: its assignment target is also a database handle, despite the outer
// command being `set`.
func setSqlite3OpenTarget(cmd []tcl.RawWord) string {
	if cmd[0].Text != "set" || len(cmd) < 2 {
		return ""
	}
	for _, word := range cmd[1:] {
		if strings.Contains(strings.TrimSpace(word.Text), "sqlite3_open") {
			return tclVarToGo(cmd[1].Text)
		}
	}
	return ""
}

// collectSqlite3Targets recursively walks TCL commands and returns a set of
// variable names that are targets of sqlite3 commands (these are *frigolite.DB,
// not string, so must NOT be pre-declared as string).
func collectSqlite3Targets(cmds [][]tcl.RawWord) map[string]bool {
	result := make(map[string]bool)
	for _, cmd := range cmds {
		if len(cmd) == 0 {
			continue
		}
		if gv := sqlite3TargetOf(cmd); gv != "" {
			result[gv] = true
		}
		if gv := setSqlite3OpenTarget(cmd); gv != "" {
			result[gv] = true
		}
		collectSqlite3TargetsBodies(result, cmd)
	}
	return result
}

// collectSqlite3TargetsBodies recurses into braced sub-bodies of a command,
// merging any sqlite3 targets found.
func collectSqlite3TargetsBodies(result map[string]bool, cmd []tcl.RawWord) {
	for i := 1; i < len(cmd); i++ {
		if cmd[i].Braced && len(cmd[i].Text) > 10 {
			parsed := parseCommands(cmd[i].Text)
			if len(parsed) > 0 {
				for k, v := range collectSqlite3Targets(parsed) {
					result[k] = v
				}
			}
		}
	}
}

// collectSetVars recursively walks TCL commands and collects all variable
// names that are assigned via set, incr, foreach, or for-init commands.
func collectSetVars(cmds [][]tcl.RawWord) []string {
	c := &varCollector{}
	c.collect(cmds)
	return c.names
}

// collectDeferredPrepareVars finds statement handles that TCL prepares but
// does not step before an intervening SQL command. The legacy runtime helper
// must not step these at prepare time: sqlite3_prepare alone holds no read
// transaction, so DDL between prepare and step is legal (schema.test 1.3).
func collectDeferredPrepareVars(cmds [][]tcl.RawWord) map[string]bool {
	result := make(map[string]bool)
	for i, cmd := range cmds {
		if len(cmd) == 0 {
			continue
		}
		collectDeferredPrepareAt(result, cmds, i, cmd)
		collectDeferredPrepareVarsBodies(result, cmd)
	}
	return result
}

// collectDeferredPrepareAt records one prepare command when a DDL command
// runs before the first step of its handle.
func collectDeferredPrepareAt(result map[string]bool, cmds [][]tcl.RawWord, i int, cmd []tcl.RawWord) {
	name, ok := prepareHandleFromCmd(cmd)
	if !ok {
		return
	}
	for _, later := range cmds[i+1:] {
		if stepHandleFromCmd(later) == name {
			return
		}
		if commandRunsSQL(later) {
			result[name] = true
			return
		}
	}
}

// collectDeferredPrepareVarsBodies recurses into braced sub-bodies so a
// prepare/step pair inside do_test or if blocks is seen in one command list.
func collectDeferredPrepareVarsBodies(result map[string]bool, cmd []tcl.RawWord) {
	for _, w := range cmd {
		if !w.Braced || len(w.Text) < 10 {
			continue
		}
		sub := parseCommands(w.Text)
		if len(sub) == 0 {
			continue
		}
		for name, deferred := range collectDeferredPrepareVars(sub) {
			if deferred {
				result[name] = true
			}
		}
	}
}

// prepareHandleFromCmd recognises `set STMT [sqlite3_prepare ...]`.
func prepareHandleFromCmd(cmd []tcl.RawWord) (string, bool) {
	if len(cmd) < 2 || cmd[0].Text != "set" {
		return "", false
	}
	raw := cmd[len(cmd)-1].Text
	if !strings.Contains(raw, "sqlite3_prepare") {
		return "", false
	}
	return strings.TrimPrefix(cmd[1].Text, "::"), true
}

// stepHandleFromCmd recognises `sqlite3_step $STMT` / `sqlite3_step $::STMT`.
func stepHandleFromCmd(cmd []tcl.RawWord) string {
	if len(cmd) < 2 || (cmd[0].Text != "sqlite3_step" && cmd[0].Text != "step") {
		return ""
	}
	return strings.TrimLeft(cmd[1].Text, "$:")
}

// commandRunsSQL reports whether a command can execute SQL between prepare
// and the first step.
func commandRunsSQL(cmd []tcl.RawWord) bool {
	for _, w := range cmd {
		u := strings.ToUpper(w.Text)
		for _, kw := range []string{"CREATE ", "DROP ", "ALTER ", "INSERT ", "UPDATE ", "DELETE "} {
			if strings.Contains(u, kw) {
				return true
			}
		}
	}
	return false
}

// registerArrayMapVar records a wholesale-populated array (`array set NAME
// {...}`) unless namespaced or not a valid Go identifier.
func registerArrayMapVar(result map[string]bool, name string) {
	if !strings.Contains(name, "::") && isValidGoIdent(tclVarToGo(name)) {
		result[name] = true
	}
}

// dynamicArrayElemName returns the base array name when the TCL variable
// reference `name(key)` carries a DYNAMIC key (`$keyvar`), or "" (a
// literal-key `set arr(K) V` can use the arr_K variable form).
func dynamicArrayElemName(name string) string {
	idx := strings.Index(name, "(")
	if idx <= 0 || !strings.HasSuffix(name, ")") {
		return ""
	}
	if !strings.HasPrefix(name[idx+1:len(name)-1], "$") {
		return ""
	}
	return name[:idx]
}

// collectArrayMapFromCmd records the array-map name when cmd assigns a
// dynamic array element or populates an array wholesale.
func collectArrayMapFromCmd(result map[string]bool, cmd []tcl.RawWord) {
	// `set arr($key) V` targets a dynamic element; `incr arr($key)` does the
	// same (update2-5.2 accumulates EXPLAIN opcodes into A).
	if (cmd[0].Text == "set" || cmd[0].Text == "incr") && len(cmd) >= 2 {
		if base := dynamicArrayElemName(cmd[1].Text); base != "" {
			result[base] = true
		}
		return
	}
	// `array set NAME {...}` populates NAME element-wise; the emitter
	// writes NAMEMap[k] = v per pair, so the map must be declared.
	if cmd[0].Text == "array" && len(cmd) >= 3 && cmd[1].Text == "set" {
		registerArrayMapVar(result, cmd[2].Text)
	}
}

// walkArrayMapCmds recurses into commands and their braced sub-bodies,
// collecting dynamically-keyed array names.
func walkArrayMapCmds(result map[string]bool, cc [][]tcl.RawWord) {
	for _, cmd := range cc {
		if len(cmd) == 0 {
			continue
		}
		collectArrayMapFromCmd(result, cmd)
		for i := 1; i < len(cmd); i++ {
			if cmd[i].Braced && len(cmd[i].Text) > 2 {
				if parsed := parseCommands(cmd[i].Text); len(parsed) > 0 {
					walkArrayMapCmds(result, parsed)
				}
			}
		}
	}
}

// collectArrayMapVars recursively walks TCL commands and collects array names
// that are assigned with a DYNAMIC key (`set arr($keyvar) V` / `incr
// arr($keyvar)`) or populated wholesale (`array set NAME {...}`). Such arrays
// must be transpiled to Go maps. Returns the base array names.
func collectArrayMapVars(cmds [][]tcl.RawWord) map[string]bool {
	result := make(map[string]bool)
	walkArrayMapCmds(result, cmds)
	return result
}

// varCollector accumulates variable names assigned by TCL commands, recursing
// into braced sub-bodies.
type varCollector struct {
	names []string
}

func (c *varCollector) collect(cmds [][]tcl.RawWord) {
	for _, cmd := range cmds {
		if len(cmd) == 0 {
			continue
		}
		c.collectCommand(cmd)
	}
}

// collectCommand dispatches one command to its variable collector.
func (c *varCollector) collectCommand(cmd []tcl.RawWord) {
	switch cmd[0].Text {
	case "set":
		c.collectSet(cmd)
	case "incr", "lappend", "append":
		c.collectIncr(cmd)
	case "foreach":
		c.collectForeach(cmd)
	case "for":
		c.collectFor(cmd)
	case "while":
		c.collectWhile(cmd)
	case "if":
		c.collectIf(cmd)
	case "do_test", "do_execsql_test", "do_catchsql_test", "do_eqp_test",
		"do_timed_execsql_test", "do_execsql2_test":
		c.collectDoTest(cmd)
	case "catch":
		c.collectCatch(cmd)
	case "db":
		c.collectDB(cmd)
	default:
		c.collectDefault(cmd)
	}
}

func (c *varCollector) collectSet(cmd []tcl.RawWord) {
	if len(cmd) >= 2 {
		c.names = append(c.names, cmd[1].Text)
	}
}

func (c *varCollector) collectIncr(cmd []tcl.RawWord) {
	if len(cmd) >= 2 {
		c.names = append(c.names, cmd[1].Text)
	}
}

func (c *varCollector) collectForeach(cmd []tcl.RawWord) {
	if len(cmd) >= 2 {
		// cmd[1] is the variable list (possibly braced with multiple vars)
		varNames := strings.Fields(cmd[1].Text)
		c.names = append(c.names, varNames...)
	}
	// The list elements (cmd[2]) may be braced scripts that a later `eval
	// $var` inlines (backup.test's `foreach zOpenScript {...} { eval
	// $zOpenScript }`). Collect set-vars from those scripts so the variables
	// are pre-declared at function scope (visible across the eval switch).
	if len(cmd) >= 3 {
		for _, v := range literalForeachList(cmd[2].Text) {
			c.collect(parseCommands(stripOuterBraces(v)))
		}
	}
	// Recurse into body (cmd[3])
	if len(cmd) >= 4 && cmd[3].Braced {
		c.collect(parseCommands(cmd[3].Text))
	}
}

func (c *varCollector) collectFor(cmd []tcl.RawWord) {
	// cmd[1] is init body, cmd[4] is loop body
	if len(cmd) >= 2 && cmd[1].Braced {
		c.collect(parseCommands(cmd[1].Text))
	}
	if len(cmd) >= 5 && cmd[4].Braced {
		c.collect(parseCommands(cmd[4].Text))
	}
	// Also process next (cmd[3])
	if len(cmd) >= 4 && cmd[3].Braced {
		c.collect(parseCommands(cmd[3].Text))
	}
}

func (c *varCollector) collectWhile(cmd []tcl.RawWord) {
	if len(cmd) >= 3 && cmd[2].Braced {
		c.collect(parseCommands(cmd[2].Text))
	}
}

func (c *varCollector) collectIf(cmd []tcl.RawWord) {
	// Walk if/elseif/else blocks
	for i := 1; i < len(cmd); i++ {
		if cmd[i].Braced && len(cmd[i].Text) > 0 {
			// Check if this looks like a body (not a condition)
			// Heuristic: bodies are after conditions and keywords
			parsed := parseCommands(cmd[i].Text)
			if parsed != nil {
				c.collect(parsed)
			}
		}
	}
}

func (c *varCollector) collectDoTest(cmd []tcl.RawWord) {
	if len(cmd) >= 3 && cmd[2].Braced {
		c.collect(parseCommands(cmd[2].Text))
	}
}

func (c *varCollector) collectCatch(cmd []tcl.RawWord) {
	if len(cmd) >= 2 && cmd[1].Braced {
		c.collect(parseCommands(cmd[1].Text))
	}
	if len(cmd) >= 3 {
		c.names = append(c.names, cmd[2].Text) // catch error variable
	}
}

func (c *varCollector) collectDB(cmd []tcl.RawWord) {
	// db transaction {body} — recurse
	if len(cmd) >= 3 && cmd[1].Text == "transaction" && cmd[2].Braced {
		c.collect(parseCommands(cmd[2].Text))
	}
}

// collectNamespaceEval handles `namespace eval ::ns { ... }`: register the
// namespace name for later ::ns::var rewriting and collect vars inside the
// namespace body, qualifying plain `variable NAME` as NS::NAME so they
// resolve to the same Go var as $NS::NAME references.
func (c *varCollector) collectNamespaceEval(cmd []tcl.RawWord) {
	nsName := ""
	if len(cmd) >= 3 {
		nsName = strings.TrimPrefix(strings.TrimSpace(cmd[2].Text), "::")
		nsName = strings.TrimSpace(nsName)
	}
	parsed := parseCommands(cmd[3].Text)
	if nsName != "" && len(parsed) > 0 {
		for i := range parsed {
			if len(parsed[i]) >= 2 && parsed[i][0].Text == "variable" && !strings.Contains(parsed[i][1].Text, "::") && !strings.Contains(parsed[i][1].Text, "$") {
				parsed[i][1].Text = nsName + "::" + parsed[i][1].Text
			}
		}
	}
	if len(parsed) > 0 {
		c.collect(parsed)
	}
}

func (c *varCollector) collectDefault(cmd []tcl.RawWord) {
	// Recognize TCL namespace helpers so `variable xyz 321` inside
	// `namespace eval ::ns { variable xyz 321 }` is collected.
	if cmd[0].Text == "namespace" && len(cmd) >= 4 && cmd[1].Text == "eval" && cmd[3].Braced {
		c.collectNamespaceEval(cmd)
		return
	}
	if cmd[0].Text == "variable" && len(cmd) >= 2 {
		c.names = append(c.names, cmd[1].Text)
		// variable NAME VALUE is an assignment — also capture the optional initial value
		return
	}
	c.collectBracedSubBodies(cmd)
}

// collectBracedSubBodies recurses into a command's braced sub-bodies that
// look like TCL scripts (multi-line, or containing `set `).
func (c *varCollector) collectBracedSubBodies(cmd []tcl.RawWord) {
	// For any other command, try to find braced sub-bodies
	for i := 1; i < len(cmd); i++ {
		if cmd[i].Braced && len(cmd[i].Text) > 10 {
			// Heuristic: only recurse if the body contains TCL commands
			if strings.Contains(cmd[i].Text, "\n") || strings.Contains(cmd[i].Text, "set ") {
				parsed := parseCommands(cmd[i].Text)
				if len(parsed) > 0 {
					c.collect(parsed)
				}
			}
		}
	}
}

// collectRefVars scans raw TCL source text for all $var references and returns
// the variable names (without $). This catches variables that are referenced
// but never set (external TCL variables).
// collectIncrOnlyVars returns variables that appear only in `incr` (never in
// `set VAR value`). TCL treats an undefined var as 0 for incr, so these must
// be initialized to "0" instead of "" in the generated Go.
func collectIncrOnlyVars(cmds [][]tcl.RawWord) map[string]bool {
	c := &incrVarCollector{
		incrVars: make(map[string]bool),
		setVars:  make(map[string]bool),
	}
	c.walk(cmds)
	only := make(map[string]bool)
	for v := range c.incrVars {
		if !c.setVars[v] {
			only[v] = true
		}
	}
	return only
}

// incrVarCollector walks TCL commands, tracking which variables appear in
// `incr` (incrVars) and which are initialized by `set VAR value` (setVars).
type incrVarCollector struct {
	incrVars map[string]bool
	setVars  map[string]bool
}

func (c *incrVarCollector) walk(cs [][]tcl.RawWord) {
	for _, cmd := range cs {
		if len(cmd) == 0 {
			continue
		}
		switch cmd[0].Text {
		case "incr":
			if len(cmd) >= 2 {
				c.incrVars[cmd[1].Text] = true
			}
		case "set":
			// set VAR value — a value that is not a bare variable reference
			// initializes the var; mark it as NOT incr-only.
			if len(cmd) >= 3 {
				c.setVars[cmd[1].Text] = true
			}
		case "foreach", "for", "while", "if", "catch", "db":
			c.walkBraced(cmd)
		}
	}
}

// walkBraced recurses into every braced word of a control-flow command.
func (c *incrVarCollector) walkBraced(cmd []tcl.RawWord) {
	for i := 1; i < len(cmd); i++ {
		if cmd[i].Braced {
			c.walk(tcl.ParseCommands(cmd[i].Text))
		}
	}
}

// constantProcValue extracts a constant return value from a simple proc body
// like "return 1" or "{ return 1 }". It returns (value, true) for bodies
// whose only statement returns an integer constant; otherwise ("", false).
// SQLite's test suite uses such procs (e.g. `proc f {args} { return 1 }`)
// registered with `db func f f` as always-returning scalar SQL functions.
func constantProcValue(body string) string {
	body = strings.TrimSpace(body)
	// Strip one level of braces.
	if strings.HasPrefix(body, "{") && strings.HasSuffix(body, "}") {
		body = strings.TrimSpace(body[1 : len(body)-1])
	}
	if !strings.HasPrefix(strings.ToLower(body), "return ") {
		return ""
	}
	val := strings.TrimSpace(body[len("return "):])
	// Only integer literals (optionally negative) are portable to Go int64.
	if _, err := strconv.ParseInt(val, 10, 64); err == nil {
		return val
	}
	return ""
}

// rangeListProcValue extracts a generated column-name list from a proc body
// like the vtabI.test helper:
//
//	proc all_col_list {} {
//	  set L [list]
//	  for {set i 1} {$i <= 100} {incr i} { lappend L "c$i" }
//	  set L
//	}
//
// The body builds "c1 c2 ... cN" by lappending a prefix plus the loop index
// into a list. Returns the resulting TCL list string (space-separated), or ""
// when the body is not a range-list build.
func rangeListProcValue(body string) string {
	body = trimBraceBlock(body)
	lines := strings.Split(body, "\n")
	if len(lines) != 3 {
		return ""
	}
	// set VAR [list]
	first := strings.Fields(strings.TrimSpace(lines[0]))
	if len(first) != 3 || first[0] != "set" || first[2] != "[list]" {
		return ""
	}
	varName := first[1]
	// set VAR  (returns the built list)
	last := strings.Fields(strings.TrimSpace(lines[2]))
	if len(last) != 2 || last[0] != "set" || last[1] != varName {
		return ""
	}
	idxVar, n, item, ok := rangeListForLoop(lines[1], varName)
	if !ok {
		return ""
	}
	prefix, ok := rangeListItem(item, varName, idxVar)
	if !ok {
		return ""
	}
	var parts []string
	for i := 1; i <= n; i++ {
		parts = append(parts, fmt.Sprintf("%s%d", prefix, i))
	}
	return strings.Join(parts, " ")
}

// rangeListForLoop parses the "for {set IDX 1} {$IDX <= N} {incr IDX}
// { lappend VAR ... }" middle line of a range-list proc body. Returns the
// loop index variable, the upper bound, the lappend body text, and whether
// the line matches the expected shape.
func rangeListForLoop(midLine, varName string) (string, int, string, bool) {
	mid := strings.TrimSpace(midLine)
	const forPrefix = "for "
	if !strings.HasPrefix(mid, forPrefix) {
		return "", 0, "", false
	}
	// Four braced groups: init, cond, incr, body.
	groups := strings.Split(mid[len(forPrefix):], "} {")
	if len(groups) != 4 {
		return "", 0, "", false
	}
	idxVar, ok := rangeListInit(groups[0])
	if !ok {
		return "", 0, "", false
	}
	n, ok := rangeListCond(groups[1], idxVar)
	if !ok {
		return "", 0, "", false
	}
	if !rangeListIncr(groups[2], idxVar) {
		return "", 0, "", false
	}
	item, ok := rangeListLappend(groups[3], varName)
	if !ok {
		return "", 0, "", false
	}
	return idxVar, n, item, true
}

// rangeListInit parses the for-loop initializer "set IDX 1".
func rangeListInit(group string) (string, bool) {
	init := strings.TrimSpace(strings.TrimPrefix(group, "{"))
	words := strings.Fields(init)
	if len(words) != 3 || words[0] != "set" || words[2] != "1" {
		return "", false
	}
	return words[1], true
}

// rangeListCond parses the for-loop condition "$IDX <= N", returning N.
func rangeListCond(group, idxVar string) (int, bool) {
	words := strings.Fields(strings.TrimSpace(group))
	if len(words) != 3 || words[0] != "$"+idxVar || words[1] != "<=" {
		return 0, false
	}
	n, err := strconv.Atoi(words[2])
	if err != nil || n < 1 || n > 10000 {
		return 0, false
	}
	return n, true
}

// rangeListIncr validates the for-loop increment "incr IDX".
func rangeListIncr(group, idxVar string) bool {
	words := strings.Fields(strings.TrimSpace(group))
	if len(words) < 2 || len(words) > 3 || words[0] != "incr" || words[1] != idxVar {
		return false
	}
	return true
}

// rangeListLappend parses the lappend body "lappend VAR ITEM" and returns
// the raw item token.
func rangeListLappend(group, varName string) (string, bool) {
	body := strings.TrimSpace(strings.TrimSuffix(group, "}"))
	words := strings.Fields(body)
	if len(words) != 3 || words[0] != "lappend" || words[1] != varName {
		return "", false
	}
	return words[2], true
}

// rangeListItem extracts the fixed prefix from a lappend item of the form
// "PREFIX$IDX": the item must end with $IDX. Returns the prefix (possibly
// empty for a bare "$IDX") and whether the item matches the expected shape.
func rangeListItem(item, varName, idxVar string) (string, bool) {
	item = strings.Trim(item, `"`)
	suffix := "$" + idxVar
	if !strings.HasSuffix(item, suffix) {
		return "", false
	}
	return strings.TrimSuffix(item, suffix), true
}

// trimBraceBlock strips one surrounding pair of braces from a TCL body when
// present (TCL renders a braced block as { ... }).
func trimBraceBlock(body string) string {
	body = strings.TrimSpace(body)
	if strings.HasPrefix(body, "{") && strings.HasSuffix(body, "}") {
		body = strings.TrimSpace(body[1 : len(body)-1])
	}
	return body
}

// joinProcValue extracts the separator from a join proc body like
// "{ return [join $args -] }" (used by func8.test: `proc joinx {args}
// {return [join $args -]}`). Returns the separator, or "" when the body is
// not a join of $args.
func joinProcValue(body string) string {
	body = strings.TrimSpace(body)
	if strings.HasPrefix(body, "{") && strings.HasSuffix(body, "}") {
		body = strings.TrimSpace(body[1 : len(body)-1])
	}
	body = strings.TrimSpace(strings.TrimPrefix(body, "return"))
	body = strings.TrimSpace(body)
	if !strings.HasPrefix(body, "[join $args ") || !strings.HasSuffix(body, "]") {
		return ""
	}
	sep := strings.TrimSpace(body[len("[join $args ") : len(body)-1])
	sep = strings.Trim(sep, "{}")
	return sep
}

// prefixProcValue extracts the prefix from a prefix proc body like
// "{ return \"window: $args\" }" (used by window6.test: `proc winproc
// {args} { return \"window: $args\" }`). The proc joins its args with a
// space and prepends the fixed prefix. Returns the prefix, or "" when the
// body is not a prefix-join of $args.
func prefixProcValue(body string) string {
	body = strings.TrimSpace(body)
	if strings.HasPrefix(body, "{") && strings.HasSuffix(body, "}") {
		body = strings.TrimSpace(body[1 : len(body)-1])
	}
	body = strings.TrimSpace(strings.TrimPrefix(body, "return"))
	body = strings.TrimSpace(body)
	if !strings.HasPrefix(body, `"`) || !strings.HasSuffix(body, `"`) {
		return ""
	}
	inner := body[1 : len(body)-1]
	if !strings.HasSuffix(inner, "$args") {
		return ""
	}
	prefix := strings.TrimSuffix(inner, "$args")
	if !strings.HasSuffix(prefix, ": ") && !strings.HasSuffix(prefix, " ") && prefix != "" {
		return ""
	}
	return prefix
}

// recorderProcVar extracts the recorded variable name from a
// `proc NAME {args} { set ::VAR $args }` body: the UDF replaces VAR with the
// TCL rendering of its argument list on every call (alter.test trigfunc).
// params must be the variadic "{args}"; returns the Go variable name, or ""
// when the body does not match.
func recorderProcVar(params, body string) string {
	if strings.TrimSpace(params) != "args" {
		return ""
	}
	body = strings.TrimSpace(body)
	if strings.HasPrefix(body, "{") && strings.HasSuffix(body, "}") {
		body = strings.TrimSpace(body[1 : len(body)-1])
	}
	if !strings.HasPrefix(body, "set ::") {
		return ""
	}
	rest := strings.TrimSpace(body[len("set ::"):])
	parts := strings.Fields(rest)
	if len(parts) != 2 || parts[1] != "$args" {
		return ""
	}
	goName := tclVarToGo(parts[0])
	if !isValidGoIdent(goName) {
		return ""
	}
	return goName
}

// counterProcValue extracts the incremented variable name from a counter proc
// body like "{ incr ::udf }". It returns the Go variable name, or "" when the
// body is not a single incr of a namespace variable.
func counterProcValue(body string) string {
	body = strings.TrimSpace(body)
	if strings.HasPrefix(body, "{") && strings.HasSuffix(body, "}") {
		body = strings.TrimSpace(body[1 : len(body)-1])
	}
	if !strings.HasPrefix(strings.ToLower(body), "incr ") {
		return ""
	}
	val := strings.TrimSpace(body[len("incr "):])
	if !strings.HasPrefix(val, "::") {
		return ""
	}
	goName := tclVarToGo(strings.TrimPrefix(val, "::"))
	if !isValidGoIdent(goName) {
		return ""
	}
	return goName
}

type IncrProcInfo struct {
	GoVar  string
	Amount int
	Ret    int
}

// isStmtSeparator splits proc bodies on ; or newline.
func isStmtSeparator(r rune) bool { return r == ';' || r == '\n' }

// incrRetProcInfo extracts the increment details from a proc body of the form
// `incr ::VAR [N]; return M`. Returns ok=false when the body does not match.
func incrRetProcInfo(body string) (info IncrProcInfo, ok bool) {
	body = trimBraceBlock(body)
	parts := strings.FieldsFunc(body, isStmtSeparator)
	if len(parts) != 2 {
		return info, false
	}
	incr := strings.Fields(strings.TrimSpace(parts[0]))
	retPart := strings.TrimSpace(parts[1])
	if len(incr) < 2 || !strings.EqualFold(incr[0], "incr") || !strings.HasPrefix(incr[1], "::") {
		return info, false
	}
	goVar := tclVarToGo(strings.TrimPrefix(incr[1], "::"))
	if !isValidGoIdent(goVar) {
		return info, false
	}
	amount := 1
	if len(incr) >= 3 {
		n, err := strconv.Atoi(incr[2])
		if err != nil {
			return info, false
		}
		amount = n
	}
	retFields := strings.Fields(retPart)
	if len(retFields) != 2 || !strings.EqualFold(retFields[0], "return") {
		return info, false
	}
	ret, err := strconv.Atoi(retFields[1])
	if err != nil {
		return info, false
	}
	return IncrProcInfo{GoVar: goVar, Amount: amount, Ret: ret}, true
}

// collectIncrRetFuncs finds proc definitions whose body increments a
// namespaced variable and returns a constant, mapping the proc name to the
// increment details so `db func OP -argcount N NAME` registrations can emit
// a faithful closure.
func collectIncrRetFuncs(cmds [][]tcl.RawWord) map[string]IncrProcInfo {
	result := make(map[string]IncrProcInfo)
	walkCommands(cmds, func(cmd []tcl.RawWord) {
		if cmd[0].Text != "proc" || len(cmd) < 4 {
			return
		}
		// cmd layout: proc NAME {params} {body}
		if info, ok := incrRetProcInfo(cmd[3].Text); ok {
			result[cmd[1].Text] = info
		}
	})
	return result
}

// dbFuncArgCount extracts the N of an `-argcount N` flag pair.
func dbFuncArgCount(rest []tcl.RawWord) (int, bool) {
	for i, a := range rest {
		arg := strings.TrimSpace(a.Text)
		if arg == "-argcount" && i+1 < len(rest) {
			if n, err := strconv.Atoi(strings.TrimSpace(rest[i+1].Text)); err == nil {
				return n, true
			}
		}
	}
	return 0, false
}
