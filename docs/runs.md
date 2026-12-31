# Runs

A **run** is one request to one agent. An **execution** is one Job of it: a run has more than one after a relaunch, an answered question or a fix round. The design is in kruzer-platform: the phase 2 plan, Q1, D19 and D22.

## The record

Postgres, in the CloudNativePG cluster `runtime-db` of this namespace: the tables `runs`, `executions` and `publications` (`internal/runs/migrations`). It has **no backup** in phase 2: losing it loses the queue and the history.

| Status of a run | Meaning |
|---|---|
| `queued` | It waits for its turn, oldest first |
| `running` | One of its executions is running (**two at most, in all**), or its result is being published, or the CI of its pull request has not ended |
| `question` | The agent asked something and waits for the answer |
| `completed`, `incomplete`, `failed` | It ended, as [the contract](sandbox-contract.md) says |

The runtime's own reasons for `failed`:

| Reason | Meaning |
|---|---|
| `repo_not_allowed` | No agent works on that repo (see "GitHub"), or it does not exist |
| `launch` | The sandbox could not be started: the agent has no model, the repo has no commits, or Kubernetes refused the Job |
| `job_missing` | It was running, and its Job does not exist |
| `no_result` | Its Job ended without a result |
| `deadline` | Its Job reached its limit, 30 minutes |
| `evicted` | Its node threw the pod out, for its disk or for memory |
| `node_lost` | Its node was lost, twice |
| `patch_…` | The patch was refused: see "What may be published" |
| `filter_failed` | The filter for secrets did not work, so nothing was published |
| `branch_moved` | Somebody else pushed to the run's branch |
| `push_refused` | A rule of GitHub does not take the commit |
| `publish_crashed` | The runtime ended three times in a row in the middle of publishing it, or of following its CI |
| `publish_expired` | It could not be published in 24 hours |
| `not_a_publisher` | Its agent may not publish |
| `fake_launcher` | It was asked for before the runtime had a real launcher |

## The Jobs

One Job per execution, `run-<run>-<execution>` in the namespace `agent-runs`, with a Secret of the same name that has the task and the result token. The Secret is deleted as soon as the execution is over, and at the latest with its Job, one hour after it ended.

**Only the runtime launches there**: any other Job in that namespace is deleted within seconds.

When it starts, and then every 5 seconds or when a Job ends, the runtime compares the record with the Jobs:

- a running execution **with no Job** ends as failed, `job_missing`;
- one whose Job **ended without a result** ends as failed, or is launched again if its node was lost;
- one whose Job **has no Secret**, because the runtime ended while it was creating them, ends as failed, `launch`;
- a Job **with no execution** in the record, or still running for one that is over, is deleted. After a result, the pod has 30 seconds to end by itself; its place is already free, so for that moment there can be one sandbox more.

If GitHub does not answer when a run starts, the run goes back to the queue and waits.

If it cannot list the Jobs, it changes nothing, starts nothing and tries again; at the start, it is not ready until it can. Only one runtime works at a time: it holds a lock in the database, and another one waits, not ready, until it is free.

### Launched again, once

Only if the pod itself proves that its node was lost (D19), because an agent can cause everything else:

| What the pod says | Then |
|---|---|
| Condition `DisruptionTarget` with the reason `DeletionByPodGC`: its node does not exist | Launched again |
| The same condition with `TerminationByKubelet`, and the pod's reason `Terminated`: its node is shutting down | Launched again |
| The pod's reason `Evicted`: disk or memory | `evicted` |
| Anything else (an exit code, a drained or unreachable node, no pod to look at) | `no_result` |

The run goes back to the front of the queue and starts from scratch: the same run id, the next execution number, another token and the repo's last commit at that moment. The proof is only in the pod, which disappears soon, so the runtime watches the pods and logs what it saw (`a pod did not end by itself`). If the pod is gone before the runtime sees it (because it was restarting, for example), the proof is lost and the run fails.

## GitHub

The runtime is the App `kruzer-agents` (kruzer-platform ADR 0019), and only it has the key. For each step it mints a token for **one repo and the permissions of that step** (`internal/github`):

| Step | Permissions | Who has it |
|---|---|---|
| Clone a private repo | `contents: read` | The sandbox, in its Secret. A public repo needs none |
| Push the branch and open the pull request | `contents: write`, `pull_requests: write` | The runtime, once the patch is checked |
| Read the CI and its logs | `actions: read`, `pull_requests: read` | The runtime |

**Agents only work on the organization's services**: repos with the topic `kruzer-service` and without `kruzer-platform-component` (plan D16), and not archived. The runtime reads the topics each time it mints a token, with one that only reads that repo's metadata and that nothing else uses. For any other repo the run fails with `repo_not_allowed`, `noop`'s runs too.

The key is read when the runtime starts: after a rotation, restart it. A sandbox's read token ends by itself, an hour after it was made.

The runtime never merges, approves or labels: it has no code for it.

## The internal API

On port 8080, with `Authorization: Bearer <token>`. The token is the value `runtime-api-token` of kruzer-platform's catalog of secrets.

| Call | What |
|---|---|
| `POST /v1/runs` with `{"agent", "repo", "request"}` | Queues a run: `201` and the run. The agent must have the trigger `api`; `repo` is `owner/name` |
| `GET /v1/runs` | The last 50 runs, the newest first |
| `GET /v1/runs/<id>` | One run, with its `branch`, `pullRequest` and `fixRounds` if it published |

`request` is untrusted text, and no answer repeats it. `503` means that the database does not answer, and `429` that 100 runs already wait.

## The results' port

On port 8081, the only one that the sandboxes reach. It has the two `POST`s of [the contract](sandbox-contract.md), at `/v1/executions/<run>/<execution>/result` and `/transcript`, and nothing else.

- **The token** is of one execution, and only its hash is in the record. It is worth nothing for another execution, nor once the runtime closed its own.
- **The result** closes the execution with its status and the code of its reason. Of the rest, only what is going to be published is kept (see "What may be published").
- **The transcripts** stay in memory, the last four, and a restart loses them, until T10f stores them.
- **Limits**, because an agent's code can reach it: 32 connections in all and 4 from one address (the others are closed at once, and counted in `kruzer_results_connections_refused_total`), one minute for each request, one body at a time for each execution and two in all, and two queries to the database at once. Every refusal waits a second and closes its connection.

## The agents

One file per agent, `agents/<name>.yaml`, part of the binary. The runtime does not start if one is wrong.

| Field | What |
|---|---|
| `name`, `description` | `name` is the file's name |
| `output` | `patch` or `review` |
| `triggers` | How it can be started: `api`, `slack`, `webhook` |
| `model` | An alias of the model gateway. Without one, no sandbox starts: its runs fail with `launch` |
| `prompt` | What to do. Trusted: never text from outside |
| `tools.harness`, `tools.mcp`, `limits` | As `allowedTools` and `limits` in [the contract](sandbox-contract.md) |

**The platform side.** What an agent may reach and spend is in kruzer-platform (`platform/agents`, `platform/litellm`). The runtime checks that it exists: an agent with a `model` needs its key in `AGENT_KEYS_DIR`, from an ExternalSecret, or the runtime does not start. The PR that adds an agent adds its line there. Extra hosts are only declared in kruzer-platform: the runtime cannot read network policies, so here they would promise something nobody checks.

`noop` is the diagnostic agent: a run of it goes through the queue, the sandbox, the model and the result, and changes no repo. As it leaves no commit, **a healthy run of it ends as `failed`, with `invalid_output`**: the contract has no success without a patch. That reason alone does not prove it, because an answer without the right format gets it too: look also at what the run did (how long it took, what it spent, its pod). While T10c is tested it has `Bash`, and runs the command its request gives, which may ask for another end (`time_limit`, `evicted`): use it only with a service made for tests.

## What may be published

Only the patch of a `completed` execution, and only if its agent has `publish: true` (`agents/<name>.yaml`). It is off by default, and `noop` does not have it: of any other result, nothing is kept.

The patch and its summary wait in Postgres, in the table `publications`, and a row lives only while its run does:

- **published**: the patch and the summary are deleted, in the same transaction that writes the pull request down;
- **refused**, or the run ends for any other reason: the whole row is deleted with it;
- **GitHub does not take it**: it is tried again, every 10 minutes at most. After 24 hours, and at least one attempt, the run fails with `publish_expired`, and the row is deleted.

The runtime (`internal/publish`) publishes one at a time, apart from the queue. After a restart it does the step again: the same patch gives the same commit, and a branch has only one pull request. The texts of the request and of the agent go in the pull request as plain text, so that no mention, link or `[skip ci]` in them counts. Not even in `main`, if the repo makes that text the message of the commit: `#5` goes as `# 5`.

**The patch** of a sandbox becomes one commit of `kruzer-agents[bot]`, whatever commits it had. It is applied in a repo without a working tree, so no hook, filter or configuration of the repo runs. What is checked is the tree it leaves, however it got there. It is refused if:

| Reason | When |
|---|---|
| `patch_does_not_apply` | It is not a series, does not apply on its base commit, or writes outside the repo or in `.git` |
| `patch_empty` | It changes nothing in the end |
| `patch_forbidden` | It changes `.github/workflows/` or `.github/actions/` (also by a rename or a link) or the submodules, or adds a link that leaves the repo or goes through another link, or a file whose name has characters that cannot be shown. Also if the repo's own workflows are links |
| `patch_too_large` | More than 100 commits, 1,000 files, 1,000 directories or 10 MiB of changed files, the old and the new ones; a file more than 40 directories deep; commits that write over 100 MiB to the disk; more than 4 minutes to check; or the repo has a file over 32 MiB. A file that several commits change counts once for each |
| `patch_secret` | The filter found a secret in the changed files, their names or the commit's message, or what the run received anywhere in the series; or a file is a store of keys (`.p12`, `.pfx`) |

**The filter for secrets** looks for the exact values that the run received (also in hexadecimal and base64; but not the token that reads a private repo, which ends within the hour), and then for what gitleaks' default rules find. The repo's own `.gitleaks.toml` and `gitleaks:allow` do not count, and of a `go.sum` only its hashes are left out. A key that a changed file already had is not the agent's doing. If the filter fails, nothing is published: each time, it has to find a fake key placed at the end. It is a filter, not a guarantee.

Git and gitleaks read what a model wrote, so the kernel limits the memory and the CPU of each call (`internal/child`). A patch that takes git over them is refused as `patch_does_not_apply`.

A run only pushes to its branch, `agent/<run-id>`, and never overwrites what somebody else put there.

## The CI, and the fix rounds

The run follows the workflows that its own pull request started on its last commit, every 30 seconds and for one hour at most. Then it is `completed`, with a reason if the CI is not green:

| Reason | Meaning |
|---|---|
| none | Green |
| `ci_red` | It still fails after two fix rounds, no log says why, or a fix round left nothing to publish |
| `ci_stopped` | Cancelled, or waiting for a person |
| `ci_none` | No workflow started in 10 minutes |
| `ci_timeout` | It did not end in an hour |
| `pr_closed` | A person closed or merged the pull request before |

If it fails, the run goes back to the queue, **twice at most**: the same agent gets its own last commit as the base and the end of the failed jobs' logs as untrusted data (`ci_log`), and what it makes is one more commit on the same branch. If a fix round does not end well, the run ends as that execution did, and the pull request stays.

## Metrics

Read from the database at each scrape, so a restart loses none.

| Metric | What |
|---|---|
| `kruzer_runs_total{agent,status}` | Runs that ended |
| `kruzer_run_duration_seconds{agent}` | From the first execution's start to the end |
| `kruzer_run_fix_rounds_total{agent}`, `kruzer_run_relaunches_total{agent}` | Fix rounds, and relaunches after a lost node |
| `kruzer_runs_queued`, `kruzer_executions_running` | The queue now |
| `kruzer_runs_database_up` | 0 if the database did not answer: the others are missing then |
