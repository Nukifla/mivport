-- Anyone can ask for one of our places to be removed, like a review or photo.
ALTER TABLE core.removal_request DROP CONSTRAINT removal_request_target_type_check;
ALTER TABLE core.removal_request ADD CONSTRAINT removal_request_target_type_check
  CHECK (target_type IN ('review', 'photo', 'place'));
