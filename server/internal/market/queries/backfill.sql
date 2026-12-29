-- name: ClaimBackfillWindow :execrows
INSERT INTO market_backfill_claims AS claim (
    configuration_id, entity_pair_id, timeframe, window_from, window_to,
    attempt_id, lease_until, execution_deadline
)
VALUES (
    sqlc.arg(configuration_id), sqlc.arg(entity_pair_id), sqlc.arg(timeframe),
    sqlc.arg(window_from), sqlc.arg(window_to), sqlc.arg(attempt_id),
    clock_timestamp() + sqlc.arg(lease_duration)::interval,
    clock_timestamp() + sqlc.arg(execution_timeout)::interval
)
ON CONFLICT (configuration_id) DO UPDATE
SET entity_pair_id = EXCLUDED.entity_pair_id,
    timeframe = EXCLUDED.timeframe,
    window_from = EXCLUDED.window_from,
    window_to = EXCLUDED.window_to,
    attempt_id = EXCLUDED.attempt_id,
    lease_until = EXCLUDED.lease_until,
    execution_deadline = EXCLUDED.execution_deadline
WHERE (claim.entity_pair_id, claim.timeframe) <> (EXCLUDED.entity_pair_id, EXCLUDED.timeframe)
  AND LEAST(claim.lease_until, claim.execution_deadline) + sqlc.arg(grace_period)::interval <= clock_timestamp();

-- name: RecoverBackfillWindow :one
UPDATE market_backfill_claims
SET attempt_id = sqlc.arg(attempt_id),
    lease_until = clock_timestamp() + sqlc.arg(lease_duration)::interval,
    execution_deadline = clock_timestamp() + sqlc.arg(execution_timeout)::interval
WHERE configuration_id = sqlc.arg(configuration_id)
  AND entity_pair_id = sqlc.arg(entity_pair_id)
  AND timeframe = sqlc.arg(timeframe)
  AND LEAST(lease_until, execution_deadline) + sqlc.arg(grace_period)::interval <= clock_timestamp()
RETURNING window_from, window_to;

-- name: RenewBackfillWindow :execrows
UPDATE market_backfill_claims
SET lease_until = clock_timestamp() + sqlc.arg(lease_duration)::interval
WHERE configuration_id = sqlc.arg(configuration_id)
  AND outbox_claim_current(attempt_id, sqlc.arg(attempt_id)::uuid, lease_until, execution_deadline);

-- name: CompleteBackfillWindow :execrows
DELETE FROM market_backfill_claims
WHERE configuration_id = sqlc.arg(configuration_id)
  AND outbox_claim_current(attempt_id, sqlc.arg(attempt_id)::uuid, lease_until, execution_deadline);
