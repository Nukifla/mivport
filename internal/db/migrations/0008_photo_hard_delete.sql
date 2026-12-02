-- Removed photos are deleted for good. A deleted photo's id waits here until
-- the API has deleted its files (retried on start).
CREATE TABLE core.photo_purge (
  id         uuid PRIMARY KEY,
  queued_at  timestamptz NOT NULL DEFAULT now()
);
INSERT INTO core.photo_purge (id) SELECT id FROM core.photo WHERE status = 'removed';
DELETE FROM core.photo WHERE status = 'removed';
DROP INDEX core.photo_dedupe_idx;
ALTER TABLE core.photo DROP COLUMN status, DROP COLUMN removed_by;
CREATE UNIQUE INDEX photo_dedupe_idx ON core.photo (place_id, sha256);
