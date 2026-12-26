CREATE TABLE workflows_instances (
  id bigserial NOT NULL PRIMARY KEY,
  instance_id varchar(128) NOT NULL,
  execution_id varchar(128) NOT NULL,
  parent_instance_id varchar(128) NULL,
  parent_execution_id varchar(128) NULL,
  parent_schedule_event_id numeric NULL,
  metadata bytea NULL,
  state int NOT NULL,
  queue varchar(128) DEFAULT '' NOT NULL,
  created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
  completed_at timestamptz NULL,
  locked_until timestamptz NULL,
  sticky_until timestamptz NULL,
  worker varchar(64) NULL
);

CREATE UNIQUE INDEX idx_workflows_instances_instance_id_execution_id on workflows_instances (instance_id, execution_id);
CREATE INDEX idx_workflows_instances_locked_until_completed_at_queue ON workflows_instances (completed_at, locked_until, sticky_until, worker, queue);
CREATE INDEX idx_workflows_instances_parent_instance_id_parent_execution_id ON workflows_instances (parent_instance_id, parent_execution_id);

CREATE TABLE workflows_pending_events (
  id bigserial NOT NULL PRIMARY KEY,
  event_id varchar(128) NOT NULL,
  sequence_id bigserial NOT NULL,
  instance_id varchar(128) NOT NULL,
  execution_id varchar(128) NOT NULL,
  event_type int NOT NULL,
  timestamp timestamptz NOT NULL,
  schedule_event_id bigserial NOT NULL,
  visible_at timestamptz NULL
);

CREATE INDEX idx_workflows_pending_events_inid_exid ON workflows_pending_events (instance_id, execution_id);
CREATE INDEX idx_workflows_pending_events_inid_exid_visible_at_schedule_id ON workflows_pending_events (instance_id, execution_id, visible_at, schedule_event_id);

CREATE TABLE workflows_history (
  id bigserial NOT NULL PRIMARY KEY,
  event_id varchar(128) NOT NULL,
  sequence_id bigserial NOT NULL,
  instance_id varchar(128) NOT NULL,
  execution_id varchar(128) NOT NULL,
  event_type int NOT NULL,
  timestamp timestamptz NOT NULL,
  schedule_event_id bigserial NOT NULL,
  visible_at timestamptz NULL
);

CREATE INDEX idx_workflows_history_instance_id_execution_id ON workflows_history (instance_id, execution_id);
CREATE INDEX idx_workflows_history_instance_id_execution_id_sequence_id ON workflows_history (instance_id, execution_id, sequence_id);

CREATE TABLE workflows_activities (
  id bigserial NOT NULL PRIMARY KEY,
  activity_id varchar(128) NOT NULL,
  instance_id varchar(128) NOT NULL,
  execution_id varchar(128) NOT NULL,
  event_type int NOT NULL,
  queue varchar(128) DEFAULT '' NOT NULL,
  timestamp timestamptz NOT NULL,
  schedule_event_id bigserial NOT NULL,
  visible_at timestamptz NULL,
  locked_until timestamptz NULL,
  worker VARCHAR(64) NULL
);

CREATE UNIQUE INDEX idx_workflows_activities_inid_exid_activity_id_worker ON workflows_activities (instance_id, execution_id, activity_id, worker);
CREATE INDEX idx_workflows_activities_locked_until_queue ON workflows_activities (locked_until, queue);

CREATE TABLE workflows_attributes (
  id BIGSERIAL NOT NULL PRIMARY KEY,
  event_id varchar(128) NOT NULL,
  instance_id varchar(128) NOT NULL,
  execution_id varchar(128) NOT NULL,
  data bytea NOT NULL
);

CREATE UNIQUE INDEX idx_workflows_attributes_instance_id_execution_id_event_id on workflows_attributes (instance_id, execution_id, event_id);
CREATE INDEX idx_workflows_attributes_event_id on workflows_attributes (event_id);
