-- Dated observations are dropped: a place's description and reviews cover it.
DELETE FROM core.removal_request WHERE target_type = 'observation';
ALTER TABLE core.removal_request DROP CONSTRAINT removal_request_target_type_check;
ALTER TABLE core.removal_request ADD CONSTRAINT removal_request_target_type_check
  CHECK (target_type IN ('review', 'photo'));
DROP TABLE core.observation;
