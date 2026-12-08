-- POST /sandboxes/{id}/commit numbers its requests: commit_requested counts
-- them, commit_done is the last one a CommitSandbox result covered, and the
-- API's commit_pending is commit_done < commit_requested (schema.md).
-- commit_idempotency_key is the last keyed request's Idempotency-Key, so its
-- replay does not request another commit.
ALTER TABLE sandboxes
    ADD COLUMN commit_requested bigint NOT NULL DEFAULT 0,
    ADD COLUMN commit_done bigint NOT NULL DEFAULT 0,
    ADD COLUMN commit_idempotency_key text;

-- A stopped or failed Sandbox has no request left to serve: the stop's own
-- commit covers them, and a lost Node's writes are gone (changes_lost). Every
-- path into those states (stop, Runtime death, failure, Node lost) passes
-- here.
CREATE FUNCTION sandbox_commit_follow_state() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.state IN ('stopped', 'failed') THEN
        NEW.commit_done := NEW.commit_requested;
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER sandbox_commit_follow_state
BEFORE UPDATE OF state ON sandboxes
FOR EACH ROW EXECUTE FUNCTION sandbox_commit_follow_state();
