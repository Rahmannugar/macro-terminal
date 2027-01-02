-- Fence old claims when a teaser is replaced. Allow a running vector
-- request to reach its deadline before the replacement can be claimed.
CREATE FUNCTION refresh_article_work() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE outbox SET status='pending', attempts=0, last_error=NULL,
        available_at=CASE WHEN status='processing' THEN greatest(now(), execution_deadline) ELSE now() END,
        deferred=false, deferrals=0, attempt_id=NULL, lease_until=NULL,
        execution_deadline=NULL, updated_at=now()
    -- Keep each job type visible to its partial index.
    WHERE (type='article_enrichment' OR type='article_index')
      AND payload->>'article_id'=NEW.id::text;
    DELETE FROM outbox WHERE type='article_cluster' AND payload->>'article_id'=NEW.id::text;
    DELETE FROM article_story_clusters WHERE article_id=NEW.id;
    DELETE FROM article_enrichments WHERE article_id=NEW.id;
    DELETE FROM article_context WHERE article_id=NEW.id AND origin='gemini';
    RETURN NEW;
END
$$;

CREATE TRIGGER refresh_article_work AFTER UPDATE OF title,content ON articles
FOR EACH ROW WHEN (OLD.title IS DISTINCT FROM NEW.title OR
    btrim(coalesce(OLD.content,'')) <> btrim(coalesce(NEW.content,'')))
EXECUTE FUNCTION refresh_article_work();

---- create above / drop below ----
DROP TRIGGER refresh_article_work ON articles;
DROP FUNCTION refresh_article_work();
