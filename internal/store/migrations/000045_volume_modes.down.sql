DROP TRIGGER sandboxes_volume_hold ON sandboxes;
DROP FUNCTION sandbox_volumes_follow_state();

-- The pre-modes trigger (migration 000036).
CREATE FUNCTION sandbox_volumes_follow_state() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.state IN ('pending', 'provisioning', 'ready', 'stopping') THEN
        UPDATE sandbox_volumes SET held = true WHERE sandbox_id = NEW.id AND NOT held;
    ELSIF NEW.state = 'failed' AND NEW.cause IS NOT DISTINCT FROM 'commit_failed' THEN
        NULL;
    ELSIF NEW.state IN ('stopped', 'failed', 'deleted') THEN
        UPDATE sandbox_volumes SET held = false WHERE sandbox_id = NEW.id AND held;
    END IF;
    RETURN NULL;
END;
$$;

CREATE TRIGGER sandboxes_volume_hold
AFTER UPDATE OF state ON sandboxes
FOR EACH ROW WHEN (OLD.state IS DISTINCT FROM NEW.state)
EXECUTE FUNCTION sandbox_volumes_follow_state();

ALTER TABLE sandbox_volumes
    DROP COLUMN generation_id,
    DROP COLUMN mode;

ALTER TABLE volumes DROP COLUMN mode;
