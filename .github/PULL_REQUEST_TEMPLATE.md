<!--
Title: conventional commit in plain language, e.g. "fix(wallet): compute balance changes from the locked row".
One problem per PR. Read AGENTS.md "Pull requests" before opening.
Run the self-review skill before opening and before every push; say under Verification what it found.
-->

## Problem

<!-- One or two sentences. What is wrong or missing, and for whom. Link the FLE ticket or issue. -->

## Change

<!-- How this fixes it. If it touches more than one layer or surface, say why they belong to the same fix. -->

## Verification

<!-- What you ran and what you saw for the changed behaviour: the focused tests, `make check-changed`,
a local-stack walk-through, a staging run. Mark each claim measured (you observed it) or inferred
(you reasoned to it). "Tests pass" alone is not verification. State what you could not check. -->

<!-- Tests kept: one line per test or journey step you added, with the mistake it catches (AGENTS.md "Tests").
"Tests kept: none" is a good answer when the evidence is above. -->

## Tradeoffs

<!-- Only the alternatives you rejected that a reviewer would otherwise ask about, one line each. Delete the section if none. -->

## Follow-ups

<!-- Review findings you accepted but are not fixing here, each with its ticket. Delete the section if none. -->

<!-- If an agent did the work, end with the model and harness. -->
