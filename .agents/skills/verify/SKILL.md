---
name: verify
description: Use when writing or reviewing behavioural tests to check whether they distinguish the intended outcome from a plausible wrong one.
---

# Try to fool the test

Name one wrong result that could still pass. Pick the smallest change that exposes it.

- For a rejection, make every competing guard pass.
- For a lookup, use distinct IDs and a decoy that would give the same count.
- For a transition, read back the resulting state. For a retry, check it again after replay.

Use the failing run from the bug fix when available. Otherwise, where practical, try the old behaviour or a temporary mutation in isolation. Confirm the intended assertion fails, discard the mutation and rerun the focused test. Say what you actually observed.
