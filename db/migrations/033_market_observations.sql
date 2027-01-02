CREATE TABLE biquote_history (
    configuration_id uuid PRIMARY KEY REFERENCES source_configurations(id) ON DELETE CASCADE,
    first_bar timestamptz NOT NULL,
    checked_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE biquote_closed_quotes (
    entity_pair_id uuid PRIMARY KEY REFERENCES entity_pairs(id) ON DELETE CASCADE,
    last_quote timestamptz NOT NULL,
    first_seen timestamptz NOT NULL,
    last_seen timestamptz NOT NULL
);

CREATE UNIQUE INDEX biquote_observed_interval ON market_closures(entity_pair_id,closed_from)
WHERE source='biquote.latest';

---- create above / drop below ----
DELETE FROM market_closures WHERE source='biquote.latest';
DROP INDEX biquote_observed_interval;
DROP TABLE biquote_closed_quotes;
DROP TABLE biquote_history;
