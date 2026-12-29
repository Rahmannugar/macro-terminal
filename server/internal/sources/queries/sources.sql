-- name: ListSources :many
SELECT *
FROM sources
ORDER BY name;

-- name: GetSourceByID :one
SELECT *
FROM sources
WHERE id = $1;

-- name: GetSourceByName :one
SELECT *
FROM sources
WHERE name = $1;

-- name: UpsertSource :one
INSERT INTO sources (id, name, type)
VALUES ($1, $2, $3)
ON CONFLICT (name) DO UPDATE
SET type = EXCLUDED.type,
    updated_at = now()
RETURNING *;

-- name: ListSourceConfigurations :many
SELECT *
FROM source_configurations
WHERE source_id = $1
ORDER BY type, id;

-- name: GetSourceConfigurationByURL :one
SELECT *
FROM source_configurations
WHERE source_id = sqlc.arg(source_id)
  AND type = sqlc.arg(config_type)
  AND (config ->> 'url') = sqlc.arg(config_url)::text
LIMIT 1;

-- name: CreateSourceConfiguration :one
INSERT INTO source_configurations (id, source_id, type, config)
VALUES ($1, $2, $3, $4)
RETURNING *;

-- name: UpdateSourceConfiguration :one
UPDATE source_configurations
SET config = $2,
    updated_at = now()
WHERE id = $1
RETURNING *;

-- name: ListSourceConfigurationsWithSource :many
SELECT sc.id,
       sc.source_id,
       sc.type,
       sc.config,
       sc.created_at,
       sc.updated_at,
       sc.last_run_at,
       s.name AS source_name,
       s.type AS source_type
FROM source_configurations sc
JOIN sources s ON s.id = sc.source_id
ORDER BY s.name, sc.type;

-- name: ClaimSourceRun :one
WITH candidate AS (
    SELECT source_configurations.id, source_configurations.run_attempt_id
    FROM source_configurations
    WHERE source_configurations.id = sqlc.arg(configuration_id)
      AND (
        (run_attempt_id IS NULL AND (last_run_at IS NULL OR last_run_at <= sqlc.arg(due_before)::timestamptz))
        OR (source_configurations.run_attempt_id IS NOT NULL
            AND LEAST(run_lease_until, run_deadline) + sqlc.arg(grace_period)::interval <= clock_timestamp())
      )
    FOR UPDATE SKIP LOCKED
)
UPDATE source_configurations sc
SET run_started_at = COALESCE(sc.run_started_at, sqlc.arg(started_at)::timestamptz),
    run_attempt_id = sqlc.arg(attempt_id)::uuid,
    run_lease_until = clock_timestamp() + sqlc.arg(lease_duration)::interval,
    run_deadline = clock_timestamp() + sqlc.arg(execution_timeout)::interval
FROM candidate
WHERE sc.id = candidate.id
RETURNING (candidate.run_attempt_id IS NOT NULL)::boolean AS reclaimed;

-- name: RenewSourceRun :execrows
UPDATE source_configurations
SET run_lease_until = clock_timestamp() + sqlc.arg(lease_duration)::interval
WHERE id = sqlc.arg(configuration_id)
  AND outbox_claim_current(run_attempt_id, sqlc.arg(attempt_id)::uuid, run_lease_until, run_deadline);

-- name: FinishSourceRun :execrows
UPDATE source_configurations
SET last_run_at = run_started_at,
    run_started_at = NULL,
    run_attempt_id = NULL,
    run_lease_until = NULL,
    run_deadline = NULL
WHERE id = sqlc.arg(configuration_id)
  AND outbox_claim_current(run_attempt_id, sqlc.arg(attempt_id)::uuid, run_lease_until, run_deadline);

-- name: SourceConfigurationsByType :many
SELECT *
FROM source_configurations
WHERE source_id = sqlc.arg(source_id)
  AND type = sqlc.arg(config_type)
ORDER BY id;

-- name: ListSourcesPage :many
SELECT *
FROM sources
WHERE (
    sqlc.narg('cursor_created_at')::timestamptz IS NULL
    OR (created_at, id) < (
        sqlc.narg('cursor_created_at')::timestamptz,
        sqlc.narg('cursor_id')::uuid
    )
)
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg('page_size');

-- name: CreateSource :one
INSERT INTO sources (id, name, type)
VALUES ($1, $2, $3)
RETURNING *;

-- name: ListSourceConfigurationsPage :many
SELECT *
FROM source_configurations
WHERE (
    sqlc.narg('cursor_created_at')::timestamptz IS NULL
    OR (created_at, id) < (
        sqlc.narg('cursor_created_at')::timestamptz,
        sqlc.narg('cursor_id')::uuid
    )
)
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg('page_size');

-- name: GetSourceConfigurationByID :one
SELECT *
FROM source_configurations
WHERE id = $1;
