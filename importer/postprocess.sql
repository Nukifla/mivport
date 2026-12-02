-- Runs after osm2pgsql has filled osm_import.feature.
-- psql variables: data_ts (timestamptz text), regions (text)
\set ON_ERROR_STOP on
SET client_min_messages = warning;

BEGIN;

ALTER TABLE osm_import.feature ADD PRIMARY KEY (osm_type, osm_id);
CREATE INDEX feature_geom_idx ON osm_import.feature USING gist (geom);
CREATE INDEX feature_point_idx ON osm_import.feature USING gist (point);

-- Shore amenities (toilets, shops, ...) are only kept near a harbour-like
-- feature or an anchorage, from OSM or one of our own active places; how near
-- depends on the kind. A place without its own position uses its linked OSM
-- feature's. Bounding-box prefilter on geometry, exact test on geography.
CREATE TEMP TABLE shore_radius (kind text PRIMARY KEY, radius_m integer NOT NULL) ON COMMIT DROP;
INSERT INTO shore_radius VALUES
  ('toilets', 300), ('showers', 300), ('water', 300), ('laundry', 300),
  ('pump_out', 300), ('waste_disposal', 300),
  ('restaurant', 500), ('cafe', 500), ('pub', 500), ('bakery', 500), ('convenience', 500),
  ('supermarket', 2000), ('pharmacy', 1000), ('hardware', 1000), ('bank', 1000),
  ('atm', 1000), ('post_office', 1000), ('customs', 1000),
  ('hospital', 5000);

DO $$
DECLARE bad text;
BEGIN
  SELECT string_agg(DISTINCT f.kind, ', ') INTO bad
  FROM osm_import.feature f
  WHERE f.class = 'shore' AND NOT EXISTS (SELECT 1 FROM shore_radius r WHERE r.kind = f.kind);
  IF bad IS NOT NULL THEN
    RAISE EXCEPTION 'shore kinds without a radius in postprocess.sql: %', bad;
  END IF;
END $$;

CREATE TEMP TABLE shore_anchor ON COMMIT DROP AS
SELECT a.geom FROM osm_import.feature a
WHERE a.class = 'marine'
  AND a.kind IN ('marina', 'harbour', 'harbour_office', 'fuel', 'club',
                 'anchorage', 'mooring')
UNION ALL
SELECT coalesce(p.geom, f.geom) FROM core.place p
LEFT JOIN link.place_osm l ON l.place_id = p.id
LEFT JOIN osm_import.feature f ON f.osm_type = l.osm_type AND f.osm_id = l.osm_id
WHERE p.status = 'active'
  AND p.kind IN ('marina', 'harbour', 'harbour_office', 'fuel', 'club',
                 'anchorage', 'mooring')
  AND coalesce(p.geom, f.geom) IS NOT NULL;
CREATE INDEX ON shore_anchor USING gist (geom);
ANALYZE shore_anchor;

DELETE FROM osm_import.feature s
USING shore_radius r
WHERE s.class = 'shore' AND r.kind = s.kind
  AND NOT EXISTS (
    SELECT 1 FROM shore_anchor a
    WHERE a.geom && ST_Expand(s.point,
            r.radius_m / (111320.0 * greatest(cos(radians(ST_Y(s.point))), 0.01)),
            r.radius_m / 111320.0)
      AND ST_DWithin(a.geom::geography, s.point::geography, r.radius_m)
  )
  -- Linked to one of our active places (it has a review or photo, say):
  -- keep it, or the place would lose its position.
  AND NOT EXISTS (
    SELECT 1 FROM link.place_osm l
    JOIN core.place p ON p.id = l.place_id AND p.status = 'active'
    WHERE l.osm_type = s.osm_type AND l.osm_id = s.osm_id
  );

DO $$
DECLARE bad text;
BEGIN
  SELECT string_agg(DISTINCT f.kind, ', ') INTO bad
  FROM osm_import.feature f
  WHERE NOT EXISTS (SELECT 1 FROM core.kind k WHERE k.name = f.kind);
  IF bad IS NOT NULL THEN
    RAISE EXCEPTION 'importer produced kinds missing from core.kind: %', bad;
  END IF;
END $$;

CREATE INDEX feature_kind_idx ON osm_import.feature (kind);

CREATE TABLE osm_import.meta (
  imported_at    timestamptz NOT NULL,
  data_timestamp timestamptz,
  regions        text NOT NULL,
  shore_radii_m  jsonb NOT NULL,
  feature_count  integer NOT NULL
);
INSERT INTO osm_import.meta
SELECT now(), nullif(:'data_ts', '')::timestamptz, :'regions',
  (SELECT jsonb_object_agg(kind, radius_m) FROM shore_radius), count(*)
FROM osm_import.feature;

-- Swap the fresh import in. The API never sees a half-built schema.
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = 'osm') THEN
    ALTER SCHEMA osm RENAME TO osm_old;
  END IF;
END $$;
ALTER SCHEMA osm_import RENAME TO osm;
DROP SCHEMA IF EXISTS osm_old CASCADE;

-- Re-check every link against the new data.
UPDATE link.place_osm l
SET status = CASE WHEN EXISTS (
      SELECT 1 FROM osm.feature f
      WHERE f.osm_type = l.osm_type AND f.osm_id = l.osm_id)
    THEN 'ok' ELSE 'missing' END,
    checked_at = now();

-- Flag our places that now look duplicated by a new OSM element.
SELECT link.find_candidates() AS open_link_candidates \gset

COMMIT;

ANALYZE osm.feature;
