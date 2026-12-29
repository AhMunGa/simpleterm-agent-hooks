# AGENTS.md

`simpleterm-hook` (Go: `cmd/`, `internal/`) and the plugins (`plugins/`) that send coding agents' events from a host
to the SimpleTerm app. [README.md](README.md) is the reference: "Development" has the commands, "Releasing" the steps.
This file is what to do before a push.

## Before the first public release

Only the latest program, plugins, app and relay exist: replace an old form outright, with no detection of an older
version, no fallback and no order in which the parts are deployed. From the first public release on, new fields are
optional and an old form stays while both exist.

## Root-cause design & extensible interface architecture

- **Fix root causes, never stack workarounds**: Never patch around an immediate symptom with ad-hoc special cases,
  fragile line/output matching, split file ownership, or layered conditionals. Diagnose the root cause and fix the
  underlying unified model (both orchestrator briefs/reviews and lead implementations).
- **Isolate every extensible axis behind interfaces**: Wherever concrete implementations can grow over time — including
  (not limited to) coding agents (Claude Code, Codex, OpenCode, Antigravity CLI, Grok Build, Copilot CLI, …),
  multiplexers (plain tab, tmux, herdr, Zellij, Orca, …), OS/shells (Windows, macOS, Ubuntu/Linux), and transport/relay
  or plugin adapters — isolate differences behind shared Go/plugin interfaces rather than scattering `if`/`switch`
  branches across callers, so adding any new implementation reuses the pipeline at equal quality.

## Before you push: check here, not on CI

For a code change CI runs one `test` job on each of Linux and Windows for about 10 minutes, so a fault it finds costs
a push, a wait and a fix. macOS is checked here: `ci-ok` passes only where the pull request's last commit has the status
`macos`, which this sets once every check passed on a Mac:

```sh
scripts/mac-check.sh          # go vet, go test -race, every hook case, at the commit you are on (no changes left)
git push && scripts/mac-check.sh --tell   # it passed before the push: tell GitHub now
```

Pushed first and told later, `ci-ok` fails: `gh run rerun <run id> --failed` decides it again. On another system, run
`go vet ./... && go test -race ./... && python3 -I tests/run_tests.py --jobs 4`, and a maintainer runs the Mac's part.

`tests/run_tests.py` also checks `CHANGELOG.md` and the versions, but only after a build and minutes of cases. The fast
part comes first:

```sh
python3 -I scripts/release-check.py   # under a second: CHANGELOG.md and the versions, each fault with its line and fix
scripts/pre-pr-check.sh               # that, go vet, go test -race (not for docs only); --full adds tests/run_tests.py
git config core.hooksPath .githooks   # once per clone: every push runs scripts/pre-pr-check.sh (--no-verify skips it)
```

After the push, `gh pr checks <number> --watch --fail-fast` returns at the first failing job (the release-check job
checks the release rules within a minute), and `gh run view <run id> --log-failed` shows only what failed.

`ci-ok` is the run's one verdict, the check to require on `main`: it passes when every job passed, or was skipped
because the pull request changes only `README.md`, `AGENTS.md`, `CLAUDE.md`, `CHANGELOG.md` or `docs/`. Such a
request runs only the release rules, in under a minute; one other file runs every job (`scripts/ci.py`).

## CHANGELOG.md

A change the people who use the hooks will notice gets a bullet under `## Unreleased`:

- one line per feature or fix that alone says what changed for them: the change in bold, then what it does;
- at most 160 characters as read (bold, code marks and link targets do not count); details go in README.md, linked;
- no wrapped lines or bullets under bullets, no `<br>`, no commit subjects (`feat(x): …`) or hashes, nothing vague
  (`Bug fixes.`).

A release renames `## Unreleased` to `## <version> - <YYYY-MM-DD>` for the version of `internal/version/version.go`.
That section is the release's notes: release-binaries.yml refuses a tag without one (`scripts/release-check.py v<version>`).
A released section stays as written, since its release page shows it: `scripts/release-check.py` fails on an edit to
one (`RELEASED`); a correction goes under `## Unreleased`.

## Easy to miss

- Go: the standard library only. Python: the standard library, run with `python3 -I`; what Windows runs keeps to 3.7.
- Never run a hook, `notify` or `ask` of the program with your own home folder: it reads `~/.simpleterm/links` and
  sends to your real devices. The tests give every case its own; give a check by hand one too (`HOME=$(mktemp -d)`).
- `tests/fixtures/v2/expected.json` changes only through `python3 -I tests/run_tests.py --regen-v2`, its diff read.
- `python3 -I tests/run_tests.py --only t_name` runs one case (repeatable), to check a fix before the whole run.
- GitHub's macOS job (`test-macos`) runs on `main` and by hand, one machine at most, and nothing waits for it: GitHub had
  none for 56 of 115 jobs from 2026-12-21 to 23. `t_ci_gate` checks it.
