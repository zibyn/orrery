-- M3 ticket #76: Sandbox Tokens are stored encrypted, like Secrets (the network model,
-- schema.md). A rename keeps rows created before this ticket.
ALTER TABLE sandboxes RENAME COLUMN token_hash TO token_ct;
ALTER TABLE sandboxes ADD COLUMN token_key_id text;
