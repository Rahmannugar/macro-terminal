WITH stages(kind, stage) AS (VALUES
 ('article_content','hydration'), ('article_enrichment','enrichment'),
 ('article_index','indexing'), ('article_cluster','clustering')
), eligible AS (
 SELECT 'article_content' AS kind, id::text AS article FROM articles
 WHERE (content IS NULL OR length(btrim(content)) < 500)
   AND source_id IN (SELECT source_id FROM source_configurations)
 UNION ALL
 SELECT 'article_enrichment', id::text FROM articles
 WHERE NOT EXISTS (SELECT FROM article_enrichments e WHERE e.article_id=articles.id)
 UNION ALL
 SELECT 'article_index', id::text FROM articles
 WHERE EXISTS (SELECT FROM article_enrichments e WHERE e.article_id=articles.id)
 UNION ALL
 SELECT 'article_cluster', id::text FROM articles
 WHERE EXISTS (SELECT FROM outbox o WHERE o.type='article_index' AND o.status='done' AND o.payload->>'article_id'=articles.id::text)
), missing AS (
 SELECT kind,article FROM eligible
 EXCEPT SELECT type,payload->>'article_id' FROM outbox WHERE type IN (SELECT kind FROM stages)
), unqueued AS (
 SELECT kind,count(*) AS n FROM missing GROUP BY kind
)
SELECT stage, coalesce(n,0)
FROM stages LEFT JOIN unqueued USING(kind)
