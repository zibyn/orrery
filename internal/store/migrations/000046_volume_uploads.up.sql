-- Volume uploads (#ticket "卷 API 上传与 CLI"): a User composes a new head
-- Generation for a Volume without a Sandbox. The session stores the requested
-- entries and deletes; commit merges them onto base_generation_id and writes
-- the resulting kind=tree Generation.

CREATE TABLE volume_uploads (
    id                 uuid PRIMARY KEY,
    owner_id           uuid NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    volume_id          uuid NOT NULL REFERENCES volumes (id) ON DELETE CASCADE,
    base_generation_id uuid,
    address            text NOT NULL,
    manifest           jsonb NOT NULL,
    expires_at         timestamptz NOT NULL,
    created_at         timestamptz NOT NULL DEFAULT now()
);

-- A repeated manifest resumes the same session until it expires.
CREATE INDEX volume_uploads_volume_address
    ON volume_uploads (volume_id, address, expires_at);
