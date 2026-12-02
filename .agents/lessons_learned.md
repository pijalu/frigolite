# Lessons Learned — Frigolite

Durable, reusable guidance only. Session-specific evidence (per-slice chronologies,
leaf counts, sweep logs) lives in `portplan/HANDOFF_*.md`, `portplan/PLAN_*.md` and
the run logs; `plan/GUIDELINES.md` and `AGENTS.md` take precedence.

Reviewed and consolidated at the start of every session: remove stale points and
merge duplicates instead of appending. The pre-consolidation cumulative log
(3,759 lines, S9…S41) is `git show d86c3cc92:.agents/lessons_learned.md` — mine it
for slice history, do not restore it wholesale.

---

## 1. Verification discipline

- **Diff failure NAME SETS, never counts.** Counts swing ±35 run-to-run under load
  (timing-sensitive busy/interrupt trials, reopens). Extract
  `TestSQLiteSuite/<family>/<leaf>` names, `sort -u`, `comm` both directions.
  Also count FAMILY-level FAIL lines: an unresolved runtime variable makes the
  harness `return` mid-family and the leaf grep shows 0.
- **An empty failure set usually means the run did not complete.** `go build ./...`
  never compiles `_test.go`; `go test`'s 10m default, a shell `timeout`, a panic, or
  two concurrent `go test` processes in one module all yield "0 failures". Check
  `tail` for `ok`/`FAIL` plus a duration, never `panic: test timed out`. Always pass
  `-timeout` (40m+ for full gates) and prefer `-v` so a hang shows its last
  `=== RUN`.
- **Never run two `go test` processes in one worktree.** Concurrent focused gates
  fabricated a `temptable2` page-count mismatch that vanished on a sequential run;
  treat concurrent results as invalid evidence.
- **Corrupted logs need a raw byte scan.** Faultsim output interleaves binary junk;
  `strings`/line-based extraction silently DROPS FAIL lines inside NUL regions (a
  1355-leaf baseline was really 1430). Use
  `re.findall(rb'--- FAIL: TestSQLiteSuite/([^\s(]+)')` and keep only names
  containing `/`. `grep -a` for every log grep; `grep -v "FAIL: TestSQLiteSuite"`
  strips leaf lines too (they contain that string).
- **Baselines come from a detached worktree, never a stash roundtrip.**
  `git worktree add --detach /tmp/base HEAD`; `git stash` without `-u` leaves
  untracked files and a stale build ("0 failures" that was a build failure once
  invented 28 fake regressions). Commit each verified unit immediately; back up
  in-flight files to /tmp before long validations (another agent's checkout has
  wiped uncommitted work).
- **Reproduce before editing, narrowly** (exact command, input, output, earliest
  divergence). Confirm a native pure-Go probe first: if it passes while the
  harness/generated test fails, the harness/converter is the suspect, not the
  engine. SQLite is ground truth — probe it before modelling, and version-tag
  every observation (`../sqlite` tree is 3.51, `/usr/bin/sqlite3` is 3.54).
- **A family-mode failure can be an artifact.** `FRIGOLITE_TEST=<family>` runs
  without the full-suite context; func6's offrec cases failed that way at every
  commit while full-suite gates were NEW=0. Run the pristine-HEAD family check
  before debugging engine code; the full gate is the regression truth.
- **Gate the RESOLVED PLAN, not a query-shape heuristic.** The LIKE pre-gate
  declined every LIKE-bearing WHERE; scan-vs-seek thresholds have no 10% cliff in
  C (a tie goes to SCAN). Planner/executor disagreements surface as "EQP prints
  SEARCH, executor scans" — route both through one derivation.
- **Instrument before theorising.** A hook logging `{idx n op mode}` plus each
  layer's returned error pinned a swallowed WAL protocol error in minutes; two
  source-reading hypotheses were both wrong. For vtab/planner divergences,
  instrument the ORACLE's procs first.
- **Remove error-text debug instrumentation before commit.** `matchExpectation` is
  exact; `[open hdr]`-style tags in engine errors corrupt catchsql comparisons.
- **Check baseline provenance.** A committed baseline may predate its slice's
  engine changes (`git log -- <baseline>`); a `NEW` may be a load flap or a
  baseline gap rather than a regression.
- **`git checkout <ref> -- <file>` over uncommitted work destroys it.** Commit
  checkpoints before bisecting, or bisect in a scratch worktree with copies.

## 2. Harness mechanics (`tests/frigolite_harness_test.go`)

- **`FRIGOLITE_TEST` matches family base names by SUBSTRING**: `wal` runs the whole
  wal group, `index1` matches `bestindex1`, `func/` matches nothing. Per-family
  truth is the `TestSQLiteSuite/<family>/<case>` paths in a log. Go's
  `-run '^TestSQLiteSuite$/^<fam>/^<case>'` targets cases (the setup case rides
  along when the name shares the prefix).
- **Sharding**: `FRIGOLITE_SHARD_INDEX`/`FRIGOLITE_SHARD_COUNT` select a family
  slice; `tools/run_json_shards.sh <binary> N` drives N contiguous shards with
  `FRIGOLITE_SHARD_OFFSET`/`FRIGOLITE_SHARD_TOTAL`, `FRIGOLITE_SHARD_PARALLEL`,
  `FRIGOLITE_SHARD_TIMEOUT`, `FRIGOLITE_SHARD_QUIET` (drops `-test.v`),
  `FRIGOLITE_COVERDATA` (`-test.gocoverdir`). A `-test.timeout` kill is NOT a
  leaf failure. Logs land as `<run_dir>/shard-<i>.log`; the runner prints
  `run_dir=` last.
- **`tools/check_harness_leaves.sh <run_dir>` is the authoritative gate**: it
  prints `current/baseline/NEW/STOCHASTIC/GONE` against
  `tools/harness_baseline_leaves.txt` and rejects panics/timeouts. GONE is normal
  per-shard; NEW must be 0. A single-leaf filter runs the leaf WITHOUT its
  family's setup (trivially passing corruption tests) — verify in family context.
- **Memory knobs**: `FRIGOLITE_MEM_LIMIT` (MiB, `debug.SetMemoryLimit`, default 3
  GiB) and `FRIGOLITE_GOGC` (default 50). They bound the Go HEAP only — see §11.
- **`FRIGOLITE_SKIP_FAMILIES`** (comma-separated, logged at suite start) excludes
  families from a tier for an execution-profile reason (e.g. `-race` memory), never
  as a corpus-gap list; the non-race tier must still run them.
- **Lifecycle fidelity**: `reopen_db`/`open_named_db` must close the replaced
  engine (C's `tester.tcl` does), or its wal-index ref keeps RefCount at 2, the
  close-time checkpoint is skipped and the main file loses schema pages
  (wal-12.2). A named-handle command must carry the handle name through both the
  handler-map and named-connection paths; `ATTACH ':memory:'` keeps a DISTINCT
  memory db per attach.
- **UDF/callback globals need the push/pull round trip**: collect write targets
  (`tcl.NotifyScriptVarTargets`), PUSH present runtime values into the callback
  interp before every invoke, PULL them back after. Push-before is required —
  a `runtime_var_reset` must land in the interp, and the clear must precede the
  push. `runtime_var_reset` sets "" (present-empty); a true UNSET needs
  `runtime_var_unset` (deletes the key) so a `$name` stays in the SQL.
- **Never fire a VFS hook or busy-handler script while holding the wal-index
  mutex** — the script re-enters the engine and self-deadlocks (C's backfill holds
  no wal-index critical section). Go mutex stacks from a `panic: test timed out`
  dump identify the holder immediately.
- **`sqlite3_column_name` is valid before `step`**: snapshot the naming pass at
  Prepare (dropping hidden vtab aliases), or `Stmt.Columns()` returns empty.
- **Interleaved `db eval SQL BODY` cannot be flattened** into the last query: the
  body observes/mutates connection state between real row steps. Emit one step
  carrying the whole body and run it in a runtime interpreter against a live
  statement.

## 3. Corpus & fixtures (`testdata/*.json`)

- **Stale-fixture signatures**: `got [""]` runtime-var mismatches, cascading
  "file is not a database", a broad "table tN already exists" cascade, or a case
  count far below the source. Regenerate ONE family from source and check the step
  count before installing (`tools/tclconvert -only <fam>`); never install without
  it (one 1.1 GB / 1.8M-test fixture shipped that way).
- **A full corpus regen is its own gated unit** (converter drift touches ~600+
  files; a blanket run re-emits 1145 fixtures in the current format). For a
  single-family fix: regenerate, keep the target family, revert and delete the
  rest (the harness glob picks up stray `.gz`).
- **Hand-pin beats wholesale regen when the converter has drifted** — but copy
  Go-marshaled blocks byte-exactly (indent two spaces, HTML-escaped `< > &`, no
  trailing newline) and keep any `names.insert` bookkeeping in source order, or
  groups stack at one stale index and regress leaves. `e_expr` drift was
  7024/32210 cases; `pager1` regen dropped 25 passing cases.
- **The corpus converts to more families than are installed** — "installed fixture
  missing" is NEW COVERAGE, not a regression.
- **The harness cannot express Tcl callback-state tests** (`db eval BODY`
  mutations, `db func` side effects, xBestIndex/xFilter globals, prepared-handle
  lifecycles). Policy: skip only the affected assertions plus dependent cleanup,
  keep lifecycle steps, and point at the generated `testgen/<fam>` suite as the
  authoritative contract.
- **`ifcapable !X { finish_test; return }` with X modelled absent stops conversion
  entirely** (8_3_names, utf16) — matching testfixture. Never "fix" it by
  implementing the capability.
- **Fixtures ARE the repo's data**: `test.zip`, `t493`, `no-such-file`,
  `file2.txt` look like junk but are referenced by `testdata/*.json`. Grep the
  corpus before deleting anything from the root.
- **Oracle fixtures must be committed, not gitignored**: an unanchored `*.db`
  ignore hid 25 backup fixtures and the FTS conformance `.db`s (the latter then
  opened as empty files and reported "malformed"). Add narrow `!path/*.db`
  exceptions, fail explicitly on missing fixtures, and anchor root-binary ignores
  (`/orafixture`) so a needed `tools/orafixture/` stays tracked.
- **`sqlite3_column_text` is a value carrier**: a body ending
  `sqlite3_step $S; sqlite3_column_text $S 0` is the CURRENT ROW's column 0, not a
  status. Emit `__COL_<handle>_<idx>__` markers; keep `__STEP_` for status users.

## 4. Converter / TCL mini-interpreter (`tools/tclconvert`)

- **TCL fidelity bugs look like engine bugs.** Print the emitted SQL and run it
  natively; if the native run matches the oracle, the converter is the suspect.
  Each omission below once corrupted a corpus family:
  - `expr` substitution is ATOMIC (numerics bare, everything else quoted+escaped);
    `==`/`!=` numeric only when BOTH operands are numeric; integer `/` truncates;
    `rand()/srand()` are Tcl's Park-Miller LCG; the unbraced `expr (...)` form is
    multi-word — join all words after `expr`.
  - `regsub` switches lead (`-all` → ReplaceAll, `-nocase` → `(?i)`); unknown
    dash-args must ERROR. `lsort` options accept unique prefixes (`-dec`).
  - Unknown `string`/`format` subcommands must ERROR, never echo the input
    (one cmdString bug produced 9,356 wrong expectations).
  - `catch` executes its first argument as a script whether braced or quoted;
    a bare `catch {...}` body value is the catch rc; a conversion-time error
    raised AFTER a statement was captured must not become the catch message
    (statement capture is authoritative).
  - Lists: an element keeps its single quotes; `foreach` over multiple
    varList/list pairs iterates the longest, padding with ""; `foreach {v…} {list}
    break` binds the FIRST chunk before the body runs; index specs (`end`, `end-N`,
    `N-M`) apply to strings and lists; `split`/`lsort`/`string match` follow real
    Tcl (no class negation). `\u` takes 1–4 hex digits; decode `\uXXXX` in quoted
    list elements before the harness sees the SQL.
  - `db eval`/`execsql` return a LIST OF ROWS: only the FIRST column per row when
    a body collects, and a FLAT list when no body — `resultFlat` for
    `lsearch $x <token>` probes, `resultAll` otherwise. `$name` in braced SQL is a
    BOUND PARAMETER made a SQL literal at runtime; `:name`/`@name` also accept
    `$` (IdChar). A bare `$t$tcl` is ONE reference (adjacent `$as$bs` too) —
    split only when every resolved segment is a bare token.
  - `db eval` binds variables as TEXT (`0000` stays `'0000'`, not integer 0);
    `printf` `%j`/`%J` are distinct JSON conversions; unsigned hex literals wrap
    before sign application; `_` digit separators are QNUMBER tokens validated by
    dequote (patch the scan contract, not three strings).
  - `do_test` expectation is the BODY's value (its last command's result). A
    trailing `string match`/`regexp`/`expr` over a `db eval` capture is a
    `runtime_expr` step, never a conversion-time evaluation. A `set ::x` inside a
    proc writes the global slot. `array unset` before each eval belongs inside the
    step contract.
- **The executor must implement every step type the converter emits**, and new
  types must join the `groupToTestCase` whitelist — an empty-SQL marker missing
  from it is silently dropped corpus-wide (runtime_list was, once 173,795 steps
  went unexecuted and unasserted). A converter-dropped user-proc call fails
  silently and migrates the expectation far from the cause.
- **Converter runaway loops are a memory bug**: a runtime-only `for` termination
  unrolls to the cap. Keep the per-interpreter statement budget + cooperative
  deadline (checked before every command, errors unstoppable by `catch`).
- **`tclWords` does NOT preserve braced spans** — module args need their own
  braced-aware splitter; `$name:` ends at a single colon (`::` continues).
- **The tcl package is also a RUNTIME interpreter**: capture branches must be
  gated on a `conversionMode` flag, or they overwrite real values in every
  harness callback interp (rtreedoc2 2-5.x).
- **A new `Stmt` field must be copied in main.go's Stmt→TestStep conversion** —
  two layers, one silent drop.
- `callbackProcs` is emitted in map order: compare generated JSON after sorting it.

## 5. Engine contracts — WAL, pager, journal

- **Sync flags**: `WAL_SYNC_FLAGS(x)=x&3` (commit, FULL only),
  `CKPT_SYNC_FLAGS(x)=(x>>2)&3`. `synchronous=FULL` still renders the sync STRING
  as "normal" on every xSync while setting the commit bits — the encoding is
  observable (tvfs xSync argument) AND gates behaviour. `SQLITE_DEFAULT_SYNCHRONOUS
  =2` is FULL. IOCAP bits: SEQUENTIAL 0x400, POWERSAFE_OVERWRITE 0x1000;
  `padToSectorBoundary` pads only with commit sync bits set AND no PSO, and the
  padding frames are real frames.
- **WAL commits never bump the file-header change counter**; the frame page
  numbers are the diagnostic. A commit's page-1 frame re-stamps nPage only in WAL
  mode and only the size bytes.
- **WAL recovery runs with WRITER+RECOVER locks and NOT the wal-index mutex** —
  file reads outside the critical section, hash population inside. Holding the
  section across recovery deadlocks every other connection.
- **Rollback-journal fd lifecycle**: TRUNCATE/PERSIST keep the journal fd open
  across commits and REUSE it (no second `xOpen`); a fresh epoch header is written
  over the existing fd. `zeroJournalHdr` zeroes 28 bytes at finalize; the analog
  must be a *live epoch* flag, not an append-offset sentinel (a no-dirty COMMIT
  once re-zeroed a truncated journal).
- **Hot-journal classification is three-way and FILE-SIZE-derived**: nPage==0 ⇒
  delete without playback; first byte 0 ⇒ not hot, leave the file; nonzero but
  unparsable ⇒ delete; valid ⇒ play records FORWARD (pgno 0 stops, >dbSize skips,
  cksum mismatch STOPS the walk), truncate to dbOrigSize, write every before-image
  to the FILE, re-seed the header, reset the cache, unlink. `schema.Init()`
  materialising page 1 makes `numPages==0` useless as the probe — use
  `file.Stat()` ceil-divided by page size.
- **Hot-journal recovery fires at the per-statement shared-lock point, not at
  Open.** Playback reopens the journal READWRITE (no write permission ⇒ CANTOPEN,
  journal stays). Readonly-connection and readonly-journal refusals are separate
  checks. A journal that vanishes between probe and reopen is ticket #3883: skip
  playback, return OK.
- **Super-journal is a COMMIT POINT**: nTrans>1 routes a `<main>-mj%06X9%02X`
  through every pager's CommitPhaseOne; each journal appends a trailing pointer
  block ([sentinel pgno][name][len][cksum][magic]) read from the FILE TAIL. A
  journal naming an EXISTING mj is uncommitted (roll back); naming a MISSING one is
  committed (delete). Delete the mj only when no other journal points at it. An
  empty `journalMode` participates (it IS the DELETE default).
- **The commit's db-file xSync runs BEFORE the journal finalize**; journal
  xClose/xDelete events fire BEFORE the actual remove (testvfs intercepts instead
  of performing).
- **Checkpoint**: unknown zDb ⇒ `unknown database: <name>` (resolve the context;
  the pragma's main fallback masks it); NULL zDb checkpoints everything but the
  triple reports the FIRST db; NOOP (`-1`) skips the CKPT lock and both passes but
  still refreshes the header and reports `{0, mxFrame, nBackfill}`; an in-txn
  veto precedes every mode (SQLITE_LOCKED). PASSIVE after a full backfill leaves
  `{0 n n}` — only TRUNCATE zeroes the log. The copyback loop checks
  `db->u1.isInterrupted` per page and skips the truncate/advance on INTERRUPT so
  the frames survive for the next attempt.
- **`PRAGMA locking_mode`**: only the BARE query reports `db->dfltLockMode`; a
  schema-qualified query reports THAT pager's mode, and a junk `=` on a qualified
  form is still a QUERY. The SET form reports the PAGER's mode and is refused
  while a heap wal-index exists.
- **NORMAL WAL connections take a persistent file-SHARED from their first txn**
  (the txn-end unlock is skipped because `WalExclusiveMode(pWal,0)` returns 0 on an
  already-NORMAL wal). It blocks only EXCLUSIVE acquisitions, never reads/writes —
  so a leaked connection blocks a later `locking_mode=exclusive` write, which is
  the "cross-case JOIN card" class.
- **Two exclusive shm states**: a heap-memory/no-shm wal-index opened before WAL,
  and WAL_EXCLUSIVE_MODE entered on the first write after WAL was open. The
  discriminator for the conversion window is whether WAL data was touched by a
  real statement (an open-adjacent schema prime must not close it).
- **`PRAGMA page_size` is not idempotent-safe**: same size is a no-op, any change
  is READONLY once the header image exists (BTS_PAGESIZE_FIXED), and an
  empty-database read must not materialise page 1.
- **`PRAGMA busy_timeout` must reach the WAL layer** (shm lock deadlines, xSleep
  events); without a handler it silently no-ops.
- **Autocommit writes need a RESERVED-equivalent mark** (atomic check-and-set at
  statement start) or two writers share one rollback journal; WAL writes are
  exempt (the -shm WRITER byte serialises them). An autocommit SELECT must hold
  SHARED for the whole statement (reader SHARED compatible with RESERVED, writer
  PENDING armed before the flush) or a concurrent flush makes the scan report
  "malformed".
- **WAL rollback starts at the WRITE-savepoint boundary, not the read snapshot**:
  closing a read-only `BEGIN` must never truncate the shared `-wal`.
- **WAL readers do not block writers; a stale snapshot does**: BEGIN on a
  connection pinning an older header fails `SQLITE_BUSY_SNAPSHOT` — keep that
  check gated on THIS connection's read mark. Preserve extended codes across
  wrapping (`ErrWalBusySnapshot` + `errors.Is`).
- **The WAL magic's checksum-order flag is the VALUE's low bit** — stored
  big-endian it is `buf[3]`; mask the whole uint32 (`&0xFFFFFFFE`) or every
  recovery silently voids.
- 8.3/DBMOVED and readonly surfaces hinge on inode identity (`os.SameFile`), not
  path strings.

## 6. Engine contracts — btrees & storage

- **WITHOUT ROWID table btrees are INDEX btrees**: walks must use `isTable=false`
  (interior dividers ARE rows — R13 moves one cell per split boundary up), else
  scans/backfills silently skip rows. The flag must follow the TABLE SHAPE
  resolved in the statement's OWN schema (temp/attached shadowing).
- **WR secondary-index records are `[indexed cols…, PK cols in PK key order…]`**,
  deduping PK columns the key already carries and ordering the tail under the PK
  collations/DESC flags. A synthetic tail is unresolvable against the PK-keyed
  table btree and leaves stale entries after DELETE. Seek lower-bound landing is
  conclusive only under BINARY PK collations.
- **WR identity traps**: every index cell carries rowid 0 (key update-side delete
  maps by the OLD PK tail, not rowid); a PK-column change must maintain EVERY
  index; CREATE INDEX backfill must remap the PK-first record to declared order
  before building the row map; DELETE after ADD COLUMN must delete by snapshot PK
  projection; ON CONFLICT REPLACE's seen set must be seeded from OLD values.
- **Interior index cells are REAL entries** (divider keys), not copies of a right
  sibling's first key — a leaf-only walk undercounts (2500 inserts → 2471 keys).
  On redistribution, the parent's boundary divider must keep the OLD key in the
  cell array (left pointer replaced by the left page's rightmost child); dropping
  it silently deletes an entry.
- **balance_nonroot must be ported whole, not window by window.** A right-side
  interior spill, 3-run extensions, left leaf gathers and edge gathers were all
  implemented and measured: each corrupted child pointers or increased page count
  (125 NEW `temptable2` failures). The parent-capacity wall is real: a 4-cell
  parent cannot take a 5th ~213-byte divider. The remaining work is C's recursive
  `balance_nonroot` cell array (`cntNew[]` packed across all gathered pages).
- **Cell-pointer offsets**: interior pages read the array at `hdr+12` (leaf at
  `hdr+8`); `+8` on an interior page is the RIGHTMOST CHILD pointer, and its high
  16 bits become a bogus cell offset (hallucinated child, often page 2 = the
  pointer-map page) → "malformed" from the schema walk. `storage.CellPointer`
  itself adds 8, so `collectInteriorEntries` passes `coff+ptroff-8`.
- **Re-key before writes**: a multi-page rewrite whose PARENT update may bail must
  prove the parent fits BEFORE any page write (predict the divider length
  byte-exactly with `dividerCellLen`, then encode+free on the commit path only).
  Divider overflow chains are freed BEFORE the replacement parent chains are
  encoded (this engine copies payloads; C inherits chains in place).
- **Rebuild parallel size arrays after sorting entries** — a stale positional
  `sizes[]` made a pack accept 113 cells needing 1017 of 1016 usable bytes.
- **Newly allocated interior pages must be exempt from pre-write divider-chain
  freeing** (their header is still zero).
- **Pooled buffers holding pointers must be cleared across the full capacity**
  before `Put`; a zero-length slice still retains stale slots.
- **`PRAGMA integrity_check`**: "row N missing from index" is the 1-based SCAN
  ORDINAL, not the rowid; report order is REVERSE creation; a 1–2 ULP float key
  drift reports "imprecise floating-point value", 3 ULPs "missing". quick_check
  skips the per-row presence pass. It is schema-scoped — carry `PragmaStmt.Schema`.
  **Any shape-measuring probe asserts `integrity_check = ok` in the same run**; the
  densprobe caught two real corruptions the data path hid.
- **Density is a separate card from correctness**: table leaves can match SQLite
  exactly while index leaves are sparse, and randomblob/random() workloads flip
  page counts run to run — compare deterministic LCG key sets against `sqlite3`,
  per-page `ncell` histograms (`pagetype` column, not `pgtype`). The accepted
  resolution asserts structural integrity + exact row counts + a loose page bound,
  plus a cross-engine write/read test.
- FTS3: the C expression parser re-tokenizes per token (O(n²)) — scan once;
  `readCellByRowID` must SeekToRowID, not scan. Posting lists are ordered
  (docid, column, position): keep O(1) append + binary-search insert, merge
  ordered lists instead of re-adding. Cache deferral/content estimates per index
  revision and invalidate on every mutation. A zero-length first term is
  CORRUPTION, not an empty doclist. Text restore after a corrupt segment load is
  load-bearing.

## 7. Engine contracts — planner, EQP, joins

- **ORDER BY index service** compares EFFECTIVE collation (explicit COLLATE, else
  the column's declared, else BINARY) with the index column's DECLARED collation,
  by name; a final rowid-named term rides the index entry's trailing rowid. A
  covering ORDER-BY-serving walk can beat a seek — port `wherePathSolver`
  (LogEst arithmetic, seek +3, walk −2, C's mixed-domain LIMIT cap), with
  `szEst` 5 for BLOB/TEXT-affinity typenames else 1.
- **Join ORDER BY delivery is a WHOLE-PATH analysis**: obSat/obDone/mask state is
  cross-loop; a UNIQUE base index can retire the whole ORDER BY before the inner
  loop is examined, and a rowid match restores distinctness for a voided non-unique
  loop. A delivered claim owns the loop order (decline the comma-join swap).
- **`whereLoopCheaperProperSubset` decides the "proper superset" choice**: a
  proper-superset loop is forced strictly cheaper, a subset strictly costlier.
  Probe order is the pIndex prepend chain = REVERSE creation order.
- **Truth probability default 1 (whereexpr.c:83) is the source of the −20-per-bound
  range estimate**, not a tuning constant; `whereLoopOutputAdjust` runs only for a
  single table WITH an ORDER BY.
- **3.54 changed the CROSS-join prereq rule**: a CROSS edge latches `mPrereq` for
  ALL later FROM terms; LEFT edges still reset. Our parser normalises every join
  through `joinTypeOf`, whose default is "CROSS" — comma joins carry
  `CommaJoin=true`, so any jointype logic must consult that flag (keying on the
  string turned `t1, t2 WHERE t2.c=1` into a CROSS edge).
- **C's OR-arm execution order is not the written order**: clause analysis walks
  BACKWARD, commuted copies of outer-column-left arms run in REVERSE order, and the
  CASE-1 same-column shape rewrites to one IN seek (written order). The RowSetTest
  fires AFTER the arm's residual terms; the deferred row fetch is two-phase (arm
  residual before, output block after).
- **A NULL-constant comparison never binds as an index term** (`col = NULL` is
  never true; nil Val in the prefix matcher means `IS NULL` — reject nil bounds).
  A correlated comparison bound IS a runtime constant, but a JOIN SIBLING's column
  is never a bound.
- **Residual folding must be exhaustive per constraint class** — folding only
  unpinned equalities leaked every GLOB conjunct (+3078 leaves once). A consumed
  subquery bound runs ONCE; re-running the full WHERE per candidate was the leak.
- **A loop may only use constraints whose bound exists when it starts**, plus
  SQLite's transitive substitution (`t2.id>999` + `t1.id=t2.id` → `t1.id>999`),
  offered to EVERY index holding that column. `USING`/`NATURAL` must expand into
  fully-qualified equalities first or the term resolves as ambiguous and is dropped.
- **Predicate push-down** substitutes each member's own select-list expression,
  preserves the compound's OUTPUT collation (wrap with the leftmost arm's
  collation), expands `SELECT *` to resolved ColumnRefs first, and refuses
  nullable-join sides, windows, compound LIMIT/OFFSET, and non-UNION-ALL compounds
  with declared collations. The pushdown qualifier is the OPERAND's own name/alias.
- **Index-seek bounds keep their own storage class when C says affinity cannot
  change it** (`sqlite3ExprNeedsNoAffinityChange`): applying the column affinity
  unconditionally rounds a big integer probe and an exclusive range finds nothing.
  Expression-index applies `sqlite3ExprAffinity` (CAST target, COLLATE/+ and
  `affExpr==SQLITE_AFF_DEFER` only — NOT a regular function's first argument).
- **Cost defaults must share ANALYZE's scale**: build.c floors the table at 1000
  rows and prices a key value at 10 rows (implement the floor, not a bare 1e-5).
- **CREATE INDEX key lists need balanced-paren + quote-aware splitting**; when
  `len(Columns) != len(Terms)` the backfill must use canonical Terms for every key.
- **REFEREE for counters (`sqlite3_search_count`)**: +1 per OP_SeekLT/LE/GE/GT,
  +1 per successful OP_Next/Prev, +1 per deferred moveto; Rewind/Last/SeekRowid
  uncounted; OP_Sort is a bare −1 (a sorter of n rows nets n−2). Probe SCHEMAS must
  be copied from the source test — a reinvented `INTEGER PRIMARY KEY` routed an arm
  to the rowid path and produced a false "oracle disagrees".
- **Eponymous modules must not shadow real schema objects**: resolve the FROM name
  through the schema first; the vtab fallback fires only on a miss — and the guard
  belongs on ALL four eponymous probes. Test with
  `FRIGOLITE_TEST=keyword1` after adding any eponymous module.
- **vtab contracts**: LEFT-JOIN null-row match terms are NOT offered to xBestIndex
  (TERM_VNULL); xBestIndex fires at PREPARE for every loop regardless of row
  counts; a JOIN ON term's other-table value side IS usable at prepare time;
  xFilter argv carries RAW values; a declared column named `oid`/`rowid` resolves
  to its declared position; `colUsed` is per FROM term, never per statement;
  xUpdate argv = old-rowid, new-rowid, values ("" for NULL) and returns the new
  rowid. `WHERE_GROUPBY` terms are the vtab's ordering candidates (hint 1,
  streaming aggregate); `WHERE_DISTINCTBY` offers select-list columns (2), 3 with
  a statement ORDER BY; a consumed GROUP BY groups through an ephemeral index, not
  a sorter.
- **`SQLITE_DBCONFIG_DEFENSIVE` does not freeze vtab shadow tables** — track the
  module context through which modules issue SQL rather than clearing the setting.
- `dbstat`/`dbpage`/`dbdata` name the row's HIDDEN schema column; a database with
  no committed pages has NO rows in `sqlite_dbpage` (mirror the page_count rule).

## 8. Engine contracts — values, functions, SQL semantics

- **CAST switches on the declared type's AFFINITY** (`util.Affinity`), not the
  name. CAST-NUMERIC keeps REAL-syntax text REAL unless bit-equal to an int64 with
  |i| < 2^51.
- **TEXT→number is the `sqlite3AtoF` prefix scan** (`value.RealValuePrefix`),
  where a dangling exponent is consumed-but-invalid and the VALUE is the
  significand (`'1english'` → 1.0). Truthiness, `iif`, CASE WHEN and CAST share it.
- **BLOB/TEXT coercion differs by call site**: `sqlite3_value_double` (abs, round,
  `sumStep`'s approx branch) parses BLOB bytes/TEXT prefix; `numeric_type`-gated
  functions (`math1Func`, ceiling, log, sign, pow/mod) return NULL for BLOB.
  Check which gate the C source uses before touching a shared converter.
- **LIKE/GLOB/REGEXP are function calls** — a user registration REPLACES the
  operator, so dispatch must use the registry result.
- **Parameters**: `?NNN` out of range → "variable number must be between ?1 and
  ?N"; an ASSIGNED index above 32766 → "too many SQL variables" (check on the
  Query path too). A prepare-time parameter error is VALUE-independent — binding
  by inlining the value hides it.
- **Function auxdata** lives per (call site, argument index) per execution:
  constant slots persist across rows, non-constant slots are fresh per call.
- **Column naming** (`select.c`): `full_column_names` names direct references
  `REAL-TABLE.COLUMN` (never the alias); short=OFF/full=OFF keeps the expression
  span text; default short=ON names the bare column. Derived tables/CTEs/views
  dedupe case-insensitively with `:N`; a COLLATE-decorated select item is still a
  bare column for naming (skip top-level COLLATE), and derived ColumnDefs inherit
  the select-list collation.
- **`sqlite3_value_numeric_type` leaves BLOB unchanged**, so `sum(x'31')`=1.0 via
  memRealValue — pin against the oracle, even when an existing test encodes the
  old bug.
- Bitwise operators coerce (reals truncate, text/blob parse with 0 on failure);
  only NULL propagates. `IS TRUE/FALSE` is boolean truth, not equality with 1/0.
  `ORDER BY <integer literal>` is POSITIONAL (gate the constant test with
  `ordinalPosition`). `likely`/`unlikely`/`likelihood` are inline no-ops whose
  EXPLAIN equals the bare argument.
- `sqlite3_db_cacheflush` flushes only dirty pages with nRef==0 through pagerStress
  — a commit-phase flushAll is NOT equivalent.
- **Shared cache decomposes as table locks** (one writer, BTS_PENDING), the bare
  "database table is locked" begin rule, statement-scoped lock failure, pending
  locks blocking new transactions, and one grouped notify callback per connection;
  page-cache sharing itself is observable-irrelevant.
- xferOptimization compares column references BY ORDINAL, is plan-time, and is
  gated by `PRAGMA foreign_keys`.
- `sqlite3_backup`: init copies nothing; a BUSY step is resumable; `finish`
  DELETES the command and ROLLS BACK the destination, returning the last step's
  code. A WAL source leaves a file destination reporting WAL (mirror with
  `SetJournalMode("wal")`, skipped for memory destinations). Restart detection
  needs a pager commit generation for memory sources (the header counter is
  skipped there).
- **`failIf`-style guards point at the guard, not the data**: a `PRAGMA
  integrity_check` that passes while a guard fires means the guard's premise is
  wrong (the `hdr+8`/`+12` interior-cell bug).
- **`VACUUM`/backup copy rows, so per-row engine hooks fire that C never runs**:
  an FTS shadow INSERT triggered `ReloadFTSIndex` → full `%_content` rescan,
  O(n²). Suppress the reload for the copy and reload each index once afterwards
  (C's `sqlite3BtreeCopyFile` copies pages).
- A `writable_schema` raw `sqlite_master` write does not re-parse the schema but
  DOES change the row text: keep parsed column/constraint caches, refresh cached
  entry text, and let statement REWRITES read each row's `sql` directly.

## 9. Quality gates & complexity ratchet

- **Two gates, different thresholds**: `tools/check_complexity_debt.sh` ratchets at
  gocyclo >15 / gocognit >30 and fails only NEW or WORSE (keyed on tool+score+pkg+
  function, so file renames are safe); `tools/quality_gate.sh` (`make quality`)
  fails at gocyclo >12 / gocognit >15 and any non-test file over 1000 lines (soft
  500). Clear BOTH; compare strict violation sets by FUNCTION NAME, not line.
- `FRIGOLITE_UPDATE_COMPLEXITY_BASELINE=1 tools/check_complexity_debt.sh` refreshes
  the baseline — only after tests pass, and it also drops unrelated stale entries.
- **`go build ./...` before trusting complexity output**: a type error makes
  gocognit report bogus NEW findings for unrelated functions.
- Compare against a HEAD worktree using the SAME file set (`git ls-files '*.go'`,
  `env PATH=… gocyclo`), or ignored/generated files appear as NEW.
- A file at the hard cap needs a cohesive helper move into a sibling file, not a
  shaved line; a pre-existing finding in a touched file still blocks the
  whole-file gate — extract a helper, never bypass the hook.
- Pin linter versions (`@latest` moves the baseline with no source change).
  Fix staticcheck debt at the source; `//lint:ignore` is not a fix.
- Project rules: no `_ =` patterns, no unused imports, no commented-out code,
  GoDoc on exported symbols, tests self-contained.

## 10. CI/CD

Job-per-concern with an explicit aggregate gate: the fast tier runs lint
(build/vet/staticcheck/complexity), SOLID + pins, compat, and a curated corpus
slice; the long tier runs the full 48-shard race + 48-shard coverage matrices,
plus a `fast-gates-check` that polls the fast run for the same SHA (skipped on
schedule). Keep the same acceptance rule in both tiers (the leaf delta) so the
cheap tier cannot mask a class it covers.

- **Cost lives in the matrix, not the checks**: measure per-job durations
  (`gh run view <id> --json jobs`) before restructuring — one native race job was
  43.7m and 96 shards took the wall clock to ~45m while all static gates together
  took 4.5m.
- **Shard by name across ALL packages**, from `go test -list`, and balance by
  measured runtime (a first draft's `^Test[A-BD-F]` silently dropped every
  `TestC*`).
- **`go.mod go 1.24.0` + a 1.22/1.23 matrix is not compatibility testing** — those
  legs silently download 1.24. Align CI to the declared minimum.
- **A standalone `go test -c -cover` binary ignores `GOCOVERDIR`**: pass
  `-test.gocoverdir=<dir>` per shard and merge with
  `go tool covdata merge -i=dir1,dir2,…` (one comma-separated argument).
- **The coverage gate measures the engine, not the tests**: `tests/` holds only
  `_test.go` files, so a bare `-cover` instruments ZERO statements and uploads no
  covmeta. Build with `-coverpkg=github.com/pijalu/frigolite`. Threshold is a
  literal 60.0 in BOTH `run_coverage_gate.sh` and `merge_coverage_gate.sh`; the
  merged total is 67.9%. The three selected native packages (frigodb,
  internal/storage, internal/util) run ALL their tests — the inherited
  `^Test[^C]` filter once excluded every fast test in them.
- **Artifact names must include `github.run_attempt`** (upload-artifact v4 rejects
  duplicate names in one run, so a retried shard would fail forever), and the
  consumer must dedupe by shard index with highest-attempt-wins. A raw directory
  count is not a contract.
- **`upload-artifact` with a glob upload path flattens the files**: uploading
  `…/coverdata/*` stores them at the artifact ROOT, so downloads have no
  `coverdata/` level. A simulation that guesses the layout verifies nothing —
  rebuild test trees with `cp src/coverdata/* dest/`.
- **A retry job inside the failing run cannot call `rerun-failed-jobs`** (HTTP 403
  "already running"). Use a separate `workflow_run: {types: [completed]}` workflow;
  read `run_attempt` from the API, cap attempts, and rerun only failed jobs.
- **exit 143 + "runner has received a shutdown signal" is infrastructure, not an
  engine result** — unless it is reproducible and always the same shard, in which
  case it is memory (see below). Pin runner images (`ubuntu-22.04`) rather than
  floating labels; bound per-runner parallelism; `tee` output with a heartbeat so
  a killed job still leaves evidence.
- **Split a chained mega-job** (lint + pins + race + coverage) into independent
  jobs with explicit timeouts, or one shard's death blocks every artifact.
- **Cross-compilation in a parallel job exposes module/OS drift**: align
  submodule `go` directives, and build-tag POSIX-only syscall helpers with a Win32
  implementation.

## 11. Memory & the race tier

- **`debug.SetMemoryLimit` bounds garbage, not live data.** `multiplex` keeps
  every connection's engine state live and `-race` shadow memory multiplies live
  memory ~8×; `FRIGOLITE_MEM_LIMIT` 1500 AND 400 both exhausted a 16 GiB runner
  (MemAvailable 14.8 GiB → 134 MiB, job killed at ~3.5 min).
- **macOS RSS is not a usable proxy** (freed pages stay resident under
  madvise(MADV_FREE)); `FreeOSMemory` does not shrink it. Get Linux numbers from a
  dispatch-only workflow that samples `/proc/meminfo` while the shard runs.
- `FRIGOLITE_SKIP_FAMILIES=multiplex` on the `-race` shards only (minimum
  MemAvailable 13.6 GiB); the non-race coverage shards still run it. Silent
  narrowing is the failure mode — the skip is logged at suite start.
- **A skip that filters a family out of the shard *plan* silently stops
  working on shard 0.** `familyShards[base] != shardIndex` reads the map's zero
  value for an absent key, and the zero value *is* shard 0, so every filtered
  family (skip/slow/unsupported) still ran there. `FRIGOLITE_SKIP_FAMILIES=multiplex`
  therefore had no effect on the one shard it was meant to protect, and the race
  tier OOM-killed at 15 GB. Guard with a presence check
  (`shardSelectsFamily`, unit-tested); the invariant is "absent from the plan
  means do not run", never "absent means shard 0".
- **Method to attribute a shard's memory to a family** (worth reusing): build
  the race binary once, run the shard in-process with `GODEBUG=gctrace=1` and
  `-test.v`, then attribute each `gc N ... X->Y->Z MB` line to the last
  `=== RUN TestSQLiteSuite/<family>` seen; `Z` is the live heap. Peak here was
  8.9 GB inside `multiplex` (0.2 GB after the fix). `-test.memprofile` written at
  process end is only useful when the retention is still reachable then; a
  per-family peak needs the gctrace correlation (or `pprof` at the peak).
- **Footprint growth law beats eviction policy.** `Pager.pageDir` was a
  pgno-indexed `[]*Page`, so its size tracked the LARGEST page number, not the
  pages held. The multiplexor reports a virtual size from its chunk layout
  (204 GB for a handful of real pages) → `numPages` 199,223,363 → the directory
  claimed that many slots (7.36 GB flat in `pprof`, page data only 4.5 MB).
  A `map[uint32]*Page` fixed it: 8,878 MB → 52 MB live, 22.9 s → 0.36 s for the
  family. **When memory scales with an identifier's magnitude rather than the
  item count, fix the container before touching any policy.**
- **Diagnosis shortcut**: `pprof -inuse_space` flat in the *container* insert
  (`setCachedPage`) with almost nothing under the *element* allocation
  (`allocateExtendLocked`) means the slots, not the data, are the cost.
- **Do not port `cache_size` recycling without refcounts.** pcache1 recycles
  because pages are refcounted (`sqlite3PagerGet/Release`) and dirty pages are
  spilled first. Here the b-tree mutates `*Page` in place (no release call) and
  `clearDirtySetLocked` empties the dirty set while the modified images stay
  resident, so "clean" ≠ "matches the file". A second-chance CLOCK recycler at
  statement close, with page-1 pinned and `len(dirty) > 0` skipped, still broke
  `TestP8IncrVacuum3OracleSequence` (freelist drain short by 185 pages), both
  b-tree rebalance churn pins and `TestNativeBtreeDividerMatchesSQLite`. The
  missing pieces are a refcount and a spill path — a design change, not a tweak.
- **A "corrupt" verdict that differs from SQLite needs the oracle, not the
  comment.** `allocateFreelistLocked` grew `numPages` to a popped freelist leaf
  citing corruptF-1.6; the oracle (`sqlite3` 3.54) on that exact 4-page image
  answers `database disk image is malformed` (btree.c:6682 rejects a leaf
  `> mxPage`). Porting the check regressed 8 native tests, so the divergence
  stays — but the growth is now harmless because the cache no longer sizes
  itself by the page number.
- `FRIGOLITE_SKIP_FAMILIES` is no longer needed in the race tier (measured
  52 MB peak, race shard 0 at 2.96 GB RSS).
- **A cost model must be dimensionally consistent before it can balance
  anything.** `harnessShardCost` returned ns for measured families and
  `weight * time.Millisecond` (ms read as ns) for the rest, so a 1 MB fixture
  scored 1e12 — above rtreeH's measured 79 s (7.9e10). Every measured family
  sorted to the END, and the round-robin piled the six slowest into the tail
  shards: race shard 23 at 21.6 min, shard 38 past 70 min, while shards 0-11
  held the biggest fixtures and finished in minutes. Fixing the unit
  (`harnessWeightCost`, 500 ns/weight unit) took shard 23 to 6.1 min under
  `-race`. Pin the relationship in a unit test, not just in prose.
- **A shard that is 6x slower than its peers is a planning bug, not a slow
  runner.** Before optimising code, print the plan: which families landed in
  the shard and what the cost function thinks they cost.
- **`git stash push` on a clean tree is a no-op** — it exits 0, saves nothing,
  and a following `git stash pop` then applies some OLD unrelated stash into
  the working tree (it conflicted on files this session never touched). Verify
  with `git stash list` before popping; after committing, use a throwaway
  `git worktree` to build an old revision instead of stashing.
- The runner's heartbeat cleanup must use a short `sleep` (5s) with a
  non-blocking kill; a `sleep 300` sub-child was a 300s gate tax.

## 12. Performance method

- **Profile the SHARED mechanism** (value representation, decoder, content-keyed
  memo, comparison primitive) — never a literal SQL string, function name or
  benchmark phase. `plan/GUIDELINES.md §1j` makes this binding.
- **Phase-isolated profiling**: `perfbench -reps 1 ONLYPHASE=<fn>`,
  `CPUPROFILE`/`MEMPROFILE` (the latter sets `MemProfileRate=1`; `-focus` needs
  the Go function name, not the phase label). Full-run profiles are ~95% insert
  allocations. Raw full-run `indexed-delete` is ~90% no-ops — use
  `ONLYPHASE=indexed-delete -rows N -point-ops 10N` or a lever looks 40× weaker.
- **Paired/interleaved measurement is mandatory** (8 pairs × 3 reps, medians
  against a frozen baseline worktree); single runs span 0.85–1.25 even for
  untouched phases. darwin profiles park 30–76% of samples in
  kevent/madvise — report wall A/B, not profile share.
- **A CPU-profile share is a rank, not a ceiling**: a map lookup attributed ~16%
  of per-page cost measured 2.4× when replaced; and a recipe cheap in one window
  (per-cell decode over 300M rows) was 16× SLOWER in another (a ~120-page count).
  Re-profile in the TARGET window.
- Alloc-driven wins: feed aggregates unboxed from record bytes via the existing
  typed lane (1.999M → 11.4k allocs, 1.937×); decode only leading key fields
  (`DecodeRecordPrefix`) instead of fully decoding both index payloads per
  comparison; memoize immutable CREATE INDEX SQL per engine.
- **A memo invalidated on every mutation is O(mutation × rebuild)**: rebuild the
  freelist set by exact per-mutator deltas, invalidate on ALL header restores
  (grep every `p.header =`), and guard with a test comparing incremental answers
  against a forced rebuild after each mutator.
- Deterministic file bytes are NOT an equivalence gate (two runs of the same
  binary differ); compare logical rows + `integrity_check`.

## 13. Flakes — reproduce, never chase a single occurrence

Known stochastic leaves: `temptable2-4.1.1` and `9.1.x` (tiny-cache temp churn,
randomblob keys), `temptable2-9.2.x`, `where2-2.4` (`ORDER BY random()`),
`atof1-2.40` (`randomblob(0)-1`), `vacuum-into-500`, `testgen/vacuum6`,
`walfault-15`/`walfault-11` (cross-leaf faultsim lock residue — intentionally
unsupported), `resetdb-300` (load flap). Rules:

- Reproduce on pristine HEAD first and repeat; run the FULL gate before calling a
  regression. Keep an explicit stochastic list in the checker rather than hiding
  leaves in the baseline or failing randomly.
- A `randomblob`/`random()` in a NEW-flagged case must be re-run several times
  before attributing anything to a build change.
- A family-mode failure that the full gate does not reproduce is a harness
  artifact (see §1).
- Slow families must be backgrounded with bounded polls; a silent log with busy
  CPU is still working (faultsim buffers per-test output).

## 14. Where the detail lives

`portplan/HANDOFF_<date>_<topic>.md` — the per-slice restart points, root causes
and evidence; `portplan/RESIDUE_CENSUS_*.md` — the functional-gap backlog;
`portplan/PLAN_*.md` — active unit plans; `TODO.md` — the live restart index;
`tools/status` — per-family pass/fail/skip. Record only durable, reusable
guidance here; put the chronology in a handoff.
