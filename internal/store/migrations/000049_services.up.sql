-- Sandbox Service (api.md §3, schema.md): a stable owner-scoped name and
-- port set, its explicit Endpoint members and the consumer Bindings that
-- authorise them. A Service owns no Sandbox and stores no image, resources,
-- lifecycle or logs.

CREATE TABLE services (
    id                uuid PRIMARY KEY,
    owner_id          uuid NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    name              text NOT NULL
                      CHECK (name ~ '^[a-z0-9]([-a-z0-9]*[a-z0-9])?$' AND char_length(name) <= 63),
    ports             integer[] NOT NULL
                      CHECK (cardinality(ports) > 0 AND 0 < ALL (ports) AND 65535 >= ALL (ports)),
    allowed_consumers uuid[] NOT NULL DEFAULT '{}',
    idempotency_key   text,
    created_at        timestamptz NOT NULL DEFAULT now(),
    updated_at        timestamptz NOT NULL DEFAULT now(),
    deleted_at        timestamptz
);

CREATE UNIQUE INDEX services_owner_name ON services (owner_id, name) WHERE deleted_at IS NULL;
CREATE UNIQUE INDEX services_owner_idempotency ON services (owner_id, idempotency_key)
    WHERE idempotency_key IS NOT NULL AND deleted_at IS NULL;
CREATE INDEX services_owner_live ON services (owner_id, id) WHERE deleted_at IS NULL;

-- ready defaults to false; only a ready Endpoint enters DNS and the Access
-- Edge. Service and Endpoint share an owner, checked by the API.
CREATE TABLE service_endpoints (
    service_id uuid NOT NULL REFERENCES services (id) ON DELETE RESTRICT,
    sandbox_id uuid NOT NULL REFERENCES sandboxes (id) ON DELETE RESTRICT,
    ready      boolean NOT NULL DEFAULT false,
    PRIMARY KEY (service_id, sandbox_id)
);
CREATE INDEX service_endpoints_sandbox ON service_endpoints (sandbox_id);

-- A Binding stores no ports: Service.ports is the whole authorisation. The
-- consumer and the Service share an owner, checked by the API.
CREATE TABLE sandbox_bindings (
    sandbox_id uuid NOT NULL REFERENCES sandboxes (id) ON DELETE RESTRICT,
    service_id uuid NOT NULL REFERENCES services (id) ON DELETE RESTRICT,
    PRIMARY KEY (sandbox_id, service_id)
);
CREATE INDEX sandbox_bindings_service ON sandbox_bindings (service_id);

-- Deleting a Sandbox is a soft delete (DeleteSandbox writes deleted_at and
-- state=deleting), so an ON DELETE RESTRICT foreign key never fires. Remove
-- the Endpoint and Binding rows in the same statement that starts the
-- deletion; the Service row itself is not touched (api.md §3).
CREATE FUNCTION sandbox_service_cascade() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    DELETE FROM service_endpoints WHERE sandbox_id = NEW.id;
    DELETE FROM sandbox_bindings WHERE sandbox_id = NEW.id;
    RETURN NULL;
END;
$$;

CREATE TRIGGER sandboxes_service_cascade
AFTER UPDATE OF state, deleted_at ON sandboxes
FOR EACH ROW WHEN (NEW.deleted_at IS NOT NULL AND OLD.deleted_at IS NULL)
EXECUTE FUNCTION sandbox_service_cascade();
