-- Volume modes (#ticket "卷的只读模式与多读者挂载"): a Volume is read-write
-- (the single holder writes it) or read-only (any number of Sandboxes mount
-- its pinned head read-only). The mode is fixed at creation.

ALTER TABLE volumes
    ADD COLUMN mode text NOT NULL DEFAULT 'rw' CHECK (mode IN ('rw', 'ro'));

-- sandbox_volumes copies the Volume's mode and pins the head Generation the
-- mount reads: set at creation and again at every start, so a running mount
-- does not follow later uploads.
ALTER TABLE sandbox_volumes
    ADD COLUMN mode text NOT NULL DEFAULT 'rw' CHECK (mode IN ('rw', 'ro')),
    ADD COLUMN generation_id uuid REFERENCES generations (id) ON DELETE RESTRICT;

-- Existing rows keep what they mount now; a stopped Sandbox re-pins at its
-- next start, so only a held row needs the pin.
UPDATE sandbox_volumes sv
SET mode = v.mode,
    generation_id = CASE WHEN sv.held THEN v.head_generation_id END
FROM volumes v
WHERE v.id = sv.volume_id;

-- Read-only mounts never hold: any number may mount one Volume. Read-write
-- rows keep the single-holder rule (the partial unique index). A stopped,
-- failed or deleted Sandbox also forgets its pin, so the Generation can be
-- collected; a commit_failed Sandbox keeps both, as before.
CREATE OR REPLACE FUNCTION sandbox_volumes_follow_state() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.state IN ('pending', 'provisioning', 'ready', 'stopping') THEN
        UPDATE sandbox_volumes SET held = true
        WHERE sandbox_id = NEW.id AND NOT held AND mode = 'rw';
    ELSIF NEW.state = 'deleting' THEN
        -- The Sandbox is going away; its pins must not keep Generations alive
        -- (the read-write hold stays until the deletion finishes).
        UPDATE sandbox_volumes SET generation_id = NULL
        WHERE sandbox_id = NEW.id AND generation_id IS NOT NULL;
    ELSIF NEW.state = 'failed' AND NEW.cause IS NOT DISTINCT FROM 'commit_failed' THEN
        NULL;
    ELSIF NEW.state IN ('stopped', 'failed', 'deleted') THEN
        UPDATE sandbox_volumes SET held = false, generation_id = NULL
        WHERE sandbox_id = NEW.id AND (held OR generation_id IS NOT NULL);
    END IF;
    RETURN NULL;
END;
$$;
