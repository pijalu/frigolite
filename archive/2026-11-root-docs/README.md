# Archived — Root Session Documents (2026-11)

These files used to sit in the repository root. They are **historical
records**, not current guidance: each was written for a single unit of work
that has since closed. The live restart index is `TODO.md`; dated deep-context
handoffs live in `portplan/`.

| File | What it was |
|------|-------------|
| `blocker.md` | Point-in-time analysis of the `fts4merge4` duplicate-row write-visibility / over-merge blocker. Resolved; see the FTS handoffs. |
| `handover.md` | "Full-suite repair" session handover (superseded by `portplan/HANDOFF_*.md`). |
| `FLEET-STATE.md` | Fleet-state snapshot closing T34 (2026-09-28). |
| `REVIEW.md` | Early gap analysis / fix plan; superseded by `PORTPLAN.md` + `portplan/DESIGN.md`. |
| `PLAN_S29.md`, `PLAN_S30.md`, `PLAN_S31.md` | Per-session unit plans (expr slices, pager1 converter and engine slices). |
| `PERFORMANCE_REANALYSIS.md` | One-off performance re-measurement note. |
| `DML_PERFORMANCE.md` | One-off INSERT/UPDATE/DELETE benchmark comparison. |
| `TESTGEN_BASELINE.md` | Generated-test (testgen) baseline note, superseded by the live testgen corpus and `tools/` scripts. |

Nothing here is referenced by the build, the tests, or CI.
