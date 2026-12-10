# Production deployment

CI builds server and client images tagged `sha-<full commit SHA>`. The VPS checks GitHub's public Actions API every five minutes. It deploys only when the latest successful `main` push CI run matches the current `main` commit. The timer uses outbound HTTPS; GitHub does not connect to the VPS.

After pushing this deployment change, bootstrap the timer once on the VPS through the existing SSH route or the provider console:

```sh
cd /opt/macro-terminal
git pull --ff-only
install -m 0644 deploy/macro-terminal-deploy.service /etc/systemd/system/
install -m 0644 deploy/macro-terminal-deploy.timer /etc/systemd/system/
systemctl daemon-reload
systemctl enable --now macro-terminal-deploy.timer
systemctl start macro-terminal-deploy.service
systemctl status macro-terminal-deploy.service macro-terminal-deploy.timer
```

Check `journalctl -u macro-terminal-deploy.service` and the running image tags. Once a successful CI revision has deployed through the timer, remove the public SSH firewall rule. Keep ports 80 and 443 open for the application. After public SSH closes, the Contabo console remains the administrative recovery path.

When `deploy/kubernetes/dependencies.env` exists, the deployment script validates the production Docker bridge and dependency source restrictions, then includes the private-port overlay for every Compose operation. The host-specific network file stays outside Git. Preserve this path for manual dependency operations too; using the base Compose file alone removes the additional bindings when containers are recreated.

The dependency firewall allows the existing Docker bridge, local host access, and Kubernetes pods to PostgreSQL, Redis, Ahnlich and the existing OTLP/HTTP receiver. It checks both direct Docker-subnet traffic and traffic translated through Kubernetes Services. Install the standalone firewall unit and Docker startup preflight together: the preflight installs rules before Docker starts, while firewall-unit reloads remain independent of Docker's lifecycle. A changed bridge gateway or interface requires review before deployment.

The external dependency Services and EndpointSlices are managed separately from the application Helm release. Their endpoints reference the private host gateway, not changing container IPs. The diagnostic pod checks PostgreSQL readiness, Redis PING, Ahnlich TCP access and empty OTLP/HTTP receiver requests; it performs no application authentication or data writes and should be deleted after verification.

Compose deployments require Linux `flock` and hold `/var/lib/macro-terminal/deployment.lock` through Git updates, image pulls and container recreation. The persistent `/var/lib/macro-terminal/compose-disabled` marker stops both polling and direct deployment scripts. At cutover, disable the timer, acquire the same lock after any active deployment finishes, and create the marker before stopping application containers. Keep the marker while Kubernetes owns the application. Direct Docker commands bypass these script guards.

The chart and desired Flux release keep `worker.enabled` false until the Compose worker has stopped and its exit is verified. Enable the Kubernetes worker through desired state only after that check. Before returning to Compose, prevent Flux from reconciling the worker back on and verify that the Kubernetes worker has exited. Suspending reconciliation alone does not stop running pods; `Recreate` and the deployment lock do not provide distributed worker fencing.

Release failure requires inspecting migration and workload state before retry or recovery. Keep the previous application images and configuration available, and verify that they can use the resulting schema before restoring them. Successful migrations may remain applied after a later failure; reverting images or Helm resources does not restore database contents. Recovery must not automatically run down migrations or restart the other worker.

The Kubernetes monitoring release is `newrelic` in namespace `newrelic`, using `newrelic/nri-bundle` 9.0.3 and `kubernetes/observability/newrelic-values.yaml`. It collects node/container metrics, cluster workload state, Kubernetes events and pod logs. The existing ingest license is referenced through Secret `newrelic-license`, key `licenseKey`; never put its value in Helm values or Git. Application telemetry continues through the existing OpenTelemetry Collector. Control-plane component scraping and automatic application-agent injection are disabled.

Before application cutover, keep a private local custom-format PostgreSQL dump and verify it with `pg_restore --exit-on-error` in a disposable PostgreSQL 17 database. Keep the production data volume unchanged. No S3 backup service or database-image replacement is part of this migration.
