# Frigolite

**Pure Go SQL database engine — SQLite-compatible file format**

Frigolite is a from-scratch reimplementation of the SQLite database engine
in pure Go. It reads and writes standard `.db` files and supports a useful
subset of SQL. Zero external dependencies, zero CGO, zero sqlite3 CLI needed.

## Features

- **Pure Go** — no CGO, no external dependencies, no sqlite3 CLI
- **SQLite file format** — creates and reads standard `.db` files
- **Full SQL subset**: `CREATE TABLE/INDEX/VIEW/TRIGGER`, `INSERT`, `SELECT`
  (with `WHERE`, `LIKE`, `ORDER BY`, `LIMIT`/`OFFSET`, `DISTINCT`, `UNION`,
  subqueries, `JOIN`), `UPDATE`, `DELETE`, `CASE`, `CAST`, `EXISTS`,
  `BETWEEN`, `IN`, `GLOB`
- **60+ SQL functions**: `UPPER`, `LOWER`, `LENGTH`, `SUBSTR`, `TRIM`, `IFNULL`,
  `COALESCE`, `ABS`, `ROUND`, `TYPEOF`, `REPLACE`, `INSTR`, `HEX`, `PRINTF`,
  `COUNT`, `SUM`, `AVG`, `MIN`, `MAX`, `TOTAL`, `GROUP_CONCAT`,
  `COMPRESS`, `UNCOMPRESS`, `CRC32`
- **Virtual tables**: `generate_series` via module system
- **25+ PRAGMAs**: `table_info`, `page_size`, `journal_mode`, etc.
- **EXPLAIN / EXPLAIN QUERY PLAN**
- **In-memory and file-based** databases (`:memory:` or file path)
- **B-tree storage** with cursor-based access
- **1,485 test functions** in `tests/` plus a 1,168-family SQLite corpus (`testdata/`)
- **Command-line shell** included

## Quick Start

### Native API

```go
package main

import (
    "fmt"
    "log"

    "github.com/pijalu/frigolite"
)

func main() {
    db, err := frigolite.Open(":memory:")
    if err != nil {
        log.Fatal(err)
    }
    defer db.Close()

    // Create a table
    db.Exec("CREATE TABLE users (id INTEGER, name TEXT, age INTEGER)")

    // Insert data
    db.Exec("INSERT INTO users VALUES (1, 'Alice', 30)")
    db.Exec("INSERT INTO users VALUES (2, 'Bob', 25)")

    // Query
    res := db.Query("SELECT * FROM users WHERE age > 20")
    if res.Error != nil {
        log.Fatal(res.Error)
    }

    for _, row := range res.Rows {
        fmt.Printf("id=%v name=%v age=%v\n", row[0], row[1], row[2])
    }
}
```

### database/sql Driver

Frigolite implements the standard `database/sql` interface, letting you use
typed scans, placeholders, prepared statements, and connection pooling:

```go
package main

import (
    "database/sql"
    "fmt"
    "log"

    _ "github.com/pijalu/frigolite/frigodb"
)

func main() {
    db, err := sql.Open("frigolite", ":memory:")
    if err != nil {
        log.Fatal(err)
    }
    defer db.Close()

    // Create a table
    db.Exec("CREATE TABLE users (id INTEGER, name TEXT, age INTEGER)")

    // Insert with placeholders
    db.Exec("INSERT INTO users VALUES (?, ?, ?)", 1, "Alice", 30)

    // Query and scan into typed variables
    var id int
    var name string
    var age int
    row := db.QueryRow("SELECT * FROM users WHERE id = ?", 1)
    if err := row.Scan(&id, &name, &age); err != nil {
        log.Fatal(err)
    }
    fmt.Printf("id=%d name=%s age=%d\n", id, name, age)
}
```

See `_examples/native/` and `_examples/driver/` for complete examples.

## CLI Shell

```bash
# Build the CLI
make build-cli

# Run
./build/frigolite mydb.db
```

Or directly:

```bash
go run github.com/pijalu/frigolite/cmd/frigolite mydb.db
```

## Tests

The behavioural suite lives in its own package, `tests/` — the module root
holds only the engine:

```bash
# Native suite (fast: no corpus)
go test ./tests/

# Everything, including the driver wrapper and internal packages
go test ./...

# Coverage profile
make test-cover

# Benchmarks
make bench
```

The SQLite compatibility corpus is **opt-in**: it is driven from the
`testdata/*.json` families and judged on its leaf delta against the checked-in
baseline, never on a raw pass/fail count.

```bash
# Key families only (the pull-request gate, ~1-2 min)
tools/run_harness_smoke.sh

# One family (substring match) — the way to reproduce a single failure
FRIGOLITE_TEST=join go test ./tests/ -run '^TestSQLiteSuite$' -v

# The complete corpus, sharded (the push / nightly gate)
go test -c -o /tmp/frigolite.test ./tests
tools/run_json_shards.sh /tmp/frigolite.test 8
```

Test counts: **1,485 test functions in `tests/`** plus **1,168 corpus
families** in `testdata/`.

### Continuous integration

CI is split by cost. Pull requests run the key elements
(`.github/workflows/ci-fast.yml`: build, vet, staticcheck, complexity ratchet,
SOLID, cross-engine pins, the SQLite compatibility test, and the key corpus
families) and finish in minutes. The complete corpus (48-way race shards), the
sharded coverage gate and the native race shards run on pushes to `main`, on
tags and nightly (`.github/workflows/ci.yml`).

## Architecture

```
frigolite/
├── frigolite.go              # Public API: Open/Close/Exec/Query/Prepare
├── frigolite_*.go            # Connection surface: backup, blob, stmt, vacuum,
│                             #   snapshot, serialize, hooks, script, status
├── testsupport.go            # Read-only shims the tests/ package needs
│
├── tests/                    # The behavioural suite (465 files, one package)
│   ├── frigolite_*_test.go   # Engine pins and features, by area
│   ├── frigo*_test.go        # Driver-wrapper and integration tests
│   └── testpaths_test.go     # repoRoot helpers for committed fixtures
│
├── frigodb/                  # database/sql driver wrapper
├── cmd/
│   ├── frigolite/            # Interactive CLI shell (separate module)
│   ├── demo/                 # Native API + driver examples
│   └── probe31/              # WAL probe utility
├── internal/                 # 27 packages, layered (see AGENTS.md)
│   ├── storage/ pager/ btree/          # file format, page cache, B+Tree
│   ├── sql/ parse/                     # lexer and LALR(1) parser
│   ├── exec/ execddl/ execdml/         # execution coordinator and DDL/DML
│   ├── execquery/ execexpr/            # SELECT planning, expressions
│   ├── execpragma/ execconstraint/     # pragmas, foreign keys
│   ├── exectrigger/ schema/ rename/    # triggers, sqlite_schema, ALTER
│   ├── function/ fts/ fts5/ vtab/      # functions and extensions
│   ├── lockreg/ quota/ recover/        # locking, quota, .recover
│   └── auth/ multiplex/ normalize/     # authorizer, VFS, filename handling
├── testdata/                 # 1,168 corpus families (JSON, opt-in)
├── testgen/                  # TCL-transpiled tests (opt-in via build tag)
├── tools/                    # oracle, shard runners, tcl2go, quality gates
├── benchmarks/               # Performance benchmarks
├── portplan/ plan/           # Live plan, design, dated handoffs
├── archive/                  # Superseded plans and session documents
└── build/                    # CLI binary output (gitignored)
```

## SQL Support

### Statements
| Statement | Status |
|-----------|--------|
| `CREATE TABLE` | ✅ Full (columns, types, IF NOT EXISTS) |
| `CREATE INDEX` | ✅ |
| `CREATE VIEW` | ✅ (stored, expanded on SELECT) |
| `CREATE TRIGGER` | ✅ (stored, fired on INSERT/UPDATE/DELETE) |
| `CREATE VIRTUAL TABLE` | ✅ (module system with generate_series) |
| `DROP TABLE / VIEW / TRIGGER / INDEX` | ✅ |
| `ALTER TABLE` | ✅ |
| `SELECT` | ✅ Full (WHERE, JOIN, subqueries, UNION, ORDER BY, LIMIT) |
| `INSERT` | ✅ (VALUES, SELECT, explicit columns) |
| `UPDATE` | ✅ (with WHERE, expressions) |
| `DELETE` | ✅ (with WHERE) |
| `BEGIN / COMMIT / ROLLBACK` | ✅ |
| `PRAGMA` | ✅ 25+ pragmas |
| `EXPLAIN / EXPLAIN QUERY PLAN` | ✅ |

### Expressions
| Expression | Status |
|------------|--------|
| Arithmetic (+, -, *, /) | ✅ |
| Comparison (=, <, >, <=, >=, <>, !=) | ✅ |
| Logical (AND, OR, NOT) | ✅ |
| `BETWEEN` | ✅ |
| `IN` / `NOT IN` | ✅ |
| `LIKE` / `GLOB` | ✅ |
| `IS NULL` / `IS NOT NULL` | ✅ |
| `CAST` | ✅ |
| `CASE` (WHEN, expr) | ✅ |
| `EXISTS` / `NOT EXISTS` | ✅ |
| Subqueries (scalar, IN) | ✅ |

### Functions
| Category | Functions |
|----------|-----------|
| **Aggregate** | COUNT, SUM, AVG, MIN, MAX, TOTAL, GROUP_CONCAT |
| **String** | UPPER, LOWER, LENGTH, SUBSTR, TRIM, LTRIM, RTRIM, REPLACE, INSTR, HEX, QUOTE, UNICODE, CHAR, PRINTF |
| **Numeric** | ABS, ROUND, RANDOM |
| **Conditional** | IFNULL, COALESCE, NULLIF |
| **Type** | TYPEOF |
| **Pattern** | GLOB, LIKE |
| **Compression** | COMPRESS, UNCOMPRESS, CRC32 |

## License

GNU General Public License v3.0 — see [LICENSE](LICENSE).

## Design Principles

- **Single Responsibility**: Each package has one concern
- **Interface Segregation**: Small, focused interfaces
- **Dependency Inversion**: High-level packages depend on abstractions
- **Go Idioms**: `io.ReaderAt`/`io.WriterAt`, `sync.RWMutex`, error wrapping
- **Test Coverage**: native suite green in `go test ./...`; corpus gated on its leaf delta
