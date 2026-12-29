---- tern: disable-tx ----
CREATE INDEX CONCURRENTLY articles_hydration_candidates_idx
    ON articles (created_at, id, source_id)
    WHERE content IS NULL OR length(btrim(content)) < 500;

---- create above / drop below ----
---- tern: disable-tx ----
DROP INDEX CONCURRENTLY articles_hydration_candidates_idx;
