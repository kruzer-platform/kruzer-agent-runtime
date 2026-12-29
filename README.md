# kruzer-agent-runtime

Kruzer's agent runtime: receives triggers from Slack and webhooks and runs each agent as a sandboxed Job.

Today it takes runs through its internal API, queues them, keeps their record in Postgres, and runs each one as a Job in Kubernetes ([docs/runs.md](docs/runs.md)). It publishes nothing yet: the branch, the pull request and Slack are next (kruzer-platform, phase 2, T10d and T10e).

Created from the Kruzer "Go service" template. It runs on the Kruzer platform: Argo CD deploys it, Prometheus scrapes its metrics and the portal shows its pods, deploy status and docs.

- How to work here (people and agents): [AGENTS.md](AGENTS.md)
- Docs: [docs/index.md](docs/index.md), also in the portal (TechDocs)
