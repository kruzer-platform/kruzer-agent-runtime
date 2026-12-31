# AGENTS.md — kruzer-agent-runtime

How to work in this repo, for people and AI agents. Read it before changing anything.

**kruzer-agent-runtime**: Kruzer's agent runtime: receives triggers from Slack and webhooks and runs each agent as a sandboxed Job.

A **platform component** (kruzer-platform ADR 0018), created from the Kruzer "Go service" template. It runs on the Kruzer platform: Argo CD deploys it from this repo, Prometheus scrapes its metrics, and the portal (Backstage) shows its pods, deploy status, links and docs.

## Commands

| Command | What it does |
|---|---|
| `make verify` | **The single verification command**: format check, `go vet`, golangci-lint and tests with the race detector. It must pass before every PR; CI runs the same. |
| `make db-check` | The tests of the record of runs against a real Postgres, in a throwaway container (needs Docker). `make verify` skips them; CI runs both |
| `make kube-check` | The queue, the launcher and the results' port against a real Kubernetes (k3s), in throwaway containers: a lost node, an eviction, the time limit and a restart (about 2 minutes; needs Docker). CI runs it |
| `make run` | Runs the service on `:8080` and `:8081`. It needs a Postgres (`DATABASE_URL`), `API_TOKEN`, and a cluster: `LAUNCHER_KUBECONFIG` (never your own kubeconfig by default) and `SANDBOX_IMAGE`; `AGENT_KEYS_DIR` with a file for each agent that has a model (`noop`; any text will do, only its presence is checked); and a GitHub App: `GITHUB_APP_ID`, `GITHUB_INSTALLATION_ID` and `GITHUB_APP_KEY_FILE` |
| `make risk-check` | Self-test of `.github/risk-tiers`: run it when you add a file or change the tiers; CI runs it too |
| `make test` | Tests only |
| `make lint` | golangci-lint only (pinned version, run with `go run`: no install needed) |
| `make build` / `make image` | Binary in `bin/server` / container image |
| `make sandbox-image` | The sandbox image, for your machine's architecture only (about 10 minutes the first time) |
| `make sandbox-check` | Runs that image, with its real Claude Code, against a fake runtime, model gateway, MCP server and GitHub. No credential needed; CI runs it on both architectures |

Requirement: Go (version in `go.mod`) and git; `make run` also needs gitleaks (`GITLEAKS`). The tests build gitleaks themselves. Nothing else, except Docker for the images, `make db-check` and `make kube-check`.

## Layout

```
agents/              one <name>.yaml per agent: its prompt, tools and limits (docs/runs.md)
cmd/server/          main: config from env, routes, graceful shutdown
cmd/sandbox/         main of the sandbox image's entrypoint
internal/agent/      reads and checks agents/
internal/httpapi/    HTTP: the API, /healthz, /readyz, /metrics, and the results' port (+ tests)
internal/launcher/   starts the Jobs in Kubernetes, and says how they ended
internal/runs/       the record of runs, the queue, the comparison with the Jobs, the run metrics; SQL in migrations/
internal/github/     the App kruzer-agents: a token for each step, pull requests, the CI and its logs
internal/patch/      a sandbox's patch: applied without running anything, checked, and pushed
internal/child/      runs git and gitleaks with limits of memory and CPU
internal/visible/    tells the text that a person sees from what only a program reads
internal/secrets/    the filter for secrets, with gitleaks (its version, in gitleaks.version)
internal/publish/    a run's result: from its patch to a pull request with its CI ended
internal/contract/   runtime-sandbox contract: Go types, and in v1/ the JSON Schemas and examples
internal/sandbox/    the entrypoint: the adapter between the contract and Claude Code
test/kube/           make kube-check: its test, a stand-in for the sandbox, a copy of the platform's rules
sandbox/             the sandbox image: Dockerfile, the Kruzer primer, what warms its caches, its tests
deploy/base/         Kubernetes manifests that do not depend on the environment
deploy/overlays/     one folder per environment: only the differences (image tag, sizing)
docs/                TechDocs, shown in the portal
catalog-info.yaml    the service in the portal's catalog
```

## Conventions

- **Handlers** live in `internal/httpapi`, with a test next to them (`net/http/httptest`). Every route goes through `instrument`, so it gets request metrics.
- **Configuration from environment variables** only (for example `PORT`). Secrets too: they arrive as environment variables or files at runtime (External Secrets), never in code, images or Git.
- **Logs**: `log/slog` in JSON to stdout, with fields instead of formatted strings.
- **Errors** are returned, not ignored: golangci-lint (errcheck, gosec) enforces it.
- **The two ports**: `ResultsHandler` (8081) is open to code an agent wrote. Only what a sandbox sends goes there, it is all untrusted, and no log line or answer repeats it.
- **The database's schema** changes with a new file in `internal/runs/migrations`; one that is in `main` is never edited.
- Keep dependencies few. If you add one, `go mod tidy` and commit `go.sum`.

## Deployment

- A merge to `main` makes CI build and push `ghcr.io/kruzer-platform/kruzer-agent-runtime:<commit SHA>` and `ghcr.io/kruzer-platform/kruzer-agent-runtime-sandbox:<commit SHA>` (amd64 + arm64) and, only once both are published, open a **bump PR** (label `deploy-bump`) that sets that same tag in both dev overlays, `deploy/overlays/local/kustomization.yaml` and `deploy/overlays/staging/kustomization.yaml`; `scripts/check-bump.sh` makes sure it changes both and nothing else. Once Juank adds `human-approved` to it, it merges itself and Argo CD deploys it within minutes. **Never edit `newTag` by hand**, never push to a `deploy/bump-*` branch, and never re-run an old CI run of `main` (it would open a bump to an older image).
- `deploy/base` holds everything that does not depend on the environment and **never an image tag**. The namespace and the Ingress host are set by the platform.
- **Another environment** (for example `prod`) is a new overlay, `deploy/overlays/prod/`, with `resources: [../../base]` and its own `newTag`. Promoting a version is a PR that sets there a SHA already running in the dev environments (`local`, `staging`): the same image, never rebuilt. A PR to `prod` needs a human's approval.
- The pod is hardened (non-root, read-only root filesystem, no capabilities, resource limits; its Kubernetes API token only reaches the Role `agent-runtime` in `agent-runs`). Keep it that way: if something needs to write, use an `emptyDir` volume.

## Security rules (mandatory)

1. **Never write secret values** in files, commits, PRs, issues or messages.
2. **gitleaks** runs in the pre-commit hook (`git config core.hooksPath .githooks`) and in CI. If it fails, nothing is committed.
3. **Never print secrets** in code, tests, logs or CI.
4. **`pull_request_target` only in `risk-tier.yml`**, which never checks out or runs the PR's code.
5. **Images without secrets**: the Dockerfile never receives one.
6. If a secret leaks: report it so it can be rotated. Removing it from the history is not enough.

## Pull requests

- **`main` only changes through a PR**: the `ci` and `risk-tier` checks must be green. Nobody can push to `main` or bypass the rule, people and agents alike.
- **`risk-tier`** labels every PR by the paths it touches (`.github/risk-tiers`; unlisted paths are high). A high one needs the label `human-approved`, which counts only from a user in `.github/approvers` and only on the commit it was added on. **Agents never add it, Claude Code included.** Juank merges every PR of this repo, low and medium ones too (a trust rule: the gate only enforces it for high); only bump PRs merge themselves, after his label.
- **Agents** open PRs with their own identity (`kruzer-agents[bot]`) and may review them. An agent never merges, never edits `.github/` or the CI to get around a check, and never edits `newTag`.
- One topic per PR, with a description of what and why.
- **End a fix with a lesson**: in the PR description, the symptom, the root cause and what now prevents it from happening again (a test, a check). If it applies beyond this repo, say so: it becomes a platform lesson.
- `make verify` green locally, then CI green, before asking for a merge.
- Commits follow Conventional Commits (`feat:`, `fix:`, `chore:`, `docs:`).
