ALTER TABLE outbox
    ADD COLUMN attempt_id uuid,
    ADD COLUMN lease_until timestamptz,
    ADD COLUMN execution_deadline timestamptz;

CREATE FUNCTION outbox_claim_current(actual uuid, expected uuid, lease_end timestamptz, deadline timestamptz)
RETURNS boolean LANGUAGE sql VOLATILE AS $$
    SELECT actual = expected AND clock_timestamp() < lease_end AND clock_timestamp() < deadline
$$;

---- create above / drop below ----
DROP FUNCTION outbox_claim_current(uuid, uuid, timestamptz, timestamptz);
ALTER TABLE outbox DROP COLUMN attempt_id, DROP COLUMN lease_until, DROP COLUMN execution_deadline;
