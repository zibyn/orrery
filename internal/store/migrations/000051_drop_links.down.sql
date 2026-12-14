ALTER TABLE sandboxes
    ADD COLUMN links_from uuid[] NOT NULL DEFAULT '{}',
    ADD COLUMN links_ports integer[] NOT NULL DEFAULT '{}';
