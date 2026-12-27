-- Without a live primary or draft, the connector defaults to archived.
alter table connectors add column state text not null default 'archived'
    check (state in ('draft', 'active', 'archived', 'destroying', 'destroyed'));

-- Backfill availability from live generations without changing any timestamps.
update connectors set state = case
    when deleted_at is not null then 'destroyed'
    when exists (
        select 1 from connector_generations g
        where g.connector_id = connectors.id and g.deleted_at is null and g.state = 'primary'
    ) then 'active'
    when exists (
        select 1 from connector_generations g
        where g.connector_id = connectors.id and g.deleted_at is null and g.state = 'draft'
    ) then 'draft'
    else 'archived'
end;
