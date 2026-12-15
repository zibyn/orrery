-- Restore the Snapshot names and drop the Template description metadata.

ALTER TABLE templates
    RENAME CONSTRAINT templates_pkey TO snapshots_pkey;
ALTER TABLE templates
    RENAME CONSTRAINT templates_owner_id_fkey TO snapshots_owner_id_fkey;
ALTER TABLE templates
    RENAME CONSTRAINT templates_current_version_id_fkey TO snapshots_current_version_id_fkey;

ALTER TABLE template_versions
    RENAME CONSTRAINT template_versions_pkey TO snapshot_versions_pkey;
ALTER TABLE template_versions
    RENAME CONSTRAINT template_versions_digest_check TO snapshot_versions_digest_check;
ALTER TABLE template_versions
    RENAME CONSTRAINT template_versions_source_check TO snapshot_versions_source_check;
ALTER TABLE template_versions
    RENAME CONSTRAINT template_versions_state_check TO snapshot_versions_state_check;
ALTER TABLE template_versions
    RENAME CONSTRAINT template_versions_build_sandbox TO snapshot_versions_build_sandbox;
ALTER TABLE template_versions
    RENAME CONSTRAINT template_versions_build_exec TO snapshot_versions_build_exec;
ALTER TABLE template_versions
    RENAME CONSTRAINT template_versions_template_id_fkey TO snapshot_versions_snapshot_id_fkey;

ALTER INDEX templates_owner_name RENAME TO snapshots_owner_name;
ALTER INDEX templates_owner_idempotency RENAME TO snapshots_owner_idempotency;
ALTER INDEX templates_current_version RENAME TO snapshots_current_version;
ALTER INDEX template_versions_template_id RENAME TO snapshot_versions_snapshot;
ALTER INDEX template_versions_idempotency RENAME TO snapshot_versions_idempotency;
ALTER INDEX template_versions_build RENAME TO snapshot_versions_build;
ALTER INDEX template_versions_build_exec RENAME TO snapshot_versions_build_exec;

ALTER TABLE sandboxes RENAME COLUMN template_digest TO snapshot_digest;
ALTER TABLE template_versions RENAME COLUMN template_id TO snapshot_id;
ALTER TABLE template_versions RENAME TO snapshot_versions;
ALTER TABLE templates RENAME TO snapshots;

ALTER TABLE snapshots DROP COLUMN description;
