-- Recreates the Resource schema the drop removed, empty. The data is not
-- restored: rollback is restoring a backup (db.go).

CREATE TABLE resources (
    id                 uuid PRIMARY KEY,
    owner_id           uuid NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    name               text NOT NULL,
    current_version_id uuid,
    idempotency_key    text,
    deleted_at         timestamptz,
    created_at         timestamptz NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX resources_owner_name
    ON resources (owner_id, name) WHERE deleted_at IS NULL;
CREATE UNIQUE INDEX resources_owner_idempotency
    ON resources (owner_id, idempotency_key)
    WHERE idempotency_key IS NOT NULL AND deleted_at IS NULL;
CREATE INDEX resources_current_version
    ON resources (current_version_id)
    WHERE current_version_id IS NOT NULL;

CREATE TABLE resource_versions (
    id                       uuid PRIMARY KEY,
    resource_id              uuid NOT NULL REFERENCES resources (id) ON DELETE RESTRICT,
    address                  text,
    manifest_key             text,
    size                     bigint NOT NULL DEFAULT 0 CHECK (size >= 0),
    provenance               jsonb NOT NULL,
    state                    text NOT NULL CHECK (state IN ('pending', 'ready', 'failed', 'unavailable')),
    cause                    text,
    idempotency_key          text,
    expires_at               timestamptz,
    created_at               timestamptz NOT NULL DEFAULT now(),
    publish_idempotency_key  text,
    publish_sandbox_id       uuid REFERENCES sandboxes (id) ON DELETE RESTRICT,
    publish_volume_id        uuid REFERENCES volumes (id) ON DELETE RESTRICT
);

CREATE INDEX resource_versions_resource ON resource_versions (resource_id, id);
CREATE UNIQUE INDEX resource_versions_resource_idempotency
    ON resource_versions (resource_id, idempotency_key) WHERE idempotency_key IS NOT NULL;
CREATE UNIQUE INDEX resource_versions_publish_sandbox_idempotency
    ON resource_versions (publish_sandbox_id, publish_idempotency_key)
    WHERE publish_idempotency_key IS NOT NULL AND publish_sandbox_id IS NOT NULL;
CREATE UNIQUE INDEX resource_versions_publish_volume_idempotency
    ON resource_versions (publish_volume_id, publish_idempotency_key)
    WHERE publish_idempotency_key IS NOT NULL AND publish_volume_id IS NOT NULL;
CREATE INDEX resource_versions_pending_sandbox_publish
    ON resource_versions (publish_sandbox_id)
    WHERE state = 'pending' AND publish_sandbox_id IS NOT NULL;
CREATE INDEX resource_versions_pending_volume_publish
    ON resource_versions (publish_volume_id)
    WHERE state = 'pending' AND publish_volume_id IS NOT NULL;

ALTER TABLE resources
    ADD CONSTRAINT resources_current_version
    FOREIGN KEY (current_version_id) REFERENCES resource_versions (id) ON DELETE RESTRICT;

CREATE TABLE resource_version_objects (
    version_id uuid NOT NULL REFERENCES resource_versions (id) ON DELETE RESTRICT,
    sha256     text NOT NULL,
    PRIMARY KEY (version_id, sha256)
);

CREATE TABLE uploads (
    id          uuid PRIMARY KEY,
    resource_id uuid NOT NULL REFERENCES resources (id) ON DELETE RESTRICT,
    address     text NOT NULL,
    manifest    jsonb NOT NULL,
    expires_at  timestamptz NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX uploads_resource_address
    ON uploads (resource_id, address, expires_at);

CREATE TABLE sandbox_resources (
    sandbox_id          uuid NOT NULL REFERENCES sandboxes (id) ON DELETE RESTRICT,
    resource_version_id uuid NOT NULL REFERENCES resource_versions (id) ON DELETE RESTRICT,
    mount               text NOT NULL,
    PRIMARY KEY (sandbox_id, mount)
);

CREATE INDEX sandbox_resources_version ON sandbox_resources (resource_version_id);
