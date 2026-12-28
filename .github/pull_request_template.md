## Summary
- **Closes Issue:** Fixes # (must be assigned to you before opening a PR)
- **What changed:** Brief technical summary of files and behavior.
- **Why this change works:** Explain the root cause, invariant, or design trade-off and why this implementation handles edge cases safely.
- **Spec / Migration Impact:** None | Updates `schemas/ocs-v0.1.json` | Adds SQL migration.

## Contribution Rules Check
- [ ] I was **assigned** to the linked issue before opening this PR.
- [ ] This is **not** an unsolicited typo, whitespace, or formatting-only PR (those are closed without points).
- [ ] My PR description explains **why** this change works, not just what files changed.
- [ ] All 5 CI checks pass (`lint-and-boundary`, `test-unit-race`, `test-python-sdk`, `test-quickstart-e2e`, `test-verify-harness`).

## Guardrail Verification Checklist
- [ ] `packages/core` and `cmd/` contain zero imports from `packages/ee`.
- [ ] All step state changes and `audit_events` writes occur in a single SQL transaction.
- [ ] No raw secrets or unredacted auth headers appear in logs, errors, or `audit_events`.
- [ ] SQL queries in drivers use parameterized placeholders (`$1, $2`) only.
- [ ] `go test -race ./...` passes on both SQLite WAL and PostgreSQL 16.
- [ ] New failure paths fail closed (`DENY` / `COMPENSATION_FAILED_DLQ`), never pass-through.

## Test Evidence
Paste key `go test -race` or `sagactl` output below.
