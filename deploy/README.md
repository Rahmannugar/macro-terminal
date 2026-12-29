# Production deployment

The API, client and worker run on Kubernetes. PostgreSQL 17, Redis, Ahnlich and the OpenTelemetry Collector remain in the existing `macro-terminal-prod` Docker Compose project with their original volumes. The former Compose application containers are stopped and retained for recovery. The Compose deployment timer is disabled.

## Release flow

Develop application code and deployment templates on `main`. GitHub Actions validates and builds server/client images tagged `sha-<full commit SHA>`. The promotion workflow runs only after successful main-push CI, verifies every required job, and updates the chart revision and image tag together on `main`. It preserves worker activation and remediation settings and rejects stale main revisions.

Flux watches `main`. Its cluster Kustomization reconciles the application, ingress, certificate controller, issuers and production certificate. Application code and deployment state are maintained together on `main`. The CI promotion workflow updates the pinned revision after successful validation. Its authenticated automation push does not start another CI run. The application chart and images are pinned to the same successful revision. Pre-install/pre-upgrade migrations must finish successfully; failed migration Jobs remain for inspection until the next attempt. Successful migrations are not automatically undone by reverting an image.

Traefik binds ports 80/443. The HTTP-origin ingress preserves the existing Cloudflare proxy behavior, while cert-manager manages the origin HTTPS certificate. Keep that HTTP route while Cloudflare uses an HTTP origin; changing Cloudflare's origin TLS mode is a separate account setting. Application workers use Recreate and one replica, but that is not distributed fencing.

## BGE cutover for the worker recovery release

A push to `main` can build and promote the release automatically. Stage the candidate with the production HelmRelease suspended so the previous API and worker keep serving while CI publishes the candidate image. Promotion preserves `spec.suspend` and pins the chart and images to the successful SHA. Confirm the hold in Flux before preparing the index.

1. Prepare the private Ahnlich AI service for BGE Base English. Update the existing private firewall and Docker bridge bindings before opening port 1370, then apply the matching Kubernetes Service, EndpointSlice and runtime configuration. Start only the new Ahnlich AI dependency. Verify the existing database, Redis, Ahnlich DB and Collector are still reachable, and verify that Ahnlich AI returns a 768-dimensional BGE vector from the application network. Preserve the database and old vector store.
2. Use the pinned candidate server image with the existing runtime configuration to run `/usr/local/bin/reindex --prepare-bge` as a one-off private job. Run the first pass while the old API and worker are live. The command reads retained enriched articles, prepares the separate BGE store and leaves outbox state intact. Keep the recorded counts for inspected, newly indexed and reused articles.
3. With the HelmRelease still suspended, stop the legacy worker and verify its process has exited. Run `--prepare-bge` again to catch articles enriched or changed during the first pass. This pass reuses matching fingerprints and embeds missing or changed inputs. Run `/usr/local/bin/reindex --verify-bge` before starting the new API and worker. It scans every retained enriched article and exits with an error if any current vector is missing. Check that the candidate store has 768 dimensions.
4. Run the candidate image's Tern migration command with the same runtime references as the Helm migration hook. Apply migrations through 028 before proceeding. Then run `/usr/local/bin/reindex --release-gemini` from the same image to make pending Gemini embedding pauses eligible. Migration 023 must be present before running that command. Keep the old worker stopped throughout the schema and queue changes.
5. Resume the pinned HelmRelease. Its migration hook checks the schema on the way into the rollout. Confirm the API, client and only one worker are Ready at the candidate revision, and check feed, semantic search and related articles through the normal application paths.
6. Confirm New Relic receives worker queue depth and age, job transitions, and database pool and query metrics before changing the dashboard. Compare stage arrival and completion rates and check the database pool cap against the release settings. Use the observability guide for the metric names.

If preparation fails, leave the release suspended while resolving it. If the cutover is abandoned before migrations and the legacy worker has already been stopped, restore its prior replica count while the release is held. If rolling back after activation, stop the new worker before restoring the known prior revision and keep both vector stores available. The migrations remain in place during an image rollback. Legacy processing rows use the existing stale timeout before the new worker reclaims them.

## Private dependencies and configuration

External dependency Services and EndpointSlices reference the private Docker bridge gateway, not container IPs. Preserve the host-specific `deploy/kubernetes/dependencies.env`, its port overlay, and the firewall rules. The standalone firewall unit reloads independently of Docker; the Docker startup preflight installs rules before daemon startup. Review matching endpoints/firewall configuration if the bridge changes.

The runtime synchronization helper selects only AWS bootstrap credentials into the application Secret and ordinary settings into its ConfigMap. The existing image entrypoint fetches the application secret from AWS. Never commit private runtime/network files or kubeconfig credentials. Configuration changes need a controlled pod restart.

## Monitoring

New Relic release `newrelic` in namespace `newrelic` uses `newrelic/nri-bundle` 9.0.3 and `kubernetes/observability/newrelic-values.yaml`. It collects node/container metrics, workload state, events and pod logs. The existing ingest license is referenced through Secret `newrelic-license`, key `licenseKey`; its value never belongs in Helm values or Git. The Go API and worker export logs through OpenTelemetry, so their pods are excluded from duplicate Fluent Bit forwarding. Client and infrastructure pod logs are forwarded normally. Automatic application-agent injection and control-plane component scraping are disabled.

## Recovery

Keep the verified private local PostgreSQL dump outside Git. Its restore was checked in an isolated database; no S3 service or database-image replacement is part of this migration. Preserve the original production data volume when recovering application services.

Compose deployments require Linux flock and refuse to run while `/var/lib/macro-terminal/compose-disabled` exists. Keep that marker and the disabled timer while Kubernetes owns the application. Direct Docker commands bypass these script guards.

Before returning to Compose, prevent Flux from restoring the Kubernetes worker and verify the worker process has exited. Suspending reconciliation alone does not stop a running pod; force-deleting a pod does not prove the process stopped. Restore only known previous application images/configuration compatible with the actual schema. Do not automatically run down migrations or start both workers.
