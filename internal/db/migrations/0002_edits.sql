-- Accounts, tokens and the editing machinery.

-- Opaque bearer tokens. Only a SHA-256 of the token is stored.
CREATE TABLE core.token (
  hash        bytea PRIMARY KEY,
  user_id     uuid NOT NULL REFERENCES core.app_user (id) ON DELETE CASCADE,
  client      text NOT NULL,          -- e.g. "opencpn-plugin", shown in the user's token list
  created_at  timestamptz NOT NULL DEFAULT now(),
  last_used   timestamptz,
  expires_at  timestamptz NOT NULL
);
CREATE INDEX token_user_idx ON core.token (user_id);

-- Who created a place (for "you may delete your own").
ALTER TABLE core.place ADD COLUMN created_by uuid REFERENCES core.app_user (id);

-- When each field was last changed, by the client clock of the edit that
-- set it. Keys: kind, name, geom, parent_id, osm, status, attrs.<key>.
-- Used to pick the newest edit when two offline edits touch the same field.
ALTER TABLE core.place ADD COLUMN field_made_at jsonb NOT NULL DEFAULT '{}';

-- Which fields a revision changed (same keys as field_made_at).
ALTER TABLE core.place_revision ADD COLUMN changed text[] NOT NULL DEFAULT '{}';
-- Transaction that wrote the revision. The change feed only hands out
-- revisions older than every still-running transaction, so a client never
-- skips a revision whose seq was taken earlier but committed later.
ALTER TABLE core.place_revision ADD COLUMN txid xid8 NOT NULL DEFAULT pg_current_xact_id();

-- Every edit a client sent, by its client-chosen id, with the answer we gave.
-- A client that resends a batch (dropped connection) gets the same answers
-- and nothing is applied twice. Also the basis for rate limits.
CREATE TABLE core.edit_log (
  edit_id       uuid PRIMARY KEY,
  user_id       uuid NOT NULL REFERENCES core.app_user (id),
  changeset_id  bigint NOT NULL REFERENCES core.changeset (id),
  place_id      uuid,
  op            text NOT NULL,
  result        jsonb NOT NULL,
  created_at    timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX edit_log_user_time_idx ON core.edit_log (user_id, created_at);

-- A field two edits disagreed on. The edit with the newest made_at won;
-- both values are kept so a human can check.
CREATE TABLE core.edit_conflict (
  id                bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  place_id          uuid NOT NULL REFERENCES core.place (id),
  field             text NOT NULL,
  incoming_value    jsonb,
  incoming_made_at  timestamptz NOT NULL,
  incoming_won      boolean NOT NULL,
  current_value     jsonb,
  current_made_at   timestamptz,
  changeset_id      bigint NOT NULL REFERENCES core.changeset (id),  -- of the incoming edit
  created_at        timestamptz NOT NULL DEFAULT now(),
  resolved_at       timestamptz,
  resolved_by       uuid REFERENCES core.app_user (id)
);
CREATE INDEX edit_conflict_open_idx ON core.edit_conflict (place_id) WHERE resolved_at IS NULL;
