#!/usr/bin/env python3
"""Sync AWS bootstrap credentials and ordinary startup configuration from the VPS."""

import base64
import json
from pathlib import Path
import subprocess
import sys
from urllib.parse import urlsplit


BOOTSTRAP_KEYS = (
    "AWS_ACCESS_KEY_ID",
    "AWS_SECRET_ACCESS_KEY",
    "MACRO_TERMINAL_SECRETS_ARN",
)
CONFIGURATION_KEYS = (
    "AWS_REGION",
    "MACRO_TERMINAL_ENVIRONMENT",
    "MACRO_TERMINAL_HTTP_PORT",
    "MACRO_TERMINAL_DATABASE_HOST",
    "MACRO_TERMINAL_DATABASE_PORT",
    "MACRO_TERMINAL_DATABASE_NAME",
    "MACRO_TERMINAL_DATABASE_USER",
    "MACRO_TERMINAL_DATABASE_SSL_MODE",
    "MACRO_TERMINAL_DATABASE_API_POOL_MAX",
    "MACRO_TERMINAL_DATABASE_WORKER_POOL_MAX",
    "MACRO_TERMINAL_REDIS_URL",
    "MACRO_TERMINAL_AHNLICH_DB_ADDR",
    "MACRO_TERMINAL_AUTH_TRUSTED_PROXIES",
    "MACRO_TERMINAL_AI_MODEL",
    "MACRO_TERMINAL_AI_EXPLANATION_MODEL",
    "MACRO_TERMINAL_AHNLICH_AI_ADDR",
    "MACRO_TERMINAL_WORKER_ENQUEUE_BATCH",
    "MACRO_TERMINAL_WORKER_CLAIM_BATCH",
    "MACRO_TERMINAL_WORKER_HYDRATION_CONCURRENCY",
    "MACRO_TERMINAL_WORKER_HYDRATION_TIMEOUT",
    "MACRO_TERMINAL_WORKER_CLUSTERING_CONCURRENCY",
    "MACRO_TERMINAL_WORKER_CLUSTERING_TIMEOUT",
    "MACRO_TERMINAL_WORKER_ENRICHMENT_BATCH",
    "MACRO_TERMINAL_WORKER_ENRICHMENT_TIMEOUT",
    "MACRO_TERMINAL_WORKER_INDEXING_PARALLEL",
    "MACRO_TERMINAL_WORKER_ENRICHMENT_PARALLEL",
    "MACRO_TERMINAL_WORKER_FAN_OUT_PARALLEL",
    "MACRO_TERMINAL_WORKER_WEBHOOK_PARALLEL",
    "MACRO_TERMINAL_WORKER_EMAIL_PARALLEL",
    "MACRO_TERMINAL_WORKER_BACKFILL_PARALLEL",
    "MACRO_TERMINAL_WORKER_SOURCE_PARALLEL",
    "MACRO_TERMINAL_WORKER_QUEUE_HIGH_WATER",
    "MACRO_TERMINAL_WORKER_INDEXING_BATCH",
    "MACRO_TERMINAL_WORKER_INDEXING_TIMEOUT",
    "MACRO_TERMINAL_WORKER_NOTIFICATION_FANOUT_TIMEOUT",
    "MACRO_TERMINAL_WORKER_WEBHOOK_DELIVERY_TIMEOUT",
    "MACRO_TERMINAL_WORKER_EMAIL_DELIVERY_TIMEOUT",
    "MACRO_TERMINAL_WORKER_INGESTION_TIMEOUT",
    "MACRO_TERMINAL_WORKER_BACKFILL_TIMEOUT",
    "MACRO_TERMINAL_WORKER_RETENTION_TIMEOUT",
    "OTEL_EXPORTER_OTLP_ENDPOINT",
)

class SyncError(Exception):
    pass


def run(command, *, payload=None):
    result = subprocess.run(
        command, input=payload, text=True, capture_output=True, check=False
    )
    if result.returncode:
        # Tool errors can include rendered credentials or the submitted Secret.
        raise SyncError(f"{command[0]} failed; private output suppressed")
    return result.stdout


def application_environment(compose):
    api = compose["services"]["api"]["environment"]
    worker = compose["services"]["worker"]["environment"]
    if api != worker:
        raise SyncError("API and worker environments differ; a shared Secret is unsafe")
    if any(not isinstance(value, str) for value in api.values()):
        raise SyncError("Compose environment must contain resolved string values")
    if any(not api.get(key, "").strip() for key in (*BOOTSTRAP_KEYS, "AWS_REGION")):
        raise SyncError("Required AWS bootstrap configuration is missing")
    bootstrap = {key: api[key] for key in BOOTSTRAP_KEYS}
    configuration = {key: api[key] for key in CONFIGURATION_KEYS if key in api}
    # A credential-bearing URL must never be copied into a ConfigMap.
    for key in ("MACRO_TERMINAL_REDIS_URL", "OTEL_EXPORTER_OTLP_ENDPOINT"):
        address = urlsplit(configuration.get(key, ""))
        if address.username is not None or address.password is not None or address.query:
            raise SyncError("Startup URL contains credentials or query parameters")
    return bootstrap, configuration


def main():
    root = Path("/opt/macro-terminal")
    kubeconfig = Path("/etc/rancher/k3s/k3s.yaml")
    if not kubeconfig.is_file() or not (root / "deploy/.env").is_file():
        raise SyncError("Run on the VPS checkout with its existing deployment environment")
    compose = json.loads(run([
        "docker", "compose", "--project-directory", str(root),
        "--env-file", str(root / "deploy/.env"),
        "-f", str(root / "deploy/compose.yml"), "config", "--format", "json",
    ]))
    bootstrap, configuration = application_environment(compose)
    secret = {
        "apiVersion": "v1",
        "kind": "Secret",
        "metadata": {"name": "macro-terminal-runtime", "namespace": "macro-terminal"},
        "type": "Opaque",
        "data": {
            key: base64.b64encode(value.encode()).decode()
            for key, value in bootstrap.items()
        },
    }
    config_map = {
        "apiVersion": "v1",
        "kind": "ConfigMap",
        "metadata": {"name": "macro-terminal-runtime", "namespace": "macro-terminal"},
        "data": configuration,
    }
    kubectl = [
        "kubectl", "--kubeconfig", str(kubeconfig), "-n", "macro-terminal",
        "--request-timeout=30s",
    ]
    apply = kubectl + [
        "apply", "--server-side", "--field-manager=macro-terminal-runtime", "-f", "-",
    ]
    resources = (("configmap", config_map), ("secret", secret))
    for _, resource in resources:
        run(apply + ["--dry-run=server"], payload=json.dumps(resource))
    for kind, resource in resources:
        run(apply, payload=json.dumps(resource))
        stored = json.loads(run(kubectl + ["get", kind, "macro-terminal-runtime", "-o", "json"]))
        if stored.get("data") != resource["data"]:
            raise SyncError("Stored startup configuration does not match the VPS source")
    print("Bootstrap Secret and startup ConfigMap synchronized and verified; values were not printed.")
    print("Existing pods retain their environment until a controlled restart.")


if __name__ == "__main__":
    try:
        main()
    except (SyncError, KeyError, ValueError, OSError):
        print("Startup configuration synchronization failed; private details suppressed.", file=sys.stderr)
        sys.exit(1)
