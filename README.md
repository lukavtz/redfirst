# redfirst

**Tests that pass without the fix prove nothing.**

`redfirst` reverts every changed source file to the base branch, keeps the change's
tests, and reruns the suite. If the tests still pass, the change is not tested — and
your CI goes red.

```console
$ redfirst --base origin/main -- go test ./...
redfirst 0.1.3
base: main (a0157b2)
head: 802d259
changed: 2 files (1 tests, 1 source)
reverting 1 source files to a0157b2
run: go test ./...
--- FAIL: TestAnswer (0.00s)
    answer_test.go:7: Answer() = 0, want 42
FAIL
FAIL	demo	0.276s
FAIL
DETECTED: tests fail without the source change (exit 1)
```

Swap the assertion for one that passes on both revisions and the same change goes red:

```console
VACUOUS: tests pass with sources reverted to main
the change is not detected; the tests prove nothing about this diff
```

[![CI](https://github.com/lukavtz/redfirst/actions/workflows/ci.yml/badge.svg)](https://github.com/lukavtz/redfirst/actions/workflows/ci.yml)
![Go](https://img.shields.io/github/go-mod/go-version/lukavtz/redfirst)
![License](https://img.shields.io/github/license/lukavtz/redfirst)

## Why

Agent-written changes arrive with their own tests. Those tests often assert what the
new code does, not what it should do — and a green suite looks like proof.

`redfirst` adds the missing falsification step. A test is evidence only if it fails
when the behavior is absent.

It is deliberately not mutation testing: no per-mutant builds, no language plugins,
one extra test run. Use a mutation tool when you need to grade assertion quality;
use `redfirst` to stop changes whose tests cannot fail at all.

## Install

```sh
go install github.com/lukavtz/redfirst@latest
```

Requires Go 1.27.4+ at build time. The produced binary only needs `git`.

## Use

```sh
redfirst --base origin/main -- <your test command>
```

The command is everything after `--`: `go test ./...`, `pytest -q`, `bun test`,
`cargo test`, `make test`. `redfirst` does not know your framework.

| Flag            | Meaning                                                              |
| --------------- | -------------------------------------------------------------------- |
| `--base <ref>`  | Ref to compare against. Default: `origin/main`, `main`, `origin/master`, `master` |
| `--tests <re>`  | Test-file path regexp. Default covers `tests/`, `*_test.go`, `test_*.py`, `*.test.*`, `*.spec.*` |
| `--allow-dirty` | Run with uncommitted changes present                                  |
| `--json`        | Machine-readable result on stdout; child output on stderr             |

Exit codes: `0` detected, `1` vacuous, `2` error, `130` interrupted.

## How it works

```mermaid
flowchart LR
  A["git diff base...HEAD"] --> B["classify: tests vs source"]
  B --> C["snapshot source files"]
  C --> D["write source from base"]
  D --> E["run test command"]
  E -->|"fails"| F["detected: exit 0"]
  E -->|"passes"| G["vacuous: exit 1"]
  D --> H["restore snapshot"]
  E --> H
```

The diff and the revert both use the merge base of `--base` and `HEAD`, so a base
branch that advanced after the branch point does not change the "before" state.

The worktree is modified in place, so dependencies stay installed and the suite runs
exactly as it does in CI. A dirty worktree is refused; the snapshot is restored on
normal exit, on error, and on `SIGINT`/`SIGTERM`.

## In CI

```yaml
- uses: actions/checkout@v4
  with:
    fetch-depth: 0   # redfirst needs the base commit

- uses: actions/setup-go@v5
  with:
    go-version-file: go.mod

- run: go install github.com/lukavtz/redfirst@latest

- run: redfirst --base origin/${{ github.base_ref }} -- go test ./...
```

Run it after the normal test step: `redfirst` assumes the change's own tests pass on
`HEAD`. If they do not, the verdict is meaningless.

## Limits

- **Compile and import errors count as red.** A test that references a new symbol
  fails against the base, but that proves dependency, not that an assertion catches
  the bug. Review the diff when the failure is a build error.
- **In-place revert.** `kill -9` leaves the worktree reverted; run `git checkout -- .`
  to recover. Kill the tool, not the machine.
- **Non-test changes are reverted too**, including manifests and lockfiles. Usually
  safe because dependencies are already installed, but a change that depends on a
  new dependency at runtime will fail for the wrong reason.
- **One run, one signal.** A flaky suite can pass on the base by luck. Rerun before
  trusting a vacuous verdict.
- Submodules, symlinks, and generated files are out of scope in v1.

## License

MIT
