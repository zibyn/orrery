-- User-facing raw Link is removed (api.md §3): access is authorized by
-- Service Bindings and compiled into the internal Access Edge. No data is
-- backfilled.
ALTER TABLE sandboxes DROP COLUMN links_from, DROP COLUMN links_ports;
