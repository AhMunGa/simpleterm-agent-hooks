# SimpleTerm agent hooks

Hooks that connect a coding agent on your server to the SimpleTerm iPad/phone SSH app:

- **Alerts**: end-to-end encrypted notifications when the agent finishes, asks a question,
  hits an error, or needs a permission.
- **Approvals and answers**: approve or deny a permission request from the app, with a reason or
  for a scope the agent suggested, answer an agent's question, approve a plan, also with the app closed
  (from the lock screen or a watch). Your answer goes to the agent for that very request. What the agent
  allows by itself asks nobody, and an answer that comes too late does nothing ([how](#how-an-answer-reaches-the-agent)).
- **What is asked**: the command, the diff, the URL, the questions and their choices, the plan, and
  which answers the agent takes from a hook (event format v2, see below).
- **Status badges** (Claude Code): the terminal tab shows running, waiting for approval, or done.
- **Context and rate limits**: how full the agent's context window is and, where the agent
  reports it, how much of its rate limits is used.
- **`simpleterm notify`**: the same alerts from your own scripts.
- **`simpleterm ask`**: a script asks you yes or no, or one of 2 or 3 choices, on your devices (the
  agents' approval card) and on its terminal, and gets the first answer as its exit code.

One repository serves six agents: Claude Code, Codex, GitHub Copilot CLI, Antigravity CLI, Grok Build
and OpenCode 2.x, on macOS, Linux, Windows and the BSDs. Each agent gets a small file that only names
the hooks. The work is done by one program, `simpleterm-hook`, in `~/.simpleterm/bin`. It is not a service: every hook starts
it, and it ends by itself. OpenCode and Claude Code get a module of ours too, for what only a plugin inside them learns
(in Claude Code [what fills its context](#what-fills-claude-codes-context)).

## What each agent supports

| Agent | Alerts | Answer from the device | Badge | Context / limits |
|---|---|---|---|---|
| Claude Code | permission, question, plan, done, error, sign-in | allow, allow for a suggested scope, deny, deny with a reason, answer a question, approve a plan (default or accept edits) or ask for changes; the terminal prompt stays open, first answer wins (waits up to 540 s) | yes | context; 5-hour, 7-day and per-model limits by [asking Claude Code](#asking-the-agent-for-its-limits) |
| Codex | permission, plan, done, sign-in | allow, deny, deny with a reason: in the connected app, or from another device when no app is connected (Codex hides its prompt while a hook waits, up to 60 s) | Codex sends OSC 7501 itself | context, limits (the rollout and [asking Codex](#asking-the-agent-for-its-limits)), plan |
| GitHub Copilot CLI | permission, question (alert), plan, done, error, sign-in | in tmux, herdr, Zellij and Orca, on Windows in a plain tab too: allow, deny; the terminal prompt stays open, first answer wins (waits up to 540 s). In a plain tab on macOS and Linux its prompts are alerts | no | premium requests, chat and completions quota (from its session events and its own cache) |
| Antigravity CLI (`agy`) | question, plan, done, error, sign-in; every prompt for an approval, a sub-agent's too | allow, deny, deny with a reason, answer a question; the terminal prompt stays open, first answer wins (waits up to 540 s) | agy sends OSC 7501 itself | limits by [asking agy](#asking-the-agent-for-its-limits) (1.5.22 and later) |
| Grok Build | permission, question, plan (alert), idle question, done, error, sign-in | allow, deny, deny with a reason, answer a question; the terminal prompt stays open, first answer wins (waits up to 540 s) | no | session tokens |
| OpenCode 2.x | permission, question (input form, alert), done, error, sign-in | allow, always (the pattern), deny, deny with a reason; device or terminal, first answer wins | the TUI sends OSC 7501 itself | no |

An alert shows that the agent is waiting; you answer it in the terminal.
Codex's "Implement this plan?" alert closes on the device when the picker closes: the hook watches its own pane in
tmux or herdr when it runs in the Codex screen, the session's next hook ends it, and answer 2 ends it through the
approved plan it reads; in a plain tab, in Zellij and under Codex's shared server, 3 and Esc end it at the session's next prompt.
Not in tmux 3.3a-12.el10 to 3.3a-14.el10 (RHEL, AlmaLinux and Rocky Linux 10), whose server can abort on the pane
read: there the session's next hook ends it ([Known limitations](#known-limitations)).
Which answers a request takes is in the request itself (`req.can`, see [Event format v2](#event-format-v2)):
the app never shows a button the agent would not take.
Windows: see [Windows](#windows).

### How an answer reaches the agent

An agent's own rules come first: a call that it allows by itself is never held up and never told to a device. Only once its
own prompt is on the screen, or would be next, does a request go out, and it takes one answer, from whoever is first. How
the answer gets there differs:

| Agent | Your answer goes | An answer that comes too late |
|---|---|---|
| Claude Code, Codex, OpenCode | as the output of the hook that the agent runs for the request | the hook has ended by then |
| Antigravity CLI | to agy's own server on this machine (`127.0.0.1`, with the token that agy keeps in a file for you alone), for the conversation and the step that asks | agy refuses it: that step asks nothing any more |
| Grok Build | to Grok's own background service on this machine (a socket, on Windows a named pipe, for you alone), under the id of the request | Grok answers that the request is over |
| Copilot CLI | as one key in its pane, `1` (this once) or Esc, typed by the command of tmux, herdr, Zellij or Orca, on Windows into the console that it runs in | no key is typed |

Copilot CLI takes no answer from another program, and its hook for a permission runs before its rules, for calls they allow as
well. A key names no request, so it is typed only when all of this holds, looked at twice: Copilot's record has this request
open and no other call at work, Copilot and not a shell has the terminal, and its pane shows this request with its choices and
`1` as a plain "Yes". Enter is never typed. Several calls in one answer of the model are therefore answered in the terminal, and
so is everything in a plain tab on macOS and Linux: no program can see what it shows. Windows lets a program of yours look into the
console of another and type there, whichever terminal or multiplexer shows it, so an answer reaches Copilot in a plain tab as well.

An answer is offered only where the alert says what it would let happen: the command, the file and its change, the address, or
what goes into the tool, as the agent itself tells it for that request. Where all there is is "permission requested", so is the alert,
without buttons.

What an agent does not take from outside stays an alert: Copilot's questions, the review of a plan in Copilot, Grok and Antigravity,
and OpenCode's input forms. What a sub-agent asks goes to the connected app alone; its session's alert says that it waits.
The services of Antigravity and Grok are theirs, not a documented interface: where an update changes them, the prompt in the
terminal stays as it was and the alert has no buttons.

## Requirements

- macOS, Linux (x86-64, 64- and 32-bit ARM, 32-bit x86), Windows 10 or later, FreeBSD or OpenBSD. The
  program is one file that needs nothing else: no `curl`, `openssl`, `awk` or PowerShell module.
- One of the agents above. The hook inputs replayed in `tests/` were recorded with Claude Code 2.1.316,
  Codex 0.165.0, OpenCode 2.2.5, Copilot CLI 1.0.105, Antigravity CLI 1.4.12 and Grok Build 1.0.70
  (with local model stubs).
- The SimpleTerm app, paired with this server (see [Pair with the SimpleTerm app](#pair-with-the-simpleterm-app)).

## Install

One line. The SimpleTerm app does the same when you turn it on for a server.

macOS, Linux and the BSDs:

```sh
curl -fsSL https://raw.githubusercontent.com/AhMunGa/simpleterm-agent-hooks/v0.21.7/scripts/install.sh | sh
```

Windows (PowerShell):

```powershell
irm https://raw.githubusercontent.com/AhMunGa/simpleterm-agent-hooks/v0.21.7/scripts/install.ps1 | iex
```

The script takes the file for your system from the newest [release](https://github.com/AhMunGa/simpleterm-agent-hooks/releases),
compares its SHA-256 with the release's `SHA256SUMS` and installs nothing when they differ. The program
then puts itself into `~/.simpleterm/bin` as `simpleterm-hook-<version>`, and `simpleterm-hook` names the
one in use (a link, on Windows a copy). Then it runs `simpleterm-hook setup`. You can also download the file
yourself, make it executable and run `./<file> self-update --install` and `./<file> setup`, or build it:
`go build ./cmd/simpleterm-hook` (Go 1.27.4).

### What setup does

`simpleterm-hook setup` connects every coding agent that is on this host. It puts files of its own, with
SimpleTerm's name, where the agent reads its user's hooks, and edits none of yours:

| Agent | What is put there |
|---|---|
| Claude Code | `~/.claude/skills/simpleterm/` (`hooks/hooks.json`, `hooks/register.js`, `.claude-plugin/plugin.json`) |
| Codex | the plugin `simpleterm@simpleterm`, by Codex's own `plugin` commands, from `~/.simpleterm/codex/` |
| GitHub Copilot CLI | `~/.copilot/hooks/simpleterm.json` |
| Antigravity CLI | `~/.gemini/config/plugins/simpleterm-antigravity/` |
| Grok Build | `~/.grok/hooks/simpleterm.json` |
| OpenCode 2.x | `~/.config/opencode/plugins/simpleterm/` |

It is written for the versions of today: keep your agents up to date. `setup` asks none for its version.

`CLAUDE_CONFIG_DIR`, `CODEX_HOME`, `COPILOT_HOME`, `GROK_HOME` and `XDG_CONFIG_HOME` (OpenCode) move the agent's folder;
`status`, a later `setup` and `remove` find it again without the variable. An agent that is open
takes them once you start it again (OpenCode, Antigravity and Grok Build at once). One you installed and never started
is found by its command and gets its folder made. An agent you install later is connected by the next `setup`; the app
and `self-update` run it.

**What is yours stays.** `~/.simpleterm/setup.json` records each file that `setup` put somewhere, with its SHA-256 (folders below your home as `~/…`).
Only such a file, unchanged since, or one that is to the byte what the program has built in is replaced or removed: one
of ours that you changed, by a space even, is yours from then on, and that agent counts as not connected.
Anything else with SimpleTerm's name (a hook or a skill of your own, a link, a marketplace) is left as it is, and `setup`
says that it is in the way. What you turn off in an agent (its plugin, one hook, all hooks) stays off: `setup` and updates
leave it so, and `status` says so. What you take out of an agent (by its own command, or by deleting our files) stays
out: updates leave it so, `status` says so, and your next `setup` puts it back, as turning SimpleTerm on in the app does.

**Codex's approval.** Codex runs a hook only after its user approved it, and that approval is part of what you
turn on with `setup`. Codex records it itself, over its own interface (`codex app-server`), in `config.toml` as its
`/hooks` screen does: `setup` hands back the hashes that Codex lists, for this plugin's hooks alone and only when
each is to the letter the one built into the program, and then asks Codex whether it runs them. No other
hook is touched, and nothing is bypassed. Where it does not come through (an administrator's rules, a Codex without
that interface) `setup` says that Codex is not connected. Codex binds an approval to every byte of a plugin; this
one names no version of the program, so an update asks for nothing.

```
simpleterm-hook status     how each agent is connected
simpleterm-hook setup      again: mends what is missing, writes nothing that is as it should be
simpleterm-hook remove     takes SimpleTerm out of every agent; its files alone go, and hooks still open do nothing
```

**Without the program the hooks do nothing.** Every hook command ends with exit code 0, whether the
program is missing, fails or crashes, and Antigravity's `PreToolUse` then answers
`{"decision":"allow"}` (agy takes no answer for a denial), so its own permission rules decide.

### Notes on the agents

- **Claude Code** loads a plugin in `~/.claude/skills` with no install step (`/plugin` shows it as `skills-dir`). An
  administrator can shut that place (`strictPluginOnlyCustomization`, `strictKnownMarketplaces`).
- **Grok Build** also runs the hooks of Claude Code's settings and installed plugins, but does not look in
  `~/.claude/skills`, so nothing comes twice. None of its hooks can approve a permission, so an answer goes to its background
  service ([how](#how-an-answer-reaches-the-agent)).
- **GitHub Copilot CLI**: its permission hook runs for every tool call, also for those that never prompt
  (read-only commands, already allowed ones), so it is not registered; what asks is read from its session's record.
  Errors that Copilot retries are no alerts; the turn that ends on one is.
- **OpenCode 2.x** runs plugins in a shared background service, so ours sends alerts to linked devices but writes
  nothing to the terminal. `index.js` runs in that service. `tui.js` runs in every OpenCode TUI and tells the service
  which session the TUI shows, with that terminal tab's SimpleTerm marker and its tmux, screen, herdr or Zellij
  pane. The service then sends a session's alerts and requests with the tab of the TUI that shows it, and keeps a
  record for resuming a session that a SimpleTerm tab shows. A session that runs in another tab of the TUI is
  marked so that the app does not move the row to it, and a session that several TUIs show at once is sent
  without a tab. Its automations count as scheduled turns. abduco and
  dtach are not detected for OpenCode 2.x.

#### Antigravity CLI (`agy`)

agy has one command per hook for every system, run by `sh` or, on Windows, by `cmd.exe`, so each
command is written to work in both. agy reads `{}` or nothing from `PreToolUse` as a denial and a failed
or timed-out hook as a failed tool call (measured), so that command answers `{"decision":"allow"}`
whenever the program does not.

agy has no hook for a prompt either. Ours takes its `PreInvocation` hook, which runs before
every model call, as a turn's start when `invocationNum` is 0: a person's prompt, a background
command's report and a scheduled run all start that way (measured on 1.5.16 and 1.5.5). It sends the SSH
tunnel `state` `running`; at a later call of the turn the hook ends at once. agy waits for this
hook before it calls the model: about 14 ms at a turn's start and 8 ms at each later call (the program
alone, on an Apple silicon Mac).

agy has no "waiting for permission" event: its `PreToolUse` hook runs before every tool call,
before agy decides whether to ask. agy's own store tells: the database of the conversation
(`~/.gemini/antigravity-cli/conversations/<id>.db`) has the status of each call, also that it waits
for you. The hook goes with a call there until it is over (four looks a second at first, then one, a few
hundred bytes each; read only, without a lock): a prompt that opens is an alert within half a second,
answered in the terminal, and the alert ends when the prompt closes. Of several calls that ask at once
agy shows one prompt after the other: each is told as it comes to the front. It is the same in a plain tab, in
every multiplexer and on every system, whatever agy shows on the screen and whatever status line
you have; the screen is never read. A call agy allows by itself sends nothing. Where the store cannot
be read, the multiplexer is asked for what agy told it of itself (Zellij: `zellij action list-panes`;
tmux 3.7 and later: `#{pane_pb_state}`).

The prompt can be answered from a device while it stands (`agy_wait`, up to 540 seconds), a question too: the answer goes to
agy's own server for that step ([how](#how-an-answer-reaches-the-agent)), and agy says "Answered from another device." A plan
for review (agy writes `plan.md` with `RequestFeedback`) is an alert, not a `done`: you review it in agy.

**Signing in over SSH.** With SSH variables set, agy keeps its sign-in in a file instead of the
keychain (measured), so on a server you reach by SSH you sign in to agy there once.

## Pair with the SimpleTerm app

No alert is sent until the app links this server. In SimpleTerm, connect a tab to the
server, open the **Agents** panel and turn it on there (relay push must be on in Settings > Notifications). The app writes one link file per device to
`~/.simpleterm/links/<linkId>.conf`, holding the relay address and the keys for that device, with `simpleterm-hook link put` over the SSH
connection itself ([Admin commands](#admin-commands)).
Revoking the link in the app stops delivery at the relay. Deleting the file stops the hook from
sending.

Status badges need no link: in a SimpleTerm session (`SIMPLETERM=1`) Claude Code shows them as
soon as `setup` has run.

### Through the SSH connection (inside tmux too)

While SimpleTerm is connected to a server set up for alerts, it also opens an SSH tunnel: the
server forwards a loopback port (`127.0.0.1`) to the app over that SSH connection, and the app
writes a link file with `kind=tunnel` and that port. What the hook sends there is encrypted and what
comes back is signed as on the way over the relay, so:

- alerts and approvals reach the app inside tmux, screen or zellij, where terminal notifications
  are dropped, and without the relay, an account or a push service;
- a permission answered in the app goes to that exact agent; no keys are typed into the terminal.

The tunnel lives as long as the connection. The app removes its file when the connection ends;
a file left by a dropped connection is removed the next time that device connects. When the
tunnel is gone the hook stops waiting there at once. The server must allow TCP forwarding
(OpenSSH's default `AllowTcpForwarding yes`); otherwise only the relay works.

**Tunnel first** (0.13.0, SimpleTerm `if/ssh-tunnel-http#routing`). Every event goes to the SSH
tunnels first, and the app's answer may leave out that device's own relay links
(`skip_relay_links`): it has the event already. Every other relay link gets it, under the
same `rid`; an answer without that field, an unknown event or no answer leaves out nothing (a
duplicate, never a missed alert). A relay link still sent to gets it at once and with `"fast":true`
(`if/relay-http#fast`) when the tunnels were asked and none took the event (the app is away) or when
every tunnel that took it routes it. Without a tunnel link to ask, or after a tunnel that does not route
the event, the app may still tell the relay that it showed it: an event nobody waits on goes to the relay
4 seconds after it happened, so that the app's word is there first, and one that is answered before that is
never sent. An approval goes at once. A relay link whose file has
`tunnel_routing=1` gets `fast` without a tunnel link too: with no tunnel here, that device's app
is away. The app writes the line only for a device that has had an SSH tunnel to this host (its
server allows forwarding) and keeps it only while that device's tunnels are on; otherwise a phone
looking at the session without a tunnel would get a push it did not need. A request that waits
(an approval, `simpleterm ask`) is waited on at the tunnels at once and goes to the relays right
after, beside that wait, so a relay that takes seconds to answer delays no decision made in the
app.

## What it sends

| Agent event | Alert (`ev`) | Badge (Claude Code, SimpleTerm sessions only) |
|---|---|---|
| Claude `PermissionRequest` | `permission` (waits for your answer, up to 540 s); for `AskUserQuestion` a `question` you can answer on every device | waiting, then running |
| Claude `PermissionRequest` of a subagent (`agent_id`) | `question`, once Claude Code's session file says that a prompt is on the screen; answered there, as Claude Code hides a subagent's prompt while its hook waits. One that your rules or the classifier settle sends nothing (but for a call that runs for more than a minute while another prompt stands). It goes to the SSH tunnel only, as every request of a sub-agent; its session alerts once meanwhile | none (Claude Code's own report says it) |
| Claude `Notification` `permission_prompt` with no `PermissionRequest` before it: the card for a call that its sandbox or auto mode stopped, or an approval that no hook was asked about; `agent_needs_input` for a menu in its own session | `question`; answered there, and ended once it is gone. It has the command only where Claude's record leaves no doubt which one it is (not with two that were stopped, or a sub-agent's), else Claude's words and the addresses. While a card stands, the turn's `done` is not sent as well | none (a menu: waiting) |
| Claude `PreToolUse` `AskUserQuestion`, `Notification` (idle, elicitation, input needed) | `question` (one per question: the `PermissionRequest` of the same question goes first, the `PreToolUse` one only when none came within `ask_delay`; `idle_prompt` once, for a turn whose end no hook told, such as Esc while the model writes, and to the SSH tunnel only: none after a `/model` or `/effort` of a session without a turn) | waiting (idle keeps done; `agent_needs_input`, another session's, leaves the badge) |
| Claude `UserPromptSubmit`, `PostToolUse`, `PostToolUseFailure` | none (context, see below) | running |
| Claude `Stop` / `StopFailure` | `done` (sent 3 s later on Claude Code, see below; none for a subagent's own `Stop`, with `agent_id`) / `error` or `auth` | done / error (a login error too) |
| Claude `Stop` with `background_tasks` in flight | none (and no idle question until the next turn), unless its last message ends with a question mark (`question`), or only servers or tasks that ran before your prompt are left (`done`) | background (+ `bg_working`, see below); waiting (+ `bg_question`) for a question |
| Claude `Stop` with `session_crons` set, turn started by a schedule | none (a question: `question`) | background, `scheduled: <schedule>` |
| Claude `Stop` with no schedule left, turn started by a schedule | `done` to the SSH tunnel only, at once (the app lists it without an alert); one that ends asking you something is a plain `done` | `done_scheduled` (`done` when it asks) |
| Claude `Interrupt` (Esc, also before the first word), `PostToolUseFailure` with `is_interrupt` (not for a subagent's tool, `agent_id` set) | `state` `idle` (`turn.end: interrupt`; SSH tunnel only) | idle |
| Claude `SessionStart` (not of a compaction) | `state` `idle` with the model the session starts on (SSH tunnel only) | none |
| Claude `PostModelSwitch` | none (the new model with the context, or alone in a `usage` report, also with `usage=0`; SSH tunnel only) | none |
| Claude `PostCompact` | none (context) | none |
| Claude `SessionEnd`, `SubagentStart`, `SubagentStop` | `state` `ended`, `sub_start`, `sub_stop` (SSH tunnel only) | none |
| Codex `PermissionRequest` | `permission`, to the SSH tunnel first; to the relay (waits up to 60 s) only when no tunnel answered, else an alert there | none |
| Codex `Stop` | `done`, none while a `/goal` is active; a `question` (plan) when the turn ended on "Implement this plan?" | none |
| Codex `UserPromptSubmit`, `PreToolUse`, `PostToolUse` | none (session records; `state` `running`) | none |
| Codex `PostModelRequest` (after every model request; any but `failed` ends the hook at once) | `error` (`auth` for a refused sign-in) when the turn ends on one: from the turn's first failed request the hook reads the turn's lines in the rollout (`transcript_path`, its last MiB) for 120 s at most, and the turn's `task_complete` with an `error` is one event. Nothing when a retry fixed it | none |
| Codex' record says that the turn was stopped (Esc: `turn_aborted`), read once a second while the turn runs, and through those that a `/goal` starts | `state` `idle` (`turn.end: interrupt`; SSH tunnel only) | none |
| The record of Copilot CLI (Ctrl+C: `abort`) or Antigravity CLI (Esc: a step `CANCELED`) says the same, read in the same way; "No, cancel" at an approval of Antigravity ends its turn too: its store says that the conversation rests | `state` `idle` (`turn.end: interrupt`; SSH tunnel only) | none |
| Codex `SessionStart` (resumed or forked session), `PostCompact` | none (context) | none |
| Codex `SubagentStart`, `SubagentStop` | `sub_start`, `sub_stop` (SSH tunnel only) | none |
| Codex `SessionEnd` | `state` `ended` (SSH tunnel only) and the session record's `.ended`. Codex runs it when it exits normally (`/quit`, Ctrl+D, Ctrl+C, the end of `codex exec`), not when killed by a signal (an SSH drop); by default (its shared daemon) only when the conversation is closed there, about 30 minutes later, or the daemon stops. It gives the hook 3 seconds at most | none |
| agy's own prompt opens for a call (the hook of its `PreToolUse` looks on) | `permission` (waits up to 540 s, ended when the prompt closed); a `question` with nothing to decide when `agy_wait` is 0 or its server is not reached | none |
| agy `ask_question` | `question` you can answer on every device | none |
| agy `PreToolUse`/`PostToolUse` `write_file` of a plan for review | none (the next `Stop` is the review) | none |
| agy `PreInvocation` (the first of a turn, `invocationNum` 0) | `state` `running` (SSH tunnel only) | none |
| agy `Stop` (fully idle) | `done` or `error` (`auth` for a refused sign-in); after a plan for review a `question` (plan) | none |
| agy `Stop` (not fully idle: a background command or a schedule left) | `state` `background` or `scheduled` (SSH tunnel only) | none |
| Grok `Notification` `permission_prompt` (a plan's review while its call of `exit_plan_mode` is open), `elicitation_dialog`, `idle_prompt` | `permission` for a prompt and `question` for a question, both with what Grok's background service says is asked, waiting up to 540 s; a `question` with nothing to decide for a plan, or where the service is not reached (what is asked is from the `PreToolUse` before it; `idle_prompt` once, for a turn whose end no hook told, and to the SSH tunnel only) | none |
| Grok `SessionStart` | `state` `idle` with the model the session starts on (SSH tunnel only) | none |
| Grok `SessionEnd`, `SubagentStart`, `SubagentStop` | `state` (SSH tunnel only) | none |
| Grok `Stop` (`end_turn`) / `StopFailure` | `done` (none with `backgroundTasks` or `sessionCrons`, same rules as Claude) / `error` or `auth` | none |
| Grok `StopCancelled` (instead of `Stop` when a turn ends without completing: Ctrl+C, a rejected permission) | `state` `idle` (`turn.end: interrupt`), as Claude Code's Esc | none |
| OpenCode permission request | `permission` (waits up to 540 s) | none |
| OpenCode turn finished / failed | `done` (none while a subagent of it runs; a background shell is judged as Claude Code's `background_tasks`) / `error` or `auth` | none |
| OpenCode turn interrupted (Esc: `session.execution.interrupted` of the session itself; the plugin runs the hook with `StopCancelled`) | `state` `idle` (`turn.end: interrupt`), as Claude Code's Esc; no `done` | none |
| OpenCode child session started / ended | `sub_start`, `sub_stop` (SSH tunnel only) | none |
| OpenCode 2.x input form | `question` | none |
| Copilot `notification` (permission prompt, question) | `permission` (waits up to 540 s) for a prompt in a pane that a key can be typed into, else a `question` with nothing to decide; what is asked is from its request in the session's `events.jsonl` | none |
| Copilot `preToolUse` `exit_plan_mode` | `question` (plan) | none |
| Copilot `agentStop` | `done` (none while background shells or subagents run, as for Claude Code; after a turn a `/every` or `/after` schedule started, none while a schedule is left, and the last one to the SSH tunnel only); a subagent's own stop: `state` `sub_stop` | none |
| Copilot `errorOccurred` of a model call (every try) | none at once; from the turn's first one the hook reads Copilot's own record (`<COPILOT_HOME or ~/.copilot>/session-state/<sessionId>/events.jsonl`) from the turn's `user.message` for 120 s at most, and the turn's `session.error` (its `originatingMessageId` is that message's id) is one `error` (`auth` for a refused sign-in). Nothing when a retry fixed it | none |
| Copilot `userPromptSubmitted`, `sessionEnd`, `subagentStart`/`Stop` | `state` (SSH tunnel only); `error` when a session ends on one (`auth` when the turn's record says its sign-in was refused) | none; on `sessionEnd` an OSC 7501 `clear` on the terminal (see below) |
| `simpleterm notify` | `notify` | OSC 777 notification instead |
| `simpleterm ask` | `permission` (yes or no) or `question` (`--choices` or `--option`), which waits; then `resolved` to every link that got it | none |

**How the hook speaks with a relay** (SimpleTerm `if/relay-http`, `if/relay-bell`). One call goes for one event and all
links of that relay (`POST /v1/ingest`), and says of each what became of it. For a request that waits for you the hook
makes a random name, its bell, puts it into the envelopes and reads your answer there: over a socket where the relay has
them, else it asks every 3 seconds, after a minute every 10. How the request ended goes in one call too (`POST /v1/end`).

- **Nothing you press is lost, and nothing stays open.** What was sent is written down before it goes
  (`run/rl.<rid>`, for you alone), an answer before the agent gets it. A hook that is killed over it, a relay that is
  away, a server that starts again: a background child says the end until the relay took it, ten minutes long, and after
  that any later hook on the server, for a day.
- **A relay that fails for a moment is tried again.** No answer, a 5xx, a 408 of a proxy, a 429, and a link the relay
  answers `failed` or `limited` for: an event nobody waits on, and `simpleterm notify --strict`, 3 times at most, about 0.5
  and then 1.5 seconds apart; a request that waits, until its time is over, 2 to 16 seconds apart. Every try has the same
  `rid`, which the relay takes once. Any other 4xx says the same again and is not repeated, nor is an SSH tunnel (its port
  may be another program's by then).
- **A relay that is away holds nobody up.** Where the agent asks in its own window only after the hook (Codex,
  Antigravity CLI), the hook gives up when no link has the request after 10 seconds. As an agent exits, it is held for 8
  seconds at most, and by a relay that does not answer for 4; the rest is said later.
- **When the time is over** the hook tells the relay so, for 8 seconds at most, or 2 where no link had the request: an
  answer you gave until then still counts.
- **What the relay's operator switched off.** A 503 `service-disabled` sends that relay's links nothing for a minute
  (`run/<link id>.paused`); a request that the agent asks in its own window meanwhile goes to them after that. A 503 `status-disabled` (`done`, `error`, `info`, `notify` alone) keeps only those back for a
  minute (`run/<link id>.status-paused`): approvals, questions and sign-ins still go. A link the relay says is `revoked` is
  used no more.

**States go to the SSH tunnel when they change.** A session's `state` (`running`, `background`,
`scheduled`, `idle`, `ended`) goes only when it is not the one sent before, one a second at most: a
change within the second goes a second later unless a newer one replaced it. A turn's end starts
this over. After a `done`, a `question`, an `error` or an `auth` that ends a turn, and after a
`background`, `scheduled` or `idle` state, the next state goes even when it is the one sent
before, so the next turn's `running` always arrives; a state still waiting for its second is
dropped then, so that it does not arrive after the turn's end. `sub_start` and `sub_stop` go each
time, at once.

**Background work is not done.** Claude Code, Grok Build and OpenCode end a turn while a
shell, subagent or monitor started in the background still runs, and take the turn up again when
it reports back (OpenCode: `shell.created`/`shell.exited`, sent as `background_tasks`, and
running child sessions). Such a `Stop` lists that work (`background_tasks`, Grok `backgroundTasks`), so the
hook sends no `done` and no idle question then; the turn the agent takes up later sends `done` as
usual. The badge says `background`. Claude Code also reports its own turns through OSC
7501 and counts only background subagents as working, and it drops a hook's OSC 7501 (it passes
on only OSC 0, 1, 2, 9, 99, 777 and BEL in `terminalSequence`, and drops the whole field for one
sequence outside them). So the hook writes the pause as one more OSC 9 value after the badge's:
`simpleterm:state=bg_working <what runs>`, and `simpleterm:state=bg_clear` in the first output of
the next turn, also when the pause ended without an output meanwhile (the late `done` below) and
in the new session of `/clear`, `/resume` or `/branch` in the same folder (a mark,
`~/.simpleterm/run/<session>.bgclr`, says the screen still shows the pause; it is kept 30 days);
SimpleTerm reads them as a record of the terminal (`simpleterm-bg`). It writes them only
outside tmux and screen, and without
`CLAUDE_CODE_DISABLE_TERMINAL_TITLE`.
Codex's background terminals and subagents do not wake it,
so its `Stop` is done then; a `/goal` does (Codex starts each next turn itself), so no `done` while
the rollout's last `thread_goal_updated` is `active` and no `update_goal` call followed it, unless
no next turn starts within `codex_goal_check` seconds (default 5: a goal can also end blocked, on
a limit or by `/goal clear` without a trace in the rollout). Whatever else is
left wakes the agent again by itself, a shell command as well as a subagent, a workflow, a monitor or a
teammate that works: no `done` comes for such a pause, however long it takes, and the app's list says that the agent
waits and for what. A teammate that has gone idle (`isActive` in the team's file) wakes nobody and is not
counted. Claude Code's own
housekeeping (dream, auto-mode scan, memory import or save) is not counted.

More rules decide, at a `Stop` that still lists background work or schedules, whether you are
told (Claude Code and Grok Build; Codex's background work does not wake it, so none of this applies
there):

- **A question while waiting.** If the last message of the turn (`last_assistant_message`, Grok
  `lastAssistantMessage`) ends with a question mark, you get a `question` alert with that text and the
  badge says `waiting`. The last sentence ends with `?` or a full-width `？`; code and table rows are left
  out. The mark alone counts, no word of any language: "tell me if you need more" asks nothing, nor does a
  question with one more sentence after it. Claude Code gets `simpleterm:state=bg_question <the question>` instead of
  `bg_working`; the next turn writes `bg_clear`. The idle question 60 s later stays suppressed.
- **A server is not waited for.** It never ends, so nothing wakes the agent, and the turn is over: `done`,
  ending with `(still running in the background: <task>)`. A command is a server by its state, never by its
  words: one of its processes listens on a TCP port outside the range from which the system hands ports out
  (a test run's own servers take theirs there), and between two looks no process of it was new and
  all of them together used less than 5 % of a processor (a test run that rests over two looks on such a port is taken for one). The looks are at the turn's end and 10, 20, 40, 80 seconds and 3, 6 and 10 minutes
  later, so the first `done` comes about ten seconds late, twenty where the server opens its port after the turn's end;
  at a later turn's end the server is known, and
  `done` goes at once. The processes are found by the file the command's output goes to (Claude Code tells it
  when the command starts), by the shell's process id (OpenCode, Grok Build) or as the agent's own children that lead
  a group (Antigravity CLI and Copilot CLI, which name no process).
  Linux and macOS only: elsewhere, and for a watcher that holds no port (`tsc --watch`, `tail -f`), the pause goes on until you
  or the agent start the next turn.
- **Your own prompt is answered.** At every `Stop` the hook records the ids of the tasks running.
  When you typed the prompt that started the turn and every task still running was already running
  before it, the turn is a report: `done`, with the same `(still running in the background: ...)`
  ending. A task started by that turn keeps it waiting. Turns the agent starts itself (a task's
  report, a schedule) always wait. Who started the turn: Claude Code puts it in
  `UserPromptSubmit` `source` (`user` and `sdk` are people; `system`, `loop_wakeup`,
  `schedule_wakeup`, `poll_event` are not; found in the 2.1.316 binary). Where
  it sends none (2.1.316 to 2.1.358), the record says at the turn's end who gave the prompt
  (`origin.kind`: `human`, `task-notification`); until then, and for a schedule or another agent, a
  `<task-notification>` or `<agent-message>` prompt, the `/loop` sentinel, or a prompt equal to one
  listed in the last `Stop`'s `session_crons` marks a turn the agent started; every other prompt is yours. Grok Build has no such field: a prompt id that
  starts with `task-completed-`, `bash-completed-`, `monitor-completed-`, `subagent-completed-`,
  `workflow-completed-`, `parent-agent-message-`, `parent-message-`, `notifications-`,
  `goal-summary-`, `goal-classifier-nudge-`, `plan-resume-` or `scheduler-fired-` marks one (read
  from the 1.0.70 binary; your prompts carry a UUID).
- **Loops and schedules are quiet.** While `session_crons` (Grok `sessionCrons`: `/loop`,
  CronCreate, ScheduleWakeup) is set, a turn the schedule started sends no `done` and the badge
  says `background`, `scheduled: <schedule>` (`+N more`); Claude Code gets a `working`
  record with that text. A turn you typed still ends with `done`, so does a turn a task's report
  started once none of its work is left, a question still alerts, and an error always does. The
  first `Stop` that finds no schedule left after a turn the schedule started is the `done`: to the
  SSH tunnels only and at once (no relay push), with `done_scheduled` on Claude Code's screen, so the
  app shows it in its list without an alert. When that turn ends asking you something it is a plain
  `done` everywhere. Copilot CLI's `/every` (`/loop`) and `/after` follow the same rules: its
  scheduled prompt starts with `[Scheduled prompt #<id>]` (one you type that starts so is yours:
  its `user.message` in the session's `events.jsonl` has no `schedule-<id>` source), and the
  schedules left come from that `events.jsonl`. Grok Build 1.0.77 runs each scheduled run as a
  background subagent: the `subagent-completed-` turn its result opens is the schedule's when its
  prompt names (`scheduler_delete("<id>")`) a schedule of that `Stop`'s or the previous `Stop`'s
  `sessionCrons`. The report of work that a scheduled turn started (a background agent or shell) is
  the schedule's turn too, and so is the report of work that report started: Claude Code's
  `<task-notification>` by its `<task-id>`, Grok's `task-completed-` or `subagent-completed-` by
  the id after it, Copilot's `<system_notification>` by the shell (detached ones too) or background
  subagent the notification that opened the turn names in `events.jsonl` (a notification handed to
  a running turn opens none). A report that comes while a turn runs
  (Claude Code hands work that ended inside the turn to it as a prompt) belongs to that turn. The
  hook keeps the ids of up to 32 such pieces of work until no schedule is left or the session ends.
  The report of work a turn you typed started still ends with `done`.

**A `done` waits 3 seconds on Claude Code and Grok Build** (`done_delay`). Another Stop hook (yours
or a plugin's) may block the stop so that the agent works on; the agent then fires `Stop` again
with `stop_hook_active: true`. Any newer event of the same session within the delay (a tool call,
a prompt, a permission request) cancels the `done`, and a newer `Stop` replaces it, so such a turn
sends one `done`, for its real end. The badge changes at once; only the alert is late. For
the other agents the wait would only delay the alert: their default is 0 (at once; set `done_delay` to wait anyway,
a newer `Stop` then still replaces the first). With `done_delay=0` a `done` goes at once, but for one: after a turn in
which Claude Code's sandbox or auto mode stopped a command, whose card comes up only when the last `Stop` hook has
ended, it waits those 3 seconds, so that the card rings alone and not the `done` as well. Only events of the main thread cancel the wait: a
subagent's own tool calls (their hook input carries `agent_id`, foreground or background; from the
binary's schema, not yet captured from a background subagent's `PostToolUse`) carry the
session id too, but are no sign of the main thread going on, so a `done` that leaves background
work running is not lost to them. A `done` whose `Stop` carried `stop_hook_active: true` also carries
`"stop_hook_active":true` in its plaintext.

**An agent that another agent started, and a run of one prompt** (SimpleTerm issue #1590). An agent
that another agent's session started (a command that session ran, such as `claude -p` from Antigravity
CLI's terminal or `codex exec` from Claude Code's Bash tool, or its MCP server, `codex mcp-server`) has
that session's environment: its tab marker, its `TMUX_PANE` or `HERDR_PANE_ID`, often its terminal.
Nobody sits at a prompt of its own: its alerts would take you to the other agent's pane, and a
permission request would hold it up for an answer nobody can give there. So the hook sends, records
and waits for nothing of such an agent (Antigravity CLI still gets its default answer). It tells
them apart by its ancestors' command names and arguments: the agent that runs the hook is the
nearest of Claude Code, Codex, Copilot CLI, Antigravity CLI, Grok Build, OpenCode and Gemini CLI
among 6 ancestors (over shells); the processes of the same agent right above it are its own (a
launcher such as npm's `codex.js`, a shared host's chain); another agent within 8 more steps, over
shells and other programs (`make`, `npm`, a test runner), started it. The walk ends at the way into
the machine (`sshd`, `login`), a multiplexer (tmux, screen, herdr, Zellij, abduco, dtach: a pane's processes
are its server's children) and the system's own processes, so an agent in its own pane or tab is
never another's. A shared host's sessions (`c` `daemon`, see `tab`) are reported as before. A run of one prompt
that you or a script start (`claude -p`, `codex exec`, `e`, `review` or `mcp-server`, `agy -p`,
`copilot -p`, `grok -p`, `opencode run`) is reported (its turn's end, an error), but it has no prompt:
its permission requests, questions, forms and plans are sent nowhere and wait for nothing, and the
agent decides as it does without the hook. Where the process table cannot be read, the hook goes on
as before. A request it skips leaves a line in `agent-hook.log` (`skip nested under=<agent>`,
`skip headless`).

**Workers ask nobody, and sub-agents raise no alert.** A session that another session started as its worker in a pane
or tab of its own (a team lead's worker) has no agent above it in the process table, so whoever starts
it says so in its environment: `SIMPLETERM_SUBAGENT=1`, or a team's name in `SIMPLETERM_TEAM`. It answers to that
session, not to you: it rings no device, takes no place among the sessions that may, asks nobody and waits for nothing
(Antigravity CLI still gets its default answer), and it is no conversation to resume. An app that is connected sees what
it does all the same: its `state` events (`running`, `waiting`, `idle`, `ended`, …) go over the SSH tunnel, each with
`role` `worker`, and `simpleterm-hook state` names it among `live`. Switch its bell on in the app, and it is told as any
session. What a worker itself runs (`claude -p`, another agent) has its environment and is no session of its own.

A sub-agent of a session runs in the session's own process. Its start and stop are reported as before, and its
permission requests, questions and plans go to the app over the SSH tunnel, with who asks, but to no relay link
at any level. While a prompt of one waits for you, its session does: that session alerts once, however many
sub-agents ask, as its own requests do (at `needs-reply` and up), with nothing of what is asked, and the alert is
taken back when none of their prompts is left. Only a prompt that is there counts, and each agent shows it in a way of
its own:

| Agent | Whose the prompt is | That it stands, and that it was answered |
|---|---|---|
| Claude Code | `agent_id` | its session file says that a prompt stands and since when, not whose: one that came up after the call is the call's. A call made while another's prompt stands is told when a new one comes up, or after a minute: the first may have been allowed and run on. The sub-agent's transcript has the result of a call you refused |
| Codex (0.177.4, 0.180.0) | `agent_id` | the hook holds it, then the prompt has it. The sub-agent's rollout says that you refused; a call you allowed there is not to be seen before it ends (after 10 s at most for one that goes on) |
| OpenCode (2.6.7) | the child session | the hook holds it beside the prompt; the plugin tells of every answer |
| Antigravity CLI (1.6.5) | a conversation that another one started | that conversation's own store: the status of the call. It gives up on a sub-agent's call by itself after 60 s without an answer, and does not run it |
| Grok Build (2.0.25) | the notification names the session alone: the sub-agent with a call that began within 1 s before the notification, where it is the only one; else the session | not to be seen before the call or its turn ends, as in Codex |
| Copilot CLI (1.0.118) | the notification names the session alone; the session's `events.jsonl` has the request, with the sub-agent's id | the same file: `permission.completed` |

In doubt a prompt is the session's own, and alerts as one: where more than one may have asked, where the record of
Copilot CLI does not tell within 1.5 s, and until a window stood for half a second. Two sub-agents of Claude Code that ask at the same moment cannot be told apart by its session
file: a call that your rules allow just then shows in the app as asking until it has run.

**The end of a Copilot CLI session.** Copilot CLI writes no OSC 7501 `clear` when it exits
(1.0.109), so SimpleTerm would keep it as the tab's agent until the next shell prompt. On
`sessionEnd` the hook writes `ESC ] 7501 ; state=clear BEL` to its terminal, before anything else
(but for a Copilot CLI that another agent's session ran), once: only in a SimpleTerm session (`SIMPLETERM=1`), outside tmux, screen and herdr (`TMUX`, `STY`
and `HERDR_ENV` all empty: there the bytes would reach the multiplexer, and a `clear` passed out of
one pane could end another pane's agent; Zellij keeps each pane's own state, so there it ends this
pane's alone), and when `/dev/tty` opens (`copilot -p` in a pipe has
none). Otherwise it writes nothing. Copilot runs its hooks in the shell's session, so the write
lands before Copilot puts the terminal back. The other agents clear their own (Claude Code, Codex,
Grok Build) or have no end hook (OpenCode, Antigravity CLI).

Codex runs a `PermissionRequest` hook before it shows its own approval prompt, so while the hook
waits the terminal shows only `Waiting for approval in SimpleTerm`. The wait is 60 seconds by
default and is skipped when no device was notified.

Codex runs hooks with your shell: `$SHELL -c` (Codex 0.165; `$SHELL -lc`, which also reads your
login profile, only when it has no single local environment). Whatever your shell's startup files
print to standard output (zsh always reads `~/.zshenv`) becomes the hook's output: it breaks the
approval answer, and on `SessionStart` Codex adds it to the session as developer context. The
plugin's `SessionStart` hook runs only for resumed and forked sessions (a new one has no usage
yet), and the program prints nothing where no answer is needed. Neither
can catch what the shell prints before the command runs: **if a startup file writes to
standard output (`~/.zshenv`, `BASH_ENV`, or a login profile when Codex uses `-lc`), that text
can end up in the developer context of a resumed or forked session.** Print from those files
only in an interactive shell (zsh: `[[ -o interactive ]] && …`).

### How long a hook holds the agent

An agent waits for its hook. A run takes about 20 ms and hands what it sends to a child of its own, so neither a relay nor
a device that does not answer holds the agent. Two runs wait on purpose: a permission request, for the answer from your
device ([Configuration](#configuration)), and the end of a session, whose last state goes out before the agent takes the
hook with it (at most 2 seconds for an SSH connection that does not answer). Any other run that is not over after 5
seconds ends by itself, with exit code 0 and, for Antigravity, `allow`: a full disk, a broken file or a hook that was killed
never stops an agent. Ten agents that call a tool each second use about 8 % of one core (measured in a Linux container on
Apple silicon), and a run 20 MB while it lasts.

## Event format v2

Every event carries the v1 fields and the fields of format v2 after them (the numeric `v` is 1). The contract is in the SimpleTerm app's specs (`index/if-agent-events`:
`if/event-v2`, `if/event-v2-request`, `if/event-v2-limits`, `if/event-decision`); in short:

> **Spec IDs.** Names like `if/event-v2#fields` here, in the code
> and in the tests are IDs of the SimpleTerm app's specs, in the SimpleTerm repository
> (`AhMunGa/simple-term`): the `id:` at the head of a file under `docs/spec/`, `docs/interfaces/`,
> `docs/data/` or `docs/ops/` (`spec/` feature specs, `if/` interfaces, `data/` data, `hist/` the
> decisions and measurements next to them in `_history/`, `ops/` runbooks, `index/` the chapter and
> group READMEs); `#name` is an anchor `{#name}` in that file. To find one, start at
> `docs/spec/README.md` (top level), go to the group README, then the file.

- **Who sent it**: the format (`fmt`: 2), the program's version, the agent's version (from its
  transcript or rollout, `COPILOT_CLI_BINARY_VERSION`, or for OpenCode, Antigravity and Grok Build a
  cached `--version`, run in the background when the executable changes), the session and turn
  ids, the subagent, the working folder, the permission mode, a multiplexer (`tmux`, `screen`,
  `herdr`, `zellij`, `orca`; `unknown` for OpenCode 2.x, whose service keeps the first TUI's environment, and in
  another agent's shared host, see `tab`) and the id of
  the agent's pane there (`pane`: `TMUX_PANE`, `HERDR_PANE_ID`, `terminal_` and
  `ZELLIJ_PANE_ID`, in Orca the part of `ORCA_PANE_KEY` after the `:`; for Codex only from a screen that
  runs the hook itself, see [Known limitations](#known-limitations); never for OpenCode 2.x),
  with which the app ties an event to a herdr, tmux, Zellij or Orca session row. Two fields say which
  server of that kind the pane is in: `msess`, herdr's named session (`HERDR_SESSION`) or Zellij's
  session (`ZELLIJ_SESSION_ID`, which stays when it is renamed), and `msock`, the
  tmux socket path (the part of `TMUX` before the first comma; SSH tunnel only); for Codex they go
  with `pane`. These are for
  diagnosis and records; nothing is switched on or off by a version.
- **Where it began** (`began`): `terminal` for a session in a terminal window of this machine, `ssh` for
  one in another SSH login than the app's; none in a multiplexer (`mux` says it), in the app's own tab and
  where nothing tells it. An alert shows it, as you may have no tab of that session. With Codex's shared
  server it is where the screen of the session runs: the one started as `resume <session>`, else the
  only one there is as it takes a prompt.
- **Whose event it is** (`seat`, `chosen`): the session's number, 16 hex digits made with this host's own random salt, which
  say nothing to anyone else, and when its bell was turned on or off last, where it was. By them a device that silenced the
  session knows its push, and rings again once you turned it on somewhere else, also while its app is closed.
- **Which model** (`mdl`, `eff`, SSH tunnel only, and the session record): the model and effort the
  session uses as far as the hook knows them, so the app can show them before the agent's own record
  names one: Claude Code's `SessionStart` and `PostModelSwitch` input (the effort an `/effort` set
  for the session, else from `CLAUDE_CODE_EFFORT_LEVEL` or the settings; the session after a `/clear`
  has the model of the one before), Codex's input (the effort from the rollout or `config.toml`),
  Grok Build's `grok-session-effort`, Antigravity CLI's input (`modelName`), otherwise the end of the
  agent's own record (Copilot CLI). OpenCode's plugin sends none: the app asks its service.
- **Which terminal tab** (`tab`, SSH tunnel only, from 0.8.0): the app gives every shell it opens
  a marker in the environment (`LC_SIMPLETERM_TAB`), and the hook says what it can tell from it:
  `{"st":"a","tm":"st1-…"}` (the marker of the tab the agent runs in), `{"st":"b"}` (no marker, no
  `SIMPLETERM` and no container: not a SimpleTerm tab) or `{"st":"c","why":…}` (it cannot tell:
  `mux` inside tmux, screen, herdr, Zellij, abduco or dtach, whose panes keep the environment of the tab
  that started the server; `daemon` in Codex's daemon, an OpenCode 2.x service or another agent's
  host shared by several tabs; `container`;
  `refused` for an app that predates the marker; `form` for a marker of another form). Inside tmux,
  herdr and Zellij, and for a Codex daemon hook whose session no Codex screen names, it adds `n`, the
  number of tabs that look at the pane (or of Codex screens), and `cl`, the markers it could read
  from them (at most 8). Zellij counts a session's clients and names none, so their markers go only when
  you have just as many Zellij clients open. How it reads them is under [Privacy](#privacy). With it the app puts a
  request on the row of the tab that asked, and shows a tmux you started yourself as one row with
  its tab. From 0.13.0 (SimpleTerm issue #1415, `if/hook-tab-identity#shared-host`) the hosts other
  agents share between tabs are `{"st":"c","why":"daemon"}` too, with `mux` `unknown` and no
  `pane`, `msess` or `msock`: Claude Code's background sessions (`claude --bg`, `claude
  agents`, `/background`: a `claude` with `--bg-spare` or `--bg-pty-host`, or `claude daemon
  run`), Grok Build's leader (`grok agent leader`, with `use_leader = true`), a Copilot CLI AHP
  host (`copilot --host-ahp`, `copilotd`) and Antigravity CLI's remote control (`agy
  remote-control`). Such a host has the environment of the tab that started it, for every session
  it runs, so its marker and its `TMUX`, `HERDR_*` or `ZELLIJ*` would put another tab's alerts on that tab.
  The hook tells it from the command names and arguments of the agent that runs the hook and of that
  agent's own processes right above it (see [What it sends](#what-it-sends): an agent that another
  agent's session started sends nothing at all); the app places such a session by its id. Likewise
  `TMUX`, `STY`, `HERDR_*` and `ZELLIJ*` count only where that multiplexer's server is the nearest one among the
  hook's ancestors (SimpleTerm issue #1590): a process outside it (an app started from one of its
  panes, a run whose pane has closed) is `{"st":"c","why":"daemon"}` with `mux` `unknown` and no
  `pane`, `msess` or `msock`, and one inside another multiplexer is `c` `mux` with that multiplexer
  and no pane. With the variables of two (tmux started in a Zellij pane, or the other way round) the
  nearest server's count. Ancestors that cannot be read leave the variables as they are.
- **What is asked** (`req`): the window's kind (shell, edit, read, web, mcp, question, plan, form,
  login, other), the tool, the request itself (the command and its description, the file and the
  change as a replacement, a whole new file or a patch, the URL, the MCP server, tool and
  arguments, the questions with their choices, the plan), the answers the agent takes from a hook
  (`can`), the scopes Claude Code or OpenCode suggest, the other requests an OpenCode answer also
  settles, and whether the agent's own prompt shows while the hook waits (`wait`: shared, hidden,
  none).
- **Per link**: the SSH tunnel gets the whole request (32 KiB), the relay a summary (2200 bytes):
  each field is cut at its limit, then whole items and objects are left out in a fixed order and
  the event says what was cut (`cut`). What a tool approval approves (a command, a path, a URL, MCP
  arguments, a change) is cut in its middle, `npm test && … 230 characters … && git push`, so its end
  is always there; a relay carries some 1200 bytes of a command, for which the event's `msg` keeps
  only its start, and fewer where the scopes or the other requests need the room (400 at least). MCP
  arguments go to the SSH tunnel alone; the relay gets `… 52 characters …` in their place. Limits are in
  bytes, and a Hangul syllable or a CJK character takes 3 (0.15.0): a relay keeps 360 bytes of a question (120 of them, the 120 columns
  a quick question may have), 128 of an option or a scope (42) and 64 of a question's header
  (the SSH tunnel 600, 300 and 96). Before a question would be left out, which would take its
  choice buttons with it, the event's `msg` (the v1 copy of the question) is cut to 100 characters
  and recorded in `cut`, so a long Korean question in a multiplexer's pane keeps its choices.
  A plan or a turn's last message cut inside a fenced code
  block (```` ``` ```` or `~~~`) gets the block closed within its limit. Every link takes the
  v2 decisions and questions: a link file's `fmt` line is not read.
- **Answers** (`dext`): the app seals what you chose (a scope, a reason, your answers, a plan mode)
  with the link's keys next to the v1 allow/deny. The hook checks it: its MAC, that it answers this
  request (`req`), that the choice was offered to that link, that you saw every other request an
  OpenCode answer also settles, and that the request was not answered in the terminal meanwhile.
  A decision that fails ends only that link's wait; a tunnel hears it (`resolved`, scope link)
  and gets the request again (3 times at most). A plain allow/deny (an alert's quick action)
  works with its plain meaning.
- **Who waits where**: Claude Code and OpenCode show their prompt while the hook waits, so every
  link gets the request: the SSH tunnels first, waited on at once, the relays right after, beside
  that wait (tunnel first, above). Codex and Antigravity hide it: the SSH tunnel gets it first, and
  when the app answers there the relay only gets an alert (other devices show it without buttons),
  so nothing you press on another device goes unheard; only when no tunnel answers is the relay
  asked, and the hook waits there. A link that has it (`sent`) is waited for.
- **A connection that opens while a request waits** (0.13.0, SimpleTerm issue #1410): when the app
  connects again (it was quit and opened again, its tab closed, the network changed) it writes a
  tunnel link file with a new id. A hook that waits on the tunnels (Claude Code, Codex, OpenCode and
  Antigravity CLI, not its plan reviews or a wait on the relay alone; and `simpleterm ask`) sends
  the request there at once: the same `rid` and
  `req.id`, `"replay":true` and `"waited":<seconds>`, how long it has waited already (after the
  other v2 fields, before `cut` and `ts`), the time it is now and a nonce of that link's own. It waits on that tunnel as on the others, checks its decision
  the same way, and that tunnel hears how the request ended (`resolved`) like every other link that
  got it, so no card stays. Each link id gets it once (a link file written again gets nothing more;
  a relay link that appears gets nothing; a tunnel that takes no connection yet is tried twice
  more, a second apart), 16 tunnels a request at most. Where the agent's own window shows while
  the hook waits (Claude Code, OpenCode, `simpleterm ask`), a request whose
  tunnel's connection ended and that no other link waits on waits 20 seconds more for the app's
  next connection. There is no daemon: only a hook that waits looks, with one `stat` of
  `~/.simpleterm/links` every 250 ms, a look into it when its time changes, and one every 2 seconds
  anyway (a file written within the same time stamp). A reconnected app gets the request about
  0.25 s after its link file appears [measured macOS].
- **One answer per request** (SimpleTerm `if/ssh-tunnel-http#push`): a tunnel answers `sent` (the
  hook waits on it) or `suppressed`: then the hook sends that tunnel nothing more and does not wait
  on it (a connection that opens later still gets the request as a replay, above). An older app's
  `"held":true` is not read: that answer is a `suppressed` like any other.
- **How long a request waits** (`wait_sec`, 0.19.0): every copy a device can decide (one with a
  `nonce`) has `"wait_sec":<seconds>` at the top level, after `replay` and `waited`, before `cut` and `ts`:
  the seconds from its `ts` until the hook stops waiting for a decision there, that is its
  `<agent>_wait` (or `simpleterm ask --timeout`) less the time it has waited already, 1 at least (a
  replay's is what is left). The app ends the request's buttons then, without reading
  `agent-hook.conf`. It is never cut, so a relay's 2200 bytes keep it (16 bytes at most); a copy
  nobody decides has none.
- **Answered in the terminal**: Claude Code keeps its permission hook until the tool it allowed has
  ended, so a hook waiting on the app would go on waiting, and the app go on showing the request,
  while that tool runs. A waiting hook reads the same session record once a second: once it has
  seen its own prompt open (alone on it) and the record then says twice in a row that the session
  waits on nothing, it ends the wait and tells the app the request was answered in the terminal
  (`resolved`, `terminal`), about 2 seconds after the answer (or after every link has taken the
  request, when that is later). A prompt shared by parallel tool calls ("1 of 2") or a record that
  cannot be read ends nothing: the wait then ends as before, when the tool has ended. Another
  prompt in its place ends nothing while it is there; once the session then waits on nothing, the
  wait ends as above (SimpleTerm `if/ssh-tunnel-wait#window-closed`, issue
  AhMunGa/simple-term#895).
- **Ends and states**: a turn's end carries how it ended, who started it, whether its last message
  asks you something, its last message (tunnel), the background work still running (new this turn
  or older, services), the schedules with their next run and the server's time zone (tunnel), and an
  active Codex goal. To the SSH tunnel only: `state`
  (running, background, scheduled, idle, ended, a subagent starting or stopping) and `resolved`
  (how a request ended: applied, answered in the terminal, left to the agent's window, ...).
- **Session records** (every session of your account here, wherever you began it and whether the app
  is connected or not; no `claude -p` or `codex exec`, none that a program runs through an SDK, no sub-agent, no worker): `~/.simpleterm/sessions/<agent>/`
  keeps one record per session (id, folder, title, last prompt, times, transcript path, permission
  mode, settings folder, state, the first 200 characters of the agent's last message), a `.beat` file whose time is the session's last hook event (touched
  at most every 30 seconds) and an `.ended` file after the session ended, for the app's "resume"
  list and its list of agents: the last words and times are there as it connects. 30 days, 200
  records at most. They stay on this machine.
- **Which sessions alert** (SimpleTerm `if/session-alerts-hook`, `if/session-alerts-file`, issue
  AhMunGa/simple-term#1997): three sessions of your account at most, whatever servers they run on, one of them at its end
  too. First those whose bell you switched on in the app, the latest first, then those you wrote to last. The bells stand on each
  server in `~/.simpleterm/session-alerts`, so they hold while the app is closed: a line per session
  with its level and when you picked it. **All** sends
  everything; **needs reply** sends only waits (permission, question, plan, sign-in), a `done` whose
  last message asks you something and an `error`, which stops the agent as well; **none** sends
  nothing to the relay. SSH tunnels and terminal signals always get everything, and `resolved` always
  reaches the relay links that got the request. The level of a session is for every device.
  - **The relay counts over all your servers** (SimpleTerm `if/relay-seats`): with each alert, some
    seconds after a prompt of yours to one that no bell picked, and when it changes, this server tells its
    relays of its first three sessions, as a random number each, when you picked it and how long ago you
    wrote to it, and nothing else of them. Your prompt waits for none of it. To a session outside the three, also one that lost its seat since it asked,
    the relay answers `no-seat`: no phone rings, the app's list shows that it waits, and the agent asks at its
    own window. A relay of your own counts for itself.
  - A seat that no bell takes goes to the sessions that got a prompt of yours last,
    at needs reply: so a session you began at your computer alerts too. A prompt counts in a tab of the app and
    from its chat, in a tmux, herdr or Zellij pane that somebody has in front as it comes, in a terminal window of this machine,
    in another SSH login with an interactive shell, and in Orca. One of a run without a prompt of its
    own (`claude -p`, `codex exec`), of a terminal that a script opened, of another agent's session or
    of a session marked as a worker does not count. Where nothing says who gave it (Codex's shared server, OpenCode 2.x, Claude Code that a
    program runs through its SDK, a scheduled run of Antigravity CLI, a tmux pane in front with no key in the last 5 s), it counts as one of an hour
    earlier.
  - **A seat is taken only by a session known to live,** picked in the app or not: its agent's process
    still runs that agent, and it is the session of that process heard last; or, where it has no
    process of its own (Codex's servers, an editor's too, OpenCode), it told something within the last hour, or
    within a day where you picked it, unless it is over: its end was told (OpenCode: you deleted it), the process that
    serves it is gone, another agent runs in its pane, or the machine was started again. The session that asks
    lives, and is counted from then on: no fourth rings.
  - What is kept: `~/.simpleterm/run/live.<agent>.+<process>` (the session its agent's process was
    heard with last, when, and its pane; `live.<agent>.<session>` where it has no process of its own),
    which goes at its end, and `spoke.<agent>.<session>` (when you last wrote to it, and whether
    something says that it was you). Both go 30 days after its last event. `~/.simpleterm/seat-salt`: the random
    number that the numbers of the sessions and of this machine are made with; it never leaves this machine.
  - A script's alerts (`simpleterm notify`, `simpleterm ask`) belong to no session: they always go.

  The hook keeps a session's line with the session across `/clear`, a resume and a move between a tab
  and a multiplexer, and only rewrites a file that is there (`v=1`, at most 65536 bytes, never
  through a symbolic link). What the levels kept from the relay links is counted per session in
  `~/.simpleterm/relay-skip/<agent>/<session>` (done, error, info; 7 days) and logged in
  `~/.simpleterm/relay-skip/log` (event, agent and level only, the last 5000 lines). Every `state`,
  `sub_start` and `sub_stop` carries `alerts` (the level the session alerts at) and, through the SSH
  tunnel, `seat` (the session's number for the relays) and `bells` (the sessions of this server that may alert, those you picked and the first three of the others, in the order in
  which they have seats, `"<agent> <session> <level> <when you picked it, 0> <when you last wrote to it, 0> <seat, or - for one not known to live> <marker>"`;
  the marker says where it runs, if that is known), and, with a
  session id, `alerts_skipped` (those counts), after `st`.
- **Relay cooldown**: a session's `done` that asks you nothing reaches the relay links once within
  `relay_cooldown` seconds (45; see [Configuration](#configuration)) of its last `done` that went to
  them, and its `error` once within 45 seconds of its last `error`
  (`~/.simpleterm/run/<session>.rcool.done`, `.rcool.error`; one the SSH tunnels kept from every
  relay link, or that no relay link took, does not count), so an agent in a loop of short turns
  pushes once, not at every turn. One held back is dropped there, not sent later; the SSH tunnels get
  every one at once. A permission, a question, a sign-in, `resolved`, a `done` that asks you
  something and the end of a turn you typed (`turn.by` `user`) are never held. A held one is logged
  (`route ev=done cooldown`), not counted in `alerts_skipped`.

## `simpleterm notify`

```sh
make test; simpleterm notify "Tests finished" "exit $?"
make 2>&1 | tail -n 3 | simpleterm notify "Build finished" -
simpleterm notify --strict "Backup done" || echo "no device took it"
```

`simpleterm notify [--strict] <title> [<body> | -]`. In a SimpleTerm session it shows an OSC 777
notification on the terminal (inside tmux only with `set -g allow-passthrough on`), and it sends a
`notify` event to every linked device (the SSH tunnel and the relay), so it also reaches you when
the app is in the background. It returns at once and exits 0; the event goes out in the background.
The event says where it ran, as every event does (`if/event-v2#script`): its folder (`cwd`; `dir`
to the SSH tunnel), its tmux, screen or herdr pane (`mux`, `pane`, `msess`; `msock` to the SSH
tunnel) and its SimpleTerm tab (`tab`, to the SSH tunnel), so a tap opens that tab or pane. Its
`app` is `script`: it tells the app nothing of an agent session running there, and carries no
field of one (`sid`, `turn`, `st`, `alerts`). A script that an agent's session runs is placed
as that agent's own events are: under a host shared by several tabs (Codex's daemon, an OpenCode
2.x service, a Claude Code background session) it names no tab. The doctor's `--send-test` alert
does the same.

- **`--strict`**: send it now and wait (a relay that fails for a moment is tried again, 3 tries at
  most; see [What it sends](#what-it-sends)), then exit 0 when a linked device took it (HTTP 200
  from an SSH tunnel or a relay; what the relay did with the push is in the log) and 1 when none
  did or there is no link, with the reason on standard error. A tunnel that holds the alert for
  the tab on screen is a device that took it: the relays get it after the hold, in the background.
- **The body from standard input**: `-` reads standard input to its end (a terminal there is wrong
  use, exit 2). The first 64 KiB are kept (and a pipe is read to its end, so the program writing into
  it is never cut off) and the body is that text as below: 200 characters. Without `-` standard input
  is never read, so a title-only `simpleterm notify "$l"` inside `while read l; do ...; done` leaves
  the loop its lines.
- `--strict` is the only option and `--help` alone prints the help; any other word is text, as it
  always was (`--` ends the options: `simpleterm notify -- --strict`).

The terminal and the event get the same text, so the app can tell the two copies of one
notification from two notifications: runs of whitespace, line breaks included (tab, LF, VT, FF,
CR, NEL, U+2028, U+2029), become one space; other control characters (C0, DEL, C1) and invalid
UTF-8 are removed; `;`, which separates the fields of OSC 777, becomes `,`; leading and trailing
spaces go; the title is cut at 64 characters (256 bytes) and the body at 200 characters
(800 bytes), between characters and not after a space. Text that is only whitespace sends
nothing.

`~/.simpleterm/bin/simpleterm` is `simpleterm-hook` under a shorter name for `notify` and `ask` (a
link, made at the first session start or turn end). Add the folder to your `PATH`, for example in `~/.profile` or `~/.zshrc`:

```sh
export PATH="$HOME/.simpleterm/bin:$PATH"
```

## `simpleterm ask`

```sh
simpleterm ask "Deploy to staging?" --title deploy.sh || exit 1
env=$(simpleterm ask "Which environment?" --choices staging,prod,skip) || exit 1
next=$(simpleterm ask "Tests failed. Go on?" --option "Yes, deploy anyway" --option "No, stop here") || exit 1
```

A script asks you and waits for the first answer: on your SimpleTerm devices, as an agent asks for an
approval (the same request, card and notification buttons, with `app` `script` and where it ran, as
`simpleterm notify` says it), and on the terminal it runs in, when it has one. The answer is the exit code; a choice is also printed.
`simpleterm-hook ask` is the same command.

| Option | |
|---|---|
| `--title <title>` | names the asker on the card (`req.tool`) and before the question in the notification, 64 characters at most. Default: the file name of the script that runs `simpleterm ask`, when a shell runs one |
| `--choices <a,b[,c]>` | 2 or 3 choices instead of yes or no, separated by commas: 64 characters each, no two alike (in any case), no comma inside one. The device shows one question with these options; short ones become notification buttons (Android and the app's own notifications; iOS shows two). The chosen one is printed |
| `--option <choice>` | one choice, given 2 or 3 times: the same as `--choices` for choices with a comma in them (`--option "Yes, proceed" --option "No, wait"`). Not together with `--choices` |
| `--timeout <seconds>` | how long to wait, 1 to 3600; default 120 |
| `--require-remote` | only a device may answer: nothing is asked on the terminal |
| `--json` | for an answer, print `{"decision":"allow"\|"deny","choice":<the choice or null>,"source":"remote"\|"tty"}` |

| Exit | |
|---|---|
| 0 | approved, or a choice was made (and printed) |
| 1 | denied |
| 2 | wrong use: the usage is printed and nothing is sent |
| 3 | no answer within `--timeout` |
| 4 | nobody can answer: no device took the question, or the last one stopped waiting (its SSH connection ended and did not come back within 20 seconds), and there is no terminal to ask on (standard input or error is not a terminal, or `--require-remote`). It never waits on a pipe or `/dev/null` |
| 130 | interrupted: Ctrl+C, `SIGTERM`, `SIGHUP`, or its shell ended (Windows: Ctrl+C, Ctrl+Break, the console closing). A signal it was started with ignored stays ignored: under `nohup` it keeps waiting when you log out |

- **Where it is asked.** The question goes to every link: the SSH tunnels first, the relays right
  after without waiting for their answers (a relay link the tunnel leaves out gets nothing), and
  every device that takes it shows it until it is answered. A yes or no is a `permission` whose
  window is `other` (approve and deny); choices are a `question` with one question and its options,
  decidable on every link. On a terminal (standard input and
  standard error are one) it is asked there too:
  `[y/N]` (Enter is no) or the numbered choices (type the number or the name); a script in the
  background is never stopped for it. The first answer from anywhere counts. When no device takes
  the question, the terminal alone asks. A device that connects while it waits (the app opened
  again) gets it at once, and hears its end too, also from the background child below.
- **Every card closes.** When it ends, every link that got the question hears how
  (`resolved`, SimpleTerm `if/ssh-tunnel-wait#resolved` and `if/relay-wait-ends`): `applied` on
  the device whose answer counted, `other` on the others, `terminal` for an answer typed on the
  terminal, `gone` when it was interrupted, ran out of time or lost its shell. A program killed
  outright (`SIGKILL`, `taskkill /F`) leaves a background child, started with the question, that
  sends `gone` for it: it reads a pipe that the system closes with the program.
- **Text.** The question (500 characters at most), the title and the choices become one line each:
  runs of white space become one space, control and bidirectional formatting characters and invalid
  UTF-8 go. A question that starts with `-` goes after `--`: `simpleterm ask -- "-2 tests failed. Go on?"`.
- The log names what happened (`ask permission links=2 waiting=2`, `ask applied allow`,
  `ask timeout`), never the question.

## Other commands

| Command | What it does |
|---|---|
| `simpleterm-hook doctor [--json] [--send-test [--to <link>[,<link>]]]` | says why no alert arrives: the program, every link (it asks each whether it takes this server), how each agent is connected, the usage asks, the terminal tab; it warns of a tmux package that can abort its server on a pane read (`tmux`, `el10_capture_pane_crash`, below). `--send-test` also sends a test alert, to every device or, with `--to`, only to the links whose id begins so (at least 8 characters; the app checks its own device this way) |
| `simpleterm-hook setup [--json] [--if-on]` | connects every coding agent of this host ([What setup does](#what-setup-does)); `--if-on`: only where SimpleTerm is on already |
| `simpleterm-hook status [--json]` | how each agent is connected; asks Codex itself whether it runs our hooks |
| `simpleterm-hook remove [--json]` | takes SimpleTerm out of every agent |
| `simpleterm-hook setup\|remove --agent <name> [--json]` | the same for one agent (`claude-code`, `codex`, …), where SimpleTerm is on; the others stay as they are |
| `simpleterm-hook usage read [--json] [--agent <name>]` | the limits known on this host and the context of the open sessions; asks nobody |
| `simpleterm-hook usage ask --agent <claude\|codex\|agy>` | asks the agent now, under the same conditions as at a turn's end |
| `simpleterm-hook usage vendor --agent <claude\|codex\|grok\|agy>` | asks the vendor's usage address with the agent's sign-in on this host (agy: asks agy) |
| `simpleterm-hook self-update [--check\|--rollback]` | installs the newest release, only tells, or goes back to the version before |
| `simpleterm-hook image preview [--max <px>] [<file>]` | a smaller copy of an image file, made in memory: what the app shows of a picture before the file itself ([below](#image-preview)) |
| `simpleterm-hook version [--json]` | the version; `--json` also lists the caps of the admin commands |
| `simpleterm-hook state`, `setup`, `link put\|set\|rm`, `conf set`, `alerts set` | what the app reads and changes under `~/.simpleterm`, in JSON: [Admin commands](#admin-commands) |
| `simpleterm-hook ctl <command> --agent opencode --b64 <request>` | lets the app drive OpenCode's background service for a session: see [OpenCode control](#opencode-control-ctl) |

## Admin commands

The SimpleTerm app reads and changes everything it keeps under `~/.simpleterm` through these commands, over one
SSH exec channel, so a server needs no SFTP for agent alerts (SimpleTerm issue AhMunGa/simple-term#1782). Each
command that changes a file reads **one JSON object on standard input**: a link's `secret`, `enc` and `mac` never go
on a command line, where `ps` and `/proc/<pid>/cmdline` show them. Each prints **one JSON object on standard
output**, `{"v":1,"ok":true,...}`, or `{"v":1,"ok":false,"error":"<code>",...}` with exit code 1; wrong arguments
exit 2 with the usage on standard error and nothing on standard output. No answer, and no log line, holds a secret,
a label or a device name. An app asks `version --json` first and uses a command only when `caps` names it, never
by comparing versions:

```
$ simpleterm-hook version --json
{"v":1,"version":"0.21.3","caps":["admin-v1","state","agents","agent-switch","link","conf","alerts"]}
```

| Cap | Commands |
|---|---|
| `admin-v1` | the frame above |
| `state` | `state [--json]` |
| `agents` | `setup`, `status`, `remove`, each with `--json`; `agents` and `setup` in `state` |
| `agent-switch` | `setup` and `remove` with `--agent <name>` |
| `link` | `link put`, `link set`, `link rm` |
| `conf` | `conf set` |
| `alerts` | `alerts set` |

| Command | Standard input | Answer (besides `v`, `ok`) |
|---|---|---|
| `state` | none | `version`, `caps`, `os`; `binary`: the version `~/.simpleterm/bin/simpleterm-hook` runs (`""`: none); `dir`, `private`: `~/.simpleterm` is there, the user's alone; `setup`: `{"on":true}`, or `false` after `remove`, no `on` when nobody was asked here; `agents` (below), by reads alone; `conf`, `alerts`: a file each (below); `values`: each key of `agent-hook.conf` that has a line, the value as read (`""`: an empty value; a byte that is not UTF-8 comes as U+FFFD, `conf` has the bytes); `settings`: `agent-hook.conf` as the hooks take it; `links`: `[{"id","state":"ok\|revoked\|invalid","why","kind":"relay\|tunnel","tunnelRouting","relay","symlink","private"}]`; `bells`: the sessions that may alert (as in a state), 64 at most; `live`: the sessions known to live here, 64 at most, each `"<agent> <session> <waiting, running, idle or -> <terminal, ssh or -> <marker or ->"`: what it does now, with `+` and for how many seconds where that is known (`waiting`: a request stands at its window, also one no device was there to hear of; `-`: no more than its record says), where it began outside a tab of the app and a multiplexer, and where it runs. Nothing that was said in them, and none that has ended |
| `setup` | none | `version`, `on`, `agents` (below). Makes `~/.simpleterm` (700, an existing one too) and `session-alerts` (`v=1` alone) when there is none, remembers in `~/.simpleterm/setup.json` that SimpleTerm is on here and what it put where, and puts our files into each agent. An agent it could not connect is in `agents` with its `why`, and the exit status is 1; `ok` is `true`, for the run was done. `--if-on`: unless it is on already, it changes nothing and makes no file or folder |
| `status` | none | the same, changing nothing; it starts Codex's, Claude Code's and OpenCode's commands |
| `remove` | none | the same, after taking our files out of every agent and remembering that SimpleTerm is off here: a hook that an agent still runs does nothing from then on. `~/.simpleterm`, the program and the links stay, and in Codex's `config.toml` its own record of the approvals |
| `link put` | `{"linkId":"<32 hex>","conf":"<the file's text>"}` | `linkId`. Writes `links/<linkId>.conf` (600; `links` 700, made with `~/.simpleterm` when needed) and reads it back. The text must be a link file the hooks read, for that `linkId`: LF line ends and a final one, UTF-8, at most 4096 bytes and 512 per line |
| `link set` | `{"linkId","tunnelRouting":true\|false}` | `linkId`, `changed`. The line the app changes after writing a link: whether the device takes the tunnel's route. It goes wherever it was and comes last, `tunnel_routing=1` (none for `false`). The file is 600 |
| `link rm` | `{"linkId"}` or `{"linkIds":[...]}` (64 at most) | `removed`, `absent`: ids. Every id is checked before one file goes |
| `conf set` | `{"set":{"<key>":"<value>",...}}`: a value as the app writes it, `null` or `""` for the default | `changed`, `file`, `values`, `settings`. Changes keys of `agent-hook.conf` (below) |
| `alerts set` | `{"agents":["<agent>",...],"set":[{"agent","sid","marker","level","at","chosen"},...],"wrote":[{"agent","sid","marker"},...]}`, at least one of them (32 agents, 16 sessions at most) | `changed`, `file`, `bells` (as in a state). The app's write of `session-alerts` (SimpleTerm `if/session-alerts-file#writing-app`): the agent lines that are missing, the level of each session with its pane's and sid's other lines removed (`at` defaults to now; a `marker` of `-` leaves the one the line has; `chosen`: when the user picked it or turned it off, in seconds by the app's clock; a line of the session that was chosen later stays). The level `default` removes the session's lines. `wrote`: the sessions the user wrote to in the app just now, by a way that no hook can tell from a script's; nothing is written in the file for them. The relays hear of a change at once |

A file in an answer is `{"exists","symlink","error","size","mode","data","cut"}`: its bytes in base64 (at most the
file's limit; `cut`: it is longer), so a comment in another code page (CP949, say) and Windows line ends come back as
they are.

**`conf set`.** The program changes `agent-hook.conf` itself, on the file as it is under the lock below, so
the app sends only the keys it changes and never the file's bytes. Each key is one of
[Configuration](#configuration), its value what the app
writes: `usage` `0` or `1`, a word key `on` or `off`, seconds without leading zeros within the app's range
(the six `_wait` keys 0-540, the others 0-86400). `poll_wait` is no
key since 0.19.0 and `bg_done_after` none since 0.21.1 (`invalid-key`): a line of them stays as any line the hooks do not read.
The keys change one after another in the order of the program's key table (`usage`, `usage_ask`,
`claude_wait`, `codex_wait`, `opencode_wait`, `agy_wait`, `grok_wait`, `copilot_wait`, `codex_goal_check`, `done_delay`, `ask_delay`, `relay_cooldown`), all or none, as the app's rules say
(SimpleTerm `if/hook-conf-file#writing`, its write vectors W1-W26 in
[tests/fixtures/conf/write-vectors.json](tests/fixtures/conf/write-vectors.json)): a key's first line in
the first 4096 bytes (the part the hooks read) becomes `key=value` with an LF, a comment on it moving to a
line above; a key with no line gets one at the end when that stays within those bytes, else at the start
(after a UTF-8 BOM). `null` removes the key's lines there, their comments staying, or writes its default when
removing would move another key's line into or out of those bytes. Every other byte stays: other lines'
CRLF, comments in another code page, keys it does not know, a missing final line end. A change that would
move another key's line, or a reset of `done_delay` (no default to write) that would, is refused (`window`), and so is a file over 65536 bytes, before or after (`too-large`); a change of nothing
writes nothing (`changed`: `false`).

**`agents`.** One item for each agent of this host: `{"agent","state","why","daemon_off","bin"}`. `agent`: `claude-code`,
`codex`, `antigravity`, `grok-build`, `opencode` or `copilot-cli`. `state`: `on` (all of ours is there as this program has
it, and Codex runs it), `half` (some of it, or another form of it: `setup` mends that), `missing`, `off` (the user turned
our hooks, or all hooks, off in the agent: `setup` writes nothing there and asks the agent nothing, and it is no failure) or
`unknown` (its files could not be read). With `on`, `why` is absent or `partly-off` (some of our hooks are turned off in
Codex or Grok Build). With `off` it is absent, or `taken-out`: all of ours was there and the user took it out of the agent,
there or with `remove --agent`; `setup --if-on` leaves it so, and `setup` puts it back. A hook that such an agent still
runs in a session open since before does nothing. With the others it is what keeps the agent from `on`: `incomplete`, `not-approved` (Codex does not run our hooks),
`no-command` (its command was not found, also not by the user's own shell), `command-failed`,
`not-ours` (something of the user's is at our path or has our name: it is left alone), `old-plugin`, a word of **Errors** (`permission`, `no-space`,
`read-only`, `symlink`, `not-a-file`, `not-own`). An agent with more than one folder on record is `on` when it is in each.
`setup` and `remove` do every agent they can and exit 1 when one is left; a run that broke off is mended by the next,
and of two at once the second waits. New files are written before old ones go.

**Files.** Every write is a new file in the same folder, synced, given its mode and renamed over the old one, so a
hook reads the file before or after it, never a part. A file that is there keeps its mode (`session-alerts` and link
files are always 600); a new one is 600. A symbolic link at `agent-hook.conf` or `session-alerts` (a
dotfiles checkout) is followed: the file it names is written and the link stays; a link to nothing, a
folder or another user's file is refused (`dangling`, `not-a-file`, `not-own`). A link file and the `links`
folder are never written through a symbolic link (`symlink`). `conf set`, `alerts set` and `setup`
take `~/.simpleterm/run/write.lock` while they read, change and rename, and so does a hook that rewrites
`session-alerts`, so neither loses the other's change; a hook waits 0.3 s for it at most. Only `setup` and `link put`
make `~/.simpleterm`; the others answer `not-set-up` without it. On Windows a rename is `MoveFileEx` with
`MOVEFILE_REPLACE_EXISTING`, tried again for half a second while another process has the file open, and no mode is
set: the new file takes the access list of its folder, the user's profile, as everything under `~/.simpleterm` does
(no `icacls` is run).

**Errors.** `bad-json` (no JSON object), `bad-request` (`field` names what is missing or wrong), `too-large`,
`invalid-key`, `invalid-value` and `window` (`conf set`; `key` names the key),
`invalid-linkId` (not 32 lowercase hex characters: never a path), `invalid-conf` (`why`: `too-large`,
`encoding`, `final-lf`, `line`, `version`, `fields`, `relay`, `link`), `invalid-sid`, `invalid-marker`, `invalid-level`, `invalid-chosen`, `invalid-set` (`alerts set`), `later-format` (`session-alerts` of a
later `v=`), `not-set-up`, `no-home`, `absent`, `not-a-link`, `symlink`, `dangling`, `not-a-file`, `not-own`, `busy` (the lock was held for
2 s), `verify-failed` (the file did not read back as written) and `io` (`detail`: `permission`, `no-space`
(the disk or your quota is full), `read-only`, `not-found`, `exists` or `failed`). `path` names a file under `~`.

## OpenCode control (`ctl`)

OpenCode runs every session of a user in one background service on `127.0.0.1`, which keeps
the session's pending input (its inbox) and its permission requests and question forms. The TUI is a view of it.
`ctl` lets the SimpleTerm app use that service for the session it shows, in a plain tab, tmux, herdr or Zellij alike:
send a prompt to steer or to queue, list the queue, drop an item, switch it between steer and queue, stop the
turn, answer a permission request or a question form, and switch the session's model. The TUI shows each change
at once.

- One call does one thing and ends; `watch` prints the session's state as JSON lines and ends when the app closes
  its channel (or after 30 minutes, when the app opens another). There is no service of SimpleTerm's own.
- The request comes as base64url JSON in `--b64`, so no text reaches the login shell's command line. One JSON
  line answers. Exit 3 (`"reason"`: `no_service`, `disabled`, `not_local`, `unsafe_file`, `unreachable`,
  `auth`, `schema`, `session`, `agent`) means there is no such control here: the app goes on through the
  terminal as before. Exit 4 means the service refused (`gone`: answered or delivered already; `conflict`;
  `invalid`). Once the service may have taken a write (an answer it cannot read, a connection cut after
  the request), the answer is exit 1, never 3, so the app does not type the same text as well.
- The service's password is read from `~/.local/state/opencode/service.json` (`XDG_STATE_HOME`), which must be a
  file of yours that others cannot read, and is sent only to the loopback address that file names, never
  through a proxy and never after a redirect. It is not printed, logged or passed on.
- A `--standalone` TUI runs its session in a private server, but the session is in the same database, so the
  service would find it too. Each hook run notes which OpenCode process it came from
  (`~/.simpleterm/run/ocsrv.<session>`), and `ctl` leaves a session to the terminal while another live process has it.
- The service is driven only when its API document lists every operation `ctl` uses, whatever its version; an answer of another shape also ends in exit 3.
- `model-list` gives the enabled models of the session's folder with only their id, provider, name, variants and
  status (never a model's settings, such as its API key, nor its headers or body), and the session's own model;
  `model-set` switches it. Both need `model.list` and `session.switchModel` in the API document, and `probe` names
  `model` in its `caps` when they are there.


## Image preview

`simpleterm-hook image preview` is how the SimpleTerm app shows a picture on this host over a slow link: a copy of
about 20 KB (512 pixels) for a chat's thumbnail and about 150 KB (1600 pixels) for its viewer, instead of a screenshot
of several MB. It reads the file, decodes it, turns it upright by its EXIF orientation, makes it smaller and encodes it
again, all in memory: nothing is written, nothing keeps running, and only pixels go out (no EXIF, GPS, ICC profile or
text of the file). PNG, JPEG and the first frame of a GIF; a file whose header names more than 50 million pixels, or
pixels that take more than 200 MB decoded (a 16-bit PNG takes 8 bytes a pixel, a progressive JPEG up to 15), is not
decoded. The pictures are JPEG, or PNG when they have transparent parts. The app reads the file itself when it
needs it whole (zoomed in, saved) and on a host without this command.

With a file, the picture goes to standard output (exit 1 and why on standard error when there is none). Without one,
the requests come on standard input, so no file name goes through a shell's words (Windows' cmd and PowerShell
included), and the answer is framed:

```
request lines (UTF-8, at most 64 of at most 4,096 bytes):  <max> <size> <mtime> <path>
answer:  stp1 <n>
         <k> ok <type> <bytes> <width> <height> <src-width> <src-height> <size> <mtime>   then <bytes> bytes
         <k> same | <k> missing | denied | notfile | big | format | bad | error
         stp1 end
```

`<max>` is the long side (0: `--max`, default 1600); `<size> <mtime>` are those of an earlier answer for the file
(`0 0` for none): when the file still has them, the answer is `same` and nothing is decoded. A path may start with
`~/`. Each request gets one line, in order; `<size>` and `<mtime>` (Unix nanoseconds) are the file's.

## Watching a repository

`simpleterm-hook watch` is how the app's Git screen knows at once that a repository changed, whoever changed it: a
command in another tab, an agent, another device. The app runs it on an SSH channel of its own while that screen is in
view, and then no longer asks `git status` at intervals. It writes nothing, neither into the repository nor elsewhere,
and takes no lock.

```
input:   {"v":1,"root":"<the work tree's top folder>"}     (empty lines before it are skipped)
         then any line that is not empty, each time the app looks at the repository
answer:  {"v":1,"type":"ready","hears":"all"}              or "some", with "why": "files" | "limit"
         {"v":1,"type":"changed"}
         {"v":1,"type":"seen"}                              what the app looks at now may hold changes it was not told of
         {"v":1,"type":"end","why":"..."}                  files, repository, no-git, gone, limit, system, lease, request
```

- **One line until the app looks.** After `changed` it says nothing more until the app's next line, however much goes
  on, so an agent that writes a hundred files wakes the phone once. A change is told about 50 ms after the last of its
  files, 300 ms after the first at the latest, but not in the middle of a git command that holds the index lock (a
  switch over thousands of files): then at its end, or after 30 seconds.
- **`seen`** answers a look the app began by itself, when something had changed, and comes when a change waits for the
  end of a git command. A look that finds a change without either
  line shows the app that this file system does not tell, and it goes back to its intervals.
- **What it listens to.** The work tree without what git ignores, submodules (links in a repository's list of them are
  not followed), and in the git folder what the screen shows: `HEAD`, the index, refs, stashes, worktrees, the
  configuration, a merge or a rebase that began. git itself says what is ignored (`git check-ignore`, and
  `git ls-files` for files it tracks although a rule ignores them), with the settings of a repository that could start
  a program turned off.
- **How.** inotify on Linux, [FSEvents](internal/fsevents/doc.go) on macOS (on a Mac with an Intel processor this part
  is built, but has not been run; a very busy Mac may tell of a change some seconds late), `ReadDirectoryChangesW` on
  Windows. Not on the BSDs: `end`, `system`.
- **It is in nobody's way.** Windows lets nobody rename or move a folder while one below it is open, and a folder that is
  listened to is. So the program asks Windows to be told of such a wish first (an opportunistic lock), lets go within a
  few milliseconds, and listens again when the folder is still there; else it ends with `gone`. On a disk that has no
  such locks (a network drive, FAT) it does not listen: `end`, `files`. (`system` and `no-git` are true of the whole
  machine: the app then opens no other watch on that connection.)
- **Another repository in the work tree** is what the index says of it: a submodule when it is tracked as one, whether
  `.gitmodules` names it or not, an ordinary folder when files in it are tracked, and otherwise one untracked entry
  whose content is no news. That changes with `git add`, or when its `.git` goes.
- **`some`** tells the app to look at its intervals as well. `files`: the folder is on a file system that does not tell
  of every change, such as NFS, SMB, sshfs, WSL's `/mnt` or a folder shared into a container; only local ones known to
  tell count. `limit` (Linux): a watch is needed for each folder, and the user's limit
  (`fs.inotify.max_user_watches`) is there for their editors too. All runs of the program together take a quarter of it,
  20,000 at most, and never more than half of what is free; over that, only the git folder is listened to. They count one
  another before they take more, so several that begin at once are never over it: the ones that began last give way. One
  that gave way looks for room again when the app looks, once a minute at most. With more than 100 submodules it is the
  same, on every system.
- **A file that changes again and again**, such as a log that is not ignored, is already in the app's list: it is told of
  after 1, 2, 4 … 30 seconds while that goes on, and its last state when nothing was written for 1.5 seconds (longer
  for one written every few seconds). Another file, or a change in the git folder, is told at once meanwhile.
- **What it costs.** It reads what the system gathered 40 times a second at most, however many files are written, asks
  git only about names it has not seen, and rests ten times as long as a question took that led to nothing.
- **It ends** when its input does, as the app leaves the screen or the connection closes, and after 15 minutes without a
  line of the app's: a connection that is lost without a word stays open on the server for hours. A call to a network
  disk that is gone may never return; it ends 5 seconds later all the same. An update of the program does not end it; the
  next watch is the new one.

## What a Windows server listens on and does

`simpleterm-hook host ports` and `simpleterm-hook host stats` answer the app's Ports and Monitor tools on a Windows
server, once each time the app asks. The app would start PowerShell for each answer otherwise, which takes one to two
seconds of a processor every five or six seconds while such a tool shows. They read only, start no other program and
need no administrator. On another system they end with 1 and print nothing: the app reads those with their own tools.

```
ports   ===SIMPLETERM_PORTS_WINDOWS===
        L <address> <port> <process id> <program>          a socket that listens
stats   ===SIMPLETERM_WIN_OS===                            caption, version, total_kb, free_kb, uptime_s
        ===SIMPLETERM_WIN_DISK===                          disk <drive> <bytes> <free bytes> <label>, fixed drives
        ===SIMPLETERM_WIN_CPU===                           cpu <group>,<number> <idle> <clock>, both in 100 ns; and _Total
        ===SIMPLETERM_WIN_MEM===                           available, modified, standby (bytes); swap_total_mb, swap_used_mb
```

The lines are those of the app's own scripts. A name that may hold anything (a program, a drive's label, the system's
caption) is Base64 of its UTF-8, and missing where there is none; a line whose value the system does not tell is left out.

## Context and rate limits

The hooks report how much of the context window is used and, where the agent gives it, the
rate limits. Only changes are sent, and only while SimpleTerm is connected: on Claude Code's
terminal and through the SSH tunnel. The relay gets none, because it would show every update as a
notification.

| Agent | Context | Window | Limits | From |
|---|---|---|---|---|
| Claude Code | last response's input + cache tokens, or the compaction's result; where it compacts by itself (`compact`, [below](#what-fills-claude-codes-context)) | what Claude Code names at a tool's and a turn's end (`context_window`), kept for the session until a model switch; before the first one `CLAUDE_CODE_MAX_CONTEXT_TOKENS`, `CLAUDE_CODE_DISABLE_1M_CONTEXT`, the `[1m]` model at session start, else guessed from the model (marked `est`; a guess below the context in use becomes 1M) | 5-hour, 7-day and per-model; `reached` when a turn fails on a rate limit | the session transcript (only its last 2 MiB, only the `usage` keys); the limits by [asking Claude Code](#asking-the-agent-for-its-limits) |
| Codex | the last request's tokens (`baseline` 12000, as the Codex TUI counts) | from Codex | primary/secondary windows of each limit id, plan | the session rollout file (with its record's time) and [asking Codex](#asking-the-agent-for-its-limits) |
| GitHub Copilot CLI | none | none | premium requests, chat and completions (items with a quota; 100 less the remaining percentage, monthly) | the session's `events.jsonl` (the newest model call) and Copilot's `copilot-user-cache.json` (the quota numbers only) |
| Antigravity CLI | none | none | the windows `agy usage` shows | [asking agy](#asking-the-agent-for-its-limits) |
| Grok Build | none | none | none; the session's tokens | the session's `usage.json` (under `agent-host/sessions/`) |
| OpenCode | none | none | none | |

Every window carries where it came from (`src`: `ask`, `file`, `vendor`) and when it was checked (`at`),
so the app shows "checked 3 minutes ago" and a late, older value does not replace a newer one.

**The cache.** The last limits of each account are kept in
`~/.simpleterm/run/usage-cache/<agent>.<hash of its settings folder>.json` (folder 700, files 600): the
windows, the plan's name, how the last try failed and the agent's version. No token, e-mail address or
account id is in it. `usage read` gives the cache in one answer, so a device that connects later sees
the values at once.

To send no context or limits at all, set `usage=0` in `~/.simpleterm/agent-hook.conf`.

### What fills Claude Code's context

How much of the context is tool results, messages, memory files, MCP servers or skills, and where Claude Code compacts by
itself, is known inside Claude Code alone and told to no hook. So our plugin has a module that runs in it
(`plugins/claude/hooks/register.js`): after each turn it asks Claude Code for the estimate that `/context` shows
(`$.session.usage({ breakdown: 'summary' })`, counted on this host, with no request to a model) and writes
`~/.simpleterm/run/context.claude.<session>.json` (600), which the app reads over SSH when it shows the session. That
takes 10 to 40 ms once the turn's answer is there (measured, 2.1.358).

- **Names and sizes alone**: each part's tokens, and by name the tools, servers, memory files (their paths), skills and
  sub-agents in it, the largest 500 of each. It reads no message, no tool's input and no output, and writes none.
- **`at`** is when it was measured, in milliseconds since 1970 by this host's clock. A compaction measures nothing: until the
  next turn has ended the file is the one from before it, as its `at` tells.
- **The session's own**: a sub-agent's turn changes nothing in it. A worker (`SIMPLETERM_SUBAGENT=1`,
  `SIMPLETERM_TEAM`) writes none.
- **Whole or not at all**: a new file beside it takes its place in one step. Where `~/.simpleterm/run` is not there, nothing
  is made. A file goes a day after it was last written, as the others there do.
- **`compact`** in a context report comes from it, so it is told from a session's second turn on: the tokens at which
  Claude Code compacts, or `false` where you turned that off. After a model switch or a resume it is left out until the
  next turn has ended.
- `usage=0` does not stop it: it sends nothing. `disableAllHooks` in Claude Code's settings, or turning the plugin off
  in `/plugin`, does.

### Asking the agent for its limits

Claude Code and Antigravity CLI give their limits to no hook, so at the end of a turn the hook asks the
agent itself. Codex writes its limits to its rollout file, which the hook reads after every turn, and
the hook asks Codex as well (all its limit ids, also between requests).

**When.** After a turn ends; and for Claude Code and Antigravity also at a session's other hooks (Claude
Code: its start, a prompt, a tool's end at most every 20 seconds; Antigravity: before each model call) when
what the server knows of that account would show nothing: no answer yet, `login_locked`, or every window
past its reset. Such an ask is not made from a session the macOS login keychain is shut to (an SSH login:
checked at most every 5 minutes), where Claude Code would answer as signed out. A healthy account costs those
hooks one read of a small file. Every ask, and only:

- while the SimpleTerm app is connected (an SSH tunnel took the last event within 10 minutes), or within
  24 hours after SimpleTerm last looked at this server's usage (`~/.simpleterm/run/usage.active`);
- once per 5 minutes per agent and settings folder (`CLAUDE_CONFIG_DIR`, `CODEX_HOME`), also when several
  sessions end a turn at once;
- while asks of that agent version are not stopped (below). Every version and system is asked;
- while the agent is not about to refresh its sign-in (below).

The answer is kept on the server in `~/.simpleterm` (the cache above) and, while the app is connected,
goes to it through the SSH tunnel. It never goes to the relay.

**How.** The ask runs in the background (the turn's hook does not wait), 60 seconds at most, in the empty
folder `~/.simpleterm/probe`, with `SIMPLETERM_PROBE=1` (a hook that the ask runs does nothing) and in a
process group of its own. Three seconds after the answer (or the 60 seconds) whatever is left of the
group is ended, on Windows the agent's process tree. It runs the agent's executable on `PATH`, links
followed to the end. The version comes from the path of a native install, else from `--version`, kept in
`~/.simpleterm/run/ver.<agent>` and measured again (no ask that turn) when the executable changes.

| Agent | What it runs | What comes back |
|---|---|---|
| Claude Code | `claude -p --input-format stream-json --output-format stream-json --verbose --safe-mode --strict-mcp-config --no-session-persistence --include-hook-events` with one `get_usage` control request | 5-hour, 7-day and per-model 7-day windows, plan |
| Codex | `codex app-server`: `initialize`, `account/read`, `account/rateLimits/read` | each limit id's primary and secondary window, plan |
| Antigravity CLI | `agy usage --json`, with the commands that open a browser replaced by ones that fail | the 5-hour and weekly window of each model group |

**Tokens.** The versions measured made no model request in an ask: Claude Code 2.1.316 and 2.1.317 (22
asks) and Codex 0.165.0 (11 asks) on macOS against a local mock API, and Antigravity CLI 1.5.27 on macOS
with a real sign-in, asked by the hook at the end of a real turn (0 turns, 0 tokens, no model request in
its own log, no hook started). Other
versions and systems are asked as well, taken to work the same way but not measured. What stops a
version (an `unknown` one too):

- Claude Code and Antigravity say in their answer what the ask's own session spent. If it shows any
  spend or turn, or Claude Code's ask ran a hook, that version is not asked again (it is added to
  `~/.simpleterm/run/ask.<agent>.off`, one version a line). Codex's answer has no such numbers.
- All three: after 3 failed asks in a row of the same version (no answer, an unknown one, or none in 60
  seconds) that version stops the same way. An answer clears the count
  (`~/.simpleterm/run/ask.<agent>.fail`); a sign-in result (below) does not change it.

**What the agents themselves do.** The plugin writes no agent file; the agents, when asked, do:

- Claude Code requests its usage (`GET /api/oauth/usage`, about 10 small account requests with a
  subscriber sign-in), keeps it in its state file `~/.claude.json` (`cachedUsageUtilization`) and may make a
  backup of that file next to it.
- Codex starts its app server (measured with 0.165.0 in an empty `CODEX_HOME`): it requests its usage
  (`/wham/usage`), creates or updates its own databases, `installation_id`, built-in skills
  (`skills/.system`) and a temporary file in `~/.codex`, and syncs its plugin list over the network (`git`
  to `github.com/openai/plugins`, and the ChatGPT plugin endpoints when signed in). `config.toml` and
  `auth.json` were left as they were. Not checked: whether the ChatGPT backend accepts the client name
  `simpleterm` it sees.
- Antigravity CLI requests its account and model data and writes caches and a log in
  `~/.gemini/antigravity-cli/`.

**Sign-in refresh.** An agent asked while its sign-in is about to expire refreshes it in the ask. The
server replaces the refresh token on each refresh, so an ask ended after that and before the agent saved
the new one would sign every session of that agent out. So the hook does not ask Claude Code or Codex
when the credentials file says a refresh is due. Nothing is counted then, and a later turn asks once the
agent has refreshed.

- Claude Code: `claudeAiOauth.expiresAt` less than 10 minutes ahead. With no such file (its sign-in is in
  the macOS keychain) or no such value it is asked anyway: the 60 seconds are longer than its own refresh
  timeout (measured with 2.1.325).
- Codex: the access token's `exp` less than 10 minutes ahead; when `exp` cannot be read, a `last_refresh`
  more than 7 days old or unknown. An API key sign-in is always asked. With no `auth.json`
  (`cli_auth_credentials_store` other than `file`), or one that is not whole JSON or is larger than 64 KiB,
  it is not asked: Codex refreshes at start-up and answers before it saved the refresh (measured with
  0.167.0).

Only those values are read from the file (and whether Codex's `OPENAI_API_KEY` is set), and they are not
logged.

**After a failed sign-in** (`auth`), or when the account has no plan limits (`not-subscriber`: no sign-in, an
API key, a gateway), the app gets that answer once, and the agent is not asked again until its credentials
file is newer than that answer (Antigravity: for an hour, or until its token file is newer). A Claude Code
that keeps its sign-in in the macOS keychain has no such file: delete `~/.simpleterm/run/ask.claude.*.auth`
to have it asked again. A keychain that is locked to the SSH session is `login_locked`; the next hook of an
agent that runs on the Mac's own screen asks again (above), within 5 minutes.

**To turn asking off**, set `usage_ask=off` (or `0`, `no`, `false`, in any case) in
`~/.simpleterm/agent-hook.conf`. Codex's limits still come from its rollout. To have a stopped version asked again, delete its line from
`~/.simpleterm/run/ask.<agent>.off` (and `ask.<agent>.fail` if it names that version).

### Asking the vendor

`simpleterm-hook usage vendor` runs only when you or the app start it, never from a hook. It reads the
sign-in the agent keeps on this server (Claude Code: its keychain item or `.credentials.json`; Codex and
Grok Build: `auth.json`), sends it once to that vendor's own usage address and nowhere else, follows no
redirect, and keeps only the windows and the plan. It refreshes no sign-in: an expired one is
`token_expired`. A value younger than 5 minutes is not asked for again, the vendor's `Retry-After` is kept,
and a sign-in the vendor refused is not sent a second time.

## Configuration

`~/.simpleterm/agent-hook.conf`, all optional:

```
claude_wait=540   # seconds a request of Claude Code can be answered from a device, at most 540; 0: only an alert
codex_wait=60     # the same for Codex, whose prompt shows in the terminal only after it
opencode_wait=540 # the same for OpenCode
agy_wait=540      # the same for Antigravity CLI
grok_wait=540     # the same for Grok Build
copilot_wait=540  # the same for Copilot CLI
usage=1           # 0: send no context or rate limits
usage_ask=on      # off: never ask an agent for its limits
codex_goal_check=5 # seconds to wait for a Codex /goal's next turn before sending done
done_delay=3      # seconds a done waits for a newer event of the session (another Stop hook); 0: at once, but for a turn whose blocked command Claude Code asks about next (default 3 on Claude Code and Grok Build, 0 on the others)
ask_delay=2       # seconds a Claude Code question from PreToolUse waits for its PermissionRequest (the answerable one)
relay_cooldown=45 # seconds a session's done (one that asks nothing) or error stays off the relays after one went there; 0: off
```

One long poll for a decision is 25 seconds, the most a tunnel holds one, so a decision
reaches the hook at once and a wait costs the fewest requests; since 0.19.0 a `poll_wait` line is not
read.

The first line of a key decides. Blanks around the line and the `=`, Windows line ends, a comment
from `#`, quotes around a value (`usage_ask = "off"  # never`) and a UTF-8 BOM at the start of the
file are allowed; numbers are read as decimal (`0090` is 90). The same keys can also be changed in the SimpleTerm app, in a server's
agent alert settings: the app has the program write the line of the key you change (removing it to go
back to the default) and leaves the rest of the file as it is ([`conf set`](#admin-commands)).

## Privacy

- Without a SimpleTerm link file nothing is sent over the network.
- Each alert is encrypted on the server (AES-256-CBC + HMAC-SHA256) with keys that only this
  server's link file and your device hold. The relay sees the event type and ciphertext, not the text, and of your
  answer whether it allows or denies (what else you say with it is encrypted too).
- The encrypted alert holds the agent name, the host label you gave in the app, the last folder
  name of the working directory, and a message of at most 200 characters: the command
  or file path for a permission request (its start and its end), the question, or the start of the agent's last reply
  (OpenCode: the session title). The full tool input and the conversation are never sent.
- A context report holds only numbers: tokens used, window size, limit percentages, window lengths,
  reset times and the Codex plan name. To compute it the hook reads the end of the agent's
  transcript and takes the `usage` keys; it reads no message text.
- What fills Claude Code's context stays on the server, in `~/.simpleterm/run`: sizes, and the names of tools, MCP
  servers, memory files, skills and sub-agents ([above](#what-fills-claude-codes-context)). The app reads it over SSH.
- `simpleterm notify` sends the title and body you give it.
- Event format v2 (see above) also sends what an agent asks: the command, the file and its change,
  the URL, the MCP call's arguments, the questions, the plan, and the end of a turn's last message
  and background work. The SSH tunnel gets them whole (at most 32 KiB an event); the relay gets
  a summary, still encrypted end to end (a command of up to 1500 bytes, a longer one's start and
  end), and no file contents, diffs, MCP arguments or last message. The working folder's full path, the permission mode, the model and the settings folder go
  only to the tunnel.
- Usage asks: the answer (limits, plan and when they were checked; never an account id, an error text
  or a token) stays in `~/.simpleterm` and goes to the SSH tunnel only. `usage vendor` sends the agent's
  sign-in to that agent's vendor (see [Asking the vendor](#asking-the-vendor)).
- Session records stay on the server, in `~/.simpleterm/sessions` (folder 700, files 600); the app
  reads them over SFTP when you open its resume list.
- **Other processes** (from 0.8.0, to say which terminal tab an agent runs in): inside tmux,
  herdr and Zellij, and in Codex's daemon, the hook's own environment is that of another tab, so the hook
  looks at processes of your own user. It finds them by process id, parent, command name,
  arguments and terminal only (`/proc` on Linux, the kernel's process list on macOS, `ps` on the BSDs;
  `tmux list-clients` for the clients of
  the pane's session, their last key and the pane they have in front, `zellij action list-clients` for their
  number and pane; at a prompt `herdr pane get` for whether the pane is in front), one process at a time. The
  same names say what opened the terminal of a session in no multiplexer (`began`, above). From the
  environment of a tmux, herdr or Zellij client, or of
  the Codex screen a daemon hook belongs to, it takes one value, `LC_SIMPLETERM_TAB`. The system hands
  out a process's environment only as a whole; the hook picks that value and drops the rest at once
  (when two different values show, none is taken). Whether such a process runs inside a multiplexer is
  told from its ancestors' command names, not from its variables. Nothing it read is written to a
  file or a log, kept after the hook ends, or sent, except those markers (random values the app
  made) in `tab`. A process it cannot read (gone, another user's, a macOS system binary) is only
  counted, and a Codex screen it cannot read gives "unknown", never "not a SimpleTerm tab". The
  check for a container looks for `/.dockerenv`, `/run/.containerenv` and whether process 1 has a
  variable named `container`. Windows reads no other process's environment. To tell which agent
  runs the hook (another agent's shared host from 0.13.0; another agent's command or a run of one
  prompt, SimpleTerm issue #1590) and which multiplexer it runs in, it reads the command names and
  arguments of the hook's ancestors (up to the way into the machine, a multiplexer's server or the
  system's own processes), checks with a `stat` whether a JS runtime's script path with blanks names a
  file, and keeps nothing of them.
- A permission answer is signed by the device; the hook ignores an answer whose signature does not match.
- The hook keeps a 200-line log in `~/.simpleterm/agent-hook.log` with event types, the first
  8 characters of link IDs and HTTP results, never message text or host names.

## Security notes

- Keys and texts never appear on a command line or in an environment variable. The program encrypts, signs
  and sends itself. The app hands it a link file on standard input (`link put`), and no answer or log line
  holds a key; a link file is never written through a symbolic link ([Admin commands](#admin-commands)). What it hands its background process (the event's text and link file names, no keys)
  is a file in `~/.simpleterm/run` (mode 600, folder 700) that this process deletes first thing.
- Answer signatures are compared in constant time, and the hook accepts one answer per request.
- A tunnel (`127.0.0.1`) is never reached through a proxy.
- `ctl` sends OpenCode's service password only to the service's loopback address; it never prints it.
- A hook runs without any service: background work (a delayed `done`, a usage ask) is a child process
  with a time limit.
- `self-update` and the install scripts run a downloaded file only after its SHA-256 matched the
  release's `SHA256SUMS`. Both come from the same GitHub release over HTTPS; the files are not signed with a
  key of their own.

## Update

`~/.simpleterm/bin/simpleterm-hook self-update`, or the install command again. Hooks that are waiting keep running
the version they started with. The version before stays for `self-update --rollback`. The files in the agents'
folders name no version and only change when a release changes the hooks; `self-update` then puts the new ones
there.

## Uninstall

```sh
~/.simpleterm/bin/simpleterm-hook remove
rm -rf ~/.simpleterm
```

The first line takes SimpleTerm out of every agent. The second also deletes the program, the link files and the
state; revoke the link in the app. What the agents keep themselves stays: Codex the approvals in its
`config.toml` (`[hooks.state."simpleterm@simpleterm:…"]`), which count for nothing without the plugin. A clone that broke
off under `~/.codex/.tmp` is Codex's own too: it clears it at its next start.

## Windows

All six agents run the same program, `%USERPROFILE%\.simpleterm\bin\simpleterm-hook.exe`. No hook uses a
`.cmd` file.

| Agent | Runs its hooks with |
|---|---|
| Claude Code, Grok Build | Git Bash or PowerShell, whichever the agent picks |
| Codex | PowerShell: its `commandWindows` with `-NoProfile -Command` (PowerShell 7 when installed) |
| Antigravity CLI | `cmd.exe` |
| Copilot CLI | PowerShell |
| OpenCode | no shell |

The tests run every registered command in these shells on Windows. Measured inside the agents on Windows 10:
Claude Code 2.1.332 runs Git Bash (`bash.exe -c`), Codex 0.172.0 Windows PowerShell 5.1. Antigravity CLI over SSH
reads no sign-in from the Windows credential store: sign in once inside an SSH session (`agy`). Not on
Windows: which tab looks at a tmux, herdr or Zellij pane, and the watch on the Codex plan picker.

Answers from a device were measured with Antigravity CLI 1.6.6, Grok Build 2.0.31 and Copilot CLI 1.0.129 on Windows Server
2025 over its own OpenSSH, in a plain tab, psmux 3.4.0 (tmux), herdr 0.9.5, Zellij 0.46.2 and Orca 1.4.328. Grok Build and
Copilot CLI start each hook in a job object that ends with it; what the hook leaves to the background is therefore started
outside that job, under the shell above the agent. Before the hook tells Grok's pipe anything it looks at who serves it: the
process that Grok's own file names, run by your own user.

## Known limitations

- **Copilot CLI in a plain tab on macOS and Linux** takes answers in its terminal alone ([why](#how-an-answer-reaches-the-agent)):
  start it in tmux, herdr, Zellij or Orca to answer from a closed app. A prompt of several calls at once is answered in the
  terminal everywhere.
- **OpenCode 2.x questions are alerts** (its input forms are answered over its HTTP server, which a
  plugin cannot reach yet), and OpenCode's last message is not in a turn's end.
- **Claude Code MCP forms** are alerts without the server's name (the `Notification` has none).
- **tmux 3.3a-12.el10 to 3.3a-14.el10** (RHEL, AlmaLinux and Rocky Linux 10, `_0` and other updates of
  those releases too) can abort the whole tmux server, every session in it, on `capture-pane`, and
  `tmux -V` says only `tmux 3.3a` there. On Linux the plugin asks `rpm -q tmux` (2 seconds at most,
  once a process; nothing without `rpm`) and reads no tmux pane of such a build: the watch on Codex's
  plan picker is left out, and the session's next hook ends that alert instead. `simpleterm-hook
  doctor` warns of it. Upgrade tmux past 3.3a-14.el10 (`sudo dnf upgrade tmux`).
- **`simpleterm ask` in the SimpleTerm app**: the app titles a card with the host, so the title is
  only at the start of the notification's text, and in its request panel a yes or no says to answer
  in the terminal (the notification and the toast have approve and deny). A question with choices
  is answered from its notification or the panel.
- **Codex's daemon mode** (its default): hooks run in Codex's shared daemon with the environment of
  the terminal that started it, so `TMUX`/`STY`/`HERDR_*` (`mux`) may be another session's (the hook
  sends no `pane`, `msess` or `msock` from the daemon for that reason). From 0.8.0 the hook ties
  a daemon hook (the notify program too) to a Codex screen by arguments only: the one started as
  `codex resume <this session>`. Tied, `tab` is that screen's. With no such screen it is `c`
  `daemon` with the Codex screens as candidates; the only screen is not taken for the session's,
  because an event can come after the session's screen has gone (a turn that goes on in the
  daemon, the session's end half an hour later), when the only screen is another tab's. A hook
  under another app's `codex app-server` (Orca's, VS Code's or another IDE's: one with neither
  `--managed-daemon` nor Codex's default control socket `--listen unix://`) is `b` with `mux`
  `unknown`, whatever tab started the app (SimpleTerm issue #1603). Codex's daemon from a binary that predates `--managed-daemon`
  (it listens on `unix://`) is `c` `daemon` as before, not tied to a screen. A session record
  is made at a prompt or a session's start, whatever screen the session has; its `mux` is that of
  the tied screen, else of the only one, else `unknown`. A Codex
  session's end comes when the daemon closes the conversation (about 30 minutes after you quit or
  the SSH connection drops). `codex --no-daemon` runs hooks in the session itself; the app adds
  it to the Codex lines it types. Such a screen sends its own `pane`, `msess` and `msock`: the hook
  takes the nearest `codex` among its ancestors for a screen only when its first argument that is
  not an option is absent, `resume`, `fork` or a prompt of two words or more (the options of `codex
  --help` skipped with their values); `codex exec`, any other command, a single word, an option the
  hook does not know and Windows send none (SimpleTerm `if/hook-events-identification#identification`).
  `ps` joins the arguments with blanks, so a value with a blank comes split (`-c 'k=a b' exec foo`
  reads `-c k=a b exec foo`): a Codex command anywhere among the words left after the options
  makes it no screen, so a screen started with a prompt that holds one (`review`, the alias `a`)
  sends no pane; such a value can also hide a screen (`-c 'k=a b'` alone), and a later Codex
  command that takes words of its own could read as a prompt until the hook learns it.
  SimpleTerm `if/hook-tab-identity#shared-host`,
  `if/session-record#scope`, issue #447.
- **Sessions in another agent's shared host** (Claude Code's background sessions, Grok Build's
  leader, a Copilot CLI AHP host, Antigravity CLI's remote control) are `c` `daemon`: the hook
  does not bind them to the tab that shows them (a `claude attach`, a Grok TUI); the app places
  them by their session id. The hosts are told by the arguments they start with, as `ps` shows
  them, joined by blanks: a `claude` whose whole prompt is `daemon run`, or a `grok` whose
  whole prompt is `agent leader`, reads as a host too; a host started with an option and its value
  before its own arguments is not seen. SimpleTerm `if/hook-tab-identity#shared-host`, issue #1415.
- **Agents that other agents start, and runs of one prompt** (SimpleTerm issue #1590) are told by the
  arguments as `ps` shows them too: a prompt given on the command line that holds `-p` (or another
  such option of the agent) as a word of its own reads as a run of one prompt, whose requests are not
  sent; an agent that a program which is no agent started (a script, `make`, CI) is reported as
  usual, and so is one whose starting agent is more than 8 steps above it or cannot be read. An
  OpenCode 2.x `opencode run` runs in the background service, so it is told only with
  `--standalone`. An IDE or SDK session of an agent (no terminal) is not a run of one prompt. One that
  a program writes the prompts of (Claude Code with `--input-format stream-json`; not its own editor
  extension's nor a conversation of Orca's, which say so) has no record, as a script's many would push
  the others out. It alerts as any other: it may be an editor's.
- **The tab of an agent is not always known.** Inside screen, abduco and dtach the hook says only
  that it is inside a multiplexer; a tmux, herdr or Zellij client that runs inside another multiplexer is
  only counted; OpenCode 2.x is always `c` `daemon`; and after `su -`, `env -i` or in a shell the app's
  line could not reach, the marker is gone and the app falls back to its older rules. The clients
  of a tmux session group's other sessions are not counted. SimpleTerm `if/hook-tab-identity#cut-env`.
- **Background work that never ends and holds no port.** A watcher (`tsc --watch`, `tail -f`), a server in a
  container (`docker compose up`: Docker's own process holds the port), one that computes all the time and,
  on Windows, any server cannot be told from work the agent waits for: no `done` comes for that turn, and
  the badge stays `background` until the next one (a turn you type while it still runs is `done` at
  once).
- **A turn that ends with a question is a `done`.** Its `done` carries the question (the last
  message) and no `question` follows when Claude Code's `idle_prompt` comes 60 s later, so the
  alert does not change into "response needed". The lock-screen reply action that the old 60 s
  `question` push offered is gone for these turns: type the follow-up in the app or the terminal.
  The same holds at a `Stop` that lists only services or tasks that ran before your prompt (the
  `done` carries the question). Only where the agent still waits for work it started (not a server,
  not older than your prompt) the question is sent as a `question` (see above).
- **A question without its mark is not one.** No agent tells by a field that a turn ended with a question
  to you, so the mark at the end is the only sign. "Tell me which one you want." ends the turn as any
  other text; what an agent asks with its own tool (`AskUserQuestion`, `ask_user` and the like) is always told.
- **Scheduled turns before Claude Code sends `UserPromptSubmit` `source`.** 2.1.316 sends none;
  a turn started by a schedule is recognised by its prompt (equal to one of the last `Stop`'s
  `session_crons`) and a typed prompt equal to a scheduled one counts as scheduled.
- **Grok's own OSC 7501.** Grok Build reports `done` through OSC 7501 while background work runs,
  and a Grok hook cannot write to the terminal, so the SimpleTerm tab still alerts then (the
  pushed alert does not).

## Layout

```
.github/workflows/                     tests; a tag's release with the program for every system
.githooks/pre-push                     opt-in: scripts/pre-pr-check.sh before every push (Development)
plugins/                               what each agent is given, one folder per agent, built into the program (plugins.go)
cmd/simpleterm-hook/                   the program's commands
internal/hook/                         what a hook does; usage asks; simpleterm ask. agents.go: what the engine asks of an
                                       agent; agent_*.go: one agent each, all that differs between them (a new agent
                                       is a file and a line in agents.go); subwait.go: a sub-agent's request; way.go: how a
                                       decision reaches an agent (a hook's output, a server of the agent's, a key in its pane)
internal/ways/                         the agents' own servers that take an answer for one request: agy.go, grok.go
internal/wire/, jsonx/, text/          the event format and its encryption; JSON; reading a message's text
internal/links/, tabid/, usage/        link files and HTTP; the terminal tab, and typing into a pane (keys.go); limits and their cache
internal/ctl/                          ctl: OpenCode's background service for the app
internal/watch/, fsevents/             watch: a repository's changes; macOS's file events without cgo
internal/host/                         host: a Windows server's ports and numbers for the app
internal/setup/                        setup, status, remove: one type per agent (agents.go), Codex's registration and approval (codex.go)
internal/admin/, sys/, version/        doctor, self-update, the admin commands; the system; the version
scripts/                               build-release.sh, release-notes.py, release-check.py, ci.py, pre-pr-check.sh, install.*
tests/                                 tests of the program, the hook commands and the modules in OpenCode and Claude Code
```

## Development

Go 1.27.4, the standard library only. `tests/run_tests.py` builds the program and runs it against a mock relay
(`tests/mock_relay.py`), which also plays the device: it decrypts the envelope, checks the MAC and signs
answers. It needs Python 3 (standard library) and `openssl`, and `node` for the modules in OpenCode and Claude Code. Every case has
its own home folder.

```sh
go vet ./... && go test -race ./...
python3 -I tests/run_tests.py                  # every case; --only t_name for one, --race for Go's race detector
python3 -I tests/run_tests.py --bin <file>     # a program built before (go build -tags hooktest)
python3 -I tests/run_tests.py --case-limit 900 # ends as hung, with every thread's stack, when a case takes longer (CI does)
scripts/build-release.sh                       # every system, into dist/
python3 -I scripts/release-notes.py v<version> # that release's notes, from CHANGELOG.md
python3 -I scripts/release-check.py            # CHANGELOG.md and the versions, in under a second; v<version>: and the tag
scripts/pre-pr-check.sh                        # before a push: that, go vet, go test -race; --full: and tests/run_tests.py
tests/win-remote.sh <ssh target>               # the cases on a Windows PC
```

**Before a pull request**, run what CI runs, once:
`go vet ./... && go test -race ./... && python3 -I tests/run_tests.py --jobs 4`. CI runs it on Linux and
Windows (one `test` job each, about 10 minutes), so a fault found there costs a push and a wait. On a Mac,
`scripts/mac-check.sh` runs it at a commit and tells GitHub (the commit status `macos`), which `ci-ok` asks of a pull
request's last commit; `--tell` tells of a commit that passed before it was pushed. `tests/run_tests.py` checks
`CHANGELOG.md` (below) and the versions too, after a build and minutes of cases; `scripts/release-check.py` checks
them alone in under a second, and `scripts/pre-pr-check.sh` runs it, then `go vet` and `go test -race` unless the
change is docs only, as CI decides it (`scripts/ci.py local`: from where the branch left `origin/main` to the
working tree; `--full` runs everything). `git config core.hooksPath .githooks`, once per clone, has every push run
`scripts/pre-pr-check.sh` first (`git push --no-verify` skips it). [AGENTS.md](AGENTS.md) says the same for coding
agents.

**CI** (`.github/workflows/test.yml`) runs on every pull request and every push to `main`. A pull request that
changes only `README.md`, `AGENTS.md`, `CLAUDE.md`, `CHANGELOG.md` or files under `docs/` skips the test and
build jobs and runs only the release rules, in under a minute; one other file, a push to `main` or a run by hand
runs every job (`scripts/ci.py changes` reads the files from the pull request's merge commit). The job `test` runs
`go vet`, `go test -race` and `tests/run_tests.py`, one after the other, on Linux and on Windows. On `main` and in a run
by hand `test-macos` does the same on a clean Mac of GitHub's, when there is one: nothing waits for it, as GitHub had none
for 56 of 115 jobs in three days (`t_ci_gate` holds a run to asking for one at most). The job `ci-ok`
sums the run up: it passes when every job passed or was skipped for a docs-only pull request and the request's last
commit passed on a Mac (above), and fails on a failed or cancelled job or any other skip. Being there and decided on every run, it is the one status check to
require on `main` (branch protection), docs-only pull requests included. A newer push to a pull request cancels the
run it replaces; no run on `main` is cancelled or left waiting, so every commit there gets its own verdict.

Test-only variables: a program built with `-tags hooktest`, as the tests build it, takes them; a released one has none
of them. With `SIMPLETERM_HOOK_TEST=1`, `SIMPLETERM_HOOK_TEST_IV`, `_NONCE`, `_RID`, `_TS` and `_NOW`
replace the random values and the clock so the envelope can be compared with the protocol test vectors,
`SIMPLETERM_HOOK_TEST_PLAIN=<folder>` keeps each plaintext before it is sealed (one file per event and link).
`SIMPLETERM_HOOK_TEST_IDBIN=<folder>` hands the tab identity stand-ins for every
read of another process (`ps`, `tmux`, `proc/`, `root/`); `none` turns those reads off and is honored always (the
suite sets it, so that no case reads the processes of the machine it runs on; only `t_daemon_tabid` reads them, for
the shared hosts it starts itself). `SIMPLETERM_HOOK_TEST_AGENTRUN` (a JSON list of `{"exe","argv"}`) makes the
program a stand-in agent with those arguments that runs the next command line as its child, the last one the hook;
`SIMPLETERM_HOOK_TEST_IDTOP` is the pid of the suite's own process, where those reads end (an agent that runs the
suite is not the stand-ins' parent);
`SIMPLETERM_HOOK_TEST_RECONNECT` is the seconds a request waits for the app's next connection (20), `_SETTLE` those
Copilot CLI's hook waits for its turn's lines (1), `_AWAY` those a relay that is away holds an agent up (10), and
`_BELL` is the name of the next bell. Without `SIMPLETERM_HOOK_TEST=1` too, `SIMPLETERM_HOOK_TEST_RELAY_LEVEL`
is the level of a session without a line (none: the program's own rule; the suite runs at `all`) and
`SIMPLETERM_HOOK_TEST_POLL_WAIT` one long poll's seconds, 1 to 25 (25; the suite polls 2 s at a time), and
`SIMPLETERM_HOOK_TEST_SEEN` the milliseconds an event waits for the app's word at the relay (4000; the suite 0).

`tests/fixtures/v2/cases.json` holds hook inputs per agent and version, `expected.json` the plaintext every link
gets, byte for byte. After a deliberate change, `python3 -I tests/run_tests.py --regen-v2` rewrites
`expected.json`: read the diff before committing it.

**Releasing.** Work lands on `main`. A release is the tag `v<version>` pushed there, with the version of
`internal/version/version.go` and a section for it in `CHANGELOG.md`: `release-binaries.yml` tests, builds and
publishes the program for every system with `SHA256SUMS`, and the section becomes the release's notes
(`scripts/release-notes.py`: links to README.md point at the tag, "Full history" at `CHANGELOG.md` on `main`).
Before pushing the tag, run `scripts/mac-check.sh` at its commit: a release refuses a commit without a pass on a Mac.
It first runs `scripts/release-check.py` on the tag: a tag that does not name the version of `version.go`, install
commands in this README that name another release, or no notes for it in `CHANGELOG.md` fail there, before anything is
built, and no release goes out. Run `python3 -I scripts/release-check.py v<version>` before pushing the tag: a pushed tag stays, as the repository's
rules let no `v*` tag move or go. After a failed one, fix `main`, raise the version to the next patch number everywhere
the failed one stands (`version.go`, the `CHANGELOG.md` heading, the install commands of this README) and tag that; the
number without a release is skipped. The tag has to be on `main`.

**What the agents are given (`plugins/`)** is part of the program and names no version, so a release that does not
change the hooks changes no file on any server. Codex's plugin keeps the version 1.0.0 for good: Codex asks for
approval again when a byte of it changes. `scripts/release-check.py` fails on either. From the second public release
whose hooks differ, the program also needs the SHA-256 of the files of the one before (`wasOurs` in `internal/setup`):
a host that lost `~/.simpleterm/setup.json` has them, and without it they count as the user's.

**The `CHANGELOG.md` section** is the release's notes, so it is written for the people who use the hooks: one bullet
per feature or fix, on one line, that alone tells what was added or fixed. Lead with the change in bold and say
briefly what it does for them; no commit subjects, hashes or internal names: the details go in this README, linked.
`scripts/release-check.py` (so `tests/run_tests.py`, the pre-push hook and the release too) fails while the version of
`version.go` has no section with such a bullet, and while a section from 0.12.0 on has a bullet that wraps, runs over
160 characters, has a `<br>` or reads as a commit; it names the line and the fix. A released section stays as its
release page shows it: the check pins each one from 0.12.0 on (`RELEASED`), so an edit to one fails every pull
request, `CHANGELOG.md`-only ones too; a correction goes under `## Unreleased`. Once a release's page is out,
`python3 -I scripts/release-check.py --pin <version>` prints the line that pins it (`tests/run_tests.py` fails while a
release before the version of `version.go` has none). Changes not released yet go under `## Unreleased`, at the top.

The SimpleTerm app pins one release: the program by the SHA-256 of its files (SimpleTerm `if/hook-binary#deploy`).

## License

[MIT](LICENSE)
