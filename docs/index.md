# kruzer-agent-runtime

Kruzer's agent runtime: receives triggers from Slack and webhooks and runs each agent as a sandboxed Job.

## Endpoints

| Path | What |
|---|---|
| `GET /hello?name=<name>` | Example endpoint: replace it with the service's API |
| `GET /healthz` | Liveness: the process is up |
| `GET /readyz` | Readiness: ready to receive traffic |
| `GET /metrics` | Prometheus metrics (scraped by the platform) |

## Run it

```sh
make run          # on :8080
make verify       # format, vet, lint and tests
```

What goes into a sandbox and what comes out: [Sandbox contract](sandbox-contract.md). The image that fulfils it: [Sandbox image](sandbox-image.md).

How to work in this repo: [AGENTS.md](https://github.com/kruzer-platform/kruzer-agent-runtime/blob/main/AGENTS.md).
