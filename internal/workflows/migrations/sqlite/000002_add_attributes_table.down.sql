ALTER TABLE `workflows_activities` ADD COLUMN `attributes` BLOB NULL;
UPDATE `workflows_activities` SET `attributes` = `workflows_attributes`.`data` FROM `workflows_attributes` WHERE `workflows_activities`.`id` = `workflows_attributes`.`id` AND `workflows_activities`.`instance_id` = `workflows_attributes`.`instance_id` AND `workflows_activities`.`execution_id` = `workflows_attributes`.`execution_id`;

ALTER TABLE `workflows_history` ADD COLUMN `attributes` BLOB NULL;
UPDATE `workflows_history` SET `attributes` = `workflows_attributes`.`data` FROM `workflows_attributes` WHERE `workflows_history`.`id` = `workflows_attributes`.`id` AND `workflows_history`.`instance_id` = `workflows_attributes`.`instance_id` AND `workflows_history`.`execution_id` = `workflows_attributes`.`execution_id`;

ALTER TABLE `workflows_pending_events` ADD COLUMN `attributes` BLOB NULL;
UPDATE `workflows_pending_events` SET `attributes` = `workflows_attributes`.`data` FROM `workflows_attributes` WHERE `workflows_pending_events`.`id` = `workflows_attributes`.`id` AND `workflows_pending_events`.`instance_id` = `workflows_attributes`.`instance_id` AND `workflows_pending_events`.`execution_id` = `workflows_attributes`.`execution_id`;

DROP TABLE `workflows_attributes`;
