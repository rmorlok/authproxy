-- Preserve the cleanup on downgrade. The purge discarded token data, and
-- backfilled timestamps share the same format as other token tombstones.
drop index idx_oauth2_tokens_active_connection_id;
