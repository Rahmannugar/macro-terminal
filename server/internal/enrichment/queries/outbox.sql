-- name: EnqueueMissingArticles :execrows
INSERT INTO outbox (id, type, payload)
SELECT gen_random_uuid(),
       'article_enrichment',
       jsonb_build_object('article_id', article.id::text)
FROM published_articles AS article
WHERE NOT EXISTS (
        SELECT 1
        FROM article_enrichments AS enrichment
        WHERE enrichment.article_id = article.id
    )
  AND NOT EXISTS (
        SELECT 1
        FROM outbox AS queued
        WHERE queued.type = 'article_enrichment'
          AND queued.payload->>'article_id' = article.id::text
    )
ORDER BY article.created_at
LIMIT $1;

-- name: ReclaimStaleEnrichmentJobs :execrows
UPDATE outbox
SET status = 'pending',
    available_at = now(),
    attempt_id = NULL, lease_until = NULL, execution_deadline = NULL,
    updated_at = now()
WHERE type = 'article_enrichment'
  AND status = 'processing'
  AND ((attempt_id IS NULL AND updated_at < now() - interval '10 minutes')
       OR LEAST(lease_until, execution_deadline) + make_interval(secs => sqlc.arg(grace_seconds)::double precision) <= clock_timestamp());

-- name: ClaimEnrichmentBatch :many
WITH due AS (
    SELECT id
    FROM outbox
    WHERE type = 'article_enrichment'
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

-- name: HeartbeatEnrichmentClaim :execrows
UPDATE outbox
SET lease_until = clock_timestamp() + make_interval(secs => sqlc.arg(lease_seconds)::double precision)
WHERE type = 'article_enrichment'
  AND status = 'processing'
  AND attempt_id = sqlc.arg(claim_id)::uuid
  AND outbox_claim_current(attempt_id, sqlc.arg(claim_id)::uuid, lease_until, execution_deadline);

-- name: CompleteOutboxJob :one
UPDATE outbox
SET status     = 'done',
    attempt_id = NULL, lease_until = NULL, execution_deadline = NULL,
    updated_at = now()
WHERE id = sqlc.arg(id)
  AND type = 'article_enrichment' AND status = 'processing'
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
  AND type = 'article_enrichment' AND status = 'processing'
  AND outbox_claim_current(attempt_id, sqlc.arg(claim_id)::uuid, lease_until, execution_deadline)
RETURNING status;

-- name: FailOutboxJobPermanently :one
UPDATE outbox
SET status     = 'failed',
    last_error = sqlc.narg(last_error),
    attempt_id = NULL, lease_until = NULL, execution_deadline = NULL,
    updated_at = now()
WHERE id = sqlc.arg(id)
  AND type = 'article_enrichment' AND status = 'processing'
  AND outbox_claim_current(attempt_id, sqlc.arg(claim_id)::uuid, lease_until, execution_deadline)
RETURNING status;

-- name: GetArticleForEnrichment :one
SELECT id, title, coalesce(content, '') AS content
FROM published_articles
WHERE id = $1;

-- name: LinkEnrichment :exec
INSERT INTO article_context(article_id, entity_id, origin)
SELECT a.article_id,e.id,'gemini'
FROM article_enrichments a JOIN entities e ON (a.result->'entities') ? e.code
WHERE a.article_id=$1 ON CONFLICT DO NOTHING;

-- name: StoreArticleEnrichment :execrows
INSERT INTO article_enrichments (id, article_id, model, result)
VALUES ($1, $2, $3, $4)
ON CONFLICT (article_id) DO NOTHING;

-- name: GetArticleEnrichment :one
SELECT id, article_id, model, result
FROM article_enrichments
WHERE article_id = $1;

-- name: DeferEnrichmentJob :one
UPDATE outbox
SET status = 'pending',
    deferred = true, deferrals = deferrals + 1,
    attempts = GREATEST(0, attempts - 1),
    available_at = now() + make_interval(secs => sqlc.arg(delay_seconds)::double precision),
    last_error = sqlc.arg(cause),
    attempt_id = NULL, lease_until = NULL, execution_deadline = NULL,
    updated_at = now()
WHERE id = sqlc.arg(id)
  AND type = 'article_enrichment' AND status = 'processing'
  AND outbox_claim_current(attempt_id, sqlc.arg(claim_id)::uuid, lease_until, execution_deadline)
RETURNING status;
