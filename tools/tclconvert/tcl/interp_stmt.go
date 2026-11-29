package tcl

import (
	"fmt"
	"strconv"
	"strings"
)

// commandSQLite3UnlockNotify records `sqlite3_unlock_notify DB` (test1.c):
// the registered callback evaluates the fixed "unlock_notify" proc on the
// named connection when the blocker's transaction ends.
func commandSQLite3UnlockNotify(i *Interp, _ []rawWord, args []string, _ map[string]string) error {
	if len(args) < 1 {
		return nil
	}
	step := Stmt{Type: "unlock_notify", Database: strings.TrimPrefix(args[0], "::"), TestName: i.curTest, FunctionScript: "unlock_notify"}
	step.CallbackProcs = i.notifyScriptProcs("unlock_notify")
	i.stmts = append(i.stmts, step)
	i.vars[""] = "SQLITE_OK"
	return nil
}

// NotifyScriptVarTargets lists the variables a callback script writes: the
// object of each set/lappend/append/incr command head. The unlock-notify
// machinery uses it both to track the globals a fired callback maintains
// (conversion) and to sync the writes back into the runtime variables
// (harness).
func NotifyScriptVarTargets(script string) []string {
	var names []string
	seen := make(map[string]bool)
	fields := strings.Fields(script)
	for i := 0; i+1 < len(fields); i++ {
		switch fields[i] {
		case "set", "lappend", "append", "incr":
			name := strings.TrimPrefix(fields[i+1], "::")
			if name != "" && !seen[name] {
				seen[name] = true
				names = append(names, name)
			}
		}
	}
	return names
}

// ScriptVarReads lists the variables a callback script READS: the `global`
// command's arguments plus every $name / $name(key) reference. The file-level
// sets whose names appear here must reach the harness's runtime set before
// the register snapshot (the callback bodies resolve them at invocation).
func ScriptVarReads(script string) []string {
	collector := scriptVarReadCollector{seen: make(map[string]bool)}
	collector.addGlobalReads(strings.Fields(script))
	collector.addDollarReads(script)
	return collector.names
}

// scriptVarReadCollector accumulates unique variable names in first-seen order.
type scriptVarReadCollector struct {
	names []string
	seen  map[string]bool
}

// add normalizes and records one variable reference.
func (c *scriptVarReadCollector) add(name string) {
	name = strings.TrimSuffix(name, "(")
	name = strings.TrimPrefix(name, "::")
	if name == "" || c.seen[name] {
		return
	}
	c.seen[name] = true
	c.names = append(c.names, name)
}

// addGlobalReads records the arguments of each `global` command.
func (c *scriptVarReadCollector) addGlobalReads(fields []string) {
	for i := 0; i < len(fields); i++ {
		if fields[i] != "global" {
			continue
		}
		for j := i + 1; j < len(fields) && fields[j] != ";"; j++ {
			c.add(fields[j])
		}
	}
}

// addDollarReads records every `$name` and `$name(key)` reference.
func (c *scriptVarReadCollector) addDollarReads(script string) {
	for pos := 0; pos < len(script); pos++ {
		if script[pos] != '$' {
			continue
		}
		pos++
		start := pos
		pos = scanTclVarRefEnd(script, pos)
		if pos > start {
			c.add(script[start:pos])
		}
		pos--
	}
}

// scanTclVarRefEnd returns the end of one TCL variable reference.
func scanTclVarRefEnd(script string, pos int) int {
	for pos < len(script) {
		ch := script[pos]
		if isTclVarNameByte(ch) {
			pos++
			continue
		}
		if ch == '(' {
			pos++
			for pos < len(script) && script[pos] != ')' {
				pos++
			}
		}
		break
	}
	return pos
}

// isTclVarNameByte reports whether b may appear in a bare TCL variable name.
func isTclVarNameByte(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' ||
		b >= '0' && b <= '9' || b == '_' || b == ':'
}

// commandEnableSharedCache records the sqlite3_enable_shared_cache C-API
// call (notify1.test's file-level setup): the harness toggles the
// process-global shared-cache flag; connections opened after "1" join their
// file's shared-cache group.
func commandEnableSharedCache(i *Interp, _ []rawWord, args []string, _ map[string]string) error {
	flag := "1"
	if len(args) > 0 && strings.TrimSpace(args[0]) == "0" {
		flag = "0"
	}
	i.stmts = append(i.stmts, Stmt{Type: "enable_shared_cache", SQL: flag, TestName: i.curTest})
	// The previous flag travels to `set ::enable_shared_cache [...]` so the
	// file's closing restore records the value it restores TO ("0").
	previous := "0"
	if i.sharedCacheFlag {
		previous = "1"
	}
	i.sharedCacheFlag = flag == "1"
	i.vars[""] = previous
	return nil
}

// commandCacheFlush captures `sqlite3_db_cacheflush`.
func commandCacheFlush(i *Interp, _ []rawWord, args []string, _ map[string]string) error {
	database := ""
	if len(args) > 0 && args[0] != "db" {
		database = args[0]
	}
	i.stmts = append(i.stmts, Stmt{Type: "cacheflush", Database: database, TestName: i.curTest})
	i.vars[""] = "__CACHEFLUSH__"
	return nil
}

func commandPrepareStmt(i *Interp, _ []rawWord, args []string, _ map[string]string) error {
	if len(args) < 2 {
		return nil
	}
	i.preparedSeq++
	handle := fmt.Sprintf("stmt_%d", i.preparedSeq)
	i.preparedSQL[handle] = args[1]
	database := args[0]
	if database == "db" {
		database = ""
	}
	i.stmts = append(i.stmts, Stmt{Type: "prepare_stmt", SQL: args[1], Variable: handle, Database: database, TestName: i.curTest})
	i.vars[""] = handle
	return nil
}

func commandStepStmt(i *Interp, _ []rawWord, args []string, _ map[string]string) error {
	if len(args) == 0 {
		return nil
	}
	handle := strings.TrimPrefix(args[0], "$")
	i.stmts = append(i.stmts, Stmt{Type: "stmt_step", Variable: handle, SQL: i.preparedSQL[handle], TestName: i.curTest})
	i.vars[""] = "__STEP_" + handle + "__"
	return nil
}

func commandResetStmt(i *Interp, _ []rawWord, args []string, _ map[string]string) error {
	if len(args) == 0 {
		return nil
	}
	handle := strings.TrimPrefix(args[0], "$")
	i.stmts = append(i.stmts, Stmt{Type: "stmt_reset", Variable: handle, SQL: i.preparedSQL[handle], TestName: i.curTest})
	i.vars[""] = "SQLITE_OK"
	return nil
}

func commandFinalizeStmt(i *Interp, _ []rawWord, args []string, _ map[string]string) error {
	if len(args) == 0 {
		return nil
	}
	handle := strings.TrimPrefix(args[0], "$")
	i.stmts = append(i.stmts, Stmt{Type: "stmt_finalize", Variable: handle, SQL: i.preparedSQL[handle], TestName: i.curTest})
	delete(i.preparedSQL, handle)
	i.vars[""] = "SQLITE_OK"
	return nil
}

// commandBindStmt captures `sqlite3_bind_text $STMT N VALUE LEN` /
// `sqlite3_bind_blob $STMT N VALUE LEN` (func-13.7/16.1): the harness binds
// the prepared statement's parameter before stepping.
func commandBindStmt(i *Interp, _ []rawWord, args []string, _ map[string]string) error {
	// args excludes the command name (dispatchCommand convention):
	// `sqlite3_bind_text $STMT 1 hello\000 -1` → args = [stmt_1 1 hello\000 -1].
	if len(args) < 4 {
		return nil
	}
	handle := strings.TrimPrefix(args[0], "$")
	idx, err := strconv.Atoi(strings.TrimSpace(args[1]))
	if err != nil {
		return nil
	}
	blob := sqlite3BindKind == "blob"
	i.stmts = append(i.stmts, Stmt{
		Type:      "stmt_bind",
		Variable:  handle,
		SQL:       i.preparedSQL[handle],
		BindIndex: idx,
		BindValue: args[2],
		BindBlob:  blob,
		TestName:  i.curTest,
	})
	i.vars[""] = "SQLITE_OK"
	return nil
}

// commandColumnText captures `sqlite3_column_text $STMT N`: the do_test body
// value is the CURRENT ROW's column N of the most recently stepped statement
// (pager1-39.1's `sqlite3_step $::stmt; sqlite3_column_text $::stmt 0` →
// "one"). No step is emitted — the value exists only at run time — so the
// marker the harness expands carries the handle and column index. The step
// STATUS carrier (__STEP_<handle>__) is separate: commandStepStmt keeps it,
// and the while-collect shape (func-13.7) slices column_text out of the body
// text before any dispatch reaches here.
func commandColumnText(i *Interp, _ []rawWord, args []string, _ map[string]string) error {
	if len(args) < 2 {
		return nil
	}
	handle := strings.TrimPrefix(args[0], "$")
	idx, err := strconv.Atoi(strings.TrimSpace(args[1]))
	if err != nil {
		return nil
	}
	i.vars[""] = "__COL_" + handle + "_" + strconv.Itoa(idx) + "__"
	return nil
}

// commandColumnName captures `sqlite3_column_name $STMT N`: the name is
// fixed when the statement is prepared, so the harness resolves it from the
// prepared handle before the first step and stores it in the Tcl variable.
func commandColumnName(i *Interp, _ []rawWord, args []string, _ map[string]string) error {
	if len(args) < 2 {
		return nil
	}
	handle := strings.TrimPrefix(args[0], "$")
	idx, err := strconv.Atoi(strings.TrimSpace(args[1]))
	if err != nil || idx < 0 {
		return nil
	}
	stmt := Stmt{
		Type:        "stmt_column_name",
		Variable:    handle,
		ColumnIndex: idx,
		TestName:    i.curTest,
	}
	i.vars[""] = i.markRuntimeValue(&stmt)
	i.stmts = append(i.stmts, stmt)
	return nil
}

// sqlite3BindKind is set by the dispatch wrapper: which sqlite3_bind_*
// command invoked commandBindStmt.
var sqlite3BindKind string

func commandBindText(i *Interp, rw []rawWord, args []string, lv map[string]string) error {
	sqlite3BindKind = "text"
	defer func() { sqlite3BindKind = "" }()
	return commandBindStmt(i, rw, args, lv)
}

func commandBindBlob(i *Interp, rw []rawWord, args []string, lv map[string]string) error {
	sqlite3BindKind = "blob"
	defer func() { sqlite3BindKind = "" }()
	return commandBindStmt(i, rw, args, lv)
}

// stmtCollectShape is the while-loop row-collection contract (func-13.7):
//
//	while { "SQLITE_ROW"==[sqlite3_step $STMT] } {
//	  lappend res [sqlite3_column_text $STMT 0]
//	}
type stmtCollectShape struct {
	handle  string
	column  int
	listVar string
}

// stmtCollectWhileShape reports whether a while loop is the C-API row
// collection shape and extracts its parts. Handles arrive as raw `$STMT`
// references (cond/body are unevaluated words) and are resolved through the
// variable table to the prepare machinery's stmt_N handle — the identity the
// prepare_stmt/stmt_finalize steps use.
func (i *Interp) stmtCollectWhileShape(cond, body rawWord, localVars map[string]string) (stmtCollectShape, bool) {
	condText := cond.Text
	if !isStmtCollectCondition(condText) {
		return stmtCollectShape{}, false
	}
	cmds := parseCommands(body.Text)
	if len(cmds) == 0 {
		return stmtCollectShape{}, false
	}
	shape, ok := i.stmtCollectBodyShape(cmds, localVars)
	if !ok {
		return stmtCollectShape{}, false
	}
	handle, ok := i.stmtCollectConditionHandle(condText, localVars)
	if !ok || handle != shape.handle {
		return stmtCollectShape{}, false
	}
	return shape, true
}

// isStmtCollectCondition recognizes the C-API step loop condition.
func isStmtCollectCondition(condText string) bool {
	return strings.Contains(condText, `"SQLITE_ROW"==[sqlite3_step`) ||
		strings.Contains(condText, `"SQLITE_ROW" == [sqlite3_step`)
}

// resolveStmtCollectHandle resolves a raw `$STMT` word to its prepare handle.
func (i *Interp) resolveStmtCollectHandle(raw string, localVars map[string]string) (string, bool) {
	name := strings.TrimPrefix(raw, "$")
	if name == raw {
		return "", false
	}
	val, ok := i.getVar(name, localVars)
	if !ok || val == "" || strings.HasPrefix(val, "$") {
		return "", false
	}
	return val, true
}

// stmtCollectBodyShape extracts the handle, column and list variable from the
// loop body's lappend commands.
func (i *Interp) stmtCollectBodyShape(cmds [][]rawWord, localVars map[string]string) (stmtCollectShape, bool) {
	var shape stmtCollectShape
	shape.column = -1
	for _, cmd := range cmds {
		listVar, handle, col, ok := i.parseStmtCollectLappend(cmd, localVars)
		if !ok {
			return stmtCollectShape{}, false
		}
		if shape.listVar == "" {
			shape.listVar = listVar
		} else if listVar != shape.listVar {
			return stmtCollectShape{}, false
		}
		if shape.handle == "" {
			shape.handle = handle
		} else if handle != shape.handle {
			return stmtCollectShape{}, false
		}
		if shape.column >= 0 && col != shape.column {
			return stmtCollectShape{}, false
		}
		shape.column = col
	}
	return shape, true
}

// parseStmtCollectLappend extracts one body lappend command's parts.
func (i *Interp) parseStmtCollectLappend(cmd []rawWord, localVars map[string]string) (string, string, int, bool) {
	if len(cmd) != 3 || cmd[0].Text != "lappend" {
		return "", "", 0, false
	}
	listVar := strings.TrimPrefix(cmd[1].Text, "$")
	inner := strings.TrimSpace(cmd[2].Text)
	if !strings.HasPrefix(inner, "[sqlite3_column_text ") || !strings.HasSuffix(inner, "]") {
		return "", "", 0, false
	}
	fields := strings.Fields(strings.TrimSuffix(strings.TrimPrefix(inner, "[sqlite3_column_text "), "]"))
	if len(fields) != 2 {
		return "", "", 0, false
	}
	handle, ok := i.resolveStmtCollectHandle(fields[0], localVars)
	if !ok {
		return "", "", 0, false
	}
	col, err := strconv.Atoi(strings.TrimSpace(fields[1]))
	if err != nil {
		return "", "", 0, false
	}
	return listVar, handle, col, true
}

// stmtCollectConditionHandle extracts the step handle from the loop condition.
func (i *Interp) stmtCollectConditionHandle(condText string, localVars map[string]string) (string, bool) {
	// Slice the bracketed command out of the condition
	// (`...==[sqlite3_step $STMT] ...`): word 0 is the command name, word 1 the
	// `$STMT` handle.
	stepIdx := strings.Index(condText, "[sqlite3_step")
	rest := condText[stepIdx+1:]
	if end := strings.Index(rest, "]"); end >= 0 {
		rest = rest[:end]
	}
	fields := strings.Fields(rest)
	if len(fields) != 2 {
		return "", false
	}
	return i.resolveStmtCollectHandle(fields[1], localVars)
}

// notifyScriptProcs collects the user procedures an unlock-notify callback
// script invokes (notify1-7.4's `db2 unlock_notify unlock_notify` — the
// file-level `proc unlock_notify {}` is what fires): the harness loads them
// into the script interpreter.
func (i *Interp) notifyScriptProcs(script string) []Proc {
	var procs []Proc
	for _, word := range strings.Fields(script) {
		name := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(word), "$"), "::")
		proc, ok := i.procs[name]
		if !ok {
			continue
		}
		dup := false
		for _, p := range procs {
			if p.Name == name {
				dup = true
			}
		}
		if !dup {
			procs = append(procs, *proc)
		}
	}
	return procs
}

// preRegisterNotifyTargets seeds the tracked/dynamic variable sets with the
// variables an unlock_notify callback script in THIS body writes, BEFORE the
// body executes — notify1-6.2.1's `set unlocked 0` reset precedes the
// `db unlock_notify {set unlocked 1}` registration in the body, and the
// reset must still reach the harness as a runtime_expr.
func (i *Interp) preRegisterNotifyTargets(bodyText string) {
	for _, cmd := range parseCommands(bodyText) {
		var script string
		switch {
		case len(cmd) >= 2 && cmd[0].Text == "sqlite3_unlock_notify":
			// No script argument (the C callback evals the fixed proc).
			continue
		case len(cmd) >= 3 && cmd[1].Text == "unlock_notify":
			script = cmd[2].Text
		case len(cmd) >= 3 && cmd[0].Text == "unlock_notify":
			script = cmd[2].Text
		default:
			continue
		}
		if i.trackedVars == nil {
			i.trackedVars = make(map[string]bool)
		}
		if i.dynamicVars == nil {
			i.dynamicVars = make(map[string]bool)
		}
		for _, name := range NotifyScriptVarTargets(script) {
			i.trackedVars[name] = true
			i.dynamicVars[name] = true
		}
	}
}

// commandTestVFS records `testvfs <name>` — the named testvfs wrapper VFS
// (test_vfs.c). The object's option calls (`<name> script <proc>`,
// `<name> filter <methods>`, `<name> devchar <chars>`, ...) dispatch through
// the named-object fallthrough into commandTestVFSConfig.
func commandTestVFS(i *Interp, _ []rawWord, args []string, _ map[string]string) error {
	if len(args) < 1 {
		return nil
	}
	name := args[0]
	if i.testvfsNames == nil {
		i.testvfsNames = make(map[string]bool)
	}
	i.testvfsNames[name] = true
	// `-default 1` makes the wrapper the process DEFAULT VFS: every
	// connection opened afterwards (db and the named handles) routes its
	// I/O through it (pagerfault's faultsim fixtures). `-noshm 1` /
	// `-iversion 1` mark an xShm-less wrapper (e_wal.test's oldvfs: iVersion
	// 1 lacks the version-2 shared-memory methods) — the register_testvfs
	// step's SQL names the marker and the harness fixture consumes it.
	option := ""
	for k := 1; k+1 < len(args); k += 2 {
		switch {
		case args[k] == "-default" && strings.TrimSpace(args[k+1]) != "0":
			option = "default"
		case (args[k] == "-noshm" || args[k] == "-iversion") && strings.TrimSpace(args[k+1]) != "0":
			option = strings.TrimPrefix(args[k], "-")
		}
	}
	i.stmts = append(i.stmts, Stmt{Type: "register_testvfs", Variable: name, SQL: option, TestName: i.curTest})
	return nil
}

// commandSqlite3Backup records `sqlite3_backup CMDNAME DESTHANDLE DESTNAME
// SRCHANDLE SRCNAME` (test_backup.c's backupTestInit): the command object's
// method calls dispatch through the named-object fallthrough in
// dispatchCommand. C's sqlite3_backup_init copies nothing — no step is
// emitted here.
func commandSqlite3Backup(i *Interp, _ []rawWord, args []string, _ map[string]string) error {
	if len(args) != 5 {
		return nil
	}
	name := args[0]
	if i.backupHandles == nil {
		i.backupHandles = make(map[string]backupHandleInfo)
	}
	i.backupHandles[name] = backupHandleInfo{dest: args[1], destDB: args[2], src: args[3], srcDB: args[4]}
	// C sets the command name as the result (objv[1]).
	i.vars[""] = name
	return nil
}

// backupHandleArity reports the argument count each sqlite3_backup method
// takes (false = the method is not recognized here).
func backupHandleArity(method string) (int, bool) {
	switch method {
	case "step":
		return 1, true
	case "finish", "remaining", "pagecount":
		return 0, true
	}
	return 0, false
}

// testvfsOptionArity reports the argument count each testvfs option takes
// (false = the option is not recognized here).
func testvfsOptionArity(opt string) (int, bool) {
	switch opt {
	case "script", "filter", "devchar", "sectorsize", "ioerr", "fullerr", "cantopenerr", "shm":
		return 1, true
	case "delete":
		return 0, true
	}
	return 0, false
}

// commandTestVFSConfig records a testvfs object option call
// (`tvfs script xSync`, `tvfs devchar sequential`, `tvfs filter xSync`):
// SQL carries the option, FunctionProc the script proc (option "script"),
// Variable the option's value.
// commandRegisterCircleGeom records test_rtree.c's `register_circle_geom db`
// (the circle/Qcircle/breadthfirstsearch bundle): the harness installs the
// engine's geometry callbacks on the named connection.
func commandRegisterCircleGeom(i *Interp, _ []rawWord, args []string, _ map[string]string) error {
	if len(args) < 1 {
		return nil
	}
	i.stmts = append(i.stmts, Stmt{Type: "register_rtgeom", SQL: "circle", TestName: i.curTest})
	return nil
}

// commandRegisterBoxGeom records ext/rtree/test_rtreedoc.c's
// `register_box_geom db proc`: the harness installs the box overlap callback
// whose observer executes the named proc (later redefinitions rebind —
// commandProc emits rtgeom_proc update steps from here on).
func commandRegisterBoxGeom(i *Interp, _ []rawWord, args []string, _ map[string]string) error {
	if len(args) < 2 {
		return nil
	}
	if i.rtgeomBoxProcs == nil {
		i.rtgeomBoxProcs = make(map[string]bool)
	}
	i.rtgeomBoxProcs[strings.TrimPrefix(args[1], "::")] = true
	// The callback's write targets become runtime-tracked: the file-level
	// `set ::box_geom_calls 0` resets between cases then emit reset steps
	// (the tvfs script path's seeding, applied to the box bundle).
	if proc, ok := i.procs[strings.TrimPrefix(args[1], "::")]; ok {
		i.seedCallbackTargets(proc.Body)
	}
	step := Stmt{Type: "register_rtgeom", SQL: "box", FunctionProc: strings.TrimPrefix(args[1], "::"), TestName: i.curTest}
	if proc, ok := i.procs[strings.TrimPrefix(args[1], "::")]; ok {
		step.CallbackProcs = []Proc{*proc}
	}
	i.stmts = append(i.stmts, step)
	return nil
}

func commandTestVFSConfig(i *Interp, args []string, cmd string) error {
	if len(args) < 1 {
		return nil
	}
	// test_vfs.c CMD_DELETE deletes the Tcl command (the VFS object); any
	// trailing argument is ignored. pager1-21's `tv delete` must unregister
	// the noShm wrapper before the next reopen, or the default VFS keeps
	// refusing WAL (pager1-35).
	if args[0] == "delete" {
		if i.testvfsNames != nil {
			delete(i.testvfsNames, cmd)
		}
		i.stmts = append(i.stmts, Stmt{Type: "delete_vfs", SQL: cmd, Database: cmd, TestName: i.curTest})
		return nil
	}
	if len(args) < 2 {
		return nil
	}
	step := Stmt{Type: "testvfs_config", Database: cmd, SQL: args[0], Variable: args[1], TestName: i.curTest}
	if args[0] == "shm" && len(args) >= 3 {
		// `tvfs shm FILE VALUE` (test_vfs.c CMD_SHM): the VALUE's bytes are
		// seeded into the fixture's shm buffer for FILE — walfault-12's
		// prep pre-seeds 40 zero bytes so the trial's checkpoint sees a
		// zeroed wal-index header. The bytes travel with the step.
		step.ShmSeed = args[2]
	}
	if args[0] == "script" {
		step.FunctionProc = args[1]
		// The script proc's body travels with the step (the harness loads
		// it into the fixture's callback interpreter).
		if proc, ok := i.procs[strings.TrimPrefix(args[1], "::")]; ok {
			step.CallbackProcs = []Proc{*proc}
			i.seedCallbackTargets(proc.Body)
		}
		if i.testvfsScriptProcs == nil {
			i.testvfsScriptProcs = make(map[string]bool)
		}
		i.testvfsScriptProcs[strings.TrimPrefix(args[1], "::")] = true
	}
	i.stmts = append(i.stmts, step)
	return nil
}

// seedCallbackTargets marks the variables a callback script writes as
// runtime-tracked globals: later `set NAME <value>` resets (the file-level
// `set ::sync_count 0` between walvfs tests) record runtime_expr steps.
func (i *Interp) seedCallbackTargets(body string) {
	if i.trackedVars == nil {
		i.trackedVars = make(map[string]bool)
	}
	if i.dynamicVars == nil {
		i.dynamicVars = make(map[string]bool)
	}
	for _, name := range NotifyScriptVarTargets(body) {
		i.trackedVars[name] = true
		i.dynamicVars[name] = true
	}
}

// AttachLateCallbackProcs post-processes the captured statements: steps that
// NAME a proc before the file defines it (TCL late binding — walvfs's
// `tvfs script xSync` precedes `proc xSync {...}`) carry the proc body from
// here. The interpreter is done executing, so i.procs holds every
// file-level definition.
func (i *Interp) AttachLateCallbackProcs() {
	for idx := range i.stmts {
		s := &i.stmts[idx]
		if s.FunctionProc == "" || len(s.CallbackProcs) > 0 {
			continue
		}
		if proc, ok := i.procs[strings.TrimPrefix(s.FunctionProc, "::")]; ok {
			s.CallbackProcs = []Proc{*proc}
		}
	}
}

// PreScanCallbackTargets seeds the callback write-target sets from the whole
// source BEFORE execution: a file-level `set ::cnt 2` reset can precede BOTH
// the `tvfs script xWrite` binding and the `proc xWrite {...}` definition
// (walvfs-3.x), so neither in-flight seeding point sees it.
func (i *Interp) PreScanCallbackTargets(src string) {
	bodies := preScanProcBodies(src)
	i.seedBoxGeometryCallbackTargets(src, bodies)
	i.seedScriptCallbackTargets(src, bodies)
}

// preScanProcBodies collects every `proc` body in the source, keyed by its
// unqualified name. Later redefinitions overwrite earlier ones, matching TCL.
func preScanProcBodies(src string) map[string]string {
	bodies := make(map[string]string)
	for _, cmd := range parseCommands(src) {
		if len(cmd) >= 4 && cmd[0].Text == "proc" {
			bodies[strings.TrimPrefix(cmd[1].Text, "::")] = cmd[3].Text
		}
	}
	return bodies
}

// seedBoxGeometryCallbackTargets seeds the write targets of every proc
// registered with register_box_geom (rtreedoc2 resets between MATCH cases).
func (i *Interp) seedBoxGeometryCallbackTargets(src string, bodies map[string]string) {
	boxProcs := map[string]bool{}
	for _, cmd := range parseCommands(src) {
		if len(cmd) >= 3 && cmd[0].Text == "register_box_geom" {
			boxProcs[strings.TrimPrefix(cmd[2].Text, "::")] = true
		}
	}
	for name := range boxProcs {
		if body, ok := bodies[name]; ok {
			i.seedCallbackTargets(body)
		}
	}
}

// seedScriptCallbackTargets seeds write targets from `script` bindings and
// `db busy [list busy_handler ...]` callbacks.
func (i *Interp) seedScriptCallbackTargets(src string, bodies map[string]string) {
	for _, cmd := range parseCommands(src) {
		if len(cmd) >= 3 && cmd[1].Text == "script" {
			if body, ok := bodies[strings.TrimPrefix(cmd[2].Text, "::")]; ok {
				i.seedCallbackTargets(body)
			}
		}
		i.seedBusyHandlerCallbackTarget(cmd, bodies)
	}
}

// seedBusyHandlerCallbackTarget seeds the body of a `db busy [list ...]`
// busy-handler proc (e_walckpt's busy_handler_counter).
func (i *Interp) seedBusyHandlerCallbackTarget(cmd []rawWord, bodies map[string]string) {
	if len(cmd) < 3 || cmd[0].Text != "db" || cmd[1].Text != "busy" {
		return
	}
	procName := busyHandlerProcName(cmd[2].Text)
	if procName == "" {
		return
	}
	if body, ok := bodies[procName]; ok {
		i.seedCallbackTargets(body)
	}
}

// busyHandlerProcName extracts the proc name from a `db busy <script>` word:
// the script is `[list <proc> <fixed args>]` — the first word after "list".
func busyHandlerProcName(script string) string {
	fields := strings.Fields(strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(script), "["), "]")))
	if len(fields) >= 2 && fields[0] == "list" {
		return strings.TrimPrefix(fields[1], "::")
	}
	if len(fields) >= 1 && fields[0] != "list" {
		return strings.TrimPrefix(fields[0], "::")
	}
	return ""
}

// faultsimCaptureScript executes script and returns the statements it
// captured (pulled out of the main stream): the faultsim -prep/-body bodies
// become the step trees the harness replays per trial.
func (i *Interp) faultsimCaptureScript(script string, localVars map[string]string) []Stmt {
	mark := len(i.stmts)
	i.execScript(script, localVars)
	captured := append([]Stmt(nil), i.stmts[mark:]...)
	i.stmts = i.stmts[:mark]
	return captured
}

// faultsimTestPatterns extracts the (rc, result) pattern list from the -test
// script: the `faultsim_test_result <list>...` call's arguments (each a
// braced two-element list). The class's own injected-error list is appended
// by the harness (faultsim_test_result_int prepends -injecterrlist).
func faultsimTestPatterns(testScript string) []string {
	for _, cmd := range parseCommands(testScript) {
		if len(cmd) >= 2 && cmd[0].Text == "faultsim_test_result" {
			patterns := make([]string, 0, len(cmd)-1)
			for _, w := range cmd[1:] {
				patterns = append(patterns, strings.TrimSpace(w.Text))
			}
			return patterns
		}
	}
	return nil
}

// commandDoFaultsimTest records do_faultsim_test NAME ?-faults LIST?
// -prep {..} -body {..} -test {..} (malloc_common.tcl): ONE dynamic step —
// the harness owns the trial loop (the trial count is a runtime property:
// stop at the first trial whose injected-fault count is zero).
func commandDoFaultsimTest(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	if len(args) < 1 {
		return nil
	}
	name := args[0]
	faults := "ioerr-transient ioerr-persistent full"
	prepRaw, bodyRaw, testRaw := "", "", ""
	// args excludes the command name: the option sits at args[k] (rawWords
	// [k+1]) and its braced value at args[k+1] (rawWords[k+2]).
	for k := 1; k+1 < len(args); k += 2 {
		switch args[k] {
		case "-faults":
			faults = args[k+1]
		case "-prep":
			prepRaw = rawWords[k+2].Text
		case "-body":
			bodyRaw = rawWords[k+2].Text
		case "-test":
			testRaw = rawWords[k+2].Text
		}
	}
	previous := i.curTest
	i.curTest = name
	prep := i.faultsimCaptureScript(prepRaw, localVars)
	body := i.faultsimCaptureScript(bodyRaw, localVars)
	i.curTest = previous
	i.stmts = append(i.stmts, Stmt{
		Type:         "faultsim_test",
		Variable:     name,
		SQL:          faults,
		Prep:         prep,
		Body:         body,
		TestScript:   testRaw,
		TestPatterns: faultsimTestPatterns(testRaw),
		TestName:     name,
	})
	return nil
}

// mallocTestOptions carries the do_malloc_test script options (the braced
// option values, brace-stripped like the faultsim shapes).
type mallocTestOptions struct {
	tclPrep, sqlPrep, tclBody, sqlBody, cleanup string
}

// parseMallocTestArgs splits a do_malloc_test argument list into its name
// and option scripts. An unknown option is fatal for the file (never
// silently skipped).
func parseMallocTestArgs(rawWords []rawWord, args []string) (string, mallocTestOptions, error) {
	if len(args) < 1 {
		return "", mallocTestOptions{}, nil
	}
	var opts mallocTestOptions
	for k := 1; k+1 < len(args); k += 2 {
		switch args[k] {
		case "-tclprep":
			opts.tclPrep = rawWords[k+2].Text
		case "-sqlprep":
			opts.sqlPrep = rawWords[k+2].Text
		case "-tclbody":
			opts.tclBody = rawWords[k+2].Text
		case "-sqlbody":
			opts.sqlBody = rawWords[k+2].Text
		case "-cleanup":
			opts.cleanup = rawWords[k+2].Text
		default:
			return "", opts, &UnsupportedCommandError{Cmd: "do_malloc_test " + args[k]}
		}
	}
	return args[0], opts, nil
}

// execMallocScript runs one do_malloc_test Tcl script through the
// interpreter (a missing script is a no-op arm).
func (i *Interp) execMallocScript(script string, localVars map[string]string) error {
	if script == "" {
		return nil
	}
	return i.execScript(script, localVars)
}

// emitMallocSQLStep records one do_malloc_test SQL script (-sqlprep/-sqlbody)
// as a query/exec step: it must succeed (the trial's do_test compares the
// (handled-failure, value) pair with {1 1}).
func (i *Interp) emitMallocSQLStep(sql, name string, localVars map[string]string) {
	sql = i.bindSQLParams(sql, localVars)
	if strings.TrimSpace(sql) == "" {
		return
	}
	kind := "exec"
	if isQueryStmt(lastStatement(sql)) {
		kind = "query"
	}
	i.stmts = append(i.stmts, Stmt{Type: kind, SQL: sql, TestName: name})
}

// commandDoMallocTest records do_malloc_test NAME ?-tclprep S? ?-sqlprep S?
// ?-tclbody S? ?-sqlbody SQL? ?-cleanup S? (malloc_common.tcl:416). Every
// trial deletes test.db* and opens an EMPTY database before running
// prep/body/cleanup; the first trial injects no malloc failure, so the
// observable contract without fault injection is: a fresh empty database,
// then the prep scripts, the SQL body (it must succeed), then the cleanup.
// The reset is load-bearing: fts3expr-6.1's CREATE VIRTUAL TABLE t1 only
// succeeds because the malloc section reset the database (fts3expr.test
// 4.1 created t1 with different columns).
func commandDoMallocTest(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	name, opts, err := parseMallocTestArgs(rawWords, args)
	if err != nil || name == "" {
		return err
	}
	previous := i.curTest
	i.curTest = name
	defer func() { i.curTest = previous }()
	// The per-trial fresh database (malloc_common.tcl:440-447).
	i.stmts = append(i.stmts, Stmt{Type: "reset_db"})
	if err := i.execMallocScript(opts.tclPrep, localVars); err != nil {
		return err
	}
	i.emitMallocSQLStep(opts.sqlPrep, name, localVars)
	i.emitMallocSQLStep(opts.sqlBody, name, localVars)
	if err := i.execMallocScript(opts.tclBody, localVars); err != nil {
		return err
	}
	return i.execMallocScript(opts.cleanup, localVars)
}

// commandFaultsimSave records the faultsim snapshot steps: the file pair
// copies of test.db* (tester.tcl's db_save/db_restore family).
func commandFaultsimSave(i *Interp, rawWords []rawWord, args []string, _ map[string]string) error {
	step := Stmt{Type: "faultsim_save", TestName: i.curTest}
	i.stmts = append(i.stmts, step)
	return nil
}

func commandFaultsimSaveClose(i *Interp, rawWords []rawWord, args []string, _ map[string]string) error {
	i.stmts = append(i.stmts, Stmt{Type: "faultsim_save_close", TestName: i.curTest})
	i.vars[""] = ""
	return nil
}

func commandFaultsimRestore(i *Interp, rawWords []rawWord, args []string, _ map[string]string) error {
	i.stmts = append(i.stmts, Stmt{Type: "faultsim_restore", TestName: i.curTest})
	return nil
}

func commandFaultsimRestoreReopen(i *Interp, rawWords []rawWord, args []string, _ map[string]string) error {
	i.stmts = append(i.stmts, Stmt{Type: "faultsim_restore_reopen", TestName: i.curTest})
	return nil
}
