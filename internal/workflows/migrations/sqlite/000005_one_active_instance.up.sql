-- Keep the same active-execution invariant as PostgreSQL. SQLite stores
-- the logical instance ID in id. State 0 is WorkflowInstanceStateActive.
CREATE UNIQUE INDEX idx_workflows_one_active_instance
    ON workflows_instances (id) WHERE state = 0;
