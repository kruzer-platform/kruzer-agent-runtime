# The sandbox image

`ghcr.io/kruzer-platform/kruzer-agent-runtime-sandbox:<commit SHA>`: where one execution of an agent runs. Its entrypoint is the adapter of the [contract](sandbox-contract.md) for Claude Code. CI builds it from the same commit as the runtime, with the same tag, so that the two always match. The design is in kruzer-platform's phase 2 plan (Q7, D7, D9, D20, D22 and A8).

## What is inside

- Claude Code (one version, checked by hash), `git`, `gh`, Go, `make` and gcc (for the race detector). No Node.
- `/opt/kruzer/primer.md`: what every Kruzer agent is told, before its own prompt.
- `/opt/kruzer/caches`: Go's module and build caches and golangci-lint, for a service of the Go template. The entrypoint links them in `HOME`. `go mod verify` does not work on them, because the modules are links and their zips are not there. With them, an agent's first `make verify` takes seconds instead of 6 or 7 minutes.
- No credential of any kind.

## How to run it

What the Job has to give it, besides the contract's Secret and variables:

| | |
|---|---|
| User | 65532, the image's own. Everything else as in D9: read-only root filesystem, no capabilities, no privilege escalation |
| Empty volumes that can be written | `/work`, `/home/agent` and `/tmp`. Programs run from them: they cannot be `noexec`. `HOME` cannot be another path: Go's caches only hit at the paths they were built with |
| Command and arguments | None: the entrypoint takes everything from the contract |
| Resources | D9's: 1 CPU, 1.5 GiB, `GOMEMLIMIT` and `GOFLAGS=-p=2` |

| Exit code | Meaning |
|---|---|
| 0 | The runtime has the result, whatever its status |
| 1 | The result was not delivered: refused, or the pod was told to stop |
| 2 | There was no task to answer: no token, no `task.json`, another version, or no readable address in it |

**When the pod is told to stop** (`SIGTERM`: its node goes away, or the Job reached its limit) while the agent works, the adapter sends the transcript and **no result**. A `failed` one would close the execution, and the runtime could not launch it again after losing a node (D19). If the agent had already ended, it goes on trying to send the result until it is killed.

## How Claude Code runs

- `--bare`, with `--permission-mode dontAsk`: what the task does not allow is refused. The repo's own `.claude/settings.json`, hooks, `.mcp.json` and `CLAUDE.md` do nothing, since a pull request can change them. The primer tells the agent to read `AGENTS.md`.
- **With `--bare`, this version only has the tools `Bash`, `Edit` and `Read`.** `Write`, `Grep` and `Glob` can be in `allowedTools.harness`, but they are not there: the adapter's log says which ones are missing. `Edit` creates files, and with `Bash` Claude Code searches with `grep` and `find`.
- The answer comes from `--json-schema`, not from text: `structured_output` in the last line of `stream-json`.
- Every model that Claude Code may choose is the task's alias. A new alias in LiteLLM needs its family in `families` (`internal/sandbox/harness.go`).
- If the gateway does not answer, Claude Code tries again for some minutes before giving up (`network`).
- The transcript has some lines of the adapter's own, with a `type` that starts with `kruzer_`: lines that were cut, text that was not JSON, and what Claude Code wrote to stderr.
- `gh` has no login, and a private repo's token is only used to clone it.

## Changing versions

- **Claude Code, `gh`**: the version and the hashes in `sandbox/Dockerfile`, and `claudeVersion` in `sandbox/e2e`. Then `make sandbox-image sandbox-check`: it notices if the options, the tools or the last line changed.
- **Go, golangci-lint or the template's dependencies**: `sandbox/Dockerfile` and `sandbox/warm`, together with the template (kruzer-portal). With other versions nothing breaks, but the caches do not hit. `sandbox-check` measures `make verify` with the versions of this repo, not with the template's: nothing checks yet that both are the same.
