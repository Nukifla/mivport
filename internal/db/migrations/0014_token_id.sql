-- A public id per token, so a user can list and revoke their tokens
-- (API keys for other apps) without ever seeing the secret again.
-- API keys never expire: expires_at is NULL.
ALTER TABLE core.token ADD COLUMN id bigint GENERATED ALWAYS AS IDENTITY UNIQUE;
ALTER TABLE core.token ALTER COLUMN expires_at DROP NOT NULL;
