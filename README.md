# kruzer-agent-runtime

Kruzer's agent runtime: receives triggers from Slack and webhooks and runs each agent as a sandboxed Job.

Today it takes runs through its internal API, queues them and keeps their record in Postgres. It starts no sandbox yet: the launcher is a fake one (kruzer-platform, phase 2, T10c).

Created from the Kruzer "Go service" template. It runs on the Kruzer platform: Argo CD deploys it, Prometheus scrapes its metrics and the portal shows its pods, deploy status and docs.

- How to work here (people and agents): [AGENTS.md](AGENTS.md)
- Docs: [docs/index.md](docs/index.md), also in the portal (TechDocs)
