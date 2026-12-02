-- Moderators acting on a removal themselves need not give a reason.
ALTER TABLE core.removal_request ALTER COLUMN reason DROP NOT NULL;
