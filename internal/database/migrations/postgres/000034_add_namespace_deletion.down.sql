drop index idx_namespaces_live_binary_path;
drop index idx_namespaces_pending_deletion_paths;
drop index idx_namespaces_pending_deletion_roots;

alter table namespaces drop column deletion_deadline;
alter table namespaces drop column deletion_root;
alter table namespaces drop column deletion_id;
