ALTER TABLE outbox ADD COLUMN deferred boolean NOT NULL DEFAULT false,
                   ADD COLUMN deferrals integer NOT NULL DEFAULT 0;

-- Earlier provider pauses didn't consume an attempt.
UPDATE outbox SET deferred = true
WHERE type IN ('article_content','article_index','article_enrichment','article_cluster')
  AND status = 'pending' AND available_at > now()
  AND (attempts = 0 OR last_error LIKE 'provider deferred:%');

---- create above / drop below ----
ALTER TABLE outbox DROP COLUMN deferred, DROP COLUMN deferrals;
