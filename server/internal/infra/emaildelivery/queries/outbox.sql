-- name: ReclaimStaleEmailJobs :execrows
UPDATE outbox
SET status = 'pending',
    available_at = now(),
    attempt_id = NULL, lease_until = NULL, execution_deadline = NULL,
    updated_at = now()
WHERE type = 'email_delivery'
  AND status = 'processing'
  AND ((attempt_id IS NULL AND updated_at < now() - interval '10 minutes')
       OR LEAST(lease_until, execution_deadline) + make_interval(secs => sqlc.arg(grace_seconds)::double precision) <= clock_timestamp());

-- name: ClaimEmailBatch :many
WITH due AS (
    SELECT id
    FROM outbox
    WHERE type = 'email_delivery'
      AND status = 'pending'
      AND available_at <= now()
    ORDER BY available_at, id
    LIMIT sqlc.arg(batch_limit)
    FOR UPDATE SKIP LOCKED
)
UPDATE outbox
SET status     = 'processing',
    attempts   = outbox.attempts + 1,
    attempt_id = sqlc.arg(claim_id)::uuid,
    lease_until = clock_timestamp() + make_interval(secs => sqlc.arg(lease_seconds)::double precision),
    execution_deadline = clock_timestamp() + make_interval(secs => sqlc.arg(timeout_seconds)::double precision),
    updated_at = now()
FROM due
WHERE outbox.id = due.id
RETURNING outbox.id,
          (outbox.payload->>'delivery_id')::uuid AS delivery_id,
          outbox.attempts,
          EXTRACT(EPOCH FROM (now() - outbox.available_at))::float8 AS wait_seconds;

-- name: HeartbeatEmailClaim :execrows
UPDATE outbox
SET lease_until = clock_timestamp() + make_interval(secs => sqlc.arg(lease_seconds)::double precision)
WHERE type = 'email_delivery'
  AND status = 'processing'
  AND id = sqlc.arg(id) AND attempt_id = sqlc.arg(claim_id)::uuid
  AND outbox_claim_current(attempt_id, sqlc.arg(claim_id)::uuid, lease_until, execution_deadline);

-- name: CompleteEmailJob :one
UPDATE outbox
SET status     = 'done',
    attempt_id = NULL, lease_until = NULL, execution_deadline = NULL,
    updated_at = now()
WHERE id = sqlc.arg(id)
  AND type = 'email_delivery' AND status = 'processing'
  AND outbox_claim_current(attempt_id, sqlc.arg(claim_id)::uuid, lease_until, execution_deadline)
RETURNING status;

-- name: FailEmailJob :one
UPDATE outbox
SET deferred = false, status = CASE
                 WHEN attempts >= sqlc.arg(max_attempts) THEN 'failed'
                 ELSE 'pending'
    END,
    available_at = CASE
                       WHEN attempts >= sqlc.arg(max_attempts) THEN available_at
                       ELSE now() + make_interval(secs => GREATEST(LEAST(10 * power(2, attempts - 1), 300), sqlc.arg(retry_after_secs)::double precision))
        END,
    last_error   = sqlc.narg(last_error),
    attempt_id = NULL, lease_until = NULL, execution_deadline = NULL,
    updated_at   = now()
WHERE id = sqlc.arg(id)
  AND type = 'email_delivery' AND status = 'processing'
  AND outbox_claim_current(attempt_id, sqlc.arg(claim_id)::uuid, lease_until, execution_deadline)
RETURNING status;

-- name: FailEmailJobPermanently :one
UPDATE outbox
SET status     = 'failed',
    last_error = sqlc.narg(last_error),
    attempt_id = NULL, lease_until = NULL, execution_deadline = NULL,
    updated_at = now()
WHERE id = sqlc.arg(id)
  AND type = 'email_delivery' AND status = 'processing'
  AND outbox_claim_current(attempt_id, sqlc.arg(claim_id)::uuid, lease_until, execution_deadline)
RETURNING status;

-- name: GetEmailDelivery :one
SELECT id, template, encrypted_payload, payload_nonce, expires_at, status
FROM email_deliveries
WHERE id = $1;

-- name: MarkEmailDeliveryDelivered :execrows
UPDATE email_deliveries
SET status              = 'delivered',
    delivered_at        = now(),
    provider_message_id = $2,
    encrypted_payload   = '\x00'::bytea,
    payload_nonce       = decode('000000000000000000000000', 'hex'),
    last_error          = NULL,
    updated_at          = now()
WHERE id = $1
  AND status = 'pending';

-- name: MarkEmailDeliveryTerminal :execrows
UPDATE email_deliveries
SET status              = $2,
    last_error          = $3,
    encrypted_payload   = '\x00'::bytea,
    payload_nonce       = decode('000000000000000000000000', 'hex'),
    updated_at          = now()
WHERE id = $1
  AND status = 'pending';

-- name: NoteEmailDeliveryError :exec
UPDATE email_deliveries
SET last_error = $2,
    updated_at = now()
WHERE id = $1 AND status = 'pending';
