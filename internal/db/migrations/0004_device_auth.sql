-- Device login: a plotter shows a short code, the user approves it on a
-- phone at /device, and the plotter then receives a token.
CREATE TABLE core.device_auth (
  device_hash  bytea PRIMARY KEY,          -- SHA-256 of the device_code (secret, kept by the device)
  user_code    text NOT NULL UNIQUE,       -- short code the user types, e.g. "KQ7T-M2XD"
  client       text NOT NULL,
  user_id      uuid REFERENCES core.app_user (id) ON DELETE CASCADE,  -- set when approved
  created_at   timestamptz NOT NULL DEFAULT now(),
  expires_at   timestamptz NOT NULL
);
