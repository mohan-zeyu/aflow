---
name: aflow
description: Write, set up and repair aflow workflows - YAML files that chain coding agents (claude, codex, agy, any CLI) and shell commands into one terminal command such as `aflow fix_issue 19`. Use this whenever the user mentions aflow, a `.aflow/` folder, or asks to automate a multi-step or multi-agent routine as a reusable command (plan then implement then test then review, fix an issue end to end, release steps, per-component checks in a monorepo), even if they do not say "workflow". Also use it to set aflow up across a whole repository or to debug a workflow that fails validation.
---

# aflow workflows

aflow runs a YAML file as a command. Each step is a shell command, an agent with a prompt, or another workflow. aflow owns the order, the loop-backs and the pauses; the agents and commands do the work. Your job with this skill is to write those YAML files so they are short, correct, and pleasant for a person to read and change later.

If `aflow` is not on PATH, say so and stop; do not invent a different mechanism.

## The format

```yaml
description: One line shown by `aflow list`.
args: [issue]                     # positional; [issue, base=main] gives a default
branch: fix/issue-{{ issue }}     # optional name for the worktree's branch
steps:
  - id: plan                      # optional; later prompts insert this step's reply as {{ plan }}
    agent: claude                 # built in: claude, codex, agy
    prompt: |
      Read issue {{ issue }} and write a short fix plan with the tests that prove it.
  - id: implement
    agent: codex
    prompt: |
      Implement this plan.
      {{ plan }}
  - run: npm test                 # fails on a non-zero exit code
    on_fail: implement            # go back (2 times by default) with the failure attached
  - agent: agy
    verdict: true                 # must end with VERDICT: PASS or VERDICT: FAIL
    on_fail: { goto: implement, max: 1 }
    prompt: |
      Review the changes against this plan.
      {{ plan }}
  - confirm: true                 # ask the person y/n first
    run: git push -u origin HEAD
```

That is nearly everything. The remaining pieces:

- `workflow: services/billing/fix {{ issue }}` runs another workflow as a step (see "Layers" below).
- `workspace: .` works in the project itself instead of a fresh git worktree. Leave it out unless the user wants that; the worktree keeps their checkout untouched and lets several runs proceed at once.
- `timeout: 20m` on a step.
- `agents:` adds an agent as a one-line command template, e.g. `aider: aider --yes-always --message {prompt}`. Use `{prompt}` where the prompt goes (omit it and the prompt arrives on standard input), and `{out}` for a file the tool writes its final reply to.
- `{{ note }}` is the text the person passes with `-m` for a single run. Place it in a prompt where free-form guidance belongs, or leave it out: aflow then appends a note to every agent prompt on its own. It is empty when no note is given.

## Rules that the validator enforces

Knowing these saves a round trip:

- A step has exactly one of `run`, `agent` (with `prompt`), `workflow`.
- `{{ name }}` works in prompts, `branch`, `workspace` and `workflow:` values. It can name an argument, an earlier step's `id`, or `note`.
- In `run:` use shell variables instead: `$issue` for arguments, `"$AFLOW_OUTPUTS/<id>"` (a file) for a step's reply, `$AFLOW_NOTE` for the note. This is deliberate: values never get pasted into shell text, so odd input cannot break the command.
- `on_fail` must point to an earlier step's `id`. On an agent step it needs `verdict: true`, because otherwise the agent has no way to report failure.
- Argument names are lowercase with underscores. `note` is reserved.
- A `run:` line containing `: ` must be quoted or written as a block (`run: |`). Prefer the block form for anything longer than a few words.

## Where files go

- `<project root>/.aflow/workflows/<name>.yaml` for the whole project.
- `<folder>/.aflow/workflows/<name>.yaml` for one component. It belongs to that folder and runs inside it.
- `~/.aflow/workflows/<name>.yaml` for every project on the machine.

The file name is the command. A plain name is found nearest-first (current folder, parents, then global); `services/billing/fix` names the `fix` workflow of that folder from anywhere in the project.

## How to write a good one

**Use `run:` for anything a command can decide.** Tests, linters, builds, `gh` calls and git operations are free, fast and exact as shell steps. Spending an agent on them costs money and adds doubt. Agents are for reading, deciding and editing.

**Give each agent one job and say what to reply with.** A step's reply becomes the next step's input, so a planning prompt should ask for the plan and nothing else. When a later `workflow:` or `run:` step consumes the reply as a value (a path, a name), ask for "only the path" so it is usable as is.

**Write prompts the way you would brief a capable colleague.** Agents run in their own auto mode and aflow adds no guard rails, by design. Do not pad prompts with warnings, role-play, or lists of prohibitions; state the task, the inputs, and what done looks like.

**Close the loop with something checkable.** A workflow that edits code should have a `run:` step that proves the edit (the project's real test command, found in its manifest, CI config or docs) with `on_fail` pointing at the editing step. A review step with `verdict: true` is a second, softer gate.

**Put `confirm: true` on steps with effects outside the workspace** such as pushing, opening a pull request, deploying or publishing. Keep those as their own steps so the confirmation covers exactly that action.

**Keep loop budgets small.** The default of two loop-backs is usually right. Budgets multiply through layers: a caller that retries twice around a workflow that retries twice can run the innermost agent nine times.

## Layers: one workflow per component

In a large repository, give each component its own workflows next to its `CLAUDE.md`, and let a top-level workflow dispatch to them. A component's workflow runs inside its folder, so its agents pick up that folder's instructions, and the team that owns the folder owns how its work gets done.

```yaml
# <root>/.aflow/workflows/fix_issue.yaml
args: [issue]
steps:
  - id: component
    agent: claude
    prompt: |
      Read issue {{ issue }}. Reply with only the path of the component it
      belongs to, for example services/billing.
  - workflow: "{{ component }}/fix {{ issue }}"
  - workflow: "{{ component }}/check"
    on_fail: component
```

- Quote a `workflow:` value that starts with `{{`, or YAML will misread it.
- A fixed name (`workflow: web/check`) is validated before the run, including its argument count. A name built from a reply is only checked when its step is reached, so make the prompt that produces it strict about its reply.
- The called workflow's last reply becomes the calling step's output.
- Use the same workflow names across components (`check`, `fix`, `release`) so the top level can address any of them the same way.

## Setting aflow up for a repository

When asked to set aflow up for a project, or "for the whole repo":

1. **Survey.** Run `aflow list` to see what exists. Find the components: folders with their own `CLAUDE.md`, `AGENTS.md`, package manifest or build file. For each, find the real commands for testing, linting and building (manifest scripts, Makefile, CI config).
2. **Propose before writing.** Tell the user which workflows you plan to create and where, in a few lines. Confirm the agents to use for each role; a sensible default is one agent to plan, a different one to implement, and a third to review, because a second model catches what the first missed.
3. **Write component workflows first**, usually `check` (the component's tests and linters as `run:` steps) and `fix` or `change` (plan, implement, `workflow: check` with `on_fail`). Then write the top-level workflows that dispatch to them.
4. **Validate every file** with `aflow validate <name>` and read one `aflow <name> <args> --dry-run` to see the exact commands and prompts. Fix what they report.
5. **Hand over.** List the commands the user can now run, one line each. Do not run a workflow yourself unless the user asks: running one starts real agents and spends their quota.

Commit the `.aflow/` folders with the code they describe, like any other project configuration.

## When something is wrong

- `aflow validate <name>` names the file, line and step. Fix that first; it catches unknown keys, unknown agents, bad references and wrong argument counts before any agent runs.
- A run that stopped prints `aflow resume <id>`. The session folder under `~/.aflow/sessions/` has a log per step attempt, including the exact prompt each agent received.
- "agent ... finished without any reply" or "exited with code N" is a problem with that agent CLI (sign-in, quota, flags), not with the workflow. The log shows the command that ran; override the agent under `agents:` if its flags need changing.
- A new component folder that is not committed yet is missing from a worktree. Commit it, or run with `--workspace .`.

## Useful commands

```text
aflow list                         workflows runnable from here
aflow --create <name>              start one from a commented template in an editor
aflow validate <name>              check without running
aflow <name> [args] --dry-run      show every command and prompt, run nothing
aflow <name> [args] -m "..."       add a note for this run
aflow <name> [args] --edit         edit this run's copy of the workflow first
aflow resume <session> [-m "..."]  continue a run that stopped
aflow guide                        print this guide
```
