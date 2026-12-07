# strawboss

> A straw boss is a worker who supervises the crew while still answering to
> the actual boss.

**A Claude Code supervisor that delegates coding work to free local AI
workers — with a terminal UI that shows the whole operation.**

You chat with one Claude supervisor (running on your existing Claude
subscription — marginal cost **$0.00**, no API key). It breaks your request
into tasks and delegates them to workers running on your own hardware
(local models via [opencode](https://opencode.ai) or
[DeepSeek Harness](https://github.com/deepseek-ai/deepseek-harness) against
any OpenAI-compatible endpoint). The TUI shows the live worker table,
streaming transcripts, and the token economy: what the plan-metered
supervisor spent vs. what your free local workers churned through.

Optionally, tasks can run in **roles** (architect, coder, reviewer, QA,
security…) and **pipelines** that chain them — plan → code → review with
fix rounds — inside one delegation. A role that deserves a frontier model
can run as a Claude Code worker on your subscription; those runs are
metered and never chosen automatically — the one exception is the `top`
tier, the final escalation step (Frontier roles below).

Anything you type that starts with `/` goes to the supervisor as a Claude
Code slash command — `/loop 10m Run one iteration of LOOP.md`, `/compact`,
`/context`, your own `.claude/commands` skills. Tab completes from the
list the CLI advertises; `/new` (fresh session) is the one strawboss
handles itself. A `/loop` lives only as long as the supervisor process:
`/new` or a crash drops it (the chat says so when one is scheduled). Esc
interrupts the current turn in place: the supervisor process, its running
workers, and any loop stay up.

```
┌────────────────────────── strawboss (Go, one process) ────────────────────┐
│  Agents · Tasks · Worktrees · Models · Analytics · Logs · Files           │
│    ▲                        ▲                          ▲                  │
│  supervisor driver        worker harnesses           registry watcher     │
│  (headless `claude -p`,   (opencode serve API ·      (workers.jsonl,      │
│   stream-json parsed,      dsh ACP over stdio ·       replayable)         │
│   $0 marginal cost)        claude -p, metered roles)                      │
└─────────┬─────────────────────┬───────────────────────────────────────────┘
          │ subprocess          │ HTTP / stdio
     claude CLI            local workers → your OpenAI-compatible endpoint
     (subscription auth)   (qwen, deepseek, … on your own GPU box)
```

## Why it's built this way

- **Subscription auth only.** The supervisor is the plain `claude` CLI with
  `ANTHROPIC_API_KEY` and `ANTHROPIC_AUTH_TOKEN` scrubbed — it meters
  against your Claude plan, never an API bill. A Claude Code worker that
  still comes up on a key, token or `apiKeyHelper` stops at once and fails
  with the reason.
- **Zero-token observability.** The TUI watches passively: it parses the
  supervisor's stdout and tails worker logs. Heartbeats, polling, and
  notifications never inject a token into the supervisor's context (a
  deliberate contrast to orchestrators that steer their conductor by
  messaging it).
- **Terse-result contract.** A delegation returns ~250 tokens to the
  supervisor: worker id, status, a few-line summary, a log path. Full
  transcripts flow to the TUI out-of-band, so the supervisor's context
  stays small and cheap.

## Features

- Seven tabs (`1`–`7` or `tab`): **Agents** — the supervisor chat beside
  live worker panes and a right-hand sidebar of agents and the token
  economy (`shift+tab` cycles panes, `ctrl+o` zooms one, `ctrl+t` hides
  the worker tiles); **Tasks**, **Worktrees**, **Models**, **Analytics**,
  **Logs**, **Files**
- Agents sidebar: a **NEEDS YOU** section leads — unacknowledged worker
  failures, `strawboss/*` branches awaiting review, models that are down,
  a plan window over 90% — then every configured model as a header with a
  slot meter, busy/slots and live tok/s, its workers hanging beneath it as
  a tree, so idle capacity is visible at a glance
- Files tab: a project tree (respects `.gitignore`, git status marks on
  files and `•` on folders with changes, `/` fuzzy find) beside a
  syntax-highlighted preview. `i` or `↵` edits the file in place —
  highlighting, line numbers, `shift`+arrows / `ctrl+a` selection,
  `ctrl+c`/`x`/`v` copy·cut·paste through the system clipboard, `ctrl+f`
  find, `ctrl+z`/`ctrl+y` undo/redo. `ctrl+s` saves (refusing once if a
  worker changed the file on disk meanwhile), `esc`/`ctrl+q` closes
  (asking first when there are unsaved edits); `e` opens the file in
  `$EDITOR` instead
- Live worker panes with streaming transcripts, per-worker tok/s
  sparklines, a context gauge and a deadline countdown in each tile's
  header (amber under five minutes), kill (`x`) / retry (`r`) / retry-all
  (`R`), undo a worker's edits (`u`, press twice), deadline extensions
  (`+`, default 5m per press, `workers.extend_step`), filtering (`/`); the
  supervisor pane header shows the git repo and branch it works in
  (`strawboss @ main *`, `*` = uncommitted changes) and a context gauge
  that says when a fresh session (`/new`) would be cheaper
- Roles and pipelines (opt-in, `roles.toml`): role prompts, per-role
  default models, read-only roles whose edits are reverted, and pipelines
  that hand each step's report to the next, with fix rounds driven by any
  read-only gate (reviewer, security) and each step's place on its tile. `ctrl+r` toggles whether the supervisor is offered them
  ("roles on" in its pane header); `strawboss stats --by-role` measures
  whether they pay off
- Paste images into the supervisor chat (`alt+v`, or `ctrl+v` where the
  terminal passes it through) — screenshots go in as image blocks, like
  the Claude Code TUI. Reads the clipboard via PowerShell on WSL,
  `osascript` on macOS, `wl-paste` or `xclip` on Linux
- Bash mode: type `!cmd` in the chat to run a shell command in the
  project directory without sending a prompt. Its output shows in the
  chat and is attached (capped) to your next prompt; `Esc` stops it and
  its child processes
- Token economy: plan vs. free-local split, notional API value (split by
  model on the Analytics tab, with metered Claude workers on their own
  line), real plan-window gauges (5h/7d) parsed from the stream
- Three worker harnesses: opencode server sessions, DeepSeek Harness
  (ACP, per-model `tools_mode` native / code / both), and Claude Code
  (`claude -p --model …`, metered — for frontier roles only)
- Capability tiers with auto routing, routing around down models,
  per-model `max_concurrent`, and `pool`s that load-balance identical
  model instances across hosts
- `--worktree` isolation: each parallel worker in its own git worktree +
  branch; nothing clobbers your checkout, nothing merges without you
- Per-project sessions with a picker (`s`) — resume any past conversation
  and its worker history
- Budget guard: notional-cost / plan-window ceilings that warn, then block
  new delegations with a terse refusal the supervisor understands
- Remote reach (entirely optional): worker failures push via
  [ntfy](https://ntfy.sh) to your phone. Unconfigured, you keep the
  terminal bell and nothing external is ever contacted
- Honest results: a worker that leaves stray files behind (debug tests,
  scratch scripts) has them listed in its result; a worker blocked on an
  opencode permission prompt fails in seconds with the reason instead of
  hanging to its deadline; a worker whose process died in a crash is
  marked "process lost" on the next start instead of "running" forever
- Loud permission denials with paste-ready allowlist fixes; `strawboss
  clean` retention sweeps; `strawboss costs` per-run summaries;
  `strawboss models` (which models are up, their tiers and busy slots;
  `--json` for machine-readable output);
  `strawboss stats` (per-model scorecard, `--by-role` to split by role);
  `strawboss check` (the project's verify command)
- `models.toml` is watched: edit it while strawboss runs and the Models
  tab and the supervisor's routing follow
- Inside a herdr (terminal workspace manager) pane, strawboss reports itself to
  herdr's agent sidebar (working/idle, worker and token counts, a pop-up
  when a worker fails); outside herdr this does nothing
- Everything replayable: state is JSONL under `~/.strawboss/`

## Setup

Requirements: Go 1.27+, a [Claude Code](https://claude.com/claude-code)
subscription login, an OpenAI-compatible inference endpoint (sglang, vLLM,
llama.cpp server, …), and at least one worker harness:
[opencode](https://opencode.ai) and/or DeepSeek Harness (`npm i -g
@deepseek-ai/dsh` — see the dsh notes below).

```sh
git clone https://github.com/joshgriffith1124/strawboss
cd strawboss && make build

mkdir -p ~/.strawboss
cp examples/models.toml ~/.strawboss/models.toml   # edit: your endpoint + models
cp examples/config.toml ~/.strawboss/config.toml   # optional: notify/budget/roles mode
cp examples/roles.toml ~/.strawboss/roles.toml     # optional: roles and pipelines

./bin/strawboss
```

Type what you want built. The supervisor delegates; its workers appear as
live panes beside the chat on the Agents tab. `models.toml` order is preference order — the
supervisor favors the first entry.

**Tiered models.** With more than one model — say a small fast one next to
a big slow one — give each entry a `tier` (1 = cheapest/fastest, higher =
stronger) and a one-line `description` of what it is good for. The
supervisor then routes each task to the lowest tier whose description
fits — or passes `--model auto` and strawboss scores the task onto a tier
itself — and a failed task escalates once to the next tier up. A model
that is unreachable or not loaded is routed around automatically, so a
fast model on a workstation that comes and goes is safe to list.
Optional per-entry `max_concurrent` caps how many workers a model runs at
once (extra tasks wait as "queued", or go to a free same-tier sibling),
and `timeout` sets that model's per-worker deadline (default 20m).
Entries sharing a `pool` are interchangeable instances of one model and
split work evenly across the least-loaded member.
Every delegate result ends with a `free:` line — idle slots per capped
local model — and the supervisor is prompted to write the shared contract
first, then fan file-disjoint parts out in one call spread across models,
filling those free slots instead of queueing on one.
`examples/models.toml` has a worked pair; `docs/DELEGATION.md` has the
routing rules.

**Roles and pipelines (opt-in).** `~/.strawboss/roles.toml` can define
worker roles — architect, coder, reviewer, QA — each a prompt preamble, a
default model or tier, and an optional `read_only` rule (a read-only
worker that edits anyway fails and its edits are reverted). A pipeline
chains roles inside one delegate call: `strawboss delegate --pipeline
feature --task "..."` runs plan → code → review in order in the working
directory, handing each step's full report to the next. With
`fix_rounds`, every read-only step after a writing step is a gate — a
reviewer or security audit ending on `VERDICT: CHANGES` sends its findings
back to the coder, then re-checks (each gate has its own budget); the
supervisor reads one terse result, and each step's tile shows its place
(`w906 coder · feature 2/3`, `· feature fix 1 · security`). Nothing changes until you use it: the supervisor is only
told about roles while the roles mode is on — `ctrl+r` in the TUI toggles
it live (the header shows "roles on"; the supervisor restarts on the same
session to pick it up, after the current turn if one is running), and
`[roles] mode = "on"` in `config.toml` or `strawboss --roles on` sets the
starting state. `strawboss stats --by-role` shows whether a role earns
its extra runs. `examples/roles.toml` has a starter set.

**Frontier roles (metered).** A `models.toml` entry with `harness =
"claude"` runs the worker as `claude -p --model <model>` on your
subscription (same auth rules as the supervisor) — point a security or
architect role at it with `model = "opus"`. Such runs are metered: routing
never picks one by itself (no auto routing or availability fallback onto
it), the supervisor reaches it only through a role, an explicit `--model`,
or the top tier below, a read-only role's worker gets Edit/Write denied
outright, and its notional cost shows as "Plan (workers)" apart from the
free local work and counts toward `max_cost_usd`.

**Top tier.** One claude-harness entry may set `top = true` (at most one):
the top tier, a supervisor-class frontier model on the metered plan. The
supervisor reaches it only via `--model top` (exceptionally complex tasks
the local tiers cannot handle) or automatically as the single final
escalation step after a task fails on every local tier — never by auto
routing, fallback or free-slot moves (`--escalate=false` disables it).
`--worktree` tasks escalate too, each retry in a fresh worktree.

**Verify.** Put `verify = "go test ./..."` (or your build/lint/test
command) in a `.strawboss.toml` at the project root and delegate runs it
after workers finish: a worker whose check fails is reported failed and
escalated with the failing lines, so the supervisor stops taking a small
model's "done" on faith. Parallel workers sharing one directory are
checked once after all of them, and a failure names the workers whose
files the failing output points at. `strawboss check` runs the check by
hand; `strawboss stats` shows how each model is doing.

**Branch review.** Work from `delegate --worktree` lands on `strawboss/*`
branches. Press `b` in the TUI to list them with diff stats, `enter` to
read a diff, `m` to merge one into your branch, `x` to discard it.

### Working on a remote machine

Run strawboss *on* the box that holds the code — not locally against it.
Everything that touches files is one co-located unit: the supervisor
(`claude -p`) runs with the repo as its cwd, calls `strawboss delegate`
through its own Bash tool, and delegate spawns workers in that same
filesystem. There is no useful split where the agents run here and the
code lives there.

So set the remote box up as a normal strawboss host — binary, `claude`
logged in on subscription auth, a worker harness, `~/.strawboss/models.toml`
— and attach to it:

```sh
ssh -t remote-box 'cd /path/to/repo && tmux new -A -s strawboss strawboss'
```

tmux (or mosh) matters: a dropped ssh session would otherwise take the TUI
and the run with it. Detach with `C-b d`, reattach with the same command.

Cross-compiling the binary for that box is enough — it needs no Go
toolchain of its own. On a network doing TLS inspection, Node is the part
that breaks (npm, opencode, dsh, and the `claude` CLI all ship their own
CA bundle); `docs/NOTES.md` has the verified fix, along with the macOS
and prerelease-pinning specifics.

The inference endpoint does not have to live on that box — `models.toml`
endpoints may point anywhere the box can reach, and strawboss only manages
`opencode serve` for localhost endpoints.

### Worker harness setup (at least one required)

Workers don't run themselves: each `models.toml` entry names a harness,
and that harness must be installed and able to reach your inference
endpoint. Without one, every delegation fails at spawn.

**Option A — opencode** (the simpler path):

1. Install [opencode](https://opencode.ai) so `opencode` is on your PATH.
2. Point it at your inference endpoint in
   `~/.config/opencode/opencode.json`:

   ```json
   {
     "provider": {
       "local": {
         "npm": "@ai-sdk/openai-compatible",
         "options": { "baseURL": "http://your-inference-host:8000/v1", "apiKey": "local" },
         "models": { "qwen3.8-27b": { "limit": { "context": 262144, "output": 49152 } } }
       }
     }
   }
   ```

3. Your `models.toml` entry then uses `endpoint = "http://127.0.0.1:4477"`
   (the opencode server) and `model = "local/qwen3.8-27b"`. You do NOT
   need to run `opencode serve` yourself — strawboss spawns and babysits
   it for any localhost endpoint that fails its health check. If your
   inference server exposes Basalt-style `/slots` (live slot counters), add
   `metrics = "http://127.0.0.1:8080"` for real live tok/s instead of
   usage-delta estimates.
4. Let workers reach files outside the project. opencode asks before a
   tool touches a path outside its working directory, and an unattended
   worker cannot answer — add this to the same `opencode.json`:

   ```json
   "permission": { "external_directory": "allow" }
   ```

   Without it, such a worker is aborted with a "blocked on an opencode
   permission prompt" result.

**Option B — DeepSeek Harness (dsh)**: powerful but young (developer
preview), and its setup is manual:

1. `npm i -g @deepseek-ai/dsh@0.2.1-rc.2` — the version strawboss is
   verified against (dsh is prerelease-only; pin it explicitly). Nothing
   else to install: the `acp` profile ships with dsh, and strawboss boots
   it as `dsh --profile acp --patch <overlay>`. Upgrading from dsh 0.1:
   move `~/.dsh/profiles/acp` aside first — it holds 0.1 packages.
2. Your `models.toml` entry points straight at the LLM:
   `endpoint = "http://your-inference-host:8000/v1"`, `model` = the id
   your server serves, `harness = "dsh"`. The server must speak Anthropic
   Messages (`/v1/messages`) — dsh 0.2's only wire format. strawboss
   writes its worker overlay (`strawboss.patch.yml`) into the profile on
   first use and works around the wire quirks for you (thinking-request
   shape, sglang tool-call stream nulls).

**Option C — Claude Code workers (metered, for frontier roles only)**:
not a replacement for local workers — a way to give a few roles
(security review, architecture) a frontier model.

1. Nothing to install beyond the `claude` CLI the supervisor already uses.
2. Add an entry with `harness = "claude"` and `model =
   "claude-opus-5-5"` (no endpoint), and name it from a role in
   `roles.toml` (`model = "opus"`). Routing never picks it by itself — the
   supervisor reaches it through such a role or an explicit `--model`, and
   an entry marked `top = true` additionally serves as the final
   escalation step after every local tier fails (Top tier above); every
   run draws on your plan and counts toward the budget guard.

`docs/NOTES.md` has the verified, step-by-step findings behind all of
this. `examples/models.toml` shows every harness flavor side by side, and
`examples/roles.toml` a starter set of roles and pipelines.

## Claude usage & terms

strawboss drives the official `claude` CLI through its documented
headless interface (`-p`, stream-json, `--resume`) on **your own
subscription login** — no API-key requirement, no scraping, no metering
tricks; usage draws from your plan and the TUI shows the plan-window
utilization Anthropic reports. It deliberately does **not** use the
Agent SDK, which requires API-key auth (OAuth from consumer accounts is
disallowed there) — that boundary is why invariant #1 exists.

Know the landscape before relying on it: through 2026 Anthropic has been
reworking how programmatic (`claude -p` / third-party tool) usage meters
against subscriptions — a capped monthly credit pool was announced, then
paused, and may return in some form. That's a billing question, not a
permission one, but "marginal $0.00" may some day mean "within a monthly
programmatic allowance" (the built-in budget guard helps). What clearly
crosses the line, regardless: running strawboss as a service for others
on your subscription, always-on unattended daemon farms, or anything
that spoofs the CLI. Keep it what it is — one human, steering their own
account, interactively. Read Anthropic's current consumer terms
yourself; they change. Claude Code workers (the metered roles above) use
the same CLI and login, and draw on the same plan — keep them to the few
roles that need them.

## Honest maturity notes

This is young software, built fast and verified against real binaries as
it went (every finding is dated in [`docs/NOTES.md`](docs/NOTES.md) — the
lab journal is half the value of the repo). It has one daily user so far.
The invariants above are load-bearing and tested; the edges (dsh setup)
assume you enjoy plumbing. Issues and PRs welcome —
`make build test fmt` must pass.

- [`docs/IDEA.md`](docs/IDEA.md) — full design rationale
- [`docs/KICKOFF.md`](docs/KICKOFF.md) — original milestone plan
- [`docs/ROADMAP.md`](docs/ROADMAP.md) — what's done, what's next
- [`docs/NOTES.md`](docs/NOTES.md) — verified-against-reality findings

MIT licensed.
