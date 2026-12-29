-- name: ClaimRetentionStep :one
WITH candidate AS (
    SELECT state.kind, state.attempt_id
    FROM retention_runs state
    WHERE state.kind = sqlc.arg(kind)
      AND (
        (state.finished AND (state.started_at IS NULL OR sqlc.arg(start_now)::boolean
                             OR state.started_at <= sqlc.arg(due_before)::timestamptz))
        OR (NOT state.finished AND (
            state.attempt_id IS NULL
            OR LEAST(state.lease_until, state.execution_deadline) + sqlc.arg(grace_period)::interval <= clock_timestamp()
        ))
      )
    FOR UPDATE SKIP LOCKED
)
UPDATE retention_runs state
SET started_at = CASE WHEN state.finished THEN sqlc.arg(started_at)::timestamptz ELSE state.started_at END,
    cutoff = CASE WHEN state.finished THEN sqlc.arg(cutoff)::timestamptz ELSE state.cutoff END,
    finished = false,
    attempt_id = sqlc.arg(attempt_id)::uuid,
    lease_until = clock_timestamp() + sqlc.arg(lease_duration)::interval,
    execution_deadline = clock_timestamp() + sqlc.arg(execution_timeout)::interval
FROM candidate
WHERE state.kind = candidate.kind
RETURNING state.cutoff, (candidate.attempt_id IS NOT NULL)::boolean AS reclaimed;

-- name: RenewRetentionStep :execrows
UPDATE retention_runs
SET lease_until = clock_timestamp() + sqlc.arg(lease_duration)::interval
WHERE kind = sqlc.arg(kind)
  AND outbox_claim_current(attempt_id, sqlc.arg(attempt_id)::uuid, lease_until, execution_deadline);

-- name: CompleteRetentionStep :execrows
UPDATE retention_runs
SET finished = sqlc.arg(finished),
    attempt_id = NULL,
    lease_until = NULL,
    execution_deadline = NULL
WHERE kind = sqlc.arg(kind)
  AND outbox_claim_current(attempt_id, sqlc.arg(attempt_id)::uuid, lease_until, execution_deadline);

-- name: LockStillExpiredArticles :many
SELECT id
FROM articles
WHERE id = ANY(sqlc.arg(ids)::uuid[])
  AND published_at < sqlc.arg(cutoff)
ORDER BY id
FOR UPDATE;
