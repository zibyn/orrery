-- The Link target sweeps run every few seconds over the whole sandboxes
-- table, which is never physically deleted. These partial indexes keep the
-- MarkSandboxLinkTargets scan limited to not-yet-marked rows and the
-- ListSandboxAccessTargets scan to Access Edge endpoints (schema.md,
-- api.md §3).
CREATE INDEX sandboxes_link_target ON sandboxes (id) WHERE link_target;
CREATE INDEX sandboxes_not_link_target ON sandboxes (id) WHERE NOT link_target;
