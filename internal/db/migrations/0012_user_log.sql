-- Who changed a user's role or blocked/unblocked them, and when.
-- by_user NULL means the server command line (mivport set-role).
CREATE TABLE core.user_log (
  id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  user_id     uuid NOT NULL REFERENCES core.app_user (id),
  action      text NOT NULL CHECK (action IN ('role', 'block', 'unblock')),
  old_role    text,
  new_role    text,
  by_user     uuid REFERENCES core.app_user (id),
  reason      text CHECK (length(reason) <= 1000),
  created_at  timestamptz NOT NULL DEFAULT now(),
  CHECK ((action = 'role') = (new_role IS NOT NULL))
);
CREATE INDEX user_log_user_idx ON core.user_log (user_id, id);
