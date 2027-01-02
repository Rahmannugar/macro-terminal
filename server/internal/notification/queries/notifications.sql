-- Enqueue runs only for subjects that are mapped to at least one entity.

-- name: EnqueueMissingArticleNotifications :execrows
INSERT INTO outbox (id, type, payload)
SELECT gen_random_uuid(),
       'asset_notification',
       jsonb_build_object('subject_type', 'article', 'subject_id', article.id::text)
FROM published_articles AS article
WHERE EXISTS (
        SELECT 1
        FROM article_entities AS link
        WHERE link.article_id = article.id
    )
  AND NOT EXISTS (
        SELECT 1
        FROM outbox AS queued
        WHERE queued.type = 'asset_notification'
          AND queued.payload->>'subject_type' = 'article'
          AND queued.payload->>'subject_id' = article.id::text
    )
ORDER BY article.created_at
LIMIT $1;

-- name: EnqueueMissingCalendarEventNotifications :execrows
INSERT INTO outbox (id, type, payload)
SELECT gen_random_uuid(),
       'asset_notification',
       jsonb_build_object('subject_type', 'calendar_event', 'subject_id', event.id::text)
FROM calendar_events AS event
WHERE EXISTS (
        SELECT 1
        FROM calendar_event_entities AS link
        WHERE link.calendar_event_id = event.id
    )
  AND NOT EXISTS (
        SELECT 1
        FROM outbox AS queued
        WHERE queued.type = 'asset_notification'
          AND queued.payload->>'subject_type' = 'calendar_event'
          AND queued.payload->>'subject_id' = event.id::text
    )
ORDER BY event.created_at
LIMIT $1;

-- name: ReclaimStaleNotificationJobs :execrows
UPDATE outbox
SET status = 'pending',
    available_at = now(),
    attempt_id = NULL, lease_until = NULL, execution_deadline = NULL,
    updated_at = now()
WHERE type = 'asset_notification'
  AND status = 'processing'
  AND ((attempt_id IS NULL AND updated_at < now() - interval '10 minutes')
       OR LEAST(lease_until, execution_deadline) + make_interval(secs => sqlc.arg(grace_seconds)::double precision) <= clock_timestamp());

-- name: ClaimNotificationBatch :many
WITH due AS (
    SELECT id
    FROM outbox
    WHERE type = 'asset_notification'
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
          (outbox.payload->>'subject_type')::text AS subject_type,
          (outbox.payload->>'subject_id')::uuid AS subject_id,
          outbox.attempts,
          EXTRACT(EPOCH FROM (now() - outbox.available_at))::float8 AS wait_seconds;

-- name: HeartbeatNotificationClaim :execrows
UPDATE outbox
SET lease_until = clock_timestamp() + make_interval(secs => sqlc.arg(lease_seconds)::double precision)
WHERE type = 'asset_notification'
  AND status = 'processing'
  AND id = sqlc.arg(id) AND attempt_id = sqlc.arg(claim_id)::uuid
  AND outbox_claim_current(attempt_id, sqlc.arg(claim_id)::uuid, lease_until, execution_deadline);

-- name: CompleteNotificationJob :one
UPDATE outbox
SET status     = 'done',
    attempt_id = NULL, lease_until = NULL, execution_deadline = NULL,
    updated_at = now()
WHERE id = sqlc.arg(id)
  AND type = 'asset_notification' AND status = 'processing'
  AND outbox_claim_current(attempt_id, sqlc.arg(claim_id)::uuid, lease_until, execution_deadline)
RETURNING status;

-- name: FailNotificationJob :one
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
  AND type = 'asset_notification' AND status = 'processing'
  AND outbox_claim_current(attempt_id, sqlc.arg(claim_id)::uuid, lease_until, execution_deadline)
RETURNING status;

-- name: FailNotificationJobPermanently :one
UPDATE outbox
SET status     = 'failed',
    last_error = sqlc.narg(last_error),
    attempt_id = NULL, lease_until = NULL, execution_deadline = NULL,
    updated_at = now()
WHERE id = sqlc.arg(id)
  AND type = 'asset_notification' AND status = 'processing'
  AND outbox_claim_current(attempt_id, sqlc.arg(claim_id)::uuid, lease_until, execution_deadline)
RETURNING status;

-- name: LockNotificationClaim :one
SELECT id
FROM outbox
WHERE id = sqlc.arg(id)
  AND type = 'asset_notification' AND status = 'processing'
  AND outbox_claim_current(attempt_id, sqlc.arg(claim_id)::uuid, lease_until, execution_deadline)
FOR UPDATE;

-- name: GetNotificationSubjectForArticle :one
SELECT id, title
FROM published_articles
WHERE id = $1;

-- name: GetNotificationSubjectForCalendarEvent :one
SELECT event.id, indicator.name AS title
FROM calendar_events AS event
JOIN economic_indicators AS indicator ON indicator.id = event.indicator_id
WHERE event.id = $1;

-- Fan-out targets alert opt-ins whose channel is enabled.

-- name: FanOutArticleNotifications :one
WITH affected AS (
    SELECT pair.id
    FROM entity_pairs AS pair
    WHERE pair.base_entity_id IN (SELECT link.entity_id FROM article_entities AS link WHERE link.article_id = sqlc.arg(subject_id)::uuid)
       OR pair.quote_entity_id IN (SELECT link.entity_id FROM article_entities AS link WHERE link.article_id = sqlc.arg(subject_id)::uuid)
),
recipients AS (
    SELECT alert.user_id, alert.type, alert.entity_pair_id, alert.channel
    FROM user_alerts AS alert
    JOIN user_notification_channels AS configured
      ON configured.user_id = alert.user_id
     AND configured.channel = alert.channel
    WHERE alert.type = 'new_article'
      AND alert.channel IN ('in-app', 'discord', 'slack')
      AND alert.entity_pair_id IN (SELECT id FROM affected)
),
inserted AS (
    INSERT INTO notifications (id, user_id, type, entity_pair_id, subject_type, subject_id, channel, title)
    SELECT gen_random_uuid(),
           alert.user_id,
           alert.type,
           alert.entity_pair_id,
           'article',
           sqlc.arg(subject_id)::uuid,
           alert.channel,
           sqlc.arg(title)::text
    FROM recipients AS alert
    ON CONFLICT (user_id, type, entity_pair_id, subject_type, subject_id, channel) DO NOTHING
    RETURNING 1
)
SELECT (SELECT count(*) FROM inserted) AS created,
       (SELECT count(*) FROM recipients) AS eligible;

-- name: FanOutCalendarEventNotifications :one
WITH affected AS (
    SELECT pair.id
    FROM entity_pairs AS pair
    WHERE pair.base_entity_id IN (SELECT link.entity_id FROM calendar_event_entities AS link WHERE link.calendar_event_id = sqlc.arg(subject_id)::uuid)
       OR pair.quote_entity_id IN (SELECT link.entity_id FROM calendar_event_entities AS link WHERE link.calendar_event_id = sqlc.arg(subject_id)::uuid)
),
recipients AS (
    SELECT alert.user_id, alert.type, alert.entity_pair_id, alert.channel
    FROM user_alerts AS alert
    JOIN user_notification_channels AS configured
      ON configured.user_id = alert.user_id
     AND configured.channel = alert.channel
    WHERE alert.type = 'new_calendar_event'
      AND alert.channel IN ('in-app', 'discord', 'slack')
      AND alert.entity_pair_id IN (SELECT id FROM affected)
),
inserted AS (
    INSERT INTO notifications (id, user_id, type, entity_pair_id, subject_type, subject_id, channel, title)
    SELECT gen_random_uuid(),
           alert.user_id,
           alert.type,
           alert.entity_pair_id,
           'calendar_event',
           sqlc.arg(subject_id)::uuid,
           alert.channel,
           sqlc.arg(title)::text
    FROM recipients AS alert
    ON CONFLICT (user_id, type, entity_pair_id, subject_type, subject_id, channel) DO NOTHING
    RETURNING 1
)
SELECT (SELECT count(*) FROM inserted) AS created,
       (SELECT count(*) FROM recipients) AS eligible;
