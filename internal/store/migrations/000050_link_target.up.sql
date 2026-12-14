-- sandboxes.link_target is set once when a Sandbox first becomes a Service
-- Endpoint and never cleared (schema.md, api.md §3). The inbound drop-all
-- chain is rendered from CreateSandbox.link_target or the Agent's
-- SandboxAccessTarget command.
ALTER TABLE sandboxes ADD COLUMN link_target boolean NOT NULL DEFAULT false;
