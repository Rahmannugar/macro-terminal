-- Webhook delivery drives the outbox like every other async job: claim with
-- backoff, reclaim stale claims, permanent failure after max attempts.

-- name: EnqueueWebhookDeliveries :execrows
INSERT INTO outbox (id, type, payload)
SELECT gen_random_uuid(),
       'webhook_delivery',
       jsonb_build_object('notification_id', notification.id::text)
FROM notifications AS notification
WHERE notification.channel IN ('slack', 'discord')
  AND NOT EXISTS (
        SELECT 1
        FROM outbox AS queued
        WHERE queued.type = 'webhook_delivery'
          AND queued.payload->>'notification_id' = notification.id::text
    )
ORDER BY notification.created_at
LIMIT $1;

-- name: ReclaimStaleWebhookJobs :execrows
UPDATE outbox
SET status = 'pending',
    available_at = now(),
    attempt_id = NULL, lease_until = NULL, execution_deadline = NULL,
    updated_at = now()
WHERE type = 'webhook_delivery'
  AND status = 'processing'
  AND ((attempt_id IS NULL AND updated_at < now() - interval '10 minutes')
       OR LEAST(lease_until, execution_deadline) + make_interval(secs => sqlc.arg(grace_seconds)::double precision) <= clock_timestamp());

-- name: ClaimWebhookBatch :many
WITH due AS (
    SELECT id
    FROM outbox
    WHERE type = 'webhook_delivery'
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
          (outbox.payload->>'notification_id')::uuid AS notification_id,
          outbox.attempts,
          EXTRACT(EPOCH FROM (now() - outbox.available_at))::float8 AS wait_seconds;

-- name: HeartbeatWebhookClaim :execrows
UPDATE outbox
SET lease_until = clock_timestamp() + make_interval(secs => sqlc.arg(lease_seconds)::double precision)
WHERE type = 'webhook_delivery'
  AND status = 'processing'
  AND id = sqlc.arg(id) AND attempt_id = sqlc.arg(claim_id)::uuid
  AND outbox_claim_current(attempt_id, sqlc.arg(claim_id)::uuid, lease_until, execution_deadline);

-- name: CompleteWebhookJob :one
UPDATE outbox
SET status     = 'done',
    attempt_id = NULL, lease_until = NULL, execution_deadline = NULL,
    updated_at = now()
WHERE id = sqlc.arg(id)
  AND type = 'webhook_delivery' AND status = 'processing'
  AND outbox_claim_current(attempt_id, sqlc.arg(claim_id)::uuid, lease_until, execution_deadline)
RETURNING status;

-- name: FailWebhookJob :one
UPDATE outbox
SET deferred = false, status = CASE
                 WHEN attempts >= sqlc.arg(max_attempts) THEN 'failed'
                 ELSE 'pending'
    END,
    available_at = CASE
                       WHEN attempts >= sqlc.arg(max_attempts) THEN available_at
                       ELSE now() + make_interval(secs => LEAST(30 * power(2, attempts - 1), 3600))
        END,
    last_error   = sqlc.narg(last_error),
    attempt_id = NULL, lease_until = NULL, execution_deadline = NULL,
    updated_at   = now()
WHERE id = sqlc.arg(id)
  AND type = 'webhook_delivery' AND status = 'processing'
  AND outbox_claim_current(attempt_id, sqlc.arg(claim_id)::uuid, lease_until, execution_deadline)
RETURNING status;

-- name: FailWebhookJobPermanently :one
UPDATE outbox
SET status     = 'failed',
    last_error = sqlc.narg(last_error),
    attempt_id = NULL, lease_until = NULL, execution_deadline = NULL,
    updated_at = now()
WHERE id = sqlc.arg(id)
  AND type = 'webhook_delivery' AND status = 'processing'
  AND outbox_claim_current(attempt_id, sqlc.arg(claim_id)::uuid, lease_until, execution_deadline)
RETURNING status;

-- A missing channel row means the user disconnected between enqueue and
-- delivery; the caller completes the job without POSTing. A missing
-- notification means the row vanished, which never happens in normal
-- operation and fails permanently.

-- name: GetWebhookDelivery :one
SELECT n.title,
       n.type,
       p.symbol AS pair_symbol,
       n.subject_type,
       n.subject_id,
       a.image_url,
       c.channel,
       c.webhook_url_nonce,
       c.webhook_url_encrypted
FROM notifications AS n
JOIN entity_pairs AS p ON p.id = n.entity_pair_id
LEFT JOIN articles AS a
    ON n.subject_type = 'article'
   AND a.id = n.subject_id
LEFT JOIN user_notification_channels AS c
    ON c.user_id = n.user_id
   AND c.channel = n.channel
WHERE n.id = $1;
