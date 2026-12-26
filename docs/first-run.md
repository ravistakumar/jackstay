# Your first run, and setting up a repository

The workflow file and the first command are in the [README](../README.md#start).

In a terminal, `jackstay run` follows the run and asks you at the gate:

```
gate review.1: [a]pprove [r]eject [v]iew [d]etach >
```

This workflow changes nothing, so the gate shows an empty diff: it is a
first check that your tests, the gate and the record work. Without a
terminal (in a script), `run` prints the run's ID and returns at once.

Commands get a reduced environment: `PATH`, `HOME`, `USER`, `SHELL`,
`LANG`, `LC_*`, `TMPDIR` and `TZ` from the shell that ran `jackstay run`.
If your tests need more (`GOCACHE`, `GOFLAGS`, `NODE_ENV`), name them in
the workflow's `env.pass`. When a stage fails, `jackstay show <run>` prints
its output and the end of its stderr.

The run works in its own git worktree on a branch `jackstay/<slug>-<id>`;
your checkout, index and current branch are never touched. Data lives in
`~/.jackstay` (or `$JACKSTAY_HOME`), outside the repository. From another
shell: `jackstay status`, `jackstay gates`, `jackstay approve review.1`,
`jackstay verify`.

## Setting up a repository

`jackstay init` writes `.jackstay/workflow.yaml`, the default pipeline
(spec, approve, implement, verify, review, approve, ship), and its three
prompts in `.jackstay/prompts/`, for you to edit. A repository with no
workflow file runs the same pipeline, built in. It detects the checks
from `go.mod`, `package.json`, `Cargo.toml`, `pyproject.toml`,
`pytest.ini` or a `Makefile`; `--check CMD` names them instead. Its
builder uses Claude Code, so `jackstay run` needs `claude` on your `PATH`;
its reviewer runs on Codex when `codex` is on your `PATH` too, and on
`claude` when it is not. Each runner has run live only in a short smoke
test: read "Claude Code" and "Codex" in [docs/usage.md](usage.md)
first.

**[Read the usage guide](usage.md)** for every command with real
output, the workflow reference, recovery and troubleshooting.
