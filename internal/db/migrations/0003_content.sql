-- Reviews, photos and dated observations, plus removal requests.
--
-- Unlike place data (wiki style), these belong to their author: only the
-- author or a moderator may change or remove them. Anyone may ask for one to
-- be removed; a moderator decides. Nothing is ever hard-deleted.

CREATE TABLE core.review (
  id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  place_id    uuid NOT NULL REFERENCES core.place (id),
  user_id     uuid NOT NULL REFERENCES core.app_user (id),
  stars       smallint NOT NULL CHECK (stars BETWEEN 1 AND 5),
  body        text CHECK (length(body) <= 5000),
  visited_on  date,
  status      text NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'removed')),
  removed_by  uuid REFERENCES core.app_user (id),
  created_at  timestamptz NOT NULL DEFAULT now(),
  updated_at  timestamptz NOT NULL DEFAULT now()
);
-- One review per user and place; writing again updates it.
CREATE UNIQUE INDEX review_one_per_user_idx ON core.review (place_id, user_id) WHERE status = 'active';
CREATE INDEX review_place_idx ON core.review (place_id, created_at DESC);

CREATE TABLE core.photo (
  id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  place_id    uuid NOT NULL REFERENCES core.place (id),
  user_id     uuid NOT NULL REFERENCES core.app_user (id),
  license     text NOT NULL CHECK (license IN ('CC-BY-SA-4.0', 'CC-BY-4.0', 'CC0-1.0')),
  caption     text CHECK (length(caption) <= 500),
  taken_at    timestamptz,                -- from EXIF when present
  geom        geometry(Point, 4326),      -- from EXIF GPS when present
  width       integer NOT NULL,           -- of the stored original
  height      integer NOT NULL,
  sha256      bytea NOT NULL,             -- of the uploaded file, to spot duplicates
  status      text NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'removed')),
  removed_by  uuid REFERENCES core.app_user (id),
  created_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX photo_place_idx ON core.photo (place_id, created_at DESC);
CREATE UNIQUE INDEX photo_dedupe_idx ON core.photo (place_id, sha256) WHERE status = 'active';

-- Dated facts reported by sailors: a fuel price, a measured depth, how a
-- night at anchor went. Viewers decide what is too old to trust.
CREATE TABLE core.observation (
  id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  place_id     uuid NOT NULL REFERENCES core.place (id),
  user_id      uuid NOT NULL REFERENCES core.app_user (id),
  type         text NOT NULL CHECK (type IN ('fuel_price', 'depth', 'stay', 'status', 'note')),
  observed_at  timestamptz NOT NULL,
  data         jsonb NOT NULL DEFAULT '{}' CHECK (jsonb_typeof(data) = 'object'),
  body         text CHECK (length(body) <= 2000),
  geom         geometry(Point, 4326),     -- where exactly, e.g. a depth sounding
  status       text NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'removed')),
  removed_by   uuid REFERENCES core.app_user (id),
  created_at   timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX observation_place_idx ON core.observation (place_id, observed_at DESC);

CREATE TABLE core.removal_request (
  id           bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  target_type  text NOT NULL CHECK (target_type IN ('review', 'photo', 'observation')),
  target_id    uuid NOT NULL,
  requested_by uuid NOT NULL REFERENCES core.app_user (id),
  reason       text NOT NULL CHECK (length(reason) BETWEEN 1 AND 1000),
  status       text NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'accepted', 'rejected')),
  decided_by   uuid REFERENCES core.app_user (id),
  decided_at   timestamptz,
  created_at   timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX removal_request_once_idx ON core.removal_request (target_type, target_id, requested_by)
  WHERE status = 'open';
CREATE INDEX removal_request_open_idx ON core.removal_request (created_at) WHERE status = 'open';
