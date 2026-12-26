alter table tool_set_generations add column openapi_refresh_revision bigint not null default 0 check (openapi_refresh_revision >= 0);
alter table tool_set_generations add column openapi_import_diagnostics jsonb;
