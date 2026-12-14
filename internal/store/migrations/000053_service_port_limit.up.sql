-- A Service holds at most maxServicePorts (16) ports (defaults.md, api.md §3);
-- keep the DB predicate in step with servicePortsProblem. 000049 covers
-- non-empty and 1-65535.
ALTER TABLE services
    ADD CONSTRAINT services_ports_limit CHECK (cardinality(ports) <= 16);
