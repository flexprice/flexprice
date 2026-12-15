---
name: correct
description: Use when mining past reviews for repeated corrections or deciding whether to add, change or retire a Flexprice guardrail.
---

# Learn from review

1. Start read-only. Define the pattern and sample. Reserve independent PRs for evaluation. Include resolved and outdated threads. Link each original comment and compare the reviewed code with the eventual edit. Separate accepted corrections from withdrawals, dismissals and unresolved requests.
2. Count each pattern once per PR. Trace stacked changes to the first appearance of the mistake. Apply [Enforcement](../../../AGENTS.md#enforcement) to independent examples. For an audit or insufficient evidence, report findings without changing the repo.
3. When implementing, [find the owner](../discover/SKILL.md). [Replay](../../../tools/lint/README.md#replaying-reviews) the check on each reviewed revision and its fix. Verify the intended finding disappears and a plausible exception stays clean. Remove instructions the check fully covers. Keep the rationale and judgment calls.
4. Evaluate on reserved PRs before fixes. Report accepted corrections per PR including PRs with none, false alarms among inspected warnings, and misses among accepted cases in scope. Give counts and denominators. Mark missing data or empty denominators unknown. Compare similar PRs before and after adoption.
