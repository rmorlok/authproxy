-- Outbox of resource changes awaiting delivery to change subscribers. A row is
-- written in the same transaction as the change it records, so a committed
-- change always has a row. A row names the resource and a bitmask of the aspects
-- that changed, never the new values: subscribers read current state.
--
-- id gives a rough claim order but is never used as a high-water mark, because a
-- lower id can commit after a higher one. claimed_until and claim_token are a
-- relay's lease on an unpublished row; marking a row published requires the
-- token, so a relay whose lease lapsed cannot mark rows another relay reclaimed.
-- published_at is set once the row has been dispatched, and published rows are
-- purged after a retention period.
create table resource_changes
(
    id            bigserial primary key,
    resource_kind text        not null,
    resource_id   text        not null default '',
    namespace     text        not null,
    aspects       integer     not null,
    created_at    timestamptz not null,
    claimed_until timestamptz,
    claim_token   text,
    published_at  timestamptz
);

create index idx_resource_changes_pending
    on resource_changes (published_at, claimed_until, id);

create index idx_resource_changes_published_at
    on resource_changes (published_at);
