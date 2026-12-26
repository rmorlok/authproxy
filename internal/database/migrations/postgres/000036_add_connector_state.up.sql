-- A connector's lifecycle is independent of the release states of its generations.
alter table connectors add column state text not null default 'active'
    check (state in ('active', 'destroying', 'destroyed'));

-- Preserve the visibility of pre-existing soft deletes, including their timestamps.
update connectors set state = 'destroyed' where deleted_at is not null;
