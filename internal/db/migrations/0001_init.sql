-- Initial schema.
--
--   core   our own data (ODbL). Never holds values copied from OSM.
--   link   our places <-> OSM elements.
--   osm    read-only OSM mirror, rebuilt and swapped in by the importer.
--          Only a placeholder is created here so the API works before the
--          first import; the importer owns its real contents.

CREATE EXTENSION IF NOT EXISTS postgis;
CREATE EXTENSION IF NOT EXISTS citext;

CREATE SCHEMA core;
CREATE SCHEMA link;
CREATE SCHEMA IF NOT EXISTS osm;

-- Kinds of place. Shared vocabulary for our data and the OSM import.
CREATE TABLE core.kind (
  name        text PRIMARY KEY CHECK (name ~ '^[a-z][a-z0-9_]*$'),
  grp         text NOT NULL CHECK (grp IN ('harbour', 'anchoring', 'service', 'facility', 'shore', 'other')),
  label       text NOT NULL,
  sort        integer NOT NULL
);

INSERT INTO core.kind (name, grp, label, sort) VALUES
  ('marina',         'harbour',   'Marina',                 10),
  ('harbour',        'harbour',   'Harbour',                20),
  ('guest_berth',    'harbour',   'Guest berth',            30),
  ('anchorage',      'anchoring', 'Anchorage',              40),
  ('mooring',        'anchoring', 'Mooring',                50),
  ('fuel',           'service',   'Fuel',                   60),
  ('harbour_office', 'service',   'Harbour office',         70),
  ('customs',        'service',   'Customs',                80),
  ('pump_out',       'service',   'Pump-out',               90),
  ('waste_disposal', 'service',   'Waste disposal',        100),
  ('slipway',        'service',   'Slipway',               110),
  ('boat_hoist',     'service',   'Boat hoist / crane',    120),
  ('boatyard',       'service',   'Boatyard',              130),
  ('sailmaker',      'service',   'Sailmaker',             140),
  ('chandlery',      'service',   'Chandlery',             150),
  ('boat_shop',      'service',   'Boat shop',             160),
  ('club',           'service',   'Sailing club',          170),
  ('water',          'facility',  'Drinking water',        200),
  ('electricity',    'facility',  'Shore power',           210),
  ('toilets',        'facility',  'Toilets',               220),
  ('showers',        'facility',  'Showers',               230),
  ('laundry',        'facility',  'Laundry',               240),
  ('supermarket',    'shore',     'Supermarket',           300),
  ('convenience',    'shore',     'Convenience store',     310),
  ('bakery',         'shore',     'Bakery',                320),
  ('hardware',       'shore',     'Hardware store',        330),
  ('pharmacy',       'shore',     'Pharmacy',              340),
  ('hospital',       'shore',     'Hospital / clinic',     350),
  ('post_office',    'shore',     'Post office',           360),
  ('bank',           'shore',     'Bank',                  370),
  ('atm',            'shore',     'ATM',                   380),
  ('restaurant',     'shore',     'Restaurant',            390),
  ('cafe',           'shore',     'Café',                  400),
  ('pub',            'shore',     'Pub / bar',             410),
  ('other',          'other',     'Other',                 999);

-- Accounts. Roles grow in rights: contributor < trusted < moderator < admin.
CREATE TABLE core.app_user (
  id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  username      citext NOT NULL UNIQUE CHECK (length(username) BETWEEN 2 AND 40),
  email         citext UNIQUE,
  password_hash text,
  role          text NOT NULL DEFAULT 'contributor'
                CHECK (role IN ('contributor', 'trusted', 'moderator', 'admin')),
  created_at    timestamptz NOT NULL DEFAULT now(),
  blocked_at    timestamptz
);

-- A group of edits made together (one sync, one editing session).
-- The unit of bulk revert.
CREATE TABLE core.changeset (
  id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  user_id     uuid NOT NULL REFERENCES core.app_user (id),
  client      text,            -- which app sent it, e.g. "opencpn-plugin/0.1"
  comment     text,
  created_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX changeset_user_idx ON core.changeset (user_id);

-- Current state of a place. Always equal to its latest revision.
-- geom is NULL when the place is linked to OSM and has no own position.
CREATE TABLE core.place (
  id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  kind        text NOT NULL REFERENCES core.kind (name),
  name        text,
  geom        geometry(Point, 4326),
  parent_id   uuid REFERENCES core.place (id),
  attrs       jsonb NOT NULL DEFAULT '{}' CHECK (jsonb_typeof(attrs) = 'object'),
  status      text NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'deleted')),
  rev         integer NOT NULL,
  created_at  timestamptz NOT NULL DEFAULT now(),
  updated_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX place_geom_idx ON core.place USING gist (geom);
CREATE INDEX place_parent_idx ON core.place (parent_id);
CREATE INDEX place_kind_idx ON core.place (kind);

-- Every version of every place. Never updated or deleted.
-- seq is a global, ever-increasing number: clients sync with "changes since".
CREATE TABLE core.place_revision (
  place_id      uuid NOT NULL REFERENCES core.place (id),
  rev           integer NOT NULL,
  seq           bigint GENERATED ALWAYS AS IDENTITY UNIQUE,
  kind          text NOT NULL REFERENCES core.kind (name),
  name          text,
  geom          geometry(Point, 4326),
  parent_id     uuid,
  attrs         jsonb NOT NULL,
  status        text NOT NULL,
  osm_type      char(1),
  osm_id        bigint,
  changeset_id  bigint NOT NULL REFERENCES core.changeset (id),
  made_at       timestamptz NOT NULL,   -- when the user made the edit (client clock)
  received_at   timestamptz NOT NULL DEFAULT now(),
  reverts_rev   integer,                -- set when this revision restores an older one
  PRIMARY KEY (place_id, rev)
);
CREATE INDEX place_revision_changeset_idx ON core.place_revision (changeset_id);

-- Link between one of our places and one OSM element. One OSM element can
-- back at most one place. status is refreshed by every import.
CREATE TABLE link.place_osm (
  place_id    uuid PRIMARY KEY REFERENCES core.place (id),
  osm_type    char(1) NOT NULL CHECK (osm_type IN ('N', 'W', 'R')),
  osm_id      bigint NOT NULL,
  status      text NOT NULL DEFAULT 'ok' CHECK (status IN ('ok', 'missing')),
  created_at  timestamptz NOT NULL DEFAULT now(),
  checked_at  timestamptz,
  UNIQUE (osm_type, osm_id)
);

-- Placeholder with the importer's table layout (see importer/mivport.lua).
CREATE TABLE osm.feature (
  osm_type  char(1) NOT NULL,
  osm_id    bigint NOT NULL,
  kind      text NOT NULL,
  class     text NOT NULL,
  name      text,
  tags      jsonb NOT NULL,
  geom      geometry(Geometry, 4326) NOT NULL,
  point     geometry(Point, 4326) NOT NULL,
  PRIMARY KEY (osm_type, osm_id)
);
CREATE INDEX feature_point_idx ON osm.feature USING gist (point);

CREATE TABLE osm.meta (
  imported_at    timestamptz NOT NULL,
  data_timestamp timestamptz,
  regions        text NOT NULL,
  shore_radius_m integer NOT NULL,
  feature_count  integer NOT NULL
);
