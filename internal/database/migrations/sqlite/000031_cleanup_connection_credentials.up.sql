-- Start retention at the connection's original deletion time. Credentials
-- retired by rotation already have their own retention timestamp.
update connection_credentials
set deleted_at = connections.deleted_at
from connections
where connection_credentials.connection_id = connections.id
  and connection_credentials.deleted_at is null
  and connections.deleted_at is not null;

-- Earlier versions purged connections without removing their credentials.
delete from connection_credentials
where not exists (
    select 1 from connections where connections.id = connection_credentials.connection_id
);
