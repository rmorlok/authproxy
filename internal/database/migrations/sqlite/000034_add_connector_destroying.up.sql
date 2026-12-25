-- The connector stays readable for disconnection after admission closes.
alter table connectors add column destroying integer not null default 0;

-- Finalization checks for any live connection across all namespaces and generations.
create index idx_connections_live_connector_id on connections (connector_id)
    where deleted_at is null;
