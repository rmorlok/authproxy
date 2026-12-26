-- SQLite requires all indexes that reference a column to be removed before the column.
DROP INDEX IF EXISTS `idx_workflows_instances_locked_until_completed_at_queue`;
ALTER TABLE `workflows_instances` DROP COLUMN `queue`;
CREATE INDEX `idx_workflows_instances_locked_until_completed_at` ON `workflows_instances` (`locked_until`, `sticky_until`, `completed_at`, `worker`);

DROP INDEX IF EXISTS `idx_workflows_activities_instance_id_execution_id_worker_queue`;
DROP INDEX IF EXISTS `idx_workflows_activities_locked_until_queue`;
ALTER TABLE `workflows_activities` DROP COLUMN `queue`;
CREATE INDEX `idx_workflows_activities_instance_id_execution_id_worker` ON `workflows_activities` (`instance_id`, `execution_id`, `worker`);
CREATE INDEX `idx_workflows_activities_locked_until` ON `workflows_activities` (`locked_until`);
