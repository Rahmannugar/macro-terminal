-- name: EnqueueMissingIndexJobs :execrows
INSERT INTO outbox (id, type, payload)
SELECT gen_random_uuid(),
       'article_index',
       jsonb_build_object('article_id', article.id::text)
FROM articles AS article
WHERE EXISTS (
        SELECT 1
        FROM article_enrichments AS enrichment
        WHERE enrichment.article_id = article.id
    )
  AND NOT EXISTS (
        SELECT 1
        FROM outbox AS queued
        WHERE queued.type = 'article_index'
          AND queued.payload->>'article_id' = article.id::text
    )
ORDER BY article.created_at
LIMIT $1;

-- name: ReclaimStaleIndexJobs :execrows
UPDATE outbox
SET status = 'pending',
    available_at = now(),
    attempt_id = NULL, lease_until = NULL, execution_deadline = NULL,
    updated_at = now()
WHERE type = 'article_index'
  AND status = 'processing'
  AND ((attempt_id IS NULL AND updated_at < now() - interval '10 minutes')
       OR LEAST(lease_until, execution_deadline) + make_interval(secs => sqlc.arg(grace_seconds)::double precision) <= clock_timestamp());

-- name: ClaimIndexBatch :many
WITH due AS (
    SELECT id
    FROM outbox
    WHERE type = 'article_index'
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
    updated_at = clock_timestamp()
FROM due
WHERE outbox.id = due.id
RETURNING outbox.id,
          (outbox.payload->>'article_id')::uuid AS article_id,
          outbox.attempts, outbox.deferrals, outbox.updated_at AS claim_started_at,
          EXTRACT(EPOCH FROM (now() - outbox.available_at))::float8 AS wait_seconds;

-- name: HeartbeatIndexClaim :execrows
UPDATE outbox
SET lease_until = clock_timestamp() + make_interval(secs => sqlc.arg(lease_seconds)::double precision)
WHERE type = 'article_index'
  AND status = 'processing'
  AND attempt_id = sqlc.arg(claim_id)::uuid
  AND outbox_claim_current(attempt_id, sqlc.arg(claim_id)::uuid, lease_until, execution_deadline);

-- name: CompleteOutboxJob :one
UPDATE outbox
SET status     = 'done',
    attempt_id = NULL, lease_until = NULL, execution_deadline = NULL,
    updated_at = now()
WHERE id = sqlc.arg(id)
  AND type = 'article_index' AND status = 'processing'
  AND outbox_claim_current(attempt_id, sqlc.arg(claim_id)::uuid, lease_until, execution_deadline)
RETURNING status;

-- name: FailOutboxJob :one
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
  AND type = 'article_index' AND status = 'processing'
  AND outbox_claim_current(attempt_id, sqlc.arg(claim_id)::uuid, lease_until, execution_deadline)
RETURNING status;

-- name: FailOutboxJobPermanently :one
UPDATE outbox
SET status     = 'failed',
    last_error = sqlc.narg(last_error),
    attempt_id = NULL, lease_until = NULL, execution_deadline = NULL,
    updated_at = now()
WHERE id = sqlc.arg(id)
  AND type = 'article_index' AND status = 'processing'
  AND outbox_claim_current(attempt_id, sqlc.arg(claim_id)::uuid, lease_until, execution_deadline)
RETURNING status;

-- name: DeferIndexJob :one
UPDATE outbox
SET status = 'pending',
    deferred = true, deferrals = deferrals + 1,
    attempts = GREATEST(0, attempts - 1),
    available_at = now() + make_interval(secs => sqlc.arg(delay_seconds)::double precision),
    last_error = sqlc.arg(cause),
    attempt_id = NULL, lease_until = NULL, execution_deadline = NULL,
    updated_at = now()
WHERE id = sqlc.arg(id)
  AND type = 'article_index' AND status = 'processing'
  AND outbox_claim_current(attempt_id, sqlc.arg(claim_id)::uuid, lease_until, execution_deadline)
RETURNING status;

-- name: GetArticleForIndexing :one
SELECT id, title, coalesce(content, '') AS content, published_at
FROM articles
WHERE id = $1;

-- name: ReopenIndexJobs :execrows
UPDATE outbox
SET status     = 'pending',
    attempts   = 0, deferred = false, deferrals = 0,
    available_at = now(),
    last_error  = NULL,
    updated_at  = now()
WHERE type = 'article_index'
  AND (status IN ('done', 'failed') OR (status = 'pending' AND deferred));

-- name: ArticlesForRebuild :many
SELECT article.id, article.title, coalesce(article.content, '') AS content, article.published_at
FROM articles AS article
WHERE article.id > sqlc.arg(after_id)::uuid
  AND EXISTS (
      SELECT 1
      FROM article_enrichments AS enrichment
      WHERE enrichment.article_id = article.id
  )
ORDER BY article.id
LIMIT sqlc.arg(page_size);

-- name: ReleaseEmbeddingPauses :execrows
UPDATE outbox SET available_at = now(), updated_at = now(), deferred = false,
    deferrals = 0, last_error = NULL
WHERE type = 'article_index' AND status = 'pending'
  AND (last_error LIKE 'provider deferred:%' OR last_error LIKE '%provider_daily_quota%'
       OR last_error LIKE '%local_budget%' OR last_error LIKE '%dependency paused: gemini:%');
