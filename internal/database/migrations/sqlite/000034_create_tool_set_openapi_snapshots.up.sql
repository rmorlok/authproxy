create table tool_set_openapi_snapshots
(
    tool_set_id         text not null,
    generation          integer not null check (generation > 0),
    generation_revision integer not null check (generation_revision > 0),
    encrypted_snapshot  text not null,
    digest              text not null check (length(digest) = 64),
    created_at          datetime not null,
    updated_at          datetime not null,
    encrypted_at        datetime,
    deleted_at          datetime,
    primary key (tool_set_id, generation),
    foreign key (tool_set_id, generation) references tool_set_generations (tool_set_id, generation) on delete cascade
);
