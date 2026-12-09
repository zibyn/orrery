-- #187: the Sandbox's current IPv4 address as the Agent reports it with
-- `running` (schema.md). NULL whenever the Sandbox is not running.

ALTER TABLE sandboxes ADD COLUMN address text;
