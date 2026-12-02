-- Possible duplicates: one of our places with no OSM link, and an OSM
-- element nobody has linked yet, close together and of a matching kind.
-- Typical case: a user added a marina that was missing from OSM, and later
-- someone mapped it in OSM too. Each import fills this table
-- (link.find_candidates, called from importer/postprocess.sql); a person
-- links or dismisses each pair through the API. Dismissed pairs stay so
-- they are not proposed again.
CREATE TABLE link.candidate (
  id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  place_id    uuid NOT NULL REFERENCES core.place (id),
  osm_type    char(1) NOT NULL CHECK (osm_type IN ('N', 'W', 'R')),
  osm_id      bigint NOT NULL,
  distance_m  real NOT NULL,
  status      text NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'linked', 'dismissed')),
  created_at  timestamptz NOT NULL DEFAULT now(),
  decided_by  uuid REFERENCES core.app_user (id),
  decided_at  timestamptz,
  UNIQUE (place_id, osm_type, osm_id)
);
CREATE INDEX candidate_open_idx ON link.candidate (created_at) WHERE status = 'open';

-- How close an OSM element must be (to its area, not its centre) to count
-- as the same place. Kinds in the 'harbour' group match each other
-- (a marina we added may be mapped as a harbour in OSM); other kinds only
-- match themselves.
CREATE FUNCTION link.match_radius_m(kind text, grp text) RETURNS integer
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE AS $$
  SELECT CASE
    WHEN grp IN ('harbour', 'anchoring') THEN 300
    WHEN grp = 'shore' THEN 50
    ELSE 100 END
$$;

-- Drops open candidates that no longer apply, then adds new ones.
-- Returns the number of open candidates. plpgsql so that the importer's
-- schema swap (osm_import -> osm) is picked up at call time.
CREATE FUNCTION link.find_candidates() RETURNS integer
LANGUAGE plpgsql AS $$
DECLARE n integer;
BEGIN
  DELETE FROM link.candidate c
  WHERE c.status = 'open' AND (
    NOT EXISTS (SELECT 1 FROM core.place p WHERE p.id = c.place_id AND p.status = 'active' AND p.geom IS NOT NULL)
    OR EXISTS (SELECT 1 FROM link.place_osm l WHERE l.place_id = c.place_id)
    OR EXISTS (SELECT 1 FROM link.place_osm l WHERE l.osm_type = c.osm_type AND l.osm_id = c.osm_id)
    OR NOT EXISTS (SELECT 1 FROM osm.feature f WHERE f.osm_type = c.osm_type AND f.osm_id = c.osm_id));

  INSERT INTO link.candidate (place_id, osm_type, osm_id, distance_m)
  SELECT p.id, f.osm_type, f.osm_id, ST_Distance(f.geom::geography, p.geom::geography)
  FROM core.place p
  JOIN core.kind pk ON pk.name = p.kind
  CROSS JOIN LATERAL (SELECT link.match_radius_m(p.kind, pk.grp) AS r) m
  JOIN osm.feature f
    ON f.geom && ST_Expand(p.geom,
         m.r / (111320.0 * greatest(cos(radians(ST_Y(p.geom))), 0.01)), m.r / 111320.0)
   AND ST_DWithin(f.geom::geography, p.geom::geography, m.r)
  JOIN core.kind fk ON fk.name = f.kind
  WHERE p.status = 'active' AND p.geom IS NOT NULL
    AND (f.kind = p.kind OR (pk.grp = 'harbour' AND fk.grp = 'harbour'))
    AND NOT EXISTS (SELECT 1 FROM link.place_osm l WHERE l.place_id = p.id)
    AND NOT EXISTS (SELECT 1 FROM link.place_osm l WHERE l.osm_type = f.osm_type AND l.osm_id = f.osm_id)
  ON CONFLICT (place_id, osm_type, osm_id) DO NOTHING;

  SELECT count(*) INTO n FROM link.candidate WHERE status = 'open';
  RETURN n;
END $$;
