# kruzer-agent-runtime

Kruzer's agent runtime: receives triggers from Slack and webhooks and runs each agent as a sandboxed Job.

It is being built (kruzer-platform, phase 2). Today it takes runs through its internal API, queues them, keeps their record, and runs each one in a sandbox. Its only agent is `noop`, the diagnostic one, which **publishes nothing** ([Runs](runs.md), "The agents").

## Two ports

| Port | Path | What |
|---|---|---|
| 8080 | `/v1/…` | The internal API: starts runs and shows them. It asks for a token ([Runs](runs.md)) |
| 8080 | `GET /healthz` | Liveness: the process is up |
| 8080 | `GET /readyz` | Readiness: `{"database":"up"}`; 503 with `down`, or with `starting` until the record agrees with the Jobs |
| 8080 | `GET /metrics` | Prometheus metrics (scraped by the platform) |
| 8081 | (none yet) | What the sandboxes send, and nothing else: the only port they reach |

## Configuration

| Variable | What |
|---|---|
| `PORT`, `RESULTS_PORT` | The two ports: 8080 and 8081 if not set |
| `API_TOKEN` | The internal API's token, 32 characters or more. Without it the runtime does not start |
| `DATABASE_URL` | Postgres. If not set, the standard `PG*` variables, as in the cluster |
| `AGENT_KEYS_DIR` | A folder with one file per agent, its key for the model gateway: `/run/agent-keys` if not set |

## Run it

```sh
make verify       # format, vet, lint and tests
make db-check     # the tests that need a Postgres (Docker)
make run          # needs a Postgres, a cluster and more: see AGENTS.md
```

What goes into a sandbox and what comes out: [Sandbox contract](sandbox-contract.md). The image that fulfils it: [Sandbox image](sandbox-image.md).

How to work in this repo: [AGENTS.md](https://github.com/kruzer-platform/kruzer-agent-runtime/blob/main/AGENTS.md).
