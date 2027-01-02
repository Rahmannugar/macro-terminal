-- Content discovery fills articles a listing page produced without a body.
-- Any source with a configuration is eligible: the configuration supplies
-- request defaults, and the article page itself is always fetched as a web
-- page regardless of the configuration's listing type.

-- name: EnqueueMissingContentJobs :execrows
INSERT INTO outbox (id, type, payload)
SELECT gen_random_uuid(),
       'article_content',
       jsonb_build_object('article_id', article.id::text)
FROM published_articles AS article
WHERE (article.content IS NULL
       OR length(btrim(article.content)) < 500)
  AND EXISTS (
        SELECT 1
        FROM source_configurations AS configuration
        WHERE configuration.source_id = article.source_id
    )
  AND NOT EXISTS (
        SELECT 1
        FROM outbox AS queued
        WHERE queued.type = 'article_content'
          AND queued.payload->>'article_id' = article.id::text
    )
ORDER BY article.created_at
LIMIT $1;

-- name: ReclaimStaleContentJobs :execrows
UPDATE outbox
SET status = 'pending',
    available_at = now(),
    attempt_id = NULL, lease_until = NULL, execution_deadline = NULL,
    updated_at = now()
WHERE type = 'article_content'
  AND status = 'processing'
  AND ((attempt_id IS NULL AND updated_at < now() - interval '10 minutes')
       OR LEAST(lease_until, execution_deadline) + make_interval(secs => sqlc.arg(grace_seconds)::double precision) <= clock_timestamp());

-- name: ClaimContentBatch :many
WITH due AS (
    SELECT id
    FROM outbox
    WHERE type = 'article_content'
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
          (outbox.payload->>'article_id')::uuid AS article_id,
          outbox.attempts, outbox.deferrals,
          EXTRACT(EPOCH FROM (now() - outbox.available_at))::float8 AS wait_seconds;

-- name: HeartbeatContentClaim :execrows
UPDATE outbox
SET lease_until = clock_timestamp() + make_interval(secs => sqlc.arg(lease_seconds)::double precision)
WHERE type = 'article_content'
  AND status = 'processing'
  AND id = sqlc.arg(id) AND attempt_id = sqlc.arg(claim_id)::uuid
  AND outbox_claim_current(attempt_id, sqlc.arg(claim_id)::uuid, lease_until, execution_deadline);

-- name: CompleteContentJob :one
UPDATE outbox
SET status     = 'done',
    attempt_id = NULL, lease_until = NULL, execution_deadline = NULL,
    updated_at = now()
WHERE id = sqlc.arg(id)
  AND type = 'article_content' AND status = 'processing'
  AND outbox_claim_current(attempt_id, sqlc.arg(claim_id)::uuid, lease_until, execution_deadline)
RETURNING status;

-- name: FailContentJob :one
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
  AND type = 'article_content' AND status = 'processing'
  AND outbox_claim_current(attempt_id, sqlc.arg(claim_id)::uuid, lease_until, execution_deadline)
RETURNING status;

-- name: FailContentJobPermanently :one
UPDATE outbox
SET status     = 'failed',
    last_error = sqlc.narg(last_error),
    attempt_id = NULL, lease_until = NULL, execution_deadline = NULL,
    updated_at = now()
WHERE id = sqlc.arg(id)
  AND type = 'article_content' AND status = 'processing'
  AND outbox_claim_current(attempt_id, sqlc.arg(claim_id)::uuid, lease_until, execution_deadline)
RETURNING status;

-- name: DeferContentJob :one
UPDATE outbox
SET status = 'pending',
    deferred = true, deferrals = deferrals + 1,
    attempts = GREATEST(0, attempts - 1),
    available_at = now() + make_interval(secs => sqlc.arg(delay_seconds)::double precision),
    last_error = sqlc.arg(cause),
    attempt_id = NULL, lease_until = NULL, execution_deadline = NULL,
    updated_at = now()
WHERE id = sqlc.arg(id)
  AND type = 'article_content' AND status = 'processing'
  AND outbox_claim_current(attempt_id, sqlc.arg(claim_id)::uuid, lease_until, execution_deadline)
RETURNING status;

-- name: ContentIsSufficient :one
SELECT EXISTS (
    SELECT 1 FROM published_articles WHERE id = $1 AND length(btrim(content)) >= 500
)::boolean AS sufficient;

-- name: GetContentTarget :one
SELECT article.id                    AS article_id,
       article.url                   AS article_url,
       article.source_id             AS source_id,
       configuration.id              AS configuration_id,
       configuration.type            AS configuration_type,
       configuration.config,
       source.name                   AS source_name,
       source.type                   AS source_type
FROM published_articles AS article
JOIN sources AS source ON source.id = article.source_id
JOIN source_configurations AS configuration
     ON configuration.source_id = article.source_id
WHERE article.id = $1
ORDER BY CASE WHEN configuration.type = 'web' THEN 0 ELSE 1 END,
         configuration.id
LIMIT 1;

-- A stored body is never replaced by something shorter: feed teasers
-- upgrade to the extracted article, and a thin or failed extraction
-- cannot downgrade text that is already there.

-- name: StoreArticleContent :execrows
UPDATE articles
SET content    = $2,
    updated_at = now()
WHERE id = $1
  AND (content IS NULL
       OR btrim(content) = ''
       OR length(btrim(content)) < length(btrim($2)));
