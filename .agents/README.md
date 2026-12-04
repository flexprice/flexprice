# .agents/

Agent skills for this repo. `.agents/skills/` is the tool-neutral convention —
Cursor, Codex, GitHub Copilot, VS Code and Gemini CLI discover skills there with
no setup. One directory per skill:

```
.agents/skills/<name>/
  SKILL.md     # YAML frontmatter (name, description, allowed-tools) + instructions
  bin/*        # executables the skill is allowed to run
```

`SKILL.md` is the whole format — no manifest, no registry, nothing compiled.
Tools read only the `description` at startup and load the body when a task
matches it, so many skills cost little context.

## Wiring

Claude Code is the one tool that does **not** read `.agents/skills/` — it only
scans `.claude/skills/` ([claude-code#31005](https://github.com/anthropics/claude-code/issues/31005)).
A symlink committed at `.claude/skills/<name>` bridges that, so a fresh clone
needs no setup on any tool.

Re-run after adding a skill, or if your git checkout did not materialise
symlinks (Windows with `core.symlinks=false`):

```bash
make skills-install              # symlinks + declared deps; idempotent
make skills-install-dry-run      # show what it would change
```

It also checks the binaries each skill declares in `.agents/skills/<name>/deps`
and installs the missing ones via brew or apt. Commit the symlink with the skill.

Tools with no skills concept (Warp, some Copilot modes) read the pointer table
in the root `AGENTS.md` instead and open the `SKILL.md` themselves. Add a row
there for every new skill.

## Permissions travel with the skill

Declare them in the `SKILL.md` frontmatter — `allowed-tools` pre-approves those
commands for the skill's turn, so the grant is committed with the skill and
needs no local setup:

```yaml
allowed-tools: Bash(.agents/skills/db-readonly/bin/pg *) Bash(.agents/skills/db-readonly/bin/ch *)
```

List only the skill's own `bin/` entrypoints, never the underlying tool. Once
`bin/pg` is approved, queries run without a prompt while raw `psql` still asks.
That is also why the wrappers read credentials from `.env`: approving an ad-hoc
`psql postgres://user:pass@host/db` writes the password into
`settings.local.json` as a permanent plaintext allow rule.

## Rules for a new skill

- **Scripts, not raw commands.** A skill that needs credentials exposes a
  wrapper in `bin/`. The agent runs the wrapper; it never sees or composes the
  secret.
- **Declare `allowed-tools`** in the frontmatter, and add a row to the
  `AGENTS.md` pointer table.
- **Secrets live in `.env`** (gitignored). Non-secret tunables may go in
  `.env.local` (committed) — it is sourced *after* `.env` by the
  `make run-local*` targets, so never name a secret's variable there or it will
  override the real value with a placeholder.
- **Scripts resolve the repo root from their own path**, so they work from any
  working directory, and fall back to the main worktree for `.env`.
- **Fail loudly.** `set -euo pipefail` and an explicit check for every required
  variable, naming the file the user has to edit. Check for the binaries you
  exec and print the install command — do not let a teammate hit
  `exec: psql: not found`.

## Skills

| Skill | What it does |
|---|---|
| [`db-readonly`](skills/db-readonly/SKILL.md) | Read-only SQL against Postgres or ClickHouse, per environment profile |

Credentials are per-developer and live in `.env`, so they are set up separately
from the skill itself:

```bash
make db-profiles         # probe every DBeaver connection, report drift, write nothing
make db-profiles-sync    # rewrite the generated profile block in .env
```

A production connection is kept only if it probes genuinely read-only (physical
replica, or no write grant on any table and not superuser); connection names are
never trusted. Local and staging are kept even when writable, because the
wrappers force read-only per connection.

`db-profiles-sync` is never run automatically and is not in the skill's
`allowed-tools`: it touches credentials and only the developer should trigger it.
The read-only report is pre-approved, so an agent can diagnose a missing profile
and tell you to sync.
