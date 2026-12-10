# Macro Terminal

Macro Terminal is a macroeconomic intelligence terminal that connects economic data, financial news, market data, and economic narratives into a unified information graph.

It continuously ingests information from official economic institutions, financial news sources, market-data providers, and economic-calendar providers; normalizes and deduplicates that information; maps it to relevant entities and asset relationships; and enriches it with structured AI-generated context.

Users configure the assets and economic relationships they care about, and Macro Terminal surfaces the relevant information for those assets. Users can search the information semantically, discover related stories, view economic-calendar data, request one-shot AI explanations of individual articles or calendar events using the surrounding macro context, and receive alerts for followed pairs in-app or over Slack and Discord webhooks. It is not a trading execution platform, does not generate buy/sell signals, and does not make directional trading recommendations. Its purpose is to help users understand what is happening in the macro environment, how pieces of information are connected, and why a particular piece of information matters in context.

Full system documentation lives in [ARCHITECTURE.md](ARCHITECTURE.md); the HTTP surface is mapped in [API.md](API.md).

https://excalidraw.com/#json=gNTtu36lxwijy3kd2t7Uo,SkG-HvFr6X2ghNG1eyBWyg

## Stack

- Go 1.26 — API and worker
- React 19, Vite, TypeScript
- PostgreSQL
- Redis
- Ahnlich — vector search index
- Gemini — embeddings, explanations, enrichment tagging
- Authlier — authentication
- Caddy — reverse proxy and static serving
- OpenTelemetry → New Relic
- Docker — application images and local development
- K3s — single-node Kubernetes hosting
- Helm and Flux — Kubernetes releases and deployment reconciliation

## Deployment

Application code and deployment templates are developed on `main`. GitHub Actions validates each revision and builds server/client images tagged with its full commit SHA. Flux runs on the K3s node and applies the release selected in the `gitops-production` branch of this same repository.

`gitops-production` holds deployment state: the selected chart/image revision and activation settings. It is updated after successful CI; its deployment changes are not merged back into `main`. A Flux Kustomization groups the Kubernetes resources to reconcile, while a HelmRelease selects and configures a chart.

The application chart deploys the API, client and explicitly enabled worker, with a migration Job that must succeed before application updates. PostgreSQL, Redis, Ahnlich and the OpenTelemetry Collector remain in Docker Compose and are reached over private Kubernetes Services. During cutover, the Compose worker must stop before its Kubernetes replacement starts.

New Relic Kubernetes monitoring collects node/container metrics, workload state, events and pod logs. Application traces, metrics and structured logs continue through OpenTelemetry. K9s and Freelens use the private Kubernetes context for cluster inspection.

The application cutover is still pending; the Compose deployment timer is disabled while Flux is configured. See [deployment operations](deploy/README.md) for the current activation and recovery controls.

## Web scraping

Two sources are scraped from web pages using HTML selectors: **People's Bank of China (PBOC)** (`pbc.gov.cn`) and **IEA** (`iea.org`) — their listing pages and their article bodies. Every other source is retrieved from its published feed or API.

## Layout

```
macro-terminal/
├── Taskfile.yml        # all development tasks
├── compose.yaml        # local postgres, redis, ahnlich-db, otel-collector, api, worker
├── go.mod              # module github.com/Rahmannugar/macro-terminal
├── client/             # React SPA (see client/README.md)
├── server/             # Go API and worker (see server/README.md)
├── db/migrations/      # Tern migrations
└── deploy/             # production deployment
```

## Getting started

Prerequisites: Go 1.26+, Bun, Docker, [Task](https://taskfile.dev).

```sh
cp .env.example .env
task up          # postgres, redis, otel-collector, migrations, api, worker
task logs
task down
```

The API listens on http://localhost:8081 — health at `/health/ready`, API reference at `/docs`.

To run the client:

```sh
cd client
bun install
bun run dev
```

The client runs on http://localhost:5173.

## Validation

```sh
task check               # openapi generate, formatting, tests, lint, build
cd client && bun run check   # biome, typescript
```

`task check` requires the golangci-lint version pinned in `.golangci-lint-version`. PostgreSQL integration tests run with `task test-integration` (Docker required).

## License

Licensed under the Apache License, Version 2.0. See [LICENSE](LICENSE).
