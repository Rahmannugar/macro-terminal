CREATE TABLE market_backfill_claims (
    configuration_id uuid PRIMARY KEY REFERENCES source_configurations (id) ON DELETE CASCADE,
    entity_pair_id uuid NOT NULL REFERENCES entity_pairs (id) ON DELETE CASCADE,
    timeframe text NOT NULL,
    window_from timestamptz NOT NULL,
    window_to timestamptz NOT NULL,
    attempt_id uuid NOT NULL,
    lease_until timestamptz NOT NULL,
    execution_deadline timestamptz NOT NULL,
    CONSTRAINT market_backfill_claims_ordered CHECK (window_to > window_from)
);

---- create above / drop below ----
DROP TABLE market_backfill_claims;
