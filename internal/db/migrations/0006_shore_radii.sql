-- The shore radius is now set per kind (importer/postprocess.sql).
ALTER TABLE osm.meta DROP COLUMN shore_radius_m;
ALTER TABLE osm.meta ADD COLUMN shore_radii_m jsonb;
