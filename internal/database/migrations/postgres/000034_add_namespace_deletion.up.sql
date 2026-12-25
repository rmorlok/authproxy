-- A deletion operation shares its identity and deadline across the paths it
-- claims. Existing rows stay unclaimed, including any already destroying.
alter table namespaces add column deletion_id text;
alter table namespaces add column deletion_root text;
alter table namespaces add column deletion_deadline timestamptz;

-- Page through unfinished operations by root, or one operation's rows by path.
create index idx_namespaces_pending_deletion_roots
    on namespaces (path)
    where deleted_at is null and deletion_id is not null and deletion_root = path;

create index idx_namespaces_pending_deletion_paths
    on namespaces (deletion_id, path)
    where deleted_at is null and deletion_id is not null;

-- Descendant range checks need bytewise order even when the database's
-- default collation sorts punctuation differently.
create index idx_namespaces_live_binary_path
    on namespaces (path collate "C")
    where deleted_at is null;
