-- Start retention at the connection's original deletion time. Tokens retired
-- by a refresh or revocation keep their own retention timestamps.
update oauth2_tokens
set deleted_at = connections.deleted_at
from connections
where oauth2_tokens.connection_id = connections.id
  and oauth2_tokens.deleted_at is null
  and connections.deleted_at is not null;

-- Earlier versions could purge connections while leaving their tokens behind.
delete from oauth2_tokens
where not exists (
    select 1 from connections where connections.id = oauth2_tokens.connection_id
);

-- Retirement and lookup both identify active tokens by connection.
create index idx_oauth2_tokens_active_connection_id
    on oauth2_tokens (connection_id) where deleted_at is null;
