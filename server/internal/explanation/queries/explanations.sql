-- name: LoadArticleExplanation :one
SELECT answer FROM article_explanations
WHERE article_id = $1 AND source_hash = $2;

-- name: SaveArticleExplanation :exec
INSERT INTO article_explanations (article_id, source_hash, answer)
VALUES ($1, $2, $3)
ON CONFLICT (article_id) DO UPDATE
SET source_hash = excluded.source_hash, answer = excluded.answer, generated_at = now();

-- name: LoadCalendarEventExplanation :one
SELECT answer FROM calendar_event_explanations
WHERE calendar_event_id = $1 AND source_hash = $2;

-- name: SaveCalendarEventExplanation :exec
INSERT INTO calendar_event_explanations (calendar_event_id, source_hash, answer)
VALUES ($1, $2, $3)
ON CONFLICT (calendar_event_id) DO UPDATE
SET source_hash = excluded.source_hash, answer = excluded.answer, generated_at = now();
