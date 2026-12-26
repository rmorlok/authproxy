-- Earlier releases wrote these columns with a different SQLite driver
-- (modernc.org/sqlite), which stores Go's time.Time.String() form:
--   2026-12-26 08:57:21.123456 -0600 CST m=+1.234567
-- The driver now in use (mattn/go-sqlite3) reads that form as the zero time, so
-- rewrite it to the form that driver stores:
--   2026-12-26 08:57:21.123456-06:00
-- instr() finds the space after the time of day; the numeric offset follows it.
-- Rows that already use another form do not match and are left alone.

UPDATE `workflows_instances` SET `completed_at` =
  substr(`completed_at`, 1, 10 + instr(substr(`completed_at`, 12), ' '))
  || substr(`completed_at`, 12 + instr(substr(`completed_at`, 12), ' '), 3)
  || ':'
  || substr(`completed_at`, 15 + instr(substr(`completed_at`, 12), ' '), 2)
WHERE `completed_at` GLOB '????-??-?? ??:??:??* [+-][0-9][0-9][0-9][0-9] *';

UPDATE `workflows_instances` SET `locked_until` =
  substr(`locked_until`, 1, 10 + instr(substr(`locked_until`, 12), ' '))
  || substr(`locked_until`, 12 + instr(substr(`locked_until`, 12), ' '), 3)
  || ':'
  || substr(`locked_until`, 15 + instr(substr(`locked_until`, 12), ' '), 2)
WHERE `locked_until` GLOB '????-??-?? ??:??:??* [+-][0-9][0-9][0-9][0-9] *';

UPDATE `workflows_instances` SET `sticky_until` =
  substr(`sticky_until`, 1, 10 + instr(substr(`sticky_until`, 12), ' '))
  || substr(`sticky_until`, 12 + instr(substr(`sticky_until`, 12), ' '), 3)
  || ':'
  || substr(`sticky_until`, 15 + instr(substr(`sticky_until`, 12), ' '), 2)
WHERE `sticky_until` GLOB '????-??-?? ??:??:??* [+-][0-9][0-9][0-9][0-9] *';

UPDATE `workflows_pending_events` SET `timestamp` =
  substr(`timestamp`, 1, 10 + instr(substr(`timestamp`, 12), ' '))
  || substr(`timestamp`, 12 + instr(substr(`timestamp`, 12), ' '), 3)
  || ':'
  || substr(`timestamp`, 15 + instr(substr(`timestamp`, 12), ' '), 2)
WHERE `timestamp` GLOB '????-??-?? ??:??:??* [+-][0-9][0-9][0-9][0-9] *';

UPDATE `workflows_pending_events` SET `visible_at` =
  substr(`visible_at`, 1, 10 + instr(substr(`visible_at`, 12), ' '))
  || substr(`visible_at`, 12 + instr(substr(`visible_at`, 12), ' '), 3)
  || ':'
  || substr(`visible_at`, 15 + instr(substr(`visible_at`, 12), ' '), 2)
WHERE `visible_at` GLOB '????-??-?? ??:??:??* [+-][0-9][0-9][0-9][0-9] *';

UPDATE `workflows_history` SET `timestamp` =
  substr(`timestamp`, 1, 10 + instr(substr(`timestamp`, 12), ' '))
  || substr(`timestamp`, 12 + instr(substr(`timestamp`, 12), ' '), 3)
  || ':'
  || substr(`timestamp`, 15 + instr(substr(`timestamp`, 12), ' '), 2)
WHERE `timestamp` GLOB '????-??-?? ??:??:??* [+-][0-9][0-9][0-9][0-9] *';

UPDATE `workflows_history` SET `visible_at` =
  substr(`visible_at`, 1, 10 + instr(substr(`visible_at`, 12), ' '))
  || substr(`visible_at`, 12 + instr(substr(`visible_at`, 12), ' '), 3)
  || ':'
  || substr(`visible_at`, 15 + instr(substr(`visible_at`, 12), ' '), 2)
WHERE `visible_at` GLOB '????-??-?? ??:??:??* [+-][0-9][0-9][0-9][0-9] *';

UPDATE `workflows_activities` SET `timestamp` =
  substr(`timestamp`, 1, 10 + instr(substr(`timestamp`, 12), ' '))
  || substr(`timestamp`, 12 + instr(substr(`timestamp`, 12), ' '), 3)
  || ':'
  || substr(`timestamp`, 15 + instr(substr(`timestamp`, 12), ' '), 2)
WHERE `timestamp` GLOB '????-??-?? ??:??:??* [+-][0-9][0-9][0-9][0-9] *';

UPDATE `workflows_activities` SET `visible_at` =
  substr(`visible_at`, 1, 10 + instr(substr(`visible_at`, 12), ' '))
  || substr(`visible_at`, 12 + instr(substr(`visible_at`, 12), ' '), 3)
  || ':'
  || substr(`visible_at`, 15 + instr(substr(`visible_at`, 12), ' '), 2)
WHERE `visible_at` GLOB '????-??-?? ??:??:??* [+-][0-9][0-9][0-9][0-9] *';

UPDATE `workflows_activities` SET `locked_until` =
  substr(`locked_until`, 1, 10 + instr(substr(`locked_until`, 12), ' '))
  || substr(`locked_until`, 12 + instr(substr(`locked_until`, 12), ' '), 3)
  || ':'
  || substr(`locked_until`, 15 + instr(substr(`locked_until`, 12), ' '), 2)
WHERE `locked_until` GLOB '????-??-?? ??:??:??* [+-][0-9][0-9][0-9][0-9] *';
