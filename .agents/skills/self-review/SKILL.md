---
name: self-review
description: Use to review your own diff. Mandatory before opening a PR and before each push to it.
---

# Review the change

1. Set `base` to the PR target on the remote tracking Flexprice. Run `git diff "$(git merge-base "$base" HEAD)"` and read each file from `git ls-files --others --exclude-standard`. Before pushing, confirm the commits include the intended changes.
2. Read the applicable directory instructions. For each hunk, read the whole function and trace callers affected by changed signatures, response shapes or storage. Compare the result with the stated goal.
3. Walk all six angles in [What review will check](../../../AGENTS.md#what-review-will-check) and name which entries in [Hit every surface](../../../AGENTS.md#hit-every-surface) apply. For changed behaviour, use [verify](../verify/SKILL.md) if the existing evidence leaves a plausible wrong result untested.
4. Tie each finding to a line and a concrete trigger. Fix it or explain why it stands. Follow [Verifying](../../../AGENTS.md#verifying) and report findings, evidence and follow-ups per [Pull requests](../../../AGENTS.md#pull-requests).
