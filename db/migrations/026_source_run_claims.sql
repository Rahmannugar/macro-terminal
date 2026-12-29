ALTER TABLE source_configurations
    ADD COLUMN run_started_at timestamptz,
    ADD COLUMN run_attempt_id uuid,
    ADD COLUMN run_lease_until timestamptz,
    ADD COLUMN run_deadline timestamptz;

COMMENT ON COLUMN source_configurations.last_run_at IS
    'Dispatch time of the last resolved run, used to determine when the next run is due.';

---- create above / drop below ----
COMMENT ON COLUMN source_configurations.last_run_at IS
    'When the scheduler last dispatched this configuration; survives restarts so a boot pass fetches only overdue work.';

ALTER TABLE source_configurations
    DROP COLUMN run_started_at,
    DROP COLUMN run_attempt_id,
    DROP COLUMN run_lease_until,
    DROP COLUMN run_deadline;
