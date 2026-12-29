WITH stages(kind, stage) AS (VALUES
 ('article_content','hydration'), ('article_enrichment','enrichment'),
 ('article_index','indexing'), ('article_cluster','clustering')
)
SELECT stage,
 count(*) FILTER (WHERE status='pending' AND available_at<=now()),
 count(*) FILTER (WHERE status='processing'),
 count(*) FILTER (WHERE status='pending' AND available_at>now() AND deferred),
 count(*) FILTER (WHERE status='pending' AND available_at>now() AND NOT deferred),
 count(*) FILTER (WHERE status='failed'),
 coalesce(extract(epoch FROM now()-min(available_at) FILTER (WHERE status='pending' AND available_at<=now())),0)::float8,
 coalesce(extract(epoch FROM now()-min(created_at) FILTER (WHERE status IN ('pending','processing'))),0)::float8
FROM stages
LEFT JOIN outbox ON type=kind AND status<>'done'
GROUP BY stage
