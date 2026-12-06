# aflow

[![CI](https://github.com/mohan-zeyu/aflow/actions/workflows/ci.yml/badge.svg)](https://github.com/mohan-zeyu/aflow/actions/workflows/ci.yml)

**A workflow file becomes a command. Each step is a coding agent, a shell command, or another workflow.**

```bash
aflow fix_issue 19
```

![aflow running a fix_issue workflow across three agents](docs/demo.gif)

<sub>Recorded from the real tool with stand-in agents: the replies and their timing are scripted, everything aflow prints is real. See [docs/demo](docs/demo).</sub>

In that run Claude Code works out which component the issue belongs to, that component's own workflow plans and implements the fix with two different agents, the tests fail once and send the implementer back, a third agent reviews, and a pull request is opened after a yes from you. These two files are all there is behind it:

```yaml
# .aflow/workflows/fix_issue.yaml                 ->  aflow fix_issue 19
args: [issue]
branch: fix/issue-{{ issue }}
steps:
  - id: component
    agent: claude
    prompt: |
      Read GitHub issue {{ issue }}. Reply with only the path of the component it belongs to.
  - workflow: "{{ component }}/fix {{ issue }}"
  - id: review
    agent: agy
    verdict: true
    prompt: Review the uncommitted changes for issue {{ issue }}.
  - id: pr
    agent: claude
    confirm: true
    prompt: Commit, push, and open a draft pull request for issue {{ issue }}.
```

```yaml
# services/billing/.aflow/workflows/fix.yaml      ->  runs inside services/billing/
args: [issue]
steps:
  - id: plan
    agent: claude
    prompt: |
      Plan a fix for issue {{ issue }}. Ask me if a product decision is needed.
      {{ note }}
  - id: implement
    agent: codex
    prompt: |
      Implement this plan.
      {{ plan }}
  - run: pytest -q
    on_fail: implement
```

## Why

Coding agents are now good enough that the interesting question is no longer "can it do the task" but "who does which part, in what order, and what happens when a part fails". Today there are two common ways to answer that, and they sit at opposite ends:

- **An agent as the orchestrator.** One lead agent calls the others through plugins or MCP tools. It is flexible, but the control flow lives in a model's head: it differs from run to run, and the lead spends its context supervising.
- **Agent fleet managers.** Tools built to run many sessions at once, with daemons, terminal multiplexers, dashboards or their own issue trackers. Powerful, and a lot of machinery when all you want is "plan, implement, test, review" on one issue.

aflow is the small thing in between: what `make`, `just` or a CI file is for build steps, for the agent CLIs you already have.

1. **A saved workflow is a command.** Drop `fix_issue.yaml` into a workflows folder and `aflow fix_issue 19` exists. It reads like a skill, and it is shared by committing a file.
2. **Fixed outer loop, agentic inner steps.** aflow, not a model, owns the order of steps, the worktree, the test gates, the loop-back budgets and the stops for your approval. Inside a step the agent is free.
3. **Your agents, as they are.** No API keys to re-plumb and nothing running in the background. A step is a headless call to a CLI you are already signed in to (`claude`, `codex`, `agy`, or any command), each in its own auto mode, and each step can use a different vendor.
4. **Workflows live where the code lives.** Any folder can carry its own workflows, the way it carries a `CLAUDE.md`, and a workflow can run another one. That is what makes it usable on a large repository.

It is one binary, and it keeps every run's state in a folder you can read.

<details>
<summary>How it relates to similar tools</summary>

This is not the only YAML workflow runner for coding agents. The nearest ones I know of are [Archon](https://github.com/coleam00/Archon), a larger workflow engine with a web console and a database, and [cruise](https://github.com/smartcrabai/cruise), a Rust orchestrator built around a per-user daemon. aflow's choices are narrower: no daemon or server, the workflow's file name is the command, any CLI can be an agent through a one-line template, and workflows are scoped to folders so a monorepo's components own theirs. If you need dashboards, chat integrations or run history in a database, look at those first.

</details>

## Install

With Go 1.26 or newer:

```bash
go install github.com/mohan-zeyu/aflow@latest
```

Or download a binary for macOS or Linux (Intel or ARM) from the [releases page](https://github.com/mohan-zeyu/aflow/releases), unpack it, and put `aflow` somewhere on your `PATH`. Each release lists SHA-256 checksums in `checksums.txt`.

Or build from a clone:

```bash
git clone https://github.com/mohan-zeyu/aflow && cd aflow && go build -o aflow . && mv aflow ~/.local/bin/
```

aflow needs `git` at run time. The agent CLIs you use (`claude`, `codex`, `agy`, …) must already be installed and signed in. Windows is not supported yet.

## Write a workflow

The quickest way is to let aflow start one for you:

```bash
aflow --create review
```

It asks where the workflow should live (this folder, this project, or everywhere), then opens a commented template in your editor (`$VISUAL`, then `$EDITOR`, then `vi`). Save and quit to create it; quit without changing anything to cancel. Skip the question with `--here`, `--local` or `--global`. An existing workflow is never overwritten, and if your edit has a mistake the file is kept and the error tells you what to fix.

You can also write the file by hand. The file name is the command name:

```yaml
# .aflow/workflows/plan_and_code.yaml   ->   aflow plan_and_code "add CSV export"
args: [task]
steps:
  - id: plan
    agent: claude
    prompt: "Plan how to do this, without editing yet: {{ task }}"
  - agent: codex
    prompt: |
      Implement this plan.
      {{ plan }}
```

A fuller example is in [workflows/fix_issue.yaml](workflows/fix_issue.yaml).

### Or let an agent write them

aflow ships a guide written for coding agents. Install it as a Claude Code skill:

```bash
mkdir -p ~/.claude/skills/aflow && aflow guide --skill > ~/.claude/skills/aflow/SKILL.md
```

Then ask, in any project: *"Set up aflow for this repository."* The agent surveys the components, finds each one's real test and lint commands, proposes the workflows, writes them, and validates each with `aflow validate` and `--dry-run`. It does not run them unless you ask, since running one starts real agents.

For any other agent, the same guide is one command away: tell it to run `aflow guide`, or add that line to your `AGENTS.md`. The source is [skills/aflow/SKILL.md](skills/aflow/SKILL.md).

### The whole format

| Key | Meaning |
|---|---|
| `steps` | Ordered list. Each step is `run:` (a shell command), `agent:` + `prompt:`, or `workflow:` (another workflow). |
| `id` | Optional name for a step. Its final text is saved and usable in later prompts as `{{ id }}`. |
| `args` | Positional arguments: `args: [issue]`, or `[issue, base=main]` for a default. Use `{{ issue }}` in prompts and `$issue` in `run:`. |
| `on_fail` | Where to go back to when the step fails: `on_fail: implement` (up to 2 times) or `on_fail: { goto: implement, max: 1 }`. |
| `verdict: true` | The agent must end its reply with `VERDICT: PASS` or `VERDICT: FAIL`. A `FAIL` follows `on_fail`. |
| `confirm: true` | Ask y/n in the terminal before running the step. |
| `branch` | Name of the worktree's branch. Default: `aflow/<workflow>-<session>`. |
| `workspace` | Where the work happens. Omitted: a new worktree under `~/.aflow/sessions/`. A path: the worktree is created there. `.`: the project itself, no worktree (works outside git too). |

Also accepted: `description` (shown by `aflow list`), `timeout` on a step (`timeout: 20m`), and `agents` (below). `{{ note }}` is reserved for the note of one run (see [Changing one run](#changing-one-run)).

### How a step passes or fails

- A `run:` step passes when the command exits with 0.
- An agent step passes when the agent exits with 0 and replies with something. With `verdict: true` it also needs `VERDICT: PASS`.
- A `workflow:` step passes when the workflow it runs finishes.
- When a step with `on_fail` fails, aflow goes back to the named step and appends the failing step's output to that step's prompt.
- Each `on_fail` has its own budget for the whole run. `aflow resume` does not refill it.
- An agent that crashes, cannot start, or replies with nothing stops the run instead of looping, since retrying the earlier step would not fix that.

### Things to know when writing `run:`

- Arguments arrive as environment variables (`$issue`), never pasted into the command, so odd input cannot break it.
- A step's saved output is a file: `"$AFLOW_OUTPUTS/<id>"`. The run's note is `$AFLOW_NOTE`.
- If a command contains `: `, write it as a block:

  ```yaml
  - run: |
      echo "status: ok"
  ```

## Workflows in layers

Any folder can have its own workflows in `<folder>/.aflow/workflows/`. They belong to that folder and run inside it, so the agents they start pick up that folder's `CLAUDE.md`, skills and conventions. The team that owns `services/billing/` owns how billing gets fixed, checked and released; the top level only decides and dispatches.

```text
repo/
  .aflow/workflows/fix_issue.yaml              the top level: decide and dispatch
  services/billing/CLAUDE.md
  services/billing/.aflow/workflows/fix.yaml
  services/billing/.aflow/workflows/check.yaml
  web/.aflow/workflows/check.yaml
```

A `workflow:` step runs one of them. Its value is what you would type after `aflow`:

```yaml
- workflow: services/billing/check
- workflow: "{{ component }}/fix {{ issue }}"     # the name can come from an earlier step
```

- **Names.** `services/billing/fix` is the workflow `fix` of the folder `services/billing`. A plain name such as `fix` is looked up nearest first: the current folder, its parents up to the project root, then `~/.aflow/workflows/`.
- **From the command line** the same names work: `aflow services/billing/fix 19` from the root, or `aflow fix 19` inside `services/billing/`. `aflow list` shows everything you can run from where you are.
- **Chosen at run time.** The name can come from an earlier step's reply, so an agent decides which component's workflow runs.
- **One run.** The called workflow works in the same worktree and session. Its steps are shown indented under the calling step, its questions come to your terminal, and `aflow resume` continues inside it.
- **Result.** Its last step's reply becomes the calling step's output (`{{ id }}`), and `on_fail` on the calling step loops back like any other failure.
- **Checked first.** A fixed name is validated before anything runs, including the arguments it is given. A name built from a reply can only be checked when its step is reached.

Things to know:

- A component folder must exist in git for a worktree to contain it; a brand-new, uncommitted folder is reported as missing. The workflow files themselves do not need to be committed.
- Loop budgets multiply through layers: a caller that retries twice around a workflow that retries twice can run the innermost agent nine times. The last line of every run shows how many agent calls it made.

### Where this is going

Layering is the part of aflow with the most room left. Ideas, none of them built yet:

- **Fan-out.** One step that runs the same workflow in every component that has it (`check` everywhere), or only in the components a change touched.
- **Parallel branches.** Independent components worked on at the same time, each in its own worktree, joined at a review step.
- **Workflows as an agent's tools.** An agent that runs `aflow <name>` from its own shell today starts a separate run. Joining it to the parent run would let a lead agent pick from a repository's workflows the way it picks from tools, while each workflow stays fixed and inspectable.
- **Conventions per layer.** Agents and defaults declared once per folder (`<folder>/.aflow/agents.yaml`), so a component can say "reviews here are done by this model" without repeating it.
- **Budgets across the tree.** A cap on agent calls or elapsed time for a whole run, since loops multiply through layers.
- **A map of the repository.** `aflow list` already shows every component's workflows; a top-level agent could be handed that map to route work without being told the layout.

## Changing one run

```bash
aflow fix_issue 19 -m "Reuse the retry helper; do not change the public API."
```

`-m` (or `--note`) adds your own words to one run, including the workflows it calls. Where it goes:

- If a prompt in a workflow says `{{ note }}`, the note appears there and nowhere else in that workflow. Without `-m` it is simply empty.
- If no prompt in a workflow says `{{ note }}`, the note is added to the end of every agent prompt in it.

```bash
aflow fix_issue 19 --edit
```

`--edit` opens this run's own copy of the workflow in your editor before it starts. The saved workflow is not changed. Use it to skip a step or swap an agent just this once.

Both also work when continuing a run that stopped:

```bash
aflow resume a3f2 -m "That test is flaky; rerun it once before changing code."
aflow resume a3f2 --edit
```

A note given on resume is added to the earlier one. With `--edit` on resume, change only the steps that have not run yet.

## Agents

An agent is a named command template. These three are built in:

```yaml
claude: claude -p {prompt} --permission-mode auto ...
codex:  codex exec --approve-for-me -o {out} {prompt} ...
agy:    agy -p {prompt} --mode auto
```

Add your own under `agents:` in a workflow, or in `~/.aflow/agents.yaml` for every workflow:

```yaml
agents:
  aider: aider --yes-always --message {prompt}
  claude-opus: claude -p {prompt} --permission-mode auto --model opus
```

| Placeholder | Becomes |
|---|---|
| `{prompt}` | The prompt, as one argument. Leave it out and the prompt is sent on standard input. |
| `{prompt_file}` | Path of a file containing the prompt. |
| `{out}` | A file the CLI writes its final reply to. Without it, standard output is the reply. |
| `{ask}`, `{ask_socket}`, `{aflow}` | Wiring for the `ask_user` tool (see the built-in templates in [internal/agents/agents.yaml](internal/agents/agents.yaml)). |

The template is split into arguments before the placeholders are filled in, so a prompt can never change how the command is parsed. A different model or role is just another entry. To change a built-in, define an agent with the same name.

## When an agent needs to ask you something

aflow offers agents one tool, `ask_user`, through a small built-in MCP server. When an agent calls it, the question appears in your terminal, you type the answer, and the agent carries on in the same turn.

- `claude` and `codex` get the tool on every run.
- `agy` needs it registered once: `aflow setup` (undo with `agy mcp remove aflow`).
- With `--yes`, or when no terminal is attached, the agent is told to decide for itself and say what it assumed.

## What you see

One line per finished step, a live line for the running one (elapsed time and the latest thing the tool printed), and prompts when something needs you, as in the recording at the top. `-v` prints everything; the full output of every attempt, and the exact prompt each agent received, is always in the session's `logs/` folder. When output is piped, aflow prints plain lines and never prompts.

## Sessions

Every run has a folder under `~/.aflow/sessions/<id>/` holding its state, copies of the workflows it used, step outputs, logs and (usually) the worktree.

```bash
aflow sessions            # list runs
aflow resume a3f2         # continue a run that failed, paused or was interrupted
aflow clean a3f2          # remove the worktree and folder (the branch is kept)
aflow clean --all         # same for every finished run
```

- `resume` continues at the step that stopped, at any depth, using the workflows as they were when the run first used them.
- A step that was interrupted mid-run is not replayed silently; `resume` asks first.
- `clean` refuses a worktree with uncommitted changes unless you pass `--force`.

Other commands: `aflow --create <name>`, `aflow list`, `aflow validate <workflow>`, `aflow guide`, `aflow <workflow> ... --dry-run`.

## Status

aflow is new. Everything in this repository has been tested with stand-in agents only: the test suite and the recording above never call a model, and the built-in agent commands come from each CLI's `--help`, not from observed runs. Before relying on it, do one real run in a throwaway git repository:

```bash
mkdir -p .aflow/workflows && cp /path/to/aflow/workflows/smoke.yaml .aflow/workflows/
aflow setup
aflow smoke
```

What to look for:

1. `claude` asks you for a greeting in the terminal and waits for your answer.
2. Each of the three steps finishes without stopping for a permission prompt.
3. Each step line shows a preview of the agent's reply (an empty reply is reported as a failure).
4. `hello.txt` exists in the session's worktree and the last step prints `VERDICT: PASS`.
5. In a repository with a component folder, an agent started by that component's workflow follows the folder's `CLAUDE.md`.

If a built-in command is wrong for your CLI version, override it under `agents:` or in `~/.aflow/agents.yaml`; the session log shows the exact command that ran.

## Develop

```bash
go vet ./... && go test ./...
```

The tests build the binary and run it against the scripts in `testdata/bin`, which stand in for `claude`, `codex`, `agy` and a text editor. They never call a model.

To re-record the demo after changing the output:

```bash
uv run --no-project --with pillow --with fonttools python docs/demo/record.py
```

Every push runs the tests on Linux and macOS and builds the binaries for all four platforms ([ci.yml](.github/workflows/ci.yml)). Pushing a tag such as `v0.2.0` publishes a release with those binaries attached ([release.yml](.github/workflows/release.yml)); `scripts/build-release.sh <version>` produces the same archives locally.

## License

[MIT](LICENSE)
