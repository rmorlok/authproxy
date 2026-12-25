create table tool_set_openapi_snapshots
(
    tool_set_id         text not null,
    generation          bigint not null check (generation > 0),
    generation_revision bigint not null check (generation_revision > 0),
    encrypted_snapshot  jsonb not null,
    digest              text not null check (length(digest) = 64),
    created_at          timestamptz not null,
    updated_at          timestamptz not null,
    encrypted_at        timestamptz,
    deleted_at          timestamptz,
    primary key (tool_set_id, generation),
    foreign key (tool_set_id, generation) references tool_set_generations (tool_set_id, generation) on delete cascade
);
