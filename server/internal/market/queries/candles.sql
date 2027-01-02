-- name: UpsertCandle :exec
INSERT INTO market_candles (id, source_id, entity_pair_id, timeframe, timestamp, open, high, low, close)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
ON CONFLICT (source_id, entity_pair_id, timeframe, timestamp) DO UPDATE
SET open = EXCLUDED.open,
    high = EXCLUDED.high,
    low = EXCLUDED.low,
    close = EXCLUDED.close
WHERE (market_candles.open,market_candles.high,market_candles.low,market_candles.close)
IS DISTINCT FROM (EXCLUDED.open,EXCLUDED.high,EXCLUDED.low,EXCLUDED.close);

-- name: ListCandlesPage :many
SELECT id, entity_pair_id, timeframe, timestamp, open, high, low, close
FROM market_candles
WHERE entity_pair_id = sqlc.arg('entity_pair_id')
  AND timeframe = sqlc.arg('timeframe')
  AND (
    sqlc.narg('cursor_timestamp')::timestamptz IS NULL
    OR (timestamp, id) < (
        sqlc.narg('cursor_timestamp')::timestamptz,
        sqlc.narg('cursor_id')::uuid
    )
  )
ORDER BY timestamp DESC, id DESC
LIMIT sqlc.arg('page_size');

-- name: ListCandlesWindow :many
SELECT id, entity_pair_id, timeframe, timestamp, open, high, low, close
FROM market_candles
WHERE entity_pair_id = sqlc.arg('entity_pair_id')
  AND timeframe = sqlc.arg('timeframe')
  AND (
    sqlc.narg('cursor_timestamp')::timestamptz IS NULL
    OR timestamp < sqlc.narg('cursor_timestamp')::timestamptz
  )
  AND (
    sqlc.narg('window_start')::timestamptz IS NULL
    OR timestamp >= sqlc.narg('window_start')::timestamptz
  )
ORDER BY timestamp DESC
LIMIT sqlc.arg('scan_limit');

-- name: CandleGaps :many
WITH series AS (
  SELECT timestamp
  FROM market_candles
  WHERE entity_pair_id = sqlc.arg('entity_pair_id')
    AND timeframe = sqlc.arg('timeframe')
    AND timestamp >= sqlc.arg('range_start')
    AND timestamp < sqlc.arg('range_end')
),
gaps AS (
  SELECT
    sqlc.arg('range_start')::timestamptz AS gap_start,
    min(timestamp) AS gap_end
  FROM series
  HAVING min(timestamp) >= sqlc.arg('range_start')
      + sqlc.arg('min_gap_seconds')::double precision * interval '1 second'
  UNION ALL
  SELECT
    max(timestamp) AS gap_start,
    sqlc.arg('range_end')::timestamptz AS gap_end
  FROM series
  HAVING sqlc.arg('range_end')
      > max(timestamp) + sqlc.arg('min_gap_seconds')::double precision * interval '1 second'
  UNION ALL
  SELECT lag_ts AS gap_start, ts AS gap_end
  FROM (
    SELECT
      timestamp AS ts,
      lag(timestamp) OVER (ORDER BY timestamp) AS lag_ts
    FROM series
  ) windows
  WHERE lag_ts IS NOT NULL
    AND ts > lag_ts + sqlc.arg('min_gap_seconds')::double precision * interval '1 second'
  UNION ALL
  SELECT
    sqlc.arg('range_start')::timestamptz AS gap_start,
    sqlc.arg('range_end')::timestamptz AS gap_end
  WHERE NOT EXISTS (SELECT 1 FROM series)
)
SELECT gap_start::timestamptz AS gap_start, gap_end::timestamptz AS gap_end
FROM gaps
ORDER BY (gap_end - gap_start) DESC;

-- name: BackfillChecks :many
SELECT market_backfill_checks.checked_from, market_backfill_checks.checked_to
FROM market_backfill_checks
WHERE market_backfill_checks.entity_pair_id = sqlc.arg('entity_pair_id')
  AND market_backfill_checks.timeframe = sqlc.arg('timeframe')
  AND market_backfill_checks.checked_to > sqlc.arg('range_start')
  AND market_backfill_checks.checked_from < sqlc.arg('range_end')
UNION ALL
-- Expired retries split a growing gap at its original edges without excluding it.
SELECT market_gap_retries.checked_from,
       CASE WHEN retry_at>now() THEN market_gap_retries.checked_to ELSE market_gap_retries.checked_from END
FROM market_gap_retries
WHERE market_gap_retries.entity_pair_id=sqlc.arg('entity_pair_id') AND market_gap_retries.timeframe=sqlc.arg('timeframe')
 AND market_gap_retries.checked_to>sqlc.arg('range_start') AND market_gap_retries.checked_from<sqlc.arg('range_end')
UNION ALL
SELECT market_gap_retries.checked_to,market_gap_retries.checked_to FROM market_gap_retries
WHERE market_gap_retries.entity_pair_id=sqlc.arg('entity_pair_id') AND market_gap_retries.timeframe=sqlc.arg('timeframe')
 AND market_gap_retries.checked_to>sqlc.arg('range_start') AND market_gap_retries.checked_to<sqlc.arg('range_end')
 AND market_gap_retries.retry_at<=now()
UNION ALL
SELECT market_closures.closed_from,market_closures.closed_to FROM market_closures
WHERE (market_closures.source <> 'biquote.latest' OR sqlc.arg('timeframe')='1min') AND market_closures.entity_pair_id=sqlc.arg('entity_pair_id') AND market_closures.closed_to>sqlc.arg('range_start') AND market_closures.closed_from<sqlc.arg('range_end')
ORDER BY checked_from;

-- name: RecordBackfillCheck :exec
INSERT INTO market_backfill_checks (id, entity_pair_id, timeframe, checked_from, checked_to)
VALUES ($1, $2, $3, $4, $5);

-- name: CountWindowBars :one
SELECT count(DISTINCT timestamp) FROM market_candles
WHERE entity_pair_id=sqlc.arg(pair) AND timeframe=sqlc.arg(frame)
  AND timestamp>=sqlc.arg(start_at) AND timestamp<sqlc.arg(end_at);

-- name: DelayGap :exec
INSERT INTO market_gap_retries AS r(entity_pair_id,timeframe,checked_from,checked_to,retry_at)
VALUES(sqlc.arg(pair),sqlc.arg(frame),sqlc.arg(start_at),sqlc.arg(end_at),
    now()+interval '5 minutes'*(1+random()*0.2))
ON CONFLICT (entity_pair_id,timeframe,checked_from,checked_to) DO UPDATE
SET misses=least(r.misses+1,6),
    retry_at=CASE WHEN r.misses>=5 THEN 'infinity'::timestamptz
                  ELSE now()+interval '1 minute'*(ARRAY[15,60,240,720])[r.misses]*(0.9+random()*0.2) END;

-- name: ForgetGap :exec
DELETE FROM market_gap_retries WHERE entity_pair_id=sqlc.arg(pair) AND timeframe=sqlc.arg(frame)
 AND misses<6 AND checked_from = sqlc.arg(start_at) AND checked_to = sqlc.arg(end_at);

-- name: BiquoteFloor :one
SELECT greatest(
    (SELECT DISTINCT timestamp FROM market_candles
     WHERE entity_pair_id=sqlc.arg(pair) AND timeframe=sqlc.arg(frame)
     ORDER BY timestamp DESC LIMIT 1 OFFSET sqlc.arg(bar_offset)::int),
    (SELECT first_bar FROM biquote_history
     WHERE configuration_id=sqlc.arg(config) AND checked_at>now()-interval '1 day')
)::timestamptz AS first_bar;

-- name: SaveBiquoteFloor :exec
INSERT INTO biquote_history(configuration_id, first_bar) VALUES ($1,$2)
ON CONFLICT (configuration_id) DO UPDATE SET first_bar=excluded.first_bar, checked_at=now();

-- name: ObserveBiquote :exec
WITH incoming AS (
    SELECT unnest(sqlc.arg(pairs)::uuid[]) AS pair,
           unnest(sqlc.arg(quotes)::timestamptz[]) AS quote
), reopened AS (
    DELETE FROM biquote_closed_quotes WHERE entity_pair_id=ANY(sqlc.arg(open_pairs)::uuid[])
), observations AS (
    INSERT INTO biquote_closed_quotes AS previous(entity_pair_id,last_quote,first_seen,last_seen)
    SELECT pair,quote,sqlc.arg(observed)::timestamptz,sqlc.arg(observed) FROM incoming
    ON CONFLICT (entity_pair_id) DO UPDATE SET
        first_seen=CASE WHEN previous.last_quote=excluded.last_quote
                         AND excluded.last_seen-previous.last_seen<=interval '7 minutes'
                        THEN previous.first_seen ELSE excluded.first_seen END,
        last_quote=excluded.last_quote, last_seen=excluded.last_seen
    WHERE previous.last_seen<excluded.last_seen
    RETURNING entity_pair_id,first_seen,last_seen
)
INSERT INTO market_closures(entity_pair_id,closed_from,closed_to,source)
SELECT entity_pair_id,date_trunc('minute',first_seen)+interval '1 minute',
       date_trunc('minute',last_seen),'biquote.latest'
FROM observations WHERE date_trunc('minute',last_seen)>date_trunc('minute',first_seen)+interval '1 minute'
ON CONFLICT (entity_pair_id,closed_from) WHERE source='biquote.latest'
DO UPDATE SET closed_to=greatest(market_closures.closed_to,excluded.closed_to);
