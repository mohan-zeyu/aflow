# The demo recording

`docs/demo.gif` is produced by `record.py`. It runs the real `aflow` binary in a
pseudo-terminal, in a throwaway repository, with the stand-in agents from
`testdata/bin` first on `PATH`. No model is called.

- `workflows/` holds the two workflows the demo runs (copied into the throwaway
  repository as `.aflow/workflows/fix_issue.yaml` and
  `services/billing/.aflow/workflows/fix.yaml`).
- `replies/<agent>.<n>` scripts what the n-th call of each stand-in agent prints
  and how long it takes.
- `bin/pytest` is a stand-in test command that fails once and then passes.

Everything aflow prints in the recording is its real output; only the agents'
replies, the test results and the timing are scripted.

```bash
uv run --no-project --with pillow --with fonttools python docs/demo/record.py
```
