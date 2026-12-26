CREATE TABLE IF NOT EXISTS `workflows_instances` (
  `id` TEXT NOT NULL,
  `execution_id` TEXT NOT NULL,
  `parent_instance_id` TEXT NULL,
  `parent_execution_id` TEXT NULL,
  `parent_schedule_event_id` INTEGER NULL,
  `metadata` TEXT NULL,
  `state` INTEGER NOT NULL,
  `created_at` DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  `completed_at` DATETIME NULL,
  `locked_until` DATETIME NULL,
  `sticky_until` DATETIME NULL,
  `worker` TEXT NULL,
  PRIMARY KEY(`id`, `execution_id`)
);

CREATE INDEX IF NOT EXISTS `idx_workflows_instances_id_execution_id` ON `workflows_instances` (`id`, `execution_id`);
CREATE INDEX IF NOT EXISTS `idx_workflows_instances_locked_until_completed_at` ON `workflows_instances` (`locked_until`, `sticky_until`, `completed_at`, `worker`);
CREATE INDEX IF NOT EXISTS `idx_workflows_instances_parent_instance_id_parent_execution_id` ON `workflows_instances` (`parent_instance_id`, `parent_execution_id`);

CREATE TABLE IF NOT EXISTS `workflows_pending_events` (
  `id` TEXT,
  `sequence_id` INTEGER NOT NULL,
  `instance_id` TEXT NOT NULL,
  `execution_id` TEXT NOT NULL,
  `event_type` INTEGER NOT NULL,
  `timestamp` DATETIME NOT NULL,
  `schedule_event_id` INT NOT NULL,
  `attributes` BLOB NOT NULL,
  `visible_at` DATETIME NULL,
  PRIMARY KEY(`id`, `instance_id`)
);

CREATE INDEX IF NOT EXISTS `idx_workflows_pending_events_instance_id_execution_id_visible_at_schedule_event_id` ON `workflows_pending_events` (`instance_id`, `execution_id`, `visible_at`, `schedule_event_id`);

CREATE TABLE IF NOT EXISTS `workflows_history` (
  `id` TEXT,
  `sequence_id` INTEGER NOT NULL,
  `instance_id` TEXT NOT NULL,
  `execution_id` TEXT NOT NULL,
  `event_type` INTEGER NOT NULL,
  `timestamp` DATETIME NOT NULL,
  `schedule_event_id` INT NOT NULL,
  `attributes` BLOB NOT NULL,
  `visible_at` DATETIME NULL,
  PRIMARY KEY(`id`, `instance_id`)
);

CREATE INDEX IF NOT EXISTS `idx_workflows_history_instance_sequence_id` ON `workflows_history` (`instance_id`, `execution_id`, `sequence_id`);

CREATE TABLE IF NOT EXISTS `workflows_activities` (
  `id` TEXT PRIMARY KEY,
  `instance_id` TEXT NOT NULL,
  `execution_id` TEXT NOT NULL,
  `event_type` INTEGER NOT NULL,
  `timestamp` DATETIME NOT NULL,
  `schedule_event_id` INT NOT NULL,
  `attributes` BLOB NOT NULL,
  `visible_at` DATETIME NULL,
  `locked_until` DATETIME NULL,
  `worker` TEXT NULL
);

CREATE INDEX IF NOT EXISTS `idx_workflows_activities_id_worker` ON `workflows_activities` (`id`, `worker`);
CREATE INDEX IF NOT EXISTS `idx_workflows_activities_locked_until` ON `workflows_activities` (`locked_until`);
CREATE INDEX IF NOT EXISTS `idx_workflows_activities_instance_id_execution_id_worker` ON `workflows_activities` (`instance_id`, `execution_id`, `worker`);
