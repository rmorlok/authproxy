-- The actor whose request made a change, for logging, telemetry and audit.
-- NULL when no actor was on the write's context, such as for background label
-- propagation. Subscribers never decide anything based on it.
alter table resource_changes add column actor_id text;
