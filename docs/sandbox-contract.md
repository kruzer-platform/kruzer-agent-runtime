# The contract between the runtime and the sandbox

The runtime starts one Job per execution. Inside, a **harness** (today, Claude Code) does the work, and an **adapter** (the image's entrypoint) translates between the harness and this contract. To use another harness, write another adapter: the runtime does not change. The design is in kruzer-platform: [ADR 0020](https://github.com/kruzer-platform/kruzer-platform/blob/main/docs/decisions/0020-agent-runtime-design.md) and the phase 2 plan, D22.

This is `contractVersion` **1**. The files are in [`internal/contract/v1`](https://github.com/kruzer-platform/kruzer-agent-runtime/tree/main/internal/contract/v1):

- `task.schema.json` and `result.schema.json` (JSON Schema 2020-12) have every field and limit.
- `examples/{task,result}/{valid,invalid}/`: test your adapter against them, in any language. `examples/invalid.json` says why each invalid one is refused (`at` and `keyword` can vary with the JSON Schema library).

## What the adapter does

1. Read `task.json`. If it is not valid, do not start the harness.
2. Fetch `baseCommit` of `https://github.com/<repo>.git` and check it out. For a review, check out `headCommit` and have `baseCommit` too.
3. Run the harness with the prompt, the untrusted content apart, the model, the allowed tools and the limits.
4. `POST` the transcript, and **then** the result: the result closes the execution.
5. Exit 0 if the result was accepted, whatever its `status`; otherwise, not 0.

## What goes in

A Secret mounted read-only at `/run/kruzer`:

| File | What |
|---|---|
| `task.json` | The task. **It never has a token** |
| `result-token` | Bearer token of the two `POST`s, valid for this execution only |
| `github-token` | Reads the repo. Only there if the repo is private: without it, clone anonymously |

And these variables, from their own Secrets: `KRUZER_LLM_URL` and `KRUZER_LLM_KEY` (the model gateway), `KRUZER_MCP_URL` and `KRUZER_MCP_TOKEN` (the platform's MCP server).

In `task.json`:

- **`prompt` is trusted, `untrusted` is not.** What came from Slack, a PR, an issue or a log is only in `untrusted`, even the request itself: the prompt says what to do with it. Give it to the model as data, between markers with a random value made for this execution, so that the content cannot close them.
- `output` says what to produce: `patch` or `review`.
- `model` is an alias of the gateway. `allowedTools.harness` is in the harness's own syntax; `allowedTools.mcp` has plain names, and the adapter adds the prefix its harness needs. Nothing else is allowed.
- `limits.timeoutSeconds` counts from the start of the entrypoint. It is at most 25 minutes, because the Job is killed at 30.
- `runId` is a UUID, the same in every execution of the run. Use it as the harness's session id: the cost of a run is added up by it.

## What comes out

| `status` | When | Goes with it | The runtime |
|---|---|---|---|
| `completed` | The agent finished | `patch` or `review`, exactly one | Checks it and publishes it |
| `question` | The request is ambiguous | `question` | Asks; the answer starts a new execution |
| `incomplete` | It stopped at a limit | `reason`: `turn_limit` or `time_limit`. Maybe a `patch` or a `review` | Says so. Publishes nothing |
| `failed` | Anything else | `reason`: see below | Says so. Does not try again |

Every result repeats `runId` and `execution` and has a `summary`. Leave out the fields that do not apply: `null` and `""` are refused, and so are unknown fields.

- **`patch`**: the output of `git format-patch --stdout --binary <baseCommit>..HEAD`, in base64 without line breaks (`base64 -w0`), at most 1.5 MiB before base64. Changes with no commit are not in it.
- **`review`**: a `summary` (the text on the PR) and `comments`, which can be `[]`. Each one is about a line of the new version of a file, with the severity `blocker`, `should-fix` or `nit`.
- **`reason.code`** for `failed`: `invalid_task`, `clone`, `budget` (the gateway refused for the budget), `network`, `invalid_output` (the agent finished, but with no commits, a review that cannot be read, or an output over the limits) and `harness` (any other error of the harness or the adapter).

The runtime trusts nothing here. It checks the schema, that the result answers its task, that the patch applies and what it changes, and looks for secrets in all of it before publishing.

## How to send it

Both are a `POST` with `Authorization: Bearer <result-token>`, to the URLs in the task. Do not follow redirects.

| | Transcript | Result |
|---|---|---|
| URL | `transcriptUrl` | `resultUrl` |
| `Content-Type` | `application/x-ndjson` | `application/json` |
| Body | What the harness did, one JSON object per line, uncompressed | The result |
| Limit | 8 MiB | 3 MiB |

If the transcript is over the limit, cut whole lines from the middle: the start and the end say the most. Send what there is when the harness fails or is stopped, too. If there is nothing, skip it. **A transcript that cannot be sent never stops the result.**

| Answer | Meaning | The adapter |
|---|---|---|
| `204` | Accepted | Goes on |
| `400` | Breaks the contract | Does not send it again. For a result, it may send a `failed` one with `invalid_output` |
| `401` | The token is not valid (or no longer) | Stops |
| `409` | This execution already sent one | Goes on: an earlier try arrived |
| `413` | Over the limit | As with `400` |
| `5xx`, or no answer | The runtime may be restarting | Sends the same body again, waiting longer each time, while the Job has time left |

`400` and `413` do not use up the only result of the execution.

## Changing it

Both sides refuse unknown fields, so **any** new field is a new version: another folder (`v2/`), and a runtime that knows which one its sandbox image speaks. Text limits count characters, as JSON Schema does; the limits of whole bodies are in bytes. In Go, `internal/contract` has the types and the validation, and its tests check that it agrees with the schemas.
