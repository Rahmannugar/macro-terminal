CREATE TABLE retention_runs (
    kind text PRIMARY KEY,
    started_at timestamptz,
    cutoff timestamptz,
    finished boolean NOT NULL DEFAULT true,
    attempt_id uuid,
    lease_until timestamptz,
    execution_deadline timestamptz
);

INSERT INTO retention_runs (kind)
VALUES ('articles'), ('done_outbox'), ('failed_outbox'), ('read_notifications');

---- create above / drop below ----
DROP TABLE retention_runs;
