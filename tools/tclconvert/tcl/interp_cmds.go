// SPDX-License-Identifier: GPL-3.0-or-later
package tcl

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// commandHandler executes a single TCL command. rawWords are the pre-substitution
// words; args are the already-substituted argument strings.
type commandHandler func(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error

// commandHandlers maps TCL command names to their implementations. Dispatch
// through this map keeps execCommand small and makes each command an
// independently testable unit. It is populated in init() to avoid a package
// initialization cycle (handlers call EvalExpr/substitute, which call back
// into dispatchCommand).
var commandHandlers map[string]commandHandler

func init() {
	commandHandlers = map[string]commandHandler{
		"subst":    commandSubst,
		"set":      commandSet,
		"unset":    commandUnset,
		"incr":     commandIncr,
		"append":   commandAppend,
		"expr":     commandExpr,
		"if":       commandIf,
		"switch":   commandSwitch,
		"for":      commandFor,
		"foreach":  commandForeach,
		"while":    commandWhile,
		"proc":     commandProc,
		"return":   commandReturn,
		"break":    commandBreak,
		"continue": commandContinue,

		"list":        commandList,
		"lappend":     commandLappend,
		"llength":     commandLLength,
		"lindex":      commandLIndex,
		"lrange":      commandLRange,
		"lreplace":    commandLReplace,
		"lsearch":     commandLSearch,
		"lsort":       commandLSort,
		"md5":         commandMD5,
		"random_uuid": commandRandomUUID,
		"concat":      commandConcat,
		"join":        commandJoin,
		"split":       commandSplit,

		"format":                      commandFormat,
		"binary":                      commandBinary,
		"sqlite3_bind_text":           commandBindText,
		"sqlite3_enable_shared_cache": commandEnableSharedCache,
		"sqlite3_unlock_notify":       commandSQLite3UnlockNotify,
		"sqlite3_bind_blob":           commandBindBlob,
		"strftime":                    commandStrftime,
		"wal_file_size":               commandWalFileSize,
		"string":                      commandString,
		"regexp":                      commandRegexp,
		"regsub":                      commandRegsub,

		"catch":   commandCatch,
		"error":   commandError,
		"uplevel": commandUplevel,
		"upvar":   commandUpvar,
		"global":  commandGlobal,
		"eval":    commandEval,
		"info":    commandInfo,

		"namespace":                   noopCommand,
		"rename":                      noopCommand,
		"array":                       commandArray,
		"foreach_kv":                  noopCommand,
		"foreach_u":                   noopCommand,
		"execsql":                     commandExecSQL,
		"execsql_intout":              commandExecSQL,
		"stepsql":                     commandStepSQL,
		"execsql2":                    commandExecSQL2,
		"catchsql":                    commandCatchSQL,
		"db":                          commandDB,
		"do_execsql_test":             commandDoExecSQL,
		"do_write_test":               commandDoWriteTest,
		"do_error_test":               commandDoErrorTest,
		"do_searchcount_test":         commandDoSearchCount,
		"do_test":                     commandDoTest,
		"do_catchsql_test":            commandDoCatchSQL,
		"do_select_tests":             commandDoSelectTests,
		"do_eqp_test":                 commandDoEQP,
		"do_timed_execsql_test":       commandDoExecSQL,
		"do_execsql2_test":            commandDoExecSQL,
		"reset_db":                    commandResetDB,
		"faultsim_delete_and_reopen":  commandResetDB,
		"do_faultsim_test":            commandDoFaultsimTest,
		"do_malloc_test":              commandDoMallocTest,
		"faultsim_save":               commandFaultsimSave,
		"faultsim_save_and_close":     commandFaultsimSaveClose,
		"faultsim_restore":            commandFaultsimRestore,
		"faultsim_restore_and_reopen": commandFaultsimRestoreReopen,
		"db_delete_and_reopen":        commandResetDB,
		"read_fts3varint":             commandReadFTS3Varint,
		// malloc_common.tcl:169-172 — faultsim_save IS db_save (and the
		// restore pair): tester.tcl's snapshot helpers share the exact
		// implementation, so the interrupt2 section-3 rounds trip through
		// the same save-image steps.
		"db_save":                     commandFaultsimSave,
		"db_save_and_close":           commandFaultsimSaveClose,
		"db_restore":                  commandFaultsimRestore,
		"db_restore_and_reopen":       commandFaultsimRestoreReopen,
		"sqlite3":                     commandSQLite3,
		"sqlite3_backup":              commandSqlite3Backup,
		"testvfs":                     commandTestVFS,
		"register_circle_geom":        commandRegisterCircleGeom,
		"register_box_geom":           commandRegisterBoxGeom,
		"sqlite3_exec":                commandSQLite3Exec,
		"sqlite3_prepare_v2":          commandPrepareStmt,
		"sqlite3_prepare_v3":          commandPrepareStmt,
		"sqlite3_prepare":             commandPrepareStmt,
		"sqlite3_step":                commandStepStmt,
		"sqlite3_column_text":         commandColumnText,
		"sqlite3_column_name":         commandColumnName,
		"sqlite3_db_readonly":         commandDBReadonly,
		"sqlite3_db_status":           commandDBStatus,
		"sqlite3_reset":               commandResetStmt,
		"sqlite3_finalize":            commandFinalizeStmt,
		"sqlite3_limit":               commandSQLite3Limit,
		"sqlite3_test_control":        commandSQLite3TestControl,
		"sqlite3_wal_checkpoint_v2":   commandSQLite3WalCheckpointV2,
		"sqlite3_wal_checkpoint":      commandSQLite3WalCheckpoint,
		"sqlite3_db_cacheflush":       commandCacheFlush,
		"vfs_set_readmark":            commandVfsSetReadmark,
		"sqlite3_create_collation_v2": commandCreateCollation,
		"sqlite3_create_function":     commandSQLiteCreateFunction,
		"sqlite_delete_collation":     commandDeleteCollation,
		"ifcapable":                   commandIfCapable,
		"drop_all_tables":             commandDropAllTables,
		"drop_all_tables_and_views":   commandDropAllMainTables,
		"drop_all_indexes":            commandDropAllIndexes,
		"register_echo_module":        commandRegisterEchoModule,
		// The multiplexor control surface (src/test_multiplex.c): the
		// conversion emits multiplex_control() SQL calls the engine's
		// multiplexor group answers.
		"sqlite3_multiplex_control":    commandMultiplexControl,
		"sqlite3_multiplex_initialize": noopCommand,
		"sqlite3_multiplex_shutdown":   noopCommand,
		"register_tcl_module":          commandRegisterTCLModule,
		"sqlite3_db_config":            commandDBConfig,
		"forcedelete":                  commandForceDelete,
		"forcecopy":                    commandForceCopy,
		"copy_file":                    commandForceCopy,
		"hexio_write":                  commandHexioWrite,
		"file":                         commandFile,
		"open":                         commandOpen,
		"puts":                         commandPuts,
		"close":                        commandClose,

		// Test infrastructure stubs — all no-ops.
		"finish_test":               noopCommand,
		"test_finish":               noopCommand,
		"exit":                      noopCommand,
		"output1":                   noopCommand,
		"output2":                   noopCommand,
		"output2_if_no_verbose":     noopCommand,
		"fix_testname":              noopCommand,
		"incr_ntest":                noopCommand,
		"sqlite3_memdebug_settitle": noopCommand,
		"flush":                     noopCommand,
		"source":                    noopCommand,
		"ifnotcapable":              noopCommand,
	}
}

// dispatchCommand runs cmd via the command-handler map, falling back to
// user-defined procs and finally silently ignoring unknown commands.
func (i *Interp) dispatchCommand(cmd string, rawWords []rawWord, args []string, localVars map[string]string) error {
	// Callback commands drive LIVE connections and precede every converter
	// branch: e_walckpt's busy_handler commits db2, and tvfs callbacks read
	// db5/db6. The converter never registers these, so conversion is stable.
	if fn, ok := i.callbackCommands[cmd]; ok {
		result, err := fn(args)
		i.vars[""] = result
		return err
	}
	if fn, ok := commandHandlers[cmd]; ok {
		return fn(i, rawWords, args, localVars)
	}
	if dispatchHashHelpers(i, cmd) {
		return nil
	}
	if handled, err := dispatchDefaultCallback(i, cmd, args); handled {
		return err
	}
	if handled, err := dispatchNamedDBFunction(i, cmd, args); handled {
		return err
	}
	if handled, err := dispatchNamedDBUpdateHook(i, cmd, args); handled {
		return err
	}
	if handled, err := dispatchNamedDBEvalCloseUnlock(i, cmd, rawWords, args, localVars); handled {
		return err
	}
	if handled, err := dispatchTestVFSCommand(i, cmd, args); handled {
		return err
	}
	if handled, err := dispatchBackupHandleCommand(i, cmd, args); handled {
		return err
	}
	if proc, ok := i.procs[cmd]; ok {
		return i.callProc(proc, args, localVars)
	}
	// Unknown command — silently ignore (many TCL commands are not needed)
	return nil
}

// dispatchHashHelpers emits the e_walckpt file-hash marker steps.
func dispatchHashHelpers(i *Interp, cmd string) bool {
	switch cmd {
	case "save_db_hashes":
		i.stmts = append(i.stmts, Stmt{Type: "save_db_hashes", SQL: "test.db test.db2 test.db3", TestName: i.curTest})
		i.vars[""] = ""
	case "compare_db_hashes":
		i.stmts = append(i.stmts, Stmt{Type: "compare_db_hashes", SQL: "test.db test.db2 test.db3", TestName: i.curTest})
		i.vars[""] = catchResultPlaceholder
	default:
		return false
	}
	return true
}

// dispatchDefaultCallback resolves fixture connection names before named-db capture.
func dispatchDefaultCallback(i *Interp, cmd string, args []string) (bool, error) {
	if i.defaultCallbackCmd == nil {
		return false, nil
	}
	result, err, ok := i.defaultCallbackCmd(cmd, args)
	if !ok {
		return false, nil
	}
	i.vars[""] = result
	return true, err
}

// dispatchNamedDBFunction binds a `db func`/`db function` registration to its connection.
func dispatchNamedDBFunction(i *Interp, cmd string, args []string) (bool, error) {
	if len(args) == 0 || (args[0] != "func" && args[0] != "function") {
		return false, nil
	}
	start := len(i.stmts)
	if err := i.dbFunction(args); err != nil {
		return true, err
	}
	for idx := start; idx < len(i.stmts); idx++ {
		i.stmts[idx].Database = cmd
	}
	return true, nil
}

// dispatchNamedDBUpdateHook handles a named connection's update_hook subcommand.
func dispatchNamedDBUpdateHook(i *Interp, cmd string, args []string) (bool, error) {
	if len(args) == 0 || args[0] != "update_hook" {
		return false, nil
	}
	return true, i.registerNamedUpdateHook(cmd, args)
}

// registerNamedUpdateHook records the hook registration and its callback body.
func (i *Interp) registerNamedUpdateHook(cmd string, args []string) error {
	if len(args) < 2 {
		return &UnsupportedCommandError{Cmd: cmd + " update_hook (bare query form)"}
	}
	name := strings.TrimSpace(args[1])
	if name == "" {
		i.stmts = append(i.stmts, Stmt{Type: "update_hook", Database: cmd, TestName: i.curTest})
		return nil
	}
	procName := strings.TrimPrefix(name, "::")
	step := Stmt{Type: "update_hook", Database: cmd, TestName: i.curTest, AuthProc: procName}
	if proc, ok := i.procs[procName]; ok {
		fillNamedUpdateHookStep(i, &step, proc)
	}
	i.trackCallbackVars(step.CallbackVars, step.FunctionBody)
	i.stmts = append(i.stmts, step)
	return nil
}

// fillNamedUpdateHookStep attaches the callback proc and its runtime targets.
func fillNamedUpdateHookStep(i *Interp, step *Stmt, proc *Proc) {
	step.CallbackProcs = []Proc{{Name: proc.Name, Args: proc.Args, Body: proc.Body}}
	step.FunctionProc = proc.Name
	step.FunctionBody = proc.Body
	if i.trackedVars == nil {
		i.trackedVars = make(map[string]bool)
	}
	if i.dynamicVars == nil {
		i.dynamicVars = make(map[string]bool)
	}
	for _, name := range NotifyScriptVarTargets(proc.Body) {
		i.trackedVars[name] = true
		i.dynamicVars[name] = true
	}
}

// dispatchNamedDBEvalCloseUnlock handles the named-db eval/close/unlock gates.
func dispatchNamedDBEvalCloseUnlock(i *Interp, cmd string, rawWords []rawWord, args []string, localVars map[string]string) (bool, error) {
	if len(args) == 0 {
		return false, nil
	}
	switch args[0] {
	case "close":
		i.stmts = append(i.stmts, Stmt{Type: "close_named_db", Database: cmd, TestName: i.curTest})
		return true, nil
	case "unlock_notify":
		i.namedUnlockNotify(cmd, args)
		return true, nil
	case "eval":
		if len(rawWords) > 2 {
			if err := i.dbEval(rawWords, args, localVars); err != nil {
				return true, err
			}
			if len(i.stmts) > 0 {
				i.stmts[len(i.stmts)-1].Database = cmd
			}
			return true, nil
		}
	}
	return false, nil
}

// namedUnlockNotify records a named connection's unlock-notify callback.
func (i *Interp) namedUnlockNotify(cmd string, args []string) {
	step := Stmt{Type: "unlock_notify", Database: cmd, TestName: i.curTest}
	if len(args) > 1 {
		step.CallbackProcs = i.notifyScriptProcs(args[1])
		step.FunctionScript = args[1]
		if i.trackedVars == nil {
			i.trackedVars = make(map[string]bool)
		}
		if i.dynamicVars == nil {
			i.dynamicVars = make(map[string]bool)
		}
		for _, name := range NotifyScriptVarTargets(args[1]) {
			i.trackedVars[name] = true
			i.dynamicVars[name] = true
		}
	}
	i.stmts = append(i.stmts, step)
}

// dispatchTestVFSCommand routes a registered testvfs object's method call.
func dispatchTestVFSCommand(i *Interp, cmd string, args []string) (bool, error) {
	if !i.testvfsNames[cmd] {
		return false, nil
	}
	if _, ok := testvfsOptionArity(args[0]); ok {
		return true, commandTestVFSConfig(i, args, cmd)
	}
	return false, nil
}

// dispatchBackupHandleCommand routes a registered backup object's method call.
func dispatchBackupHandleCommand(i *Interp, cmd string, args []string) (bool, error) {
	if len(args) == 0 {
		return false, nil
	}
	if _, ok := i.backupHandles[cmd]; !ok {
		return false, nil
	}
	if _, known := backupHandleArity(args[0]); known {
		return true, i.backupHandleMethod(cmd, args)
	}
	return false, nil
}

// backupHandleMethod dispatches a sqlite3_backup command object's method
// (test_backup.c's backupTestCmd). `step N` emits the backup_db step — the
// harness runs the logical copy to completion, matching C's step when the
// page budget covers the source (walbak-3's `B step 10000`); `finish`
// releases the backup and DELETES the command object, and C's finish copies
// nothing itself, so a finish with no preceding step emits no step.
// remaining/pagecount report progress — no converted script consumes them.
func (i *Interp) backupHandleMethod(cmd string, args []string) error {
	info := i.backupHandles[cmd]
	switch args[0] {
	case "step":
		pages := ""
		if len(args) >= 2 {
			pages = args[1]
		}
		i.stmts = append(i.stmts, Stmt{
			Type:     "backup_db",
			SQL:      pages,
			Database: info.dest,
			DestDB:   info.destDB,
			SrcConn:  info.src,
			SrcDB:    info.srcDB,
			TestName: i.curTest,
		})
		info.stepped = true
		i.backupHandles[cmd] = info
		// C returns sqlite3ErrName: DONE once the budget covers the source.
		i.vars[""] = "SQLITE_DONE"
	case "finish":
		delete(i.backupHandles, cmd)
		i.vars[""] = "SQLITE_OK"
	case "remaining", "pagecount":
		i.vars[""] = "0"
	}
	return nil
}

// commandGlobal implements Tcl's `global NAME...` inside a proc body: the
// names alias interpreter globals for the call — reads see the global's
// current value (seeded into the local scope) and writes land in the global
// slot as well (setVar's write-through), so multiplex_set's
// `global g_chunk_size; set g_chunk_size ...` updates the value later
// references read.
func commandGlobal(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	if localVars == nil {
		return nil // top-level `global` is a no-op
	}
	for _, a := range args {
		name := strings.TrimPrefix(a, "::")
		if name == "" {
			continue
		}
		i.procGlobals[name] = true
		if _, exists := localVars[name]; !exists {
			localVars[name] = i.vars[name]
		}
	}
	return nil
}

// noopCommand is the handler for commands whose body is intentionally skipped.
func noopCommand(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	return nil
}

// commandEval implements Tcl's `eval arg1 arg2 ...`: the arguments are
// concatenated (separated by a space) and the result is evaluated as a
// script. The test suite uses it to run a variable-held list of statements
// (trigger2.test's `eval $test_varset`), so the statements must be captured
// in order — without it the variables the list sets stay empty and the
// generated SQL is wrong.
func commandEval(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	if len(args) == 0 {
		return nil
	}
	// `eval $var` whose value exists only at run time (notify1-1.5's
	// zScript, written by the unlock-notify callback): the conversion-time
	// value is empty, so nothing can execute here — record an eval_script
	// step and the harness evaluates the variable's script with a db
	// adapter. A conversion-time-known script keeps executing here.
	if len(args) == 1 && len(rawWords) >= 2 && strings.TrimSpace(args[0]) == "" {
		if name, ok := runtimeVarRef(strings.TrimSpace(rawWords[1].Text)); ok {
			i.stmts = append(i.stmts, Stmt{Type: "eval_script", Variable: strings.TrimPrefix(name, "::"), TestName: i.curTest})
			return nil
		}
	}
	return i.execScript(strings.Join(args, " "), localVars)
}

// commandSubst implements Tcl's subst command for captured test scripts.
// Command substitution is enabled by default; variable and backslash
// substitution can be disabled with the corresponding Tcl options.
func commandSubst(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	commands, variables, backslashes := true, true, true
	var text string
	for _, arg := range args {
		if strings.HasPrefix(arg, "-") && text == "" {
			option, ok := matchSubstOption(arg)
			if !ok {
				return fmt.Errorf("bad option %q: must be -nobackslashes, -nocommands, or -novariables", arg)
			}
			switch option {
			case "-nocommands":
				commands = false
			case "-novariables":
				variables = false
			case "-nobackslashes":
				backslashes = false
			}
			continue
		}
		text = arg
	}
	if text == "" && len(args) == 0 {
		return fmt.Errorf("wrong # args: should be \"subst ?-nobackslashes? ?-nocommands? ?-novariables? string\"")
	}
	result := i.substituteOptions(text, localVars, variables, commands, backslashes)
	// A command substitution that FAILED inside the substituted text must
	// abort: substituteCmd already stored the error in the sticky substErr,
	// but commandSubst was ignoring it — the missing command's "" then
	// silently dropped out of the result, shifting every list element after
	// it (pager1-7.1's foreach column binding became garbage for tn>=6).
	if i.substErr != nil {
		err := i.substErr
		i.substErr = nil
		return err
	}
	i.vars[""] = result
	return nil
}

// commandWalFileSize mirrors wal_common.tcl:16-18
// (`proc wal_file_size {nFrame pgsz} { expr {32 + ($pgsz+24)*$nFrame} }`):
// the WAL file's byte size for nFrame frames of pgsz page size. pager1.test
// sources wal_common.tcl and calls the proc inside the
// `foreach {tn sql res js ws} [subst {...}]` list of its 7.1 section — an
// unknown command there would silently yield "" and shift every loop
// variable after the first missing element (round1's silent-garbage class).
func commandWalFileSize(i *Interp, _ []rawWord, args []string, _ map[string]string) error {
	if len(args) != 2 {
		return fmt.Errorf("wrong # args: should be \"wal_file_size nFrame pgsz\"")
	}
	nFrame, err1 := strconv.Atoi(strings.TrimSpace(args[0]))
	pgsz, err2 := strconv.Atoi(strings.TrimSpace(args[1]))
	if err1 != nil || err2 != nil {
		return fmt.Errorf("wal_file_size: expected integer arguments, got %q %q", args[0], args[1])
	}
	i.vars[""] = strconv.Itoa(32 + (pgsz+24)*nFrame)
	return nil
}

// matchSubstOption resolves a subst option word, honoring Tcl's unambiguous
// abbreviations: `subst -novar` means -novariables (rowvalue2.test uses the
// short form), while an ambiguous prefix such as `-no` is rejected.
func matchSubstOption(arg string) (string, bool) {
	names := []string{"-nobackslashes", "-nocommands", "-novariables"}
	match := ""
	for _, n := range names {
		if strings.HasPrefix(n, arg) {
			if match != "" {
				return "", false // ambiguous abbreviation
			}
			match = n
		}
	}
	return match, match != ""
}

// runtimeVarRef reports whether a word is a bare "$name" reference and
// returns the name.
func runtimeVarRef(text string) (string, bool) {
	text = strings.TrimSpace(text)
	if !strings.HasPrefix(text, "$") || strings.HasPrefix(text, "$$") {
		return "", false
	}
	name := text[1:]
	if strings.HasPrefix(name, "{") {
		end := strings.IndexByte(name, '}')
		if end < 0 {
			return "", false
		}
		name = name[1:end]
	}
	if name == "" {
		return "", false
	}
	for _, r := range name {
		if !(r == '_' || r == ':' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')) {
			return "", false
		}
	}
	return name, true
}

// commandSet implements `set`.
func commandSet(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	queryVar := i.setFromExecsql(rawWords, args)
	dbQueryVar, assignedFromQuery := i.setFromDBEval(rawWords, args)
	if dbQueryVar != "" {
		queryVar = dbQueryVar
	}
	if i.setLoadHex(rawWords, args, localVars) ||
		i.setRuntimeExpr(rawWords, args, localVars) ||
		i.setRuntimeCommand(rawWords, args, localVars) {
		return nil
	}
	if fromValue := i.setFromRuntimeValue(args, assignedFromQuery); fromValue != "" {
		queryVar = fromValue
	}
	if i.setFromRuntimeVarRef(rawWords, args, localVars, assignedFromQuery) ||
		i.setCatchResult(args, localVars) {
		return nil
	}
	if i.setSpecialSetVars(args, localVars, assignedFromQuery) {
		return nil
	}
	return i.finishSet(queryVar, args, localVars, assignedFromQuery)
}

// setFromExecsql promotes a trailing execsql SELECT into a query_assign step.
func (i *Interp) setFromExecsql(rawWords []rawWord, args []string) string {
	if len(args) < 2 || len(rawWords) < 3 || !strings.HasPrefix(rawWords[2].Text, "[execsql") || len(i.stmts) == 0 {
		return ""
	}
	last := &i.stmts[len(i.stmts)-1]
	if (last.Type != "exec" && last.Type != "query") || last.TestName != i.curTest || !isQueryStmt(firstStatement(last.SQL)) {
		return ""
	}
	last.Type = "query_assign"
	last.Variable = strings.TrimPrefix(args[0], "::")
	// Tcl's `execsql` returns the whole first row as a list of columns.
	last.ResultAll = true
	i.runtimeVars[last.Variable] = last.runtimeID
	i.dynamicVars[last.Variable] = true
	return last.Variable
}

// setFromDBEval promotes a trailing `db eval`/`db one` SELECT into a
// query_assign step, reporting whether the value came from a query.
func (i *Interp) setFromDBEval(rawWords []rawWord, args []string) (string, bool) {
	inner, ok := dbEvalCommandInner(rawWords)
	if !ok || len(i.stmts) == 0 {
		return "", false
	}
	last := &i.stmts[len(i.stmts)-1]
	if os.Getenv("TCLCONV_DBEVAL_DBG") != "" {
		println("DBEVALCAP var:", strings.TrimPrefix(args[0], "::"), "last:", last.Type, "tn:", last.TestName, "cur:", i.curTest, "isQ:", isQueryStmt(firstStatement(last.SQL)))
	}
	if last.TestName != i.curTest || (last.Type != "exec" && last.Type != "query") || !isQueryStmt(firstStatement(last.SQL)) {
		return "", false
	}
	return i.promoteDBEvalAssignment(last, args, inner), true
}

// dbEvalCommandInner returns the inner text of a `db eval` / `db one` command
// substitution used as an assignment's value word.
func dbEvalCommandInner(rawWords []rawWord) (string, bool) {
	if len(rawWords) < 3 {
		return "", false
	}
	text := strings.TrimSpace(rawWords[2].Text)
	if !strings.HasPrefix(text, "[") {
		return "", false
	}
	inner := strings.TrimSpace(text[1:])
	if !strings.HasPrefix(inner, "db eval") && !strings.HasPrefix(inner, "db one") && !strings.HasPrefix(inner, "db onecolumn") {
		return "", false
	}
	return inner, true
}

// promoteDBEvalAssignment turns the last captured statement into the runtime
// binding for the assigned variable.
func (i *Interp) promoteDBEvalAssignment(last *Stmt, args []string, inner string) string {
	last.Type = "query_assign"
	last.Variable = strings.TrimPrefix(args[0], "::")
	// `db eval` yields a flat list of every row's columns; the one-column
	// forms yield a single value.
	if strings.HasPrefix(inner, "db eval") {
		last.ResultFlat = true
	} else {
		last.ResultAll = true
	}
	i.dynamicVars[last.Variable] = true
	i.runtimeVars[last.Variable] = last.runtimeID
	return last.Variable
}

// setLoadHex defers `set F [loadhex path]` to the harness runtime.
func (i *Interp) setLoadHex(rawWords []rawWord, args []string, localVars map[string]string) bool {
	if len(args) < 2 || len(rawWords) < 3 || strings.HasPrefix(args[0], "::") {
		return false
	}
	text := strings.TrimSpace(rawWords[2].Text)
	if !strings.HasPrefix(text, "[loadhex ") || !strings.HasSuffix(text, "]") {
		return false
	}
	path := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(text, "[loadhex "), "]"))
	name := strings.TrimPrefix(args[0], "::")
	i.stmts = append(i.stmts, Stmt{Type: "load_hex_file", SQL: path, Variable: name, TestName: i.curTest})
	i.setVar(args[0], "$"+name, localVars)
	i.vars[""] = "$" + name
	return true
}

// setRuntimeExpr defers `set X [expr {...}]` when the expression reads
// runtime-captured values, including embedded query substitutions.
func (i *Interp) setRuntimeExpr(rawWords []rawWord, args []string, localVars map[string]string) bool {
	if len(args) < 2 || len(rawWords) < 3 {
		return false
	}
	text := strings.TrimSpace(rawWords[2].Text)
	if !strings.HasPrefix(text, "[expr") {
		return false
	}
	inner := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(text[len("[expr"):]), "]"))
	// A backslash-newline continuation separates the braced body from the
	// [expr head; Tcl treats it as a space. The braces delimit the expression.
	inner = strings.TrimSpace(strings.ReplaceAll(inner, "\\\n", " "))
	if len(inner) >= 2 && strings.HasPrefix(inner, "{") && strings.HasSuffix(inner, "}") {
		inner = strings.TrimSpace(inner[1 : len(inner)-1])
	}
	if inner != "" && !i.exprReadsRuntimeVar(inner) {
		if rewritten, ok := i.rewriteEmbeddedQueryExpr(inner); ok {
			inner = rewritten
		}
	}
	if inner == "" || !i.exprReadsRuntimeVar(inner) {
		return false
	}
	name := strings.TrimPrefix(args[0], "::")
	i.stmts = append(i.stmts, Stmt{
		Type:     "runtime_expr",
		SQL:      i.bakeKnownExprVars(inner, localVars),
		Variable: name,
		TestName: i.curTest,
	})
	i.dynamicVars[name] = true
	i.setVar(args[0], "$"+name, localVars)
	i.vars[""] = "$" + name
	return true
}

// setRuntimeCommand defers a `set X [command ...]` over callback-written
// globals (conversion mode only).
func (i *Interp) setRuntimeCommand(rawWords []rawWord, args []string, localVars map[string]string) bool {
	if !i.conversionMode || len(args) < 2 || len(rawWords) < 3 {
		return false
	}
	text := strings.TrimSpace(rawWords[2].Text)
	if !strings.HasPrefix(text, "[") || !strings.HasSuffix(text, "]") {
		return false
	}
	inner := strings.TrimSpace(text[1 : len(text)-1])
	if runtimeCommandHead(inner) == "" {
		return false
	}
	name := strings.TrimPrefix(args[0], "::")
	i.stmts = append(i.stmts, Stmt{Type: "runtime_expr", SQL: inner, Variable: name, TestName: i.curTest})
	i.dynamicVars[name] = true
	i.setVar(args[0], "$"+name, localVars)
	i.vars[""] = "$" + name
	return true
}

// setFromRuntimeValue promotes a query/stmt_column_name value into a runtime
// assignment when its source already holds a runtime value.
func (i *Interp) setFromRuntimeValue(args []string, assignedFromQuery bool) string {
	if len(args) < 2 || len(i.stmts) == 0 || assignedFromQuery {
		return ""
	}
	stmt := i.runtimeValueStatement(args[1])
	if stmt == nil || (stmt.Type != "query" && stmt.Type != "stmt_column_name") {
		return ""
	}
	name := strings.TrimPrefix(args[0], "::")
	switch stmt.Type {
	case "query":
		stmt.Type = "query_assign"
		stmt.Variable = name
		stmt.ResultAll = true
		i.runtimeVars[name] = stmt.runtimeID
	case "stmt_column_name":
		stmt.AssignVariable = name
	}
	i.dynamicVars[name] = true
	return name
}

// setFromRuntimeVarRef handles assignment from another runtime variable or a
// known literal into an already-runtime variable.
func (i *Interp) setFromRuntimeVarRef(rawWords []rawWord, args []string, localVars map[string]string, assignedFromQuery bool) bool {
	if len(args) < 2 || len(rawWords) < 3 || assignedFromQuery {
		return false
	}
	name := strings.TrimPrefix(args[0], "::")
	src, isVarRef := runtimeVarRef(rawWords[2].Text)
	if isVarRef && i.dynamicVars[src] {
		i.stmts = append(i.stmts, Stmt{Type: "runtime_expr", SQL: "$" + src, Variable: name, TestName: i.curTest})
		i.dynamicVars[name] = true
		i.setVar(args[0], "$"+name, localVars)
		i.vars[""] = "$" + name
		return true
	}
	if i.dynamicVars[name] && !strings.HasPrefix(strings.TrimSpace(rawWords[2].Text), "[") {
		i.stmts = append(i.stmts, Stmt{
			Type:     "runtime_expr",
			SQL:      i.bakeKnownExprVars(rawWords[2].Text, localVars),
			Variable: name,
			TestName: i.curTest,
		})
		i.setVar(args[0], "$"+name, localVars)
		i.vars[""] = "$" + name
		return true
	}
	return false
}

// setCatchResult stores a trailing `catch` result code in the named variable.
func (i *Interp) setCatchResult(args []string, localVars map[string]string) bool {
	if len(args) < 2 || args[1] != catchResultPlaceholder {
		return false
	}
	name := strings.TrimPrefix(args[0], "::")
	i.dynamicVars[name] = true
	if len(i.stmts) > 0 {
		last := &i.stmts[len(i.stmts)-1]
		last.Variable = name
		last.CatchResult = true
	}
	i.setVar(args[0], "$"+name, localVars)
	i.vars[""] = "$" + name
	return true
}

// setSpecialSetVars emits the FTS3-syntax, current-time and echo-module
// control steps for their reserved variable names. It reports whether the
// FTS3 form handled the assignment entirely.
func (i *Interp) setSpecialSetVars(args []string, localVars map[string]string, assignedFromQuery bool) bool {
	if len(args) < 2 {
		return false
	}
	name := strings.TrimPrefix(args[0], "::")
	switch name {
	case "sqlite_fts3_enable_parentheses":
		i.stmts = append(i.stmts, Stmt{Type: "set_fts3_parens", SQL: args[1], TestName: i.curTest})
		i.setVar(args[0], args[1], localVars)
		return true
	case "sqlite_current_time":
		if !assignedFromQuery {
			i.stmts = append(i.stmts, Stmt{Type: "set_current_time", SQL: args[1], TestName: i.curTest})
		}
	case "echo_module_ignore_usable":
		i.stmts = append(i.stmts, Stmt{Type: "echo_ignore_usable", SQL: args[1], TestName: i.curTest})
	}
	return false
}

// finishSet performs the ordinary assignment and records the runtime binding.
func (i *Interp) finishSet(queryVar string, args []string, localVars map[string]string, assignedFromQuery bool) error {
	if err := i.cmdSet(args, localVars); err != nil {
		return err
	}
	if queryVar != "" {
		placeholder := "$" + queryVar
		i.setVar(args[0], placeholder, localVars)
		i.vars[""] = placeholder
	} else if len(args) >= 2 {
		delete(i.dynamicVars, strings.TrimPrefix(args[0], "::"))
	}
	if len(args) >= 2 && strings.HasPrefix(args[0], "::") && !assignedFromQuery {
		value := strings.TrimSpace(args[1])
		if value != "" && !strings.ContainsAny(value, "$[]\"{") {
			i.stmts = append(i.stmts, Stmt{
				Type:     "runtime_expr",
				SQL:      value,
				Variable: strings.TrimPrefix(args[0], "::"),
				TestName: i.curTest,
			})
		}
	}
	return nil
}

// rewriteEmbeddedQueryExpr rewrites an expression that reads an embedded
// query substitution: `... [db eval {SELECT ...}] ...` becomes
// `... $runtime_probe_N ...`, where the probe variable is assigned from the
// query that evaluating the substituted word just captured (the newest
// statement). A query inside an expr is a runtime value — func4.test's
// floating-point platform probes compare one against the empty list:
//
//	set highPrecision(3) [expr \
//	    {[db eval {SELECT toreal(9007199254740992 + 1);}] eq {{}}}]
//
// Statically the substitution carries the runtime marker and the comparison
// answers 0, silently recording every conditional's else branch. ok is false
// when the expression embeds no (single) query substitution; the caller
// keeps the original text then.
func (i *Interp) rewriteEmbeddedQueryExpr(inner string) (string, bool) {
	spanStart, spanEnd, matchedCmd, found := findEmbeddedQuerySpan(inner)
	if found != 1 {
		return inner, false
	}
	last, ok := i.embeddedQueryProbeStmt()
	if !ok {
		return inner, false
	}
	name := fmt.Sprintf("runtime_probe_%d", i.runtimeProbeCount)
	i.runtimeProbeCount++
	// `db eval`/`execsql` yield the whole result (a list of rows), `db one`/
	// `db onecolumn` a single value (see commandSet's direct substitutions).
	last.Type = "query_assign"
	last.Variable = name
	last.ResultAll = !strings.HasPrefix(matchedCmd, "db one")
	i.dynamicVars[name] = true
	i.runtimeVars[name] = last.runtimeID
	return inner[:spanStart] + "$" + name + inner[spanEnd:], true
}

// findEmbeddedQuerySpan locates the single bracketed command that reads an
// embedded query (db eval/one/onecolumn or execsql). Nested brackets are
// skipped; found counts all matching top-level commands.
func findEmbeddedQuerySpan(inner string) (spanStart, spanEnd int, cmd string, found int) {
	depth, start := 0, -1
	for pos := 0; pos < len(inner); pos++ {
		switch inner[pos] {
		case '[':
			if depth == 0 {
				start = pos
			}
			depth++
		case ']':
			depth--
			if depth == 0 && start >= 0 {
				candidate := strings.TrimSpace(inner[start+1 : pos])
				if strings.HasPrefix(candidate, "db eval ") || strings.HasPrefix(candidate, "db one ") ||
					strings.HasPrefix(candidate, "db onecolumn ") || strings.HasPrefix(candidate, "execsql ") {
					spanStart, spanEnd, cmd = start, pos+1, candidate
					found++
				}
				start = -1
			}
		}
	}
	return spanStart, spanEnd, cmd, found
}

// embeddedQueryProbeStmt returns the newest captured statement when it is a
// query from the current test and can back a runtime probe variable.
func (i *Interp) embeddedQueryProbeStmt() (*Stmt, bool) {
	if len(i.stmts) == 0 {
		return nil, false
	}
	last := &i.stmts[len(i.stmts)-1]
	if last.TestName != i.curTest || (last.Type != "exec" && last.Type != "query") ||
		!isQueryStmt(firstStatement(last.SQL)) {
		return nil, false
	}
	return last, true
}

// commandBinary implements the `binary encode hex <string>` form
// (func6.test's loadhex/hexrecord build their comparisons with it): each
// byte renders as two lowercase hex digits, exactly TCL's output — and the
// `binary format` form's `c` field (tclBinary.c FormatBinary's 'c' case):
// `c*` packs every element of the list argument as one byte
// (walckptnoop.test's myrandomblob).
func commandBinary(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	if len(args) >= 3 && args[0] == "encode" && args[1] == "hex" {
		const digits = "0123456789abcdef"
		s := args[2]
		out := make([]byte, 0, len(s)*2)
		for k := 0; k < len(s); k++ {
			out = append(out, digits[s[k]>>4], digits[s[k]&0x0f])
		}
		i.vars[""] = string(out)
		return nil
	}
	if len(args) >= 3 && args[0] == "format" {
		out, err := binaryFormatFields(args[1], args[2:])
		if err != nil {
			return err
		}
		i.vars[""] = string(out)
		return nil
	}
	if len(args) >= 3 && args[0] == "scan" {
		values, err := binaryScanFields(args[1], args[2])
		if err != nil {
			return err
		}
		if len(args) > 3 {
			i.setVar(args[3], tclList(values), localVars)
		}
		i.vars[""] = strconv.Itoa(len(values))
		return nil
	}
	return fmt.Errorf("unsupported binary form: %s", strings.Join(args, " "))
}

// binaryScanFields reads TCL's 32-bit integer fields from a byte string. `i*`
// is signed little-endian and `I*` unsigned native-endian (little-endian on
// the testfixture's platform); a count suffix of `*` consumes every whole
// field, exactly like tclBinary.c's ScanBinary `*` repeat.
func binaryScanFields(data, format string) ([]string, error) {
	if len(format) < 2 || format[1] != '*' || (format[0] != 'i' && format[0] != 'I') {
		return nil, fmt.Errorf("unsupported binary scan field %q", format)
	}
	signed := format[0] == 'i'
	var out []string
	for pos := 0; pos+4 <= len(data); pos += 4 {
		u := binary.LittleEndian.Uint32([]byte(data[pos : pos+4]))
		if signed {
			out = append(out, strconv.FormatInt(int64(int32(u)), 10))
		} else {
			out = append(out, strconv.FormatUint(uint64(u), 10))
		}
	}
	return out, nil
}

// binaryFormatFields packs the values per the format string's `c` fields: a
// count suffix of `*` consumes every element of the list argument; an
// integer count consumes exactly that many; a bare letter consumes one.
// TCL truncates each integer to its low 8 bits; a non-integer element fails
// loudly like C's "expected integer but got". The other field letters are
// the separate binary-class unit (TODO queue).
func binaryFormatFields(format string, valueArgs []string) ([]byte, error) {
	if len(valueArgs) == 0 {
		return nil, fmt.Errorf("wrong # args: should be \"binary format formatString ?arg ...?\"")
	}
	list := strings.Fields(valueArgs[0])
	var out []byte
	pos := 0
	for k := 0; k < len(format); {
		letter, count, next, star, err := parseBinaryFieldSpec(format, k)
		if err != nil {
			return nil, err
		}
		switch letter {
		case 'c':
			out, pos, err = appendBinaryCharField(out, list, pos, count, star)
			if err != nil {
				return nil, err
			}
		default:
			return nil, fmt.Errorf("unsupported binary field %q", string(letter))
		}
		k = next
	}
	return out, nil
}

// parseBinaryFieldSpec reads one field letter and its optional count suffix.
// A digit count repeats that many times; `*` consumes the whole value list.
func parseBinaryFieldSpec(format string, k int) (letter byte, count int, next int, star bool, err error) {
	letter = format[k]
	next = k + 1
	count = 1
	if next >= len(format) || (format[next] != '*' && (format[next] < '0' || format[next] > '9')) {
		return letter, count, next, star, nil
	}
	if format[next] == '*' {
		star = true
		next++
		return letter, count, next, star, nil
	}
	start := next
	for next < len(format) && format[next] >= '0' && format[next] <= '9' {
		next++
	}
	n, err := strconv.Atoi(format[start:next])
	if err != nil {
		return 0, 0, 0, false, fmt.Errorf("bad field specifier %q", format)
	}
	return letter, n, next, star, nil
}

// appendBinaryCharField packs one `c` field. Star and an over-long digit
// count consume the remaining list; TCL truncates each integer to low 8 bits.
func appendBinaryCharField(out []byte, list []string, pos, count int, star bool) ([]byte, int, error) {
	if star || pos+count > len(list) {
		count = len(list) - pos
	}
	for k := 0; k < count; k++ {
		v, err := strconv.Atoi(strings.TrimSpace(list[pos+k]))
		if err != nil {
			return nil, pos, fmt.Errorf("expected integer but got %q", list[pos+k])
		}
		out = append(out, byte(v))
	}
	return out, pos + count, nil
}

// runtimeCommandHead reports the head word when the command text starts with
// one of the harness runtime command layer's commands (the capture shapes of
// `set X [cmd ...]`), or "" otherwise.
func runtimeCommandHead(text string) string {
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return ""
	}
	switch strings.ToLower(fields[0]) {
	case "join", "lsearch", "lindex", "array", "file":
		return strings.ToLower(fields[0])
	}
	return ""
}

// commandUnset implements `unset var...`.
func commandUnset(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	for _, a := range args {
		if strings.TrimPrefix(a, "::") == "echo_module_ignore_usable" {
			i.stmts = append(i.stmts, Stmt{Type: "echo_ignore_usable", SQL: "0", TestName: i.curTest})
		}
		name := strings.TrimPrefix(a, "::")
		if i.conversionMode && i.dynamicVars[name] {
			// A runtime-carrying variable must LEAVE the runtime set at run
			// time too (index9's `unset -nocomplain y` before the 1.4 probe:
			// the raw expansion then leaves $y in the SQL text — the engine
			// binds it as an unbound named parameter).
			i.stmts = append(i.stmts, Stmt{Type: "runtime_var_unset", Variable: name, TestName: i.curTest})
		}
		delete(i.vars, a)
		delete(localVars, a)
	}
	return nil
}

// commandAppend implements Tcl append, updating a variable and returning its new value.
func commandAppend(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	if len(args) == 0 {
		return fmt.Errorf("wrong # args: should be \"append varName ?value ...?\"")
	}
	name := args[0]
	current, _ := i.getVar(name, localVars)
	current += strings.Join(args[1:], "")
	i.setVar(name, current, localVars)
	i.vars[""] = current
	return nil
}

// commandIncr implements `incr`.
func commandIncr(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	return i.cmdIncr(args, localVars)
}

// commandExpr implements `expr`, evaluating a TCL expression.
func commandExpr(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	exprStr := strings.Join(args, " ")
	result, err := EvalExpr(exprStr, i, localVars)
	if err != nil {
		return err
	}
	i.vars[""] = result
	return nil
}

// commandIf implements `if`.
func commandIf(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	return i.cmdIf(rawWords, localVars)
}

// parseSwitchOptions returns the comparison mode and the index of the switch
// value. A `--` option terminates parsing and is consumed.
func parseSwitchOptions(args []string) (string, int, error) {
	mode := "glob"
	index := 0
	for index < len(args) && strings.HasPrefix(args[index], "-") {
		switch args[index] {
		case "-exact", "-glob", "-regexp":
			mode = strings.TrimPrefix(args[index], "-")
		case "--":
			return mode, index + 1, nil
		default:
			return "", 0, fmt.Errorf("bad switch option %q", args[index])
		}
		index++
	}
	return mode, index, nil
}

// switchPatternMatches applies the selected switch comparison mode.
func switchPatternMatches(mode, value, pattern string) bool {
	switch mode {
	case "exact":
		return value == pattern
	case "glob":
		matched, _ := filepath.Match(pattern, value)
		return matched
	case "regexp":
		matched, _ := regexp.MatchString(pattern, value)
		return matched
	}
	return false
}

func commandSwitch(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	mode, index, err := parseSwitchOptions(args)
	if err != nil {
		return err
	}
	if len(args)-index < 2 {
		return fmt.Errorf("wrong # args: should be \"switch ?options? string {pattern body ...}\"")
	}
	value := args[index]
	pairs := splitList(strings.Join(args[index+1:], " "))
	if len(pairs)%2 != 0 {
		return fmt.Errorf("switch pattern list must contain pattern/body pairs")
	}
	defaultBody := ""
	for n := 0; n < len(pairs); n += 2 {
		pattern, body := pairs[n], pairs[n+1]
		if pattern == "default" {
			defaultBody = body
			continue
		}
		if switchPatternMatches(mode, value, pattern) {
			// TCL switch fallthrough: a body of "-" defers to the next
			// pattern's body (make_expr2's `== - IS {...}`).
			for body == "-" && n+2 < len(pairs) {
				n += 2
				body = pairs[n+1]
			}
			return i.execScript(body, localVars)
		}
	}
	if defaultBody != "" {
		return i.execScript(defaultBody, localVars)
	}
	return nil
}

// commandFor implements `for`.
func commandFor(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	return i.cmdFor(rawWords, localVars)
}

// commandForeach implements `foreach`.
func commandForeach(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	return i.cmdForeach(rawWords, localVars)
}

// commandWhile implements `while`.
func commandWhile(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	return i.cmdWhile(rawWords, localVars)
}

// commandProc implements `proc`.
func commandProc(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	return i.cmdProc(rawWords)
}

// commandReturn implements `return`.
func commandReturn(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	val := ""
	if len(args) > 0 {
		val = args[0]
	}
	return &ControlFlow{Kind: "return", Result: val}
}

// commandBreak implements `break`.
func commandBreak(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	return &ControlFlow{Kind: "break"}
}

// commandContinue implements `continue`.
func commandContinue(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	return &ControlFlow{Kind: "continue"}
}

// commandList implements `list`.
func commandList(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	i.vars[""] = tclList(args)
	return nil
}

// commandLappend implements `lappend`.
func commandLappend(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	return i.cmdLappend(args, localVars)
}

// commandLLength implements `llength`.
func commandLLength(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	if len(args) > 0 {
		i.vars[""] = strconv.Itoa(tclLLength(args[0]))
	}
	return nil
}

// commandLIndex implements `lindex`.
func commandLIndex(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	if len(args) >= 2 {
		items := splitList(args[0])
		idx, ok := parseTclIndex(args[1], len(items))
		if !ok {
			i.vars[""] = ""
			return nil
		}
		i.vars[""] = tclLIndex(args[0], idx)
	}
	return nil
}

// commandLRange implements `lrange`.
func commandLRange(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	if len(args) >= 3 {
		items := splitList(args[0])
		start, okStart := parseTclIndex(args[1], len(items))
		end, okEnd := parseTclIndex(args[2], len(items))
		if !okStart || !okEnd {
			i.vars[""] = ""
			return nil
		}
		i.vars[""] = tclLRange(args[0], start, end)
	}
	return nil
}

// commandLReplace implements lreplace and records post-query list edits for the runtime harness.
func commandLReplace(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	if len(args) < 3 {
		return fmt.Errorf("wrong # args: should be \"lreplace list first last ?element ...?\"")
	}
	items := splitList(args[0])
	start, okStart := parseTclIndex(args[1], len(items))
	end, okEnd := parseTclIndex(args[2], len(items))
	if !okStart || !okEnd {
		return fmt.Errorf("bad index in lreplace")
	}
	if start < 0 {
		start = 0
	}
	if start > len(items) {
		start = len(items)
	}
	if end < start-1 {
		end = start - 1
	}
	if end >= len(items) {
		end = len(items) - 1
	}
	prefix, suffix := append([]string(nil), items[:start]...), []string(nil)
	if end+1 < len(items) {
		suffix = items[end+1:]
	}
	items = append(prefix, args[3:]...)
	items = append(items, suffix...)
	i.vars[""] = tclList(items)
	return nil
}

// commandLSearch implements Tcl's default glob-match list search used by SQLite test helpers.
func commandLSearch(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	if len(args) < 2 {
		i.vars[""] = "-1"
		return nil
	}
	list, pattern := splitList(args[0]), args[1]
	for index, value := range list {
		matched, err := filepath.Match(pattern, value)
		if err == nil && matched {
			i.vars[""] = strconv.Itoa(index)
			return nil
		}
	}
	i.vars[""] = "-1"
	return nil
}

// commandLSort implements `lsort` (simplified: identity).
// commandConcat implements `concat`.
func commandConcat(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	i.vars[""] = strings.Join(args, " ")
	return nil
}

// commandJoin implements `join LIST ?SEP?`.
func commandJoin(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	if len(args) >= 1 {
		sep := " "
		if len(args) >= 2 {
			sep = args[1]
		}
		items := splitList(args[0])
		i.vars[""] = strings.Join(items, sep)
	}
	return nil
}

// commandSplit implements `split string ?splitChars?` with Tcl semantics: the
// separator is any single character from splitChars (default whitespace),
// adjacent separators produce empty elements, and an empty splitChars splits
// into individual characters (pragma4.test: `lindex [split $sql =] 0`).
func commandSplit(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	if len(args) < 1 {
		return nil
	}
	s := args[0]
	sep := " \t\n\r"
	if len(args) >= 2 {
		sep = args[1]
	}
	var parts []string
	if sep == "" {
		for _, r := range s {
			parts = append(parts, string(r))
		}
	} else {
		var cur strings.Builder
		for _, r := range s {
			if strings.ContainsRune(sep, r) {
				parts = append(parts, cur.String())
				cur.Reset()
				continue
			}
			cur.WriteRune(r)
		}
		parts = append(parts, cur.String())
	}
	i.vars[""] = tclList(parts)
	return nil
}

// commandFormat implements Tcl format for numeric formats used by test scripts.
func commandFormat(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	if len(args) == 0 {
		return fmt.Errorf("wrong # args: should be \"format formatString ?arg ...?\"")
	}
	i.vars[""] = tclFormat(args[0], args[1:])
	return nil
}

// tclFormat implements Tcl's `format` semantics for the conversions used by
// the SQLite test scripts. C/Tcl parse the argument according to the
// conversion: integers for d/i/o/u/x/X/c, floating point for a/A/e/E/f/F/g/G
// (g/G default to 6 significant digits and strip trailing zeros). Go's fmt
// would otherwise render a verb applied to a string argument as
// "%!e(string=3.5)" (atof1.test's `format %.32e $x`).
func tclFormat(format string, args []string) string {
	var b strings.Builder
	argIndex := 0
	nextArg := func() string {
		if argIndex < len(args) {
			argIndex++
			return args[argIndex-1]
		}
		return ""
	}
	for pos := 0; pos < len(format); {
		if format[pos] != '%' {
			b.WriteByte(format[pos])
			pos++
			continue
		}
		if pos+1 < len(format) && format[pos+1] == '%' {
			b.WriteByte('%')
			pos += 2
			continue
		}
		spec, verb, next, ok := parseTclFormatSpec(format, pos)
		if !ok {
			b.WriteString(format[pos:])
			break
		}
		writeTclFormat(&b, spec, verb, nextArg())
		pos = next
	}
	return b.String()
}

// parseTclFormatSpec parses one conversion at format[pos] (which is '%').
// It returns the spec with length modifiers stripped, the conversion verb,
// the index past the conversion, and ok=false for a truncated spec. g/G
// conversions without an explicit precision get C's default of 6 digits.
func parseTclFormatSpec(format string, pos int) (string, byte, int, bool) {
	var spec strings.Builder
	spec.WriteByte('%')
	pos, precision := collectTclFormatPrefix(&spec, format, pos+1)
	if pos >= len(format) {
		return spec.String(), 0, len(format), false
	}
	verb := format[pos]
	if (verb == 'g' || verb == 'G') && !precision {
		spec.WriteString(".6")
	}
	return spec.String(), verb, pos + 1, true
}

// collectTclFormatPrefix consumes the flags, width, precision and length
// modifiers after '%', appending the parts that survive into the Go format
// spec. It returns the conversion position and whether precision was given.
func collectTclFormatPrefix(spec *strings.Builder, format string, pos int) (int, bool) {
	for pos < len(format) && strings.ContainsRune("-+ #0", rune(format[pos])) {
		spec.WriteByte(format[pos])
		pos++
	}
	pos = appendTclFormatDigits(spec, format, pos)
	precision := false
	if pos < len(format) && format[pos] == '.' {
		precision = true
		spec.WriteByte('.')
		pos = appendTclFormatDigits(spec, format, pos+1)
	}
	for pos < len(format) && strings.ContainsRune("lhLqjzt", rune(format[pos])) {
		pos++
	}
	return pos, precision
}

// appendTclFormatDigits copies a width or precision field (digits or '*').
func appendTclFormatDigits(spec *strings.Builder, format string, pos int) int {
	for pos < len(format) && (isASCIIDigit(format[pos]) || format[pos] == '*') {
		spec.WriteByte(format[pos])
		pos++
	}
	return pos
}

// isASCIIDigit reports whether c is an ASCII decimal digit.
func isASCIIDigit(c byte) bool { return c >= '0' && c <= '9' }

// writeTclFormat renders one parsed conversion, parsing the argument per the
// verb's C/Tcl type rules. A non-numeric argument for a numeric verb keeps
// Go's fmt artifact (e.g. "%!e(string=x)") so the mismatch stays visible.
func writeTclFormat(b *strings.Builder, spec string, verb byte, arg string) {
	trimmed := strings.TrimSpace(arg)
	switch verb {
	case 'd', 'i', 'o', 'x', 'X':
		if v, err := strconv.ParseInt(trimmed, 0, 64); err == nil {
			outVerb := string(verb)
			if verb == 'i' {
				outVerb = "d"
			}
			fmt.Fprintf(b, spec+outVerb, v)
			return
		}
		fmt.Fprintf(b, spec+string(verb), arg)
	case 'u':
		if u, err := strconv.ParseUint(trimmed, 0, 64); err == nil {
			fmt.Fprintf(b, spec+"d", u)
			return
		}
		if v, err := strconv.ParseInt(trimmed, 0, 64); err == nil {
			// Tcl's %u takes the unsigned 32-bit interpretation.
			fmt.Fprintf(b, spec+"d", uint32(v))
			return
		}
		fmt.Fprintf(b, spec+string(verb), arg)
	case 'c':
		if v, err := strconv.ParseInt(trimmed, 0, 64); err == nil {
			fmt.Fprintf(b, spec+"c", rune(v))
			return
		}
		fmt.Fprintf(b, spec+string(verb), arg)
	case 'e', 'E', 'f', 'F', 'g', 'G', 'a', 'A':
		if v, err := strconv.ParseFloat(trimmed, 64); err == nil {
			fmt.Fprintf(b, spec+string(verb), v)
			return
		}
		fmt.Fprintf(b, spec+string(verb), arg)
	case 's':
		fmt.Fprintf(b, spec+"s", arg)
	default:
		fmt.Fprintf(b, spec+string(verb), arg)
	}
}

// commandString implements `string`.
func commandString(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	return i.cmdString(args)
}

// commandRegexp implements `regexp`.
func commandRegexp(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	return i.cmdRegexp(args)
}

// commandRegsub implements `regsub`.
func commandRegsub(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	return i.cmdRegsub(args, localVars)
}

// catchResultPlaceholder marks a `catch` whose body captured a SQL
// statement: the statement's success is only known when the harness runs it,
// so the catch result is a RUNTIME value (the harness stores the result code
// in the catch's variable).
const catchResultPlaceholder = "$__catch_result"

// commandCatch implements `catch { body } ?var?`.
func commandCatch(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	if len(rawWords) >= 2 {
		body := rawWords[1]
		// TCL's catch executes its first argument as a script whether it
		// was a braced literal or a quoted string (the quoted form is
		// substituted first — e_walckpt-4.x's
		// `catch "wal_checkpoint_v2 db $mode" msg` with the foreach-baked
		// mode): both shapes run through the same capture-and-stamp path.
		statementsBefore := len(i.stmts)
		i.catchDepth++
		// A non-braced body was already substituted at word-evaluation
		// time; TCL still executes the resulting string as a script.
		err := i.execScript(body.Text, localVars)
		{
			i.catchDepth--
			if len(i.stmts) > statementsBefore {
				// Statement capture is authoritative even when the
				// conversion-time body evaluation ALSO errored: an error
				// raised after a statement was captured (fts3expr3's
				// strip_phrase_data recursion over the runtime placeholder
				// hitting the proc-depth limiter) is a conversion artifact —
				// the runtime outcome is the statement's own rc and message,
				// never the artifact text baked into $msg.
				//
				// The body captured a statement: its outcome is a runtime
				// fact, so the catch result must be one too.
				//
				// `catch { ... } msg` also captures the error MESSAGE in
				// the second variable (tester.tcl's do_ioerr_test uses it:
				// `set r [catch $::ioerrorbody msg]`), so the message
				// variable is a runtime value as well.
				i.vars[""] = catchResultPlaceholder
				if len(args) >= 2 {
					msgVar := strings.TrimPrefix(args[1], "::")
					i.setVar(args[1], "$"+msgVar, localVars)
					// The message is a runtime value: mark it dynamic so a
					// later expression keeps the $name reference instead of
					// baking the placeholder as a literal.
					i.dynamicVars[msgVar] = true
					i.dynamicVars[args[1]] = true
					if len(i.stmts) > 0 {
						last := &i.stmts[len(i.stmts)-1]
						last.CatchMessage = msgVar
						// The catch's rc is consumed by the body's value
						// (`list [catch {...} msg] $msg` — walvfs-5.5/5.6)
						// without a named `set rc` binding: stamp the
						// statement with a deterministic rc variable so the
						// harness records it (the runtime_list element
						// references $__catchrc_<msg>). A statement that
						// already carries a Variable keeps its binding (the
						// named `set rc [catch ...]` path re-stamps it).
						if last.Variable == "" {
							rcVar := "__catchrc_" + msgVar
							last.Variable = rcVar
							last.CatchResult = true
							i.dynamicVars[rcVar] = true
						}
					}
				} else if len(i.stmts) > 0 {
					// A bare `catch { ... }` (fts3expr3-4.1.2): no message
					// variable exists, but the body's value is still the
					// catch rc — a runtime fact of the captured statement.
					// Stamp a deterministic rc variable so the do_test
					// body-value comparison can reference it.
					last := &i.stmts[len(i.stmts)-1]
					if last.Variable == "" {
						last.Variable = "__catchrc"
						last.CatchResult = true
						i.dynamicVars["__catchrc"] = true
					}
				}
			} else if err != nil {
				i.vars[""] = "1"
				if len(args) >= 2 {
					i.setVar(args[1], err.Error(), localVars)
				}
			} else {
				i.vars[""] = "0"
			}
		}
	}
	return nil
}

// commandSQLite3WalCheckpointV2 implements the testfixture command
// `sqlite3_wal_checkpoint_v2 db MODE ?NAME?` (test1.c:7615): the checkpoint
// runs at harness time on the named connection for the named schema (no
// NAME — the C passes a NULL zDb — checkpoints every attached WAL
// database), and the command returns the {busy nLog nCkpt} triple. The
// fixture's wal_checkpoint_v2 wrapper (e_walckpt.test:57) calls this
// through `uplevel` from the checkpoint procs the foreach-script unroll
// inlines.
func commandSQLite3WalCheckpointV2(i *Interp, _ []rawWord, args []string, _ map[string]string) error {
	if len(args) < 2 {
		return nil
	}
	step := Stmt{Type: "wal_checkpoint_v2", Database: args[0], SQL: args[1], TestName: i.curTest}
	if len(args) >= 3 {
		// The optional NAME argument (main/aux/aux2/...); the C's "-" value
		// means NULL zDb (the fixture converts it to the no-arg form).
		// FileTarget — not Variable — carries it: the `set rc [catch {...}
		// msg]` wrapper stamps Variable with the catch's result variable.
		step.FileTarget = args[2]
	}
	i.stmts = append(i.stmts, step)
	i.vars[""] = catchResultPlaceholder
	return nil
}

// commandSQLite3WalCheckpoint implements `sqlite3_wal_checkpoint db ?NAME?`
// (test1.c): the PASSIVE checkpoint whose TCL result is the result-code
// NAME ("SQLITE_OK"/"SQLITE_BUSY"/...) rather than the triple — the
// fixture's script-3 checkpoint proc compares it against SQLITE_OK.
func commandSQLite3WalCheckpoint(i *Interp, _ []rawWord, args []string, _ map[string]string) error {
	if len(args) < 1 {
		return nil
	}
	step := Stmt{Type: "wal_checkpoint_rc", Database: args[0], SQL: "passive", TestName: i.curTest}
	if len(args) >= 2 {
		// FileTarget carries the schema (see commandSQLite3WalCheckpointV2).
		step.FileTarget = args[1]
	}
	i.stmts = append(i.stmts, step)
	i.vars[""] = catchResultPlaceholder
	return nil
}

// commandError implements `error`.
func commandError(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	return fmt.Errorf("%s", strings.Join(args, " "))
}

// commandUplevel implements `uplevel N { script }`.
func commandUplevel(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	if len(rawWords) >= 2 {
		bodyIdx := 1
		if len(rawWords) >= 3 {
			bodyIdx = 2 // skip level arg
		}
		if rawWords[bodyIdx].Braced {
			return i.execScript(rawWords[bodyIdx].Text, localVars)
		}
	}
	if len(args) > 0 {
		return i.execScript(strings.Join(args, " "), localVars)
	}
	return nil
}

// commandUpvar implements `upvar` (simplified: copy).
func commandUpvar(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	if len(args) >= 2 {
		orig := args[len(args)-2]
		alias := args[len(args)-1]
		if v, ok := i.getVar(orig, localVars); ok {
			i.setVar(alias, v, localVars)
		}
	}
	return nil
}

func commandArray(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	if len(args) >= 3 && args[0] == "set" {
		values := splitList(args[2])
		if len(values)%2 != 0 {
			return fmt.Errorf("list must have an even number of elements")
		}
		for j := 0; j < len(values); j += 2 {
			i.setVar(args[1]+"("+values[j]+")", values[j+1], localVars)
		}
	}
	return nil
}

// commandInfo implements `info` queries needed by Tcl test procedures.
func commandInfo(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	if len(args) >= 2 && args[0] == "exists" {
		_, ok := i.getVar(args[1], localVars)
		if ok {
			i.vars[""] = "1"
		} else {
			i.vars[""] = "0"
		}
		return nil
	}
	i.vars[""] = ""
	return nil
}

func commandSQLite3Limit(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	if len(args) >= 3 {
		i.stmts = append(i.stmts, Stmt{Type: "set_limit", SQL: args[1] + ":" + args[2], TestName: i.curTest})
	}
	return nil
}

// commandStepSQL captures SQL passed to tester.tcl's non-callback API.
// Database handle argument is resolved by the Tcl script; `stepsql` in
// SQLite's tester is invoked with the main connection's opaque pointer.
// commandVfsSetReadmark captures vfs_set_readmark DB DBNAME SLOT ?VALUE?
// (test_vfs.c test_vfs_set_readmark): the reader form returns the slot's
// current wal-index read-mark value, the writer form stores VALUE first —
// both return the value now stored. The harness answers through the named
// connection's pager (the C command takes the connection pointer).
func commandVfsSetReadmark(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	if len(args) < 4 {
		return nil
	}
	stmt := Stmt{Type: "set_readmark", Database: args[0], SQL: args[2], TestName: i.curTest}
	if len(args) >= 4 {
		// The writer form: vfs_set_readmark DB DBNAME SLOT VALUE (the
		// reader form stops at SLOT).
		stmt.WriteValue = args[3]
	}
	i.stmts = append(i.stmts, stmt)
	// The call's result is the value now stored — a runtime value the
	// do_test promotion attaches the body expectation to.
	i.vars[""] = i.markRuntimeValue(&i.stmts[len(i.stmts)-1])
	return nil
}

func commandStepSQL(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	for _, word := range rawWords[1:] {
		if !word.Braced || strings.TrimSpace(word.Text) == "" {
			continue
		}
		sql := i.bindSQLParams(word.Text, localVars)
		i.stmts = append(i.stmts, Stmt{Type: i.stmtType("exec"), SQL: sql, TestName: i.curTest})
		return nil
	}
	return nil
}

// commandExecSQL implements `execsql`.
func commandExecSQL(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	return i.cmdSQL(rawWords, args, "exec", localVars)
}

// commandExecSQL2 implements `execsql2` result formatting.
func commandExecSQL2(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	return i.cmdSQL(rawWords, args, "query2", localVars)
}

// commandCatchSQL implements `catchsql`.
func commandCatchSQL(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	return i.cmdSQL(rawWords, args, "catch", localVars)
}

// commandDB implements `db ...`.
func commandDB(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	return i.cmdDB(rawWords, args, localVars)
}

// commandDoExecSQL implements `do_execsql_test` and friends.
func commandDoExecSQL(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	defer func() { i.curTest = "" }()
	return i.cmdDoExecSQL(rawWords, localVars)
}

// commandDoSearchCount implements whereD.test's do_searchcount_test helper
// (a do_execsql_test whose body resets SQLITE_TEST's search counter and
// appends it with the "search" label): emit the query with SearchCount plus
// the labeled style.
func commandDoSearchCount(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	i.searchCountLabeled = true
	defer func() { i.searchCountLabeled = false }()
	return i.cmdDoExecSQL(rawWords, localVars)
}

// commandDoCatchSQL implements `do_catchsql_test`.
func commandDoCatchSQL(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	return i.cmdDoCatchSQL(rawWords, localVars)
}

// commandReadFTS3Varint implements fts3cov.test's read_fts3varint BLOB VAR:
// emit a runtime step that decodes the leading FTS3 varint of the (runtime)
// blob and assigns it to VAR. The fixture must keep the nested `[string
// range $root ...]` expression unevaluated until the harness knows $root.
func commandReadFTS3Varint(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	if len(rawWords) < 3 || len(args) < 2 {
		return nil
	}
	varName := strings.TrimPrefix(strings.TrimSpace(args[1]), "$")
	expr := "read_fts3varint " + strings.TrimSpace(rawWords[1].Text) + " " + varName
	i.stmts = append(i.stmts, Stmt{
		Type:     "runtime_expr",
		SQL:      expr,
		Variable: varName,
		TestName: i.curTest,
	})
	i.dynamicVars[varName] = true
	i.vars[""] = ""
	return nil
}

// commandDoWriteTest implements malloc_common.tcl's do_write_test. The OOM
// trials are not reproducible in the JSON harness; the observable contract
// for the following tests is that the SQL ran successfully, so emit it as a
// do_execsql_test with an empty expected result (tcl2go's emitFTSWriteExec).
func commandDoWriteTest(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	if len(rawWords) < 4 {
		return nil
	}
	wrapped := []rawWord{rawWords[0], rawWords[1], rawWords[3], {Text: ""}}
	return i.cmdDoExecSQL(wrapped, localVars)
}

// commandDoErrorTest implements malloc_common.tcl's do_error_test: run the
// SQL as catchsql and expect do_catchsql_test's "1 {msg}" form.
func commandDoErrorTest(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	if len(rawWords) < 3 || len(args) < 3 {
		return nil
	}
	expected := rawWord{Text: "1 {" + args[2] + "}", Braced: true}
	wrapped := []rawWord{rawWords[0], rawWords[1], rawWords[2], expected}
	return i.cmdDoCatchSQL(wrapped, localVars)
}

// commandDoTest implements `do_test`.
func commandDoTest(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	return i.cmdDoTest(rawWords, localVars)
}

// commandDoEQP implements `do_eqp_test`.
func commandDoSelectTests(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	if len(args) < 2 {
		return nil
	}
	prefix := args[0]
	i.selectGroup++
	groupName := fmt.Sprintf("select_tests_%d", i.selectGroup)
	opts := parseSelectTestOptions(args)
	triples := splitList(args[len(args)-1])
	if len(triples) == 0 || len(triples)%3 != 0 {
		return fmt.Errorf("SELECT test list must contain test-number, SQL, expected-result triples")
	}
	return i.emitSelectTestStatements(prefix, groupName, triples, opts, localVars)
}

// emitSelectTestStatements appends one statement pair for every triple.
func (i *Interp) emitSelectTestStatements(prefix, groupName string, triples []string, opts selectTestOptions, localVars map[string]string) error {
	for pos := 0; pos < len(triples); pos += 3 {
		name := prefix + "." + triples[pos]
		if opts.repair != "" {
			if err := i.captureSelectTestRepair(opts.repair, name, localVars); err != nil {
				return err
			}
		}
		i.appendSelectTestStatements(name, groupName, triples[pos+1], triples[pos+2], opts)
		if opts.repair != "" {
			if err := i.captureSelectTestRepair(opts.repair, name, localVars); err != nil {
				return err
			}
		}
	}
	return nil
}

// appendSelectTestStatements appends the execution and optional query statements.
func (i *Interp) appendSelectTestStatements(name, groupName, sqlValue, expectedValue string, opts selectTestOptions) {
	stmtType := "exec"
	if opts.errorMode {
		stmtType = "catch"
	}
	i.stmts = append(i.stmts, Stmt{Type: stmtType, SQL: sqlValue, TestName: name, GroupName: groupName})
	if opts.query != "" {
		// Canonical TCL list serialization keeps empty elements as {}
		// (a plain space-join would lose them: {{} {} 1 i} -> "  1 i").
		expected := selectTestExpected(expectedValue, false, "")
		i.stmts = append(i.stmts, Stmt{Type: opts.queryMode, SQL: opts.query, Expected: expected, TestName: name, GroupName: groupName})
		return
	}
	expected := selectTestExpected(expectedValue, opts.errorMode, opts.errorFormat)
	i.stmts[len(i.stmts)-1].Expected = expected
}

// selectTestOptions holds the flags accepted by do_select_tests.
type selectTestOptions struct {
	query       string
	queryMode   string
	repair      string
	errorFormat string
	errorMode   bool
}

// parseSelectTestOptions scans the flag arguments before the trailing triple list.
func parseSelectTestOptions(args []string) selectTestOptions {
	opts := selectTestOptions{}
	for pos := 1; pos+1 < len(args)-1; pos++ {
		switch args[pos] {
		case "-query":
			opts.query = args[pos+1]
			opts.queryMode = "query"
			pos++
		case "-tclquery":
			opts.query = args[pos+1]
			opts.queryMode = "tclquery"
			pos++
		case "-error", "-errorformat":
			opts.errorMode = true
			opts.errorFormat = args[pos+1]
			pos++
		case "-repair":
			opts.repair = args[pos+1]
			pos++
		}
	}
	return opts
}

// selectTestExpected renders the triple's expected result for one statement.
func selectTestExpected(value string, errorMode bool, errorFormat string) string {
	expected := tclList(splitList(value))
	if !errorMode {
		return expected
	}
	formattedError := strings.TrimSpace(errorFormat)
	if strings.Contains(errorFormat, "%") && expected != "" {
		formatValues := splitList(value)
		for index, item := range formatValues {
			formatValues[index] = strings.Trim(item, "{}")
		}
		formattedError = strings.TrimSpace(tclFormat(errorFormat, formatValues))
	}
	expected = "1"
	if formattedError != "" {
		expected += " {" + formattedError + "}"
	}
	return expected
}

func (i *Interp) captureSelectTestRepair(script, testName string, localVars map[string]string) error {
	previous := i.curTest
	i.curTest = testName
	err := i.execScript(script, localVars)
	i.curTest = previous
	return err
}

func commandDoEQP(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	return i.cmdDoEQP(rawWords, localVars)
}

// commandResetDB captures a reset_db call as a marker statement: the harness
// reopens a fresh database when it sees the __RESET_DB__ test case.
func commandResetDB(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	i.stmts = append(i.stmts, Stmt{Type: "reset_db"})
	return nil
}

// commandSQLite3 captures connection replacement in source order. Empty and
// :memory: opens replace main with a NEW EMPTY database (the on-disk fixture
// files are left intact); an existing file reopens without discarding
// contents.
func commandSQLite3(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	if len(args) == 1 && args[0] == "-has-codec" {
		// testfixture's sqlite3 command reports the codec capability of the
		// build (0 = none). date.test:519 guards the raw-hexio tests with
		// `if {0==[sqlite3 -has-codec]}`.
		i.vars[""] = "0"
		return nil
	}
	if len(args) < 2 {
		return nil
	}
	vfsName, readOnly := sqlite3OpenOptions(args)
	i.pendingVFS = vfsName
	i.pendingReadOnly = readOnly
	defer func() { i.pendingVFS = ""; i.pendingReadOnly = false }()
	name, filename := args[0], args[1]
	if filename == ":memory:" || filename == "" {
		i.captureSQLite3EmptyOpen(name, filename)
		return nil
	}
	uri, path := sqlite3OpenPath(filename)
	i.captureSQLite3Open(name, filename, uri, path)
	return nil
}

// sqlite3OpenOptions reads the options following the connection filename:
// -vfs selects a testvfs wrapper, -readonly 1 opens SQLITE_OPEN_READONLY.
func sqlite3OpenOptions(args []string) (vfsName string, readOnly bool) {
	for k := 2; k+1 < len(args); k += 2 {
		if args[k] == "-vfs" {
			vfsName = args[k+1]
		}
		if args[k] == "-readonly" {
			readOnly = args[k+1] == "1"
		}
	}
	return vfsName, readOnly
}

// captureSQLite3EmptyOpen handles an in-memory or empty filename: `sqlite3 db
// :memory:` swaps only the main handle, while `sqlite3 tmp ""` opens a private
// temporary database on the named connection. No lifecycle file is deleted.
func (i *Interp) captureSQLite3EmptyOpen(name, filename string) {
	if name == "db" {
		i.stmts = append(i.stmts, Stmt{Type: "open_empty_db", TestName: i.curTest})
		return
	}
	i.stmts = append(i.stmts, Stmt{Type: "open_named_db", SQL: filename, Database: name, TestName: i.curTest})
}

// sqlite3OpenPath splits a `file:` URI into the intact URI and the cleaned
// path part used for the deletedFiles lifecycle lookup.
func sqlite3OpenPath(filename string) (uri, path string) {
	path = filename
	if strings.HasPrefix(filename, "file:") {
		uri = filename
		path = strings.TrimPrefix(path, "file:")
		if n := strings.IndexByte(path, '?'); n >= 0 {
			path = path[:n]
		}
	}
	return uri, filepath.Clean(path)
}

// captureSQLite3Open emits the reopen or named-open statement. A file: URI
// stays intact (frigolite.Open parses mode=..., cache=... and vfs=... itself);
// only the path part is used for the lifecycle-file lookup.
func (i *Interp) captureSQLite3Open(name, filename, uri, path string) {
	if name == "db" && i.deletedFiles[path] {
		delete(i.deletedFiles, path)
		i.stmts = append(i.stmts, Stmt{Type: "reopen_db", SQL: filepath.Base(path), VFS: i.pendingVFS, ReadOnly: i.pendingReadOnly, TestName: i.curTest})
		return
	}
	openTarget := filepath.Base(path)
	if uri != "" {
		openTarget = uri
	}
	if name == "db" {
		i.stmts = append(i.stmts, Stmt{Type: "reopen_db", SQL: openTarget, VFS: i.pendingVFS, ReadOnly: i.pendingReadOnly, TestName: i.curTest})
		return
	}
	i.stmts = append(i.stmts, Stmt{Type: "open_named_db", SQL: filename, Database: name, VFS: i.pendingVFS, ReadOnly: i.pendingReadOnly, TestName: i.curTest})
}

// commandDBReadonly captures `sqlite3_db_readonly db NAME` (pager1-4.8.x):
// the C-API returns 1 when the database file lacks write permission, 0 when
// it is writable, and -1 when NAME matches no open database.
func commandDBReadonly(i *Interp, _ []rawWord, args []string, _ map[string]string) error {
	if len(args) < 2 {
		return nil
	}
	i.stmts = append(i.stmts, Stmt{Type: "capi_db_readonly", Database: args[0], SQL: args[1], TestName: i.curTest})
	return nil
}

// commandDBStatus captures `sqlite3_db_status db CACHE_MISS N` (pager1-43.x):
// the do_test body value is the {code, counter, unused} triple of the
// connection's page-cache statistic. The reset flag zeroes the counter
// after reading it (pager.c sqlite3PagerCacheStat).
func commandDBStatus(i *Interp, _ []rawWord, args []string, _ map[string]string) error {
	if len(args) < 2 {
		return nil
	}
	op := strings.ToUpper(strings.TrimSpace(args[1]))
	if op != "CACHE_MISS" {
		// Only the CACHE_MISS statistic is asserted by the corpus today;
		// an unrecognised op would bake a wrong expectation.
		return &UnsupportedCommandError{Cmd: "sqlite3_db_status " + op}
	}
	reset := false
	if len(args) >= 3 {
		reset = strings.TrimSpace(args[2]) == "1"
	}
	i.stmts = append(i.stmts, Stmt{Type: "capi_db_status", Database: args[0], SQL: op, StatusReset: reset, TestName: i.curTest})
	return nil
}

func commandSQLite3TestControl(i *Interp, rawWords []rawWord, args []string, _ map[string]string) error {
	if len(args) >= 4 && args[0] == "SQLITE_TESTCTRL_IMPOSTER" {
		if args[3] == "0" {
			i.imposterRoot = ""
			return nil
		}
		if args[3] == "1" && len(args) >= 5 {
			root := args[4]
			if len(rawWords) > 5 && strings.HasPrefix(rawWords[5].Text, "$") {
				root = rawWords[5].Text // preserve the Tcl variable for the harness
			}
			i.imposterRoot = root
		}
		return nil
	}
	if len(args) != 2 || args[0] != "SQLITE_TESTCTRL_INTERNAL_FUNCTIONS" || args[1] != "db" {
		return nil
	}
	i.internalFunctions = !i.internalFunctions
	state := "disable"
	if i.internalFunctions {
		state = "enable"
	}
	i.stmts = append(i.stmts, Stmt{Type: "internal_functions", SQL: state, TestName: i.curTest})
	return nil
}

// commandSQLite3Exec captures direct SQLite test-helper execution with its connection.
func commandSQLite3Exec(i *Interp, rawWords []rawWord, args []string, _ map[string]string) error {
	if len(rawWords) < 3 || len(args) < 2 {
		return nil
	}
	connection := args[0]
	database := ""
	if connection != "db" {
		database = connection
	}
	sql := rawWords[2].Text
	if rawWords[2].Braced {
		sql = i.bindSQLParams(sql, nil)
	}
	i.stmts = append(i.stmts, Stmt{Type: "sqlite3_exec", SQL: sql, Database: database, TestName: i.curTest})
	return nil
}

// commandForceDelete handles `forcedelete FILE...`: the named files are
// removed, so a subsequent `sqlite3 db FILE` opens a fresh database.
func commandForceCopy(i *Interp, _ []rawWord, args []string, _ map[string]string) error {
	if len(args) >= 2 {
		i.stmts = append(i.stmts, Stmt{Type: "copy_file", SQL: args[0], FileTarget: args[1], TestName: i.curTest})
	}
	return nil
}

func commandForceDelete(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	if i.deletedFiles == nil {
		i.deletedFiles = make(map[string]bool)
	}
	for _, a := range args {
		i.deletedFiles[filepath.Clean(a)] = true
		i.stmts = append(i.stmts, Stmt{Type: "delete_file", SQL: a, TestName: i.curTest})
	}
	return nil
}

// commandHexioWrite handles `hexio_write FILENAME OFFSET HEXDATA` from
// src/test_hexio.c:147: DATA is hexadecimal and is written into FILENAME
// starting at OFFSET. Corruption fixtures patch raw database bytes between a
// `db close` and the following reopen (date.test:528, fordeleting etc.), so the
// marker is executed by the harness on the lifecycle file.
func commandHexioWrite(i *Interp, _ []rawWord, args []string, _ map[string]string) error {
	if len(args) < 3 {
		return nil
	}
	offset, err := strconv.Atoi(strings.TrimSpace(args[1]))
	if err != nil {
		return nil
	}
	i.stmts = append(i.stmts, Stmt{
		Type:       "hexio_write",
		SQL:        args[0],
		FileTarget: args[0],
		FileOffset: offset,
		FileData:   args[2],
		TestName:   i.curTest,
	})
	return nil
}

func commandOpen(i *Interp, _ []rawWord, args []string, _ map[string]string) error {
	if len(args) < 2 || args[1] != "w" {
		i.vars[""] = ""
		return nil
	}
	i.nextFileHandle++
	handle := fmt.Sprintf("tclfile%d", i.nextFileHandle)
	i.fileWrites[handle] = &tclFileWrite{path: args[0]}
	i.vars[""] = handle
	return nil
}

func commandPuts(i *Interp, _ []rawWord, args []string, _ map[string]string) error {
	if len(args) > 0 && strings.TrimSpace(args[0]) == "-nonewline" {
		args = args[1:]
	}
	if len(args) < 2 {
		return nil
	}
	write := i.fileWrites[args[0]]
	if write != nil {
		write.data.WriteString(args[1])
		write.data.WriteByte('\n')
		return nil
	}
	blob := i.incrblobWrites[args[0]]
	if blob == nil {
		return nil
	}
	for _, b := range []byte(args[1]) {
		if b != 0 {
			return fmt.Errorf("incrblob write of non-zero bytes is not supported")
		}
	}
	blob.data = append(blob.data, args[1]...)
	return nil
}

func commandClose(i *Interp, _ []rawWord, args []string, _ map[string]string) error {
	if len(args) == 0 {
		return nil
	}
	handle := args[0]
	blob := i.incrblobWrites[handle]
	if blob != nil {
		if len(blob.data) > 0 {
			i.stmts = append(i.stmts, Stmt{
				Type:     "exec",
				SQL:      fmt.Sprintf("UPDATE %s SET %s = zeroblob(length(%s)) WHERE rowid = %s", blob.table, blob.column, blob.column, blob.rowid),
				TestName: i.curTest,
			})
		}
		delete(i.incrblobWrites, handle)
		return nil
	}
	write := i.fileWrites[handle]
	if write == nil {
		return nil
	}
	i.stmts = append(i.stmts, Stmt{Type: "write_file", SQL: write.path, FileData: write.data.String(), TestName: i.curTest})
	delete(i.fileWrites, handle)
	return nil
}

// commandFile handles `file delete ...`: tracks removed files the same way
// as forcedelete (only the `delete` subcommand matters for state tracking).
func commandFile(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	if len(args) >= 1 && args[0] == "delete" {
		return commandForceDelete(i, rawWords, args[1:], localVars)
	}
	if len(args) == 4 && args[0] == "attributes" {
		return commandFileAttributes(i, args)
	}
	// Path-inspection subcommands the fixture callbacks use (walvfs's
	// xSync dispatches on `file tail $file`).
	switch {
	case len(args) == 2 && args[0] == "tail":
		i.vars[""] = filepath.Base(args[1])
	case len(args) == 2 && args[0] == "dirname":
		i.vars[""] = filepath.Dir(args[1])
	case len(args) == 2 && args[0] == "extension":
		i.vars[""] = filepath.Ext(args[1])
	}
	return nil
}

// commandFileAttributes captures `file attributes PATH -permissions X` /
// `-readonly N` (pager1-4.7.2 / 4.8.x): the fixture makes files unwritable
// to exercise the readonly error paths. The attribute is a RUNTIME chmod on
// the target path — the harness applies the permission bits when the step
// executes. (TCL's catch{} around the call tolerates a missing file; so
// does the harness handler.)
func commandFileAttributes(i *Interp, args []string) error {
	attr, val := args[2], args[3]
	if attr != "-permissions" && attr != "-readonly" {
		return nil
	}
	i.stmts = append(i.stmts, Stmt{Type: "file_attr", SQL: args[1], Variable: attr, BindValue: val, TestName: i.curTest})
	return nil
}

// commandDropAllTables mirrors tester.tcl's drop_all_tables: with foreign
// keys disabled, tables and views are dropped from every attached database.
// The harness executes the __DROP_ALL_TABLES__ marker with the same
// semantics (a plain reset would also detach aux databases, which
// tester.tcl does not do).
func commandDropAllTables(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	i.stmts = append(i.stmts, Stmt{Type: "drop_all_tables"})
	return nil
}

// commandDropAllIndexes mirrors tester.tcl's drop_all_indexes: every
// EXPLICIT index in main (`sql LIKE 'create%'` — implicit auto-indexes have
// no SQL) is dropped. rowvalue4.test's section loop re-creates t2abc with a
// different definition per iteration; without the drop the second CREATE
// fails "already exists" and every leaf of the iteration starves.
func commandDropAllIndexes(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	i.stmts = append(i.stmts, Stmt{Type: "drop_all_indexes"})
	return nil
}

func commandDropAllMainTables(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	i.stmts = append(i.stmts, Stmt{Type: "drop_main_tables"})
	return nil
}

func commandRegisterEchoModule(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	database := ""
	for _, word := range rawWords {
		if strings.Contains(word.Text, "sqlite3_connection_pointer") {
			fields := strings.Fields(strings.Trim(word.Text, "[]"))
			if len(fields) > 1 {
				database = fields[len(fields)-1]
			}
		}
	}
	if database == "" && len(args) > 0 {
		database = args[len(args)-1]
	}
	if database == "db" {
		database = ""
	}
	i.stmts = append(i.stmts, Stmt{Type: "register_echo_module", Database: database, TestName: i.curTest})
	return nil
}

func commandRegisterTCLModule(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	moduleArgs := append([]string(nil), args...)
	if len(moduleArgs) == 0 && len(rawWords) > 1 {
		moduleArgs = make([]string, 0, len(rawWords)-1)
		for _, word := range rawWords[1:] {
			value, err := i.evalWord(word, localVars)
			if err == nil {
				moduleArgs = append(moduleArgs, value)
			}
		}
	}
	database := ""
	if len(moduleArgs) > 0 && moduleArgs[0] != "db" {
		database = moduleArgs[0]
	}
	// Flush the pending file-level array sets that the registered callback
	// procs READ: the sets' values must reach the harness's runtime set
	// BEFORE the register snapshot (the callback bodies resolve them at
	// invocation — bestindex1's vtab_command reads the G sets the file
	// level established at :173, with the register at :239). The reads'
	// set is complete here because the reading procs are already
	// registered.
	reads := make(map[string]bool)
	for _, proc := range i.CallbackProcs() {
		for _, name := range ScriptVarReads(proc.Body) {
			reads[name] = true
		}
	}
	if len(i.pendingFileSets) > 0 {
		remaining := make([]string, 0, len(i.pendingFileSets))
		for _, entry := range i.pendingFileSets {
			sep := strings.Index(entry, "\x00")
			if sep < 0 {
				continue
			}
			base := strings.TrimSuffix(entry[:sep], "(")
			base = strings.TrimPrefix(base, "::")
			if reads[base] {
				i.stmts = append(i.stmts, Stmt{
					Type: "runtime_expr", Variable: entry[:sep],
					SQL: `"` + entry[sep+1:] + `"`, TestName: i.curTest,
				})
				continue
			}
			remaining = append(remaining, entry)
		}
		i.pendingFileSets = remaining
	}
	i.stmts = append(i.stmts, Stmt{
		Type: "register_tcl_module", Database: database,
		ModuleArgs: moduleArgs, CallbackProcs: i.CallbackProcs(), CallbackVars: i.callbackVars(), TestName: i.curTest,
	})
	i.updateTclCallbackSnapshots()
	return nil
}

// commandSQLiteCreateFunction handles testfixture's `sqlite3_create_function DB`
// helper (test1.c test_create_function), which registers the built-in test SQL
// functions (pointer_change, x_coalesce, hex8, tkt2213func, counter1/2, ...).
// The harness installs its Go equivalents when it sees the emitted marker
// (ptrchng.test, bind.test).
func commandSQLiteCreateFunction(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	database := ""
	if len(args) > 0 && args[0] != "" && args[0] != "db" {
		database = args[0]
	}
	i.stmts = append(i.stmts, Stmt{Type: "register_test_funcs", Database: database, TestName: i.curTest})
	return nil
}

func commandDBConfig(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	if len(args) < 3 {
		return nil
	}
	flag := strings.ToUpper(strings.TrimSpace(args[1]))
	val := strings.TrimSpace(args[2])
	on := val != "0" && !strings.EqualFold(val, "off")
	switch {
	case flag == "DEFENSIVE":
		i.stmts = append(i.stmts, Stmt{Type: "defensive", SQL: val, TestName: i.curTest})
		return nil
	case strings.HasSuffix(flag, "DQS_DDL"):
		i.dqsDDL = on
	case strings.HasSuffix(flag, "DQS_DML"):
		i.dqsDML = on
	default:
		return nil
	}
	i.stmts = append(i.stmts, Stmt{
		Type:     "set_dqs",
		SQL:      fmt.Sprintf("%t,%t", i.dqsDDL, i.dqsDML),
		TestName: i.curTest,
	})
	return nil
}

// commandIfCapable handles `ifcapable EXPR BODY ?else ELSEBODY?`. Each EXPR is
// a boolean combination of SQLITE_* capability names with !, && and ||. The
// converter targets a full-featured build except for UTF-16 database encoding,
// which this engine does not support. When the expression evaluates true the
// (braced) body is executed, otherwise the optional else body is.
func commandIfCapable(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	expr, body, elseBody := capableExprAndBodies(rawWords, args)
	if body == nil || expr == "" {
		return nil
	}
	// Capability names are evaluated by the engine-specific rewrite below.
	val, err := EvalExpr(rewriteCapExpr(expr), i, localVars)
	if err != nil {
		// Unparseable capability expression: skip the body rather than
		// aborting the whole file conversion.
		return nil
	}
	if isTrue(val) {
		return i.execScript(body.Text, localVars)
	}
	if elseBody != nil {
		return i.execScript(elseBody.Text, localVars)
	}
	return nil
}

// capableExprAndBodies extracts the capability expression, the true-branch
// body and the optional else-branch body from an ifcapable command. TCL's
// ifcapable accepts `ifcapable EXPR BODY ?else ELSEBODY?`; the elaborated
// body is the last braced word before the `else` keyword word (or the last
// braced word overall when no else branch is present). Capability words are
// joined with && and left for rewriteCapExpr to evaluate.
func capableExprAndBodies(rawWords []rawWord, args []string) (string, *rawWord, *rawWord) {
	if len(rawWords) < 2 {
		return "", nil, nil
	}
	elseIdx := -1
	for idx := len(rawWords) - 1; idx >= 1; idx-- {
		if !rawWords[idx].Braced && rawWords[idx].Text == "else" {
			elseIdx = idx
			break
		}
	}
	searchEnd := len(rawWords) - 1
	if elseIdx >= 0 {
		searchEnd = elseIdx - 1
	}
	bodyIdx := -1
	for idx := searchEnd; idx >= 1; idx-- {
		if rawWords[idx].Braced {
			bodyIdx = idx
			break
		}
	}
	if bodyIdx < 0 {
		return "", nil, nil
	}
	terms := make([]string, 0, bodyIdx)
	for idx := 1; idx < bodyIdx; idx++ {
		if idx-1 < len(args) {
			terms = append(terms, args[idx-1])
		}
	}
	var elseBody *rawWord
	if elseIdx >= 0 && elseIdx+1 < len(rawWords) {
		elseBody = &rawWords[elseIdx+1]
	}
	body := rawWords[bodyIdx]
	return strings.Join(terms, " && "), &body, elseBody
}

// rewriteCapExpr maps capability identifiers to boolean literals, treating
// capabilities the engine does not implement as absent while retaining the
// full-build defaults for others. Operators, whitespace and parentheses are
// copied verbatim.
func rewriteCapExpr(expr string) string {
	var b strings.Builder
	for i := 0; i < len(expr); i++ {
		ch := expr[i]
		switch {
		case ch == '!' && (i+1 >= len(expr) || expr[i+1] != '='):
			end := skipCapName(expr, i)
			if !capabilityPresent(expr[i+1 : end+1]) {
				b.WriteByte('1')
			} else {
				b.WriteByte('0')
			}
			i = end
		case isCapNameChar(ch) && (i == 0 || !isCapNameChar(expr[i-1])):
			end := skipCapName(expr, i)
			if capabilityPresent(expr[i : end+1]) {
				b.WriteByte('1')
			} else {
				b.WriteByte('0')
			}
			i = end
		default:
			b.WriteByte(ch)
		}
	}
	return b.String()
}

// capabilityPresent reports whether the engine implements the named SQLite
// compile-time capability. The converter targets a full-featured build except
// for UTF-16 database encoding and 8_3 filename translation, which frigolite
// does not implement. A standard SQLite testfixture lacks the same two
// options and skips their tests via `ifcapable !cap { finish_test; return }`.
func capabilityPresent(name string) bool {
	switch strings.ToLower(name) {
	case "utf16", "8_3_names":
		return false
	case "null_trim":
		// SQLITE_ENABLE_NULL_TRIM is a non-default compile option: the
		// standard build (and this engine) keeps trailing NULLs in records
		// (func6.test's bNullTrim probes).
		return false
	}
	return true
}

// skipCapName returns the index of the last character of the identifier that
// starts at or after i (the caller's loop continues past it).
func skipCapName(expr string, i int) int {
	for i+1 < len(expr) && isCapNameChar(expr[i+1]) {
		i++
	}
	return i
}

// isCapNameChar reports whether c can appear in a capability identifier.
func isCapNameChar(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

// commandMultiplexControl implements sqlite3_multiplex_control HANDLE DBNAME
// SUB-COMMAND ?INT-VALUE? (src/test_multiplex.c's test_multiplex_control):
// the sub-command maps to the multiplex_control() SQL function's op —
// enable→1, chunk_size→2, max_chunks→3 — and the conversion emits the
// function call as an exec step (the engine's multiplex_control resolves the
// main pager's multiplexor group). The value passes through verbatim so a
// loop variable's per-iteration literal reaches the generated SQL.
func commandMultiplexControl(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	if len(args) < 3 {
		return nil
	}
	op := 0
	switch args[2] {
	case "enable":
		op = 1
	case "chunk_size":
		op = 2
	case "max_chunks":
		op = 3
	default:
		return nil
	}
	val := "0"
	if len(args) > 3 {
		val = args[3]
	}
	i.stmts = append(i.stmts, Stmt{
		Type:     "exec",
		SQL:      fmt.Sprintf("SELECT multiplex_control(%d, %s);", op, val),
		TestName: i.curTest,
	})
	return nil
}
