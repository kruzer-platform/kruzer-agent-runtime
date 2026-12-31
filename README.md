# kruzer-agent-runtime

Kruzer's agent runtime: receives triggers from Slack and webhooks and runs each agent as a sandboxed Job.

Today it takes runs through its internal API, queues them, keeps their record in Postgres, and runs each one as a Job in Kubernetes ([docs/runs.md](docs/runs.md)). For an agent that publishes, its patch becomes a pull request, whose CI it follows. No agent does yet, and Slack is next (kruzer-platform, phase 2, T13 and T10e).

Created from the Kruzer "Go service" template. It runs on the Kruzer platform: Argo CD deploys it, Prometheus scrapes its metrics and the portal shows its pods, deploy status and docs.

- How to work here (people and agents): [AGENTS.md](AGENTS.md)
- Docs: [docs/index.md](docs/index.md), also in the portal (TechDocs)
