-- M5 ticket #94: a deleted Node stays as a tombstone (schema.md).
ALTER TABLE nodes ADD COLUMN deleted_at timestamptz;
