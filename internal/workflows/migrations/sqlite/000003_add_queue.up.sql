ALTER TABLE `workflows_instances` ADD COLUMN `queue` NVARCHAR(128) DEFAULT '';

DROP INDEX IF EXISTS `idx_workflows_instances_locked_until_completed_at`;
CREATE INDEX `idx_workflows_instances_locked_until_completed_at_queue` ON `workflows_instances` (`completed_at`, `locked_until`, `sticky_until`, `worker`, `queue`);

ALTER TABLE `workflows_activities` ADD COLUMN `queue` NVARCHAR(128) DEFAULT '';

DROP INDEX IF EXISTS `idx_workflows_activities_instance_id_execution_id_worker`;
CREATE INDEX `idx_workflows_activities_instance_id_execution_id_worker_queue` ON `workflows_activities` (`instance_id`, `execution_id`, `worker`, `queue`);

DROP INDEX IF EXISTS `idx_workflows_activities_locked_until`;
CREATE INDEX `idx_workflows_activities_locked_until_queue` ON `workflows_activities` (`locked_until`, `queue`);
