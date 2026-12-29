# Runs

A **run** is one request to one agent. An **execution** is one Job of it: a run has more than one after a relaunch, an answered question or a fix round. The design is in kruzer-platform: the phase 2 plan, Q1, D19 and D22.

## The record

Postgres, in the CloudNativePG cluster `runtime-db` of this namespace: the tables `runs` and `executions` (`internal/runs/migrations`). It has **no backup** in phase 2: losing it loses the queue and the history.

| Status of a run | Meaning |
|---|---|
| `queued` | It waits for its turn, oldest first |
| `running` | One of its executions is running. **Two at most, in all** |
| `question` | The agent asked something and waits for the answer |
| `completed`, `incomplete`, `failed` | It ended, as [the contract](sandbox-contract.md) says |

The runtime's own reasons for `failed`: `launch` (the Job could not be created), `job_missing` and `no_result` (below).

## When the runtime starts

It compares the record with the Jobs before it starts anything, and is not ready until it has:

- a running execution **with no Job** ends as failed, `job_missing`;
- one whose Job **ended without a result** ends as failed, `no_result`;
- a Job **with no execution** in the record, or still running for one that is over, is deleted.

If it cannot list the Jobs, it changes nothing and tries again. Only one runtime works at a time: it holds a lock in the database, and another one waits, not ready, until it is free.

The same comparison runs again if the database fails while a run is being started.

**Until the launcher is real (T10c), no run ends by itself**: two runs hold both places until someone ends their Jobs in the table `fake_jobs` and restarts the runtime.

## The internal API

On port 8080, with `Authorization: Bearer <token>`. The token is the value `runtime-api-token` of kruzer-platform's catalog of secrets.

| Call | What |
|---|---|
| `POST /v1/runs` with `{"agent", "repo", "request"}` | Queues a run: `201` and the run. The agent must have the trigger `api`; `repo` is `owner/name` |
| `GET /v1/runs` | The last 50 runs, the newest first |
| `GET /v1/runs/<id>` | One run |

`request` is untrusted text, and no answer repeats it. `503` means that the database does not answer, and `429` that 100 runs already wait.

## The results' port

On port 8081, the only one that the sandboxes reach. It has the two `POST`s of [the contract](sandbox-contract.md), at `/v1/executions/<run>/<execution>/result` and `/transcript`, and nothing else.

- **The token** is of one execution, and only its hash is in the record. It is worth nothing for another execution, nor once the runtime closed its own.
- **The result** closes the execution with its status and the code of its reason. Nothing else of it is kept yet: publishing it is T10d's.
- **The transcripts** stay in memory, the last four, and a restart loses them, until T10f stores them.
- **Limits**, because an agent's code can reach it: 32 connections in all and 4 from one address (the others are closed at once, and counted in `kruzer_results_connections_refused_total`), one minute for each request, one body at a time for each execution and two in all, and two queries to the database at once. Every refusal waits a second and closes its connection.

## The agents

One file per agent, `agents/<name>.yaml`, part of the binary. The runtime does not start if one is wrong.

| Field | What |
|---|---|
| `name`, `description` | `name` is the file's name |
| `output` | `patch` or `review` |
| `triggers` | How it can be started: `api`, `slack`, `webhook` |
| `model` | An alias of the model gateway. Without one, the agent never calls a model |
| `prompt` | What to do. Trusted: never text from outside |
| `tools.harness`, `tools.mcp`, `limits` | As `allowedTools` and `limits` in [the contract](sandbox-contract.md) |

**The platform side.** What an agent may reach and spend is in kruzer-platform (`platform/agents`, `platform/litellm`). The runtime checks that it exists: an agent with a `model` needs its key in `AGENT_KEYS_DIR`, from an ExternalSecret, or the runtime does not start. The PR that adds an agent adds its line there. Extra hosts are only declared in kruzer-platform: the runtime cannot read network policies, so here they would promise something nobody checks.

`noop` does nothing: it checks the runtime itself.

## Metrics

Read from the database at each scrape, so a restart loses none.

| Metric | What |
|---|---|
| `kruzer_runs_total{agent,status}` | Runs that ended |
| `kruzer_run_duration_seconds{agent}` | From the first execution's start to the end |
| `kruzer_run_fix_rounds_total{agent}`, `kruzer_run_relaunches_total{agent}` | Fix rounds, and relaunches after a lost node |
| `kruzer_runs_queued`, `kruzer_executions_running` | The queue now |
| `kruzer_runs_database_up` | 0 if the database did not answer: the others are missing then |
