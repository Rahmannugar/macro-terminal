#!/usr/bin/env sh
# Deploy the latest successful main revision when given its commit SHA.
set -eu

require_compose_deployment() {
  if [ -e /var/lib/macro-terminal/compose-disabled ]; then
    echo "Compose deployment is disabled for Kubernetes cutover" >&2
    exit 1
  fi
}

require_compose_deployment
install -d -m 0755 /var/lib/macro-terminal
exec 9>/var/lib/macro-terminal/deployment.lock
if ! flock -n 9; then
  echo "could not acquire deployment lock; Compose deployment stopped" >&2
  exit 1
fi
# A cutover may have set the marker between the first check and acquiring the lock.
require_compose_deployment

cd "$(dirname "$0")/.."
git pull --ff-only
if [ "${1:-}" != "" ]; then
  if [ "$(git rev-parse HEAD)" != "$1" ]; then
    echo "main moved beyond the validated revision; waiting for its CI result" >&2
    exit 1
  fi
  export MACRO_TERMINAL_IMAGE_TAG="sha-$1"
fi
compose() {
  if [ -f deploy/kubernetes/dependencies.env ]; then
    python3 deploy/kubernetes/dependency-network.py check
    docker compose --env-file deploy/.env \
      --env-file deploy/kubernetes/dependencies.env \
      -f deploy/compose.yml -f deploy/kubernetes/compose.dependencies.yaml "$@"
  else
    docker compose --env-file deploy/.env -f deploy/compose.yml "$@"
  fi
}

# let the registry finish serving the manifest that triggered this deploy
sleep 20
compose pull
compose up -d --wait --force-recreate
compose ps
