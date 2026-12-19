-- Retained stream of published resource changes, read by host applications in
-- sequence order. The relay copies each outbox row here in the transaction
-- that marks it published, so every published row has exactly one event.
--
-- sequence is the reader's position. It is gap-free and only becomes visible
-- in order: the relay takes its numbers from resource_event_sequence in the
-- same transaction, and that row's lock is held until commit, so a later
-- transaction always gets higher numbers and commits after. occurred_at is
-- when the change was recorded in the outbox, and published_at when it was
-- copied here; events are purged by published_at after a retention period.
create table resource_events
(
    sequence      integer     primary key,
    resource_kind text        not null,
    resource_id   text        not null default '',
    namespace     text        not null,
    aspects       integer     not null,
    actor_id      text,
    occurred_at   datetime    not null,
    published_at  datetime    not null
);

create index idx_resource_events_kind_sequence
    on resource_events (resource_kind, sequence);

create index idx_resource_events_resource_sequence
    on resource_events (resource_id, sequence);

create index idx_resource_events_published_at
    on resource_events (published_at);

-- The next resource event sequence. It has exactly one row, which the relay
-- locks by updating it in each publish transaction.
create table resource_event_sequence
(
    id   integer primary key check (id = 1),
    next integer not null
);

insert into resource_event_sequence (id, next)
values (1, 1);
