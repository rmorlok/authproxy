CREATE TABLE IF NOT EXISTS `workflows_attributes` (
  `id` TEXT NOT NULL,
  `instance_id` TEXT NOT NULL,
  `execution_id` TEXT NOT NULL,
  `data` BLOB NOT NULL,
  PRIMARY KEY(`id`, `instance_id`, `execution_id`)
);

INSERT OR IGNORE INTO `workflows_attributes` (`id`, `instance_id`, `execution_id`, `data`) SELECT `id`, `instance_id`, `execution_id`, `attributes` FROM `workflows_activities`;
ALTER TABLE `workflows_activities` DROP COLUMN `attributes`;

INSERT OR IGNORE INTO `workflows_attributes` (`id`, `instance_id`, `execution_id`, `data`) SELECT `id`, `instance_id`, `execution_id`, `attributes` FROM `workflows_history`;
ALTER TABLE `workflows_history` DROP COLUMN `attributes`;

INSERT OR IGNORE INTO `workflows_attributes` (`id`, `instance_id`, `execution_id`, `data`) SELECT `id`, `instance_id`, `execution_id`, `attributes` FROM `workflows_pending_events`;
ALTER TABLE `workflows_pending_events` DROP COLUMN `attributes`;
