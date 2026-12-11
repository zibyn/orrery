-- Existing Sandboxes deliberately stay unlimited on upgrade.
ALTER TABLE sandboxes ADD COLUMN disk bigint NOT NULL DEFAULT 0 CHECK (disk >= 0);
