-- Concurrent go-workflows starts can both pass the active check. Preserve
-- every existing execution, even if earlier races left duplicates. The
-- backend still checks all active rows, including those before the cutoff.
-- State 0 is WorkflowInstanceStateActive.
DO $$
DECLARE
    last_id bigint;
BEGIN
    -- Keep inserts out between reading the bigserial key and indexing new runs.
    LOCK TABLE workflows_instances IN SHARE MODE;
    SELECT COALESCE(MAX(id), 0) INTO last_id FROM workflows_instances;
    EXECUTE format(
        'CREATE UNIQUE INDEX idx_workflows_one_active_instance
         ON workflows_instances (instance_id) WHERE state = 0 AND id > %s',
        last_id
    );
END $$;
