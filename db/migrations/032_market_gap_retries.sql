CREATE TABLE market_gap_retries (
    entity_pair_id uuid NOT NULL REFERENCES entity_pairs(id) ON DELETE CASCADE,
    timeframe text NOT NULL,
    checked_from timestamptz NOT NULL,
    checked_to timestamptz NOT NULL CHECK (checked_to>checked_from),
    misses int NOT NULL DEFAULT 1,
    retry_at timestamptz NOT NULL,
    PRIMARY KEY(entity_pair_id,timeframe,checked_from,checked_to)
);
-- Only verified, bounded closures are excluded. Unknown sessions stay eligible.
CREATE TABLE market_closures (
    entity_pair_id uuid NOT NULL REFERENCES entity_pairs(id) ON DELETE CASCADE,
    closed_from timestamptz NOT NULL,
    closed_to timestamptz NOT NULL CHECK (closed_to>closed_from),
    source text NOT NULL CHECK (btrim(source)<>''),
    PRIMARY KEY(entity_pair_id,closed_from,closed_to)
);

---- create above / drop below ----
DROP TABLE market_closures;
DROP TABLE market_gap_retries;
