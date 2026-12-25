# Agent Instructions

- Use small, bounded work packets and checkpoint after meaningful changes. Before context becomes crowded, save verified state, evidence paths, unresolved blockers and the next action. Do not stop or claim completion solely because of an unverifiable token estimate.
- After each significant step, report what changed, what is verified, and what remains. Completion reports must disclose skipped work, skipped tests, and uncertainty.
- Use the model for judgment: classification, drafting, summarization, and extraction. Use deterministic code for routing, retries, and deterministic transforms; if code can answer, code answers.

## Read before work

- **File changes, code review, or commit/merge preparation:** Read [CODING_STANDARDS.md](CODING_STANDARDS.md), including verification gates for documentation-only changes.
- **Issue intake/publication or security-sensitive publication:** Read [issue-tracker.md](docs/agents/issue-tracker.md).
- **Triage or label changes:** Read [triage-labels.md](docs/agents/triage-labels.md).
- **Feature/design work, resolved product language, or accepted trade-offs:** Read [domain.md](docs/agents/domain.md), relevant [CONTEXT.md](CONTEXT.md) entries, and applicable [decision records](docs/decisions/).
- **Query engine planning, implementation, or review:** Start with the [workbench integration goal and ClickHouse acceptance](docs/superpowers/specs/2026-06-20-query-workbench-roadmap.md#engine-integration-acceptance). For a SQL engine, the developer authors and edits a read-only statement in the existing worksheet, runs it, and sees the governed result. Use business questions as queries in that workflow.
- **Setup, running the project, or command lookup:** Read [README.md](README.md) and [Makefile](Makefile).

## Documentation convention

L3 file headers (`input:`, `output:`, `pos:`, `note:`) are retired in this
repository. Do not add them to source files. Module `README.md` files (L2) and
the root architecture map (L1) remain in use.

## SQL migration audit

When adding or modifying `migrations/*.sql`, run `make migrate-audit` (or
`make migrate-audit GIT_DIFF=HEAD` after `git add` before committing) so
DeltaScope `v1.2.0+` replays predecessor migrations in numeric order as a
prospective schema baseline and audits only the `-- +goose Up` section of
changed files with original line numbers preserved (`--dialect mysql`,
`--preset safety`, `--target-version 8.0.40`, `--migration-format goose`,
`--sort numeric`, `--order ordered`). When using the DeltaScope MCP `audit_sql`
tool directly on a Goose migration file, pass `migration_format: "goose"` (along
with `dialect: "mysql"`, `preset: "safety"`, `target_version: "8.0.40"`) so the
`-- +goose Down` section and Goose directives are masked in place.
