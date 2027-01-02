# Macro Terminal Architecture

Macro Terminal is a macroeconomic intelligence terminal. It continuously ingests information from official economic institutions, financial news sources, market-data providers, and economic-calendar providers; normalizes and deduplicates that information; maps it to relevant entities and asset relationships; and enriches it with structured AI-generated context.

Users configure the assets and economic relationships they care about, and Macro Terminal surfaces the relevant information for those assets. Users can search the information semantically, discover related stories, view economic-calendar data, request one-shot AI explanations of individual articles or calendar events using the surrounding macro context, and receive alerts for followed pairs in-app or over Slack and Discord webhooks.

It is not a trading execution platform. It generates no buy/sell signals and makes no directional trading recommendations. Its purpose is to help users understand what is happening in the macro environment, how pieces of information are connected, and why a particular piece of information matters in context.

The HTTP surface is mapped in [API.md](API.md).

## System diagram

```
                                ┌─────────────────────────────────────────────┐
                                │                  Caddy                       │
                                │        reverse proxy + static SPA            │
                                └───────────────┬─────────────┬───────────────┘
                                                │             │
                                      /api, /docs, /health   /* (static client)
                                                │             │
                          ┌─────────────────────▼──┐   ┌──────▼──────────┐
                          │   API (Go, Gin)        │   │  Client (React) │
                          │   server/cmd/api       │   │  client/        │
                          └───┬────────────┬───────┘   └─────────────────┘
                              │            │
   /auth/*, /account/* ───────┘            │ semantic search / related articles
   (reverse proxy)                         │
                              ┌────────────▼───────────────────────────────┐
                              │                PostgreSQL                   │
                              │  articles · calendar events · market data   │
                              │  entities · pairs · users · outbox · cache  │
                              └────────────▲───────────────▲───────────────┘
                                           │               │
                              ┌────────────┴───┐   ┌───────┴──────────────┐
                              │ Worker (Go)    │   │      Redis           │
                              │ server/cmd/    │   │  outbox relay →      │
                              │ worker         │   │  Streams · SSE wake  │
                              └───┬────────┬───┘   │  · short-lived AI    │
                                  │        │       │    explanation cache │
                 fetch/parse/map/enrich    │       └──────────────────────┘
                                  │        │
                    ┌─────────────▼──┐  ┌──▼────────────────────────────┐
                    │  Providers     │  │  Gemini API                    │
                    │  RSS · API ·   │  │  explanations · enrichment     │
                    │  web selectors │  └────────────────────────────────┘
                    │  · market APIs │
                    └────────────────┘

  API + worker → Ahnlich AI (BGE) → Ahnlich DB (cosine index)

  Authlier (managed auth service) ── session cookie + /auth/* proxy
  New Relic ← OpenTelemetry collector ← API + worker traces/metrics/logs
  Slack / Discord ── signed webhook deliveries (outbox type "webhook_delivery")
```

## Stack

- **Go 1.26** — API and worker, one module (`github.com/Rahmannugar/macro-terminal`)
- **Gin** — HTTP routing; handlers wrap `net/http` handlers where the standard library already solves the job
- **React 19 + Vite + TypeScript** — single-page client (`client/`), TanStack Query, Tailwind
- **PostgreSQL** — system of record for all domain data; Tern migrations, sqlc-generated repositories
- **Redis** — durable outbox relay (Streams), live-feed wake channel, short-lived AI-explanation cache
- **Ahnlich AI and DB** — Ahnlich AI embeds text using BGE Base English v1.5. Ahnlich DB stores the vectors and answers cosine nearest-neighbour queries from its in-memory index with persistence snapshots on disk.
- **Gemini** — article and event explanations, enrichment tagging
- **Authlier** — authentication; session cookie, `/auth/*` reverse-proxied
- **Caddy** — production reverse proxy and static SPA serving
- **OpenTelemetry → New Relic** — traces, metrics, structured logs via the collector
- **Docker** — local development stack (`compose.yaml`)

## Layout

```
macro-terminal/
├── Taskfile.yml          # every development task (up, check, generate, logs, …)
├── compose.yaml          # postgres, redis, ahnlich-db, otel-collector, api, worker
├── go.mod
├── client/               # React SPA
├── server/
│   ├── cmd/
│   │   ├── api/          # HTTP server
│   │   ├── worker/       # scheduled pipelines + outbox consumers
│   │   ├── seed/         # bootstrap admin + catalog seed
│   │   └── reindex/      # re-opens completed/failed index jobs (index-loss recovery)
│   └── internal/         # every domain package (see Domain map)
├── db/migrations/        # Tern migrations (up + down)
└── deploy/               # production container definitions
```

Every domain package under `server/internal/` follows the same internal layout:

```
domain/
├── models.go             # domain types (no SQL, no HTTP)
├── service.go            # business logic; depends on consumer-declared repository interfaces
├── repository.go         # interface the service needs (consumer-side)
├── handlers.go           # HTTP handlers (Gin)
├── queries/              # sqlc-authored SQL (one file per concern)
├── repositories/generated/  # sqlc output — never edited by hand
└── *_test.go
```

## Processes

Two long-running processes share one module and one database.

### API — `server/cmd/api`

Serves the whole HTTP surface: health probes, the Authlier proxy, `/api/v1/*` for users and admins, the OpenAPI document and Scalar reference at `/docs`, and the live-feed SSE endpoint. It never runs scheduled work. Semantic search requires both Ahnlich AI and Ahnlich DB addresses. Without them, search endpoints answer 503 `search_unavailable`.

### Worker — `server/cmd/worker`

Runs every background pipeline concurrently. An unexpected task exit cancels its peers and fails the process; SIGTERM drains every task within the shutdown deadline before dependency cleanup. A worker-only HTTP listener uses the configured HTTP port for `/health/live` and `/health/ready`. Readiness requires an active supervisor and a bounded PostgreSQL ping; it becomes unavailable during shutdown. Liveness does not depend on providers. These probes report lifecycle/dependency availability, not pipeline progress, and have no public Service.

Background pipelines:

| Pipeline | Cadence | What it does |
|---|---|---|
| Ingestion runner | per-source cadence (news 5m, central banks 15m, calendar/official 30m, market 1m) | Fetch → normalize → deduplicate → map → persist articles and calendar events; wake on configuration changes via PostgreSQL LISTEN/NOTIFY |
| Enrichment cycle | 30s tick + outbox wake | Classify published articles against the registered entity codes |
| Hydration cycle | 30s tick + outbox wake | Fetch the full article body for feed teasers (selector → Readability → generic container), store only when longer than what is already there |
| Indexing cycle | 30s tick + outbox wake | Embed published articles with Ahnlich AI and store them in Ahnlich DB |
| Clustering cycle | 30s tick + outbox wake | Group semantically similar, date-adjacent articles into story clusters |
| Notification fan-out | outbox wake | Turn followed-pair matches into per-user in-app notifications and Slack/Discord webhook deliveries |
| Market backfill | on boot + every 5m | Recover missing candles within provider limits and observe Biquote sessions |
| Retention | on boot + daily, with a 1m recovery poll | Remove expired articles and vectors, old outbox history, and old read notifications |
| Live-feed publisher | after each persist pass | XADD a `feed` invalidation signal to Redis Streams for connected SSE clients |

## Domain map

Every package under `server/internal/` and what it owns:

| Package | Responsibility |
|---|---|
| `config` | Koanf-based environment loading and validation |
| `telemetry` | OpenTelemetry setup, graceful shutdown wiring |
| `database` | pgx pool construction, LISTEN/NOTIFY session |
| `cache` | Redis client (Streams, short-lived cache) |
| `infra/safehttp` | SSRF-hardened HTTP transport for all outbound fetches |
| `infra/circuitbreaker` | Redis-backed dependency pauses, leased recovery probes, and circuit transitions |
| `ingestion` | Source adapters (RSS, API, web selectors), fetcher, retry/backoff, circuit breaker, cadence runner |
| `normalization` | Feed/web/calendar payloads → canonical article candidates; URL canonicalization and deduplication |
| `mapping` | Immutable per-pass dictionary; longest-phrase-first word-boundary matching onto entities and pairs |
| `articles` | Article persistence (idempotent upsert), entity links, unmapped queue, feed queries |
| `calendar` | Calendar-event persistence, indicator classification, country/entity links |
| `entities` | Entities, economic indicators, knowledge terms, entity-pair catalog |
| `sources` | Source and source-configuration CRUD, schedule state |
| `hydration` | Full-body article extraction (selector → Readability → generic) |
| `ai` | Gemini client for explanations and batch enrichment |
| `enrichment` | Outbox pipeline that batch-tags articles with AI |
| `vector` | Ahnlich clients for embedding, storing, and ranking article vectors |
| `indexing` | Outbox pipeline that embeds published articles into the vector store |
| `clustering` | Story-cluster pipeline and related-article queries |
| `search` | Semantic search endpoint; keyset cursor over vector rank |
| `market` | Candle storage, timeframe aggregation, provider backfill |
| `notification` | In-app notifications, per-pair alert preferences, Slack/Discord webhook channels and delivery |
| `events` | SSE live-feed endpoint (Redis Streams → browser) |
| `explanation` | One-shot AI explanations for articles and calendar events |
| `assets` | User watch list (follow/unfollow pairs) with alert sync |
| `users` / `authentication` | User records; Authlier proxy, session cookie, role gates |
| `adminconfig` / `adminjobs` | Admin: source/indicator/entity configuration; failed-job inspection and replay |
| `health` | Liveness and readiness probes |
| `openapi` | Generated OpenAPI document (swag annotations; CI fails on drift) |

## Data flow

### Ingestion

The worker polls up to eight sources concurrently. Source requests and article downloads share a limit of two active fetches per host alongside the existing spacing and circuit breakers. Candle backfill processes up to two hosts concurrently, keeping each host’s windows in sequence.

Every minute the queue monitor adds queued, processing, retrying, deferred and eligible unqueued work within each article stage. When any stage reaches `MACRO_TERMINAL_WORKER_QUEUE_HIGH_WATER` (default 1,000), the worker doubles the time between article polls. Normal polling resumes when every stage falls to half the threshold or below. A failed measurement preserves the previous mode. Changes emit `worker.backpressure`. Candle and calendar schedules stay unchanged. This slows new arrivals while consumers continue to drain existing work.

1. The cadence runner compares source configurations against `last_run_at`. Configuration changes wake it through LISTEN/NOTIFY, and the minute tick also checks for interrupted runs. A worker claims one configuration in PostgreSQL when a fetch slot opens. It renews a 30-second lease every 10 seconds and has a separate configurable two-minute deadline. Another attempt can claim the run after either expiry and the shared 15-second grace period.
2. The matching adapter (RSS, API, or web selectors) fetches through the SSRF-hardened transport: browser user-agent for web article pages, retries with backoff and `Retry-After`, Redis-backed circuits grouped by host, credential reference, and feed/article operation. Throttling pauses requests immediately; repeated article access refusals produce a longer pause. Open circuits defer article work without consuming failure attempts, and one leased probe tests recovery.
3. Normalization turns the payload into canonical candidates: tracking parameters stripped, relative links resolved, in-batch duplicates collapsed, invalid and homepage-only URLs rejected.
4. Mapping runs a single immutable dictionary per pass (entities + knowledge terms + pairs; case-insensitive, word-boundary, longest-phrase-first). Mapped candidates are persisted; unmapped ones go to a queue without blocking the pass.
5. The source results and the cadence checkpoint commit in one transaction. Only the current attempt can commit. A recovery claim keeps the run’s original dispatch time and can refetch if the results never committed. Persistence still uses existing record identities for deduplication. Ordinary provider and persistence failures follow the source’s next scheduled interval. Cache refreshes and feed signals run after commit.

Calendar sources parse through the same normalize/deduplicate path, classify rows by indicator, and store events idempotently on `(source, indicator, scheduled_at)`; only explicit news rows with a unique article URL and separate publication timestamp enter the news pipeline. The worker skips future publication dates and can accept those articles on later fetches. A scheduled event alone never establishes publication. The published_articles view excludes future and withheld records from discovery and reader queries. Migration 030 withholds the scheduled Biquote BCB Focus Market Report dated January 4, 2027 while preserving the original record.

### Hydration

Feed entries arrive as teasers. The hydration job re-fetches the article page and extracts the body in layers — the source's configured content selector first, then Readability, then a generic densest-container heuristic — storing only when the new body is longer than what is already stored, so a paywall or consent wall can never destroy a good body.

Hydration claims jobs as fetch slots free up. Each job uses the shared heartbeat, lease and grace period with its own execution deadline. On retry, a body that already meets the 500-character discovery threshold satisfies the job. If a shorter body remains, hydration can fetch again. The current claim commits any body upgrade and job completion together.

### Enrichment and indexing

A stored article with no enrichment is discovered by the enrichment cycle, claimed with skip-locked semantics, and sent to Gemini in batches of up to ten. The prompt requests entity codes only. Its list is bounded to 1,024 bytes including separators. Explicit code mentions take priority in large catalogs. The worker validates the results against that list and stores up to ten codes per article. Legacy results can still supply topics and concepts to explanations. Explanations load up to 16 active dictionary labels of at most 128 bytes each.

Direct vocabulary links in article_entities drive alerts. The feed also reads article_context. Explicit mappings and validated Gemini links take priority over generic language such as “inflation” that defaults to USD. Only the dictionary writes direct links. The unmapped queue still records missing direct links. Knowledge term periods use an inclusive start and exclusive end. Powell and Jerome Powell remain active. Latest orders matches chronologically. Relevant preserves vector order except that matching articles can move ahead by up to three nonmatches.

A change in title or trimmed content invalidates old classifications, cluster membership and active claims. The worker refreshes enrichment and indexing independently. Existing attempts are fenced until their deadline. Clustering follows indexing. Related coverage limits both cluster members and semantic results to six months on either side of the article. Additional semantic matches need a score of at least 0.75.

Enrichment runs up to two concurrent provider batches by default. Each batch has its own lease and deadlines. Hydration, enrichment, indexing, and clustering use PostgreSQL attempt IDs and execution deadlines. The worker heartbeats every 10 seconds to renew a 30-second lease. Deadlines default to two minutes and heartbeats leave them fixed. After either expiry and a 15-second grace period, a scheduler pass returns the work to the queue. A replacement checks the stored enrichment before calling the provider. The current claim must still own the job when it finalizes, and a new enrichment result and the outbox completion commit in the same transaction. The remaining job types use their existing recovery rules during the transition.

Indexing runs independently of Gemini with up to four concurrent batches of ten by default and writes BGE vectors to `articles_bge_base_en_v15`. Each record carries the article ID, publication time, attempt start time, and a fingerprint of the bounded embedding input and publication time. Each batch checks the latest stored vectors before inference, including on first attempts. Matching fingerprints and dimensions let the worker complete those jobs immediately. The writer stores the replacement before deleting the older versions it observed. Lookups prefer newer versions among returned entries and emit each article ID at most once. PostgreSQL fences job completion. An Ahnlich request already in flight can still leave a stale vector because the vector write and the outbox update use separate services.

The `reindex --prepare-bge` operation fills the new store from retained published articles without changing job state. It includes articles whose completed index job has aged out. Preparation and read-only verification check current fingerprints in groups of up to 50 articles. Indexing looks up existing versions and writes new vectors in groups, then removes observed older versions. Preparation defaults to one page at a time and accepts `--prepare-parallel` from one to four. A transient RPC failure or dependency pause retries the current page up to eight attempts and rechecks stored fingerprints before embedding. Index-loss recovery (`task reindex`) reopens jobs for rebuilding.

Clustering checks PostgreSQL membership before looking up neighbors. When it needs to write memberships, a short transaction locks the current outbox claim and the overlapping articles in UUID order, reads memberships again, and commits the cluster changes and completion together. If the claim expires before completion, the transaction rolls back.

Gemini circuits share Redis state across the API and worker, scoped by model operation and a hash of the credential. A paused primary key is skipped and a configured backup key may be tried once. Ahnlich AI and DB have independent circuits per RPC method, so working reads do not hide failed writes. A circuit allows one leased recovery probe after a pause.

Article jobs can defer paused work without using a failure attempt. A permanent hydration failure leaves the stored teaser available to enrichment. Circuit logs identify dependency scope and retry timing. Worker deferral events distinguish waiting from failed work.

### Search, related articles, and relevance

`GET /api/v1/search/articles` embeds the query with the same BGE model, asks Ahnlich DB for the nearest vectors by cosine similarity, and hydrates authoritative rows from PostgreSQL in vector-rank order. The cursor tracks position in the similarity ranking. Clustering and related lookup retrieve the source article's stored vector by `article_id`. Cluster members are ordered and limited in PostgreSQL, with semantic lookup filling pages when those members are insufficient. Related lookup returns existing cluster members when the article has yet to be indexed. The home feed's "Relevant" sort embeds the user's followed pair symbols as the query and falls back to latest when there are no pairs.

### Notifications

Following a pair subscribes the user to `new_article` and `new_calendar_event` alerts on every connected channel. The in-app alert settings are the source of truth and the Slack and Discord settings mirror them. Fan-out processes up to four subjects concurrently by default using the shared heartbeat, lease, and grace period. It creates missing notification rows for enabled channels and completes the outbox job in the same PostgreSQL transaction. An existing notification keeps its read state and title when a replacement attempt replays the job.

The separate webhook phase discovers Slack and Discord notification rows and enqueues delivery jobs. Webhook URLs use a host allowlist and AES-256-GCM encryption at rest. Clients receive only a redacted hint. Delivery handles up to four jobs concurrently by default, with one active POST per endpoint, the shared heartbeat and grace period and a configurable 45-second timeout. A 2xx completes the current claim. A lost response, 429, or 5xx can retry within the existing attempt limit. Other 4xx responses fail permanently. A retry can send a duplicate if the remote system accepted the first request. Retention keeps terminal webhook jobs while their notifications exist so routine cleanup cannot make those notifications eligible for another send.

Authentication emails use the same heartbeat and grace period, with a separate 45-second timeout and up to two simultaneous deliveries by default. Resend request spacing applies across both slots. Retries reuse the delivery's Resend idempotency key and fixed expiry text. The worker checks the saved delivery status and expiry before sending. It records the result, clears the encrypted payload on terminal outcomes, and transitions the outbox claim in one PostgreSQL transaction.

### Retention

Expired articles and their dependents are removed in batches of at most 500. Completed outbox jobs, failed outbox jobs, and read notifications have independent cleanup claims. Each cleanup keeps its cutoff across attempts and uses the shared heartbeat, lease and grace period and a configurable two-minute deadline. The worker checks for due or interrupted work each minute. History cleanup can finish while Ahnlich is unavailable.

Article batches delete vectors first. A replacement checks for remaining vectors before resuming the deletion. PostgreSQL rechecks which articles are still expired and commits their deletion and claim progress together. Ahnlich calls already in flight can still race PostgreSQL changes because the vector store and database commit independently.

### Live feed

After a persist pass that stored anything, the worker XADDs a `{"type":"feed"}` signal to a Redis Stream. The SSE endpoint reads it per-connection and pushes an invalidation event; the client shows a "N new articles" pill and refetches its current query on click. No consumer groups — every instance sees every event. No article payloads, no persistence. The same stream carries `{"type":"notification"}` for the bell.

### Market data

Candles are stored at `1min` and `1day` resolution from Biquote (FX, commodities, indices) and Binance (crypto). Larger timeframes (5min–4h, 1week, 1month) are aggregated server-side from stored candles in bounded windowed scans — no provider calls, no schema change. The backfill job scans for missing history on boot and every five minutes. It claims one window per source configuration with the shared heartbeat, lease and grace period and a configurable two-minute execution timeout. A replacement checks stored candles and empty-window records before fetching the saved bounds. It skips fully covered windows and keeps the request within the current lookback. Progress counts distinct additional timestamps inside the half-open window. Corrections to existing values can still be stored. Unchanged values avoid updates. Claim removal and progress tracking commit with the writes. Historical market_backfill_checks still apply.

The worker sends one batched Biquote latest request per backfill pass for the configured symbols. A closed quote temporarily limits the scan to the last quoted bar. Consecutive closed observations with the same last quote at most seven minutes apart exclude complete intervening minutes. The first open observation clears the active state. Stored minute closures never exclude a daily bar. The only built-in exclusion is Saturday UTC for known Biquote FX minute feeds. A missing quote does not establish a closure.

Biquote history requests use the most recent 300 minute bars or 500 daily bars. The scan starts at the later of the configured lookback, the local Nth bar and the earliest bar from a rolling snapshot taken in the last day. With insufficient local history or a gap wider than the provider window the worker requests the latest bars without historical dates. Binance retains the configured lookback and pages up to 1,000 bars. These limits do not remove stored candles.

For both providers, a successful empty or duplicate-only result defers that exact gap with jitter around 5 minutes, 15 minutes, 1 hour, 4 hours and 12 hours. The sixth consecutive miss sets retry_at to PostgreSQL infinity. This means unavailable for automatic recovery, without asserting a market closure. Expired retries preserve window boundaries as gaps grow. A recovered timestamp clears the pending retry. Failed requests and malformed responses do not advance the miss count.

## Authentication and authorization

Authlier issues an HttpOnly session cookie. The API proxies `/auth/*` and `/account/*` to Authlier unchanged; the only local account endpoints are `GET/PATCH /api/v1/account`. Roles are `user`, `admin`, and `super_admin`; admin routes accept either elevated role, and only a super admin can change another super admin's role.

## Data model

Twenty-plus tables; the core graph:

- **sources** and **source_configurations** — providers, their fetch configuration (URL, type, selectors), cadence, and last-run state
- **articles** — identity `(source_id, url)`, title, body (teaser upgraded by hydration), publication date, image
- **article_entities**, **unmapped_articles** — mapping outcomes and the review queue
- **calendar_events** — indicator, schedule, actual/forecast/previous values, country/entity links
- **entities**, **entity_pairs**, **economic_indicators**, **knowledge_terms** — the information graph
- **article_enrichments** — AI tags per article (unique per article; a replay can never store twice)
- **story_clusters**, **article_story_clusters** — semantic grouping
- **market_candles** — `(pair, timeframe, open_time)` unique
- **users**, **user_assets**, **user_alerts**, **user_notifications**, **user_notification_channels** — accounts, watch list, alert preferences, notification inbox, webhook channels
- **outbox** — the single durable job queue (types: enrichment, hydration, index, cluster, notification, webhook delivery); skip-locked claims, exponential backoff, permanent failure, reclaim of abandoned rows

Migrations are forward-and-back Tern files; every migration is verified up and down before it lands.

Before the Kubernetes cutover, retain a private local PostgreSQL dump and verify it by restoring into an isolated database. Application rollback must preserve the production data volume and avoid running two workers. A local dump is a recovery checkpoint, not continuous point-in-time protection.

## API conventions

Everything app-facing is under `/api/v1`; health probes are at `/health/live` and `/health/ready`. Pagination is keyset-only — `limit` and an opaque `cursor`, never offset. Errors are `{"error":{"code":"…","message":"…"}}`. The machine-readable contract is the generated OpenAPI document (swag annotations; CI fails on drift); [API.md](API.md) is the human-readable map.

## Frontend

Single-page React app. TanStack Query owns all server state; the only imperative data path is the SSE hook, which never carries rows — it invalidates and the client refetches. The shell is a fixed sidebar plus header; dark mode is class-toggled with a localStorage preference and a pre-paint script to avoid a flash. Charts are TradingView lightweight-charts.

## Observability

OpenTelemetry traces and metrics flow to the collector and onward to New Relic; no vendor SDK is embedded in the services. Every pipeline logs structured events (`ingestion.fetch.succeeded`, `hydration.completed`, `indexing.cycle`, and so on) with counts and failure reasons. Health endpoints are process- and database-liveness only — they never make outbound calls.

## Configuration

Koanf loads `.env` first and lets process environment override. The important keys:

| Key | Purpose |
|---|---|
| `MACRO_TERMINAL_DATABASE_*` | PostgreSQL connection; separate API/worker pool caps |
| `MACRO_TERMINAL_REDIS_URL` | Redis |
| `MACRO_TERMINAL_AHNLICH_DB_ADDR` | Ahnlich DB gRPC address |
| `MACRO_TERMINAL_AHNLICH_AI_ADDR` | Ahnlich AI gRPC address |
| `MACRO_TERMINAL_WORKER_ENRICHMENT_TIMEOUT` | Enrichment attempt timeout as a Go duration, default `2m` |
| `MACRO_TERMINAL_WORKER_HYDRATION_TIMEOUT` | Hydration attempt timeout as a Go duration, default `2m` |
| `MACRO_TERMINAL_WORKER_INDEXING_TIMEOUT` | Indexing attempt timeout as a Go duration, default `2m` |
| `MACRO_TERMINAL_WORKER_CLUSTERING_TIMEOUT` | Clustering attempt timeout as a Go duration, default `2m` |
| `MACRO_TERMINAL_WORKER_NOTIFICATION_FANOUT_TIMEOUT` | Notification fan-out attempt timeout as a Go duration, default `2m` |
| `MACRO_TERMINAL_WORKER_WEBHOOK_DELIVERY_TIMEOUT` | Webhook delivery attempt timeout as a Go duration, default `45s` |
| `MACRO_TERMINAL_AUTH_*` | Authlier base URL, client URL, trusted origins/proxies, OTP HMAC secret |
| `MACRO_TERMINAL_AI_API_KEY` | Gemini key for enrichment and explanations |
| `MACRO_TERMINAL_AI_MODEL` / `_EXPLANATION_MODEL` / `_EMBEDDING_MODEL` | Model overrides |
| `MACRO_TERMINAL_RESEND_*` | Transactional email (verification, password reset) |
| `MACRO_TERMINAL_WORKER_EMAIL_DELIVERY_TIMEOUT` | Email delivery attempt timeout as a Go duration, default `45s` |
| `MACRO_TERMINAL_WORKER_INGESTION_TIMEOUT` | Scheduled source ingestion attempt timeout as a Go duration, default `2m` |
| `MACRO_TERMINAL_WORKER_BACKFILL_TIMEOUT` | Market backfill window attempt timeout as a Go duration, default `2m` |
| `MACRO_TERMINAL_WORKER_RETENTION_TIMEOUT` | Retention batch or history purge attempt timeout as a Go duration, default `2m` |
| `MACRO_TERMINAL_BACKFILL_*` | Market backfill windows |
| `MACRO_TERMINAL_CLIENT_BASE_URL` | Public client origin for links in notifications |

`.env.example` documents every key; `.env` is never committed.

## Development workflow

```sh
cp .env.example .env
task up          # postgres, redis, ahnlich-db, otel-collector, migrations, api, worker
task check       # openapi generate, formatting, tests, lint, build
cd client && bun run check
task down
```

Integration tests run against real PostgreSQL in Docker (`task test-integration`). After changing migrations or route annotations, `task generate` refreshes sqlc output and the OpenAPI document; `task check` fails on any drift.

## Invariants

- Pagination is keyset everywhere. Offset pagination does not exist.
- The outbox is the only path for background work. Nothing important is fire-and-forget.
- Hydration never overwrites stored content with something shorter.
- AI never writes links, never touches the unmapped queue, and never runs on a user's hot path — explanations are one-shot requests, tagging and embedding are background jobs.
- Webhook URLs are encrypted at rest and never leave the server in plaintext.
- Ahnlich AI computes embeddings and Ahnlich DB stores them. PostgreSQL holds authoritative article records.
- Every outbound fetch goes through the SSRF-hardened transport.
- Refetching a source is always idempotent — identity is stable, publication dates never move.
