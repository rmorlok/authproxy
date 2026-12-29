-- Check all surviving connections across generations and namespaces during destruction.
create index idx_connections_live_connector_id on connections (connector_id)
    where deleted_at is null;
