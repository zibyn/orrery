-- Rename the Snapshot domain to Template (schema.md). Rows and references are
-- preserved; existing Templates get an empty description.

ALTER TABLE snapshots RENAME TO templates;
ALTER TABLE snapshot_versions RENAME TO template_versions;
ALTER TABLE template_versions RENAME COLUMN snapshot_id TO template_id;
ALTER TABLE sandboxes RENAME COLUMN snapshot_digest TO template_digest;

ALTER TABLE templates ADD COLUMN description text NOT NULL DEFAULT '';

ALTER TABLE templates
    RENAME CONSTRAINT snapshots_pkey TO templates_pkey;
ALTER TABLE templates
    RENAME CONSTRAINT snapshots_owner_id_fkey TO templates_owner_id_fkey;
ALTER TABLE templates
    RENAME CONSTRAINT snapshots_current_version_id_fkey TO templates_current_version_id_fkey;

ALTER TABLE template_versions
    RENAME CONSTRAINT snapshot_versions_pkey TO template_versions_pkey;
ALTER TABLE template_versions
    RENAME CONSTRAINT snapshot_versions_digest_check TO template_versions_digest_check;
ALTER TABLE template_versions
    RENAME CONSTRAINT snapshot_versions_source_check TO template_versions_source_check;
ALTER TABLE template_versions
    RENAME CONSTRAINT snapshot_versions_state_check TO template_versions_state_check;
ALTER TABLE template_versions
    RENAME CONSTRAINT snapshot_versions_build_sandbox TO template_versions_build_sandbox;
ALTER TABLE template_versions
    RENAME CONSTRAINT snapshot_versions_build_exec TO template_versions_build_exec;
ALTER TABLE template_versions
    RENAME CONSTRAINT snapshot_versions_snapshot_id_fkey TO template_versions_template_id_fkey;

ALTER INDEX snapshots_owner_name RENAME TO templates_owner_name;
ALTER INDEX snapshots_owner_idempotency RENAME TO templates_owner_idempotency;
ALTER INDEX snapshots_current_version RENAME TO templates_current_version;
ALTER INDEX snapshot_versions_snapshot RENAME TO template_versions_template_id;
ALTER INDEX snapshot_versions_idempotency RENAME TO template_versions_idempotency;
ALTER INDEX snapshot_versions_build RENAME TO template_versions_build;
ALTER INDEX snapshot_versions_build_exec RENAME TO template_versions_build_exec;
