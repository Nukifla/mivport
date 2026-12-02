#!/bin/sh
# Imports testdata/fixture.osm into a scratch database "mivport_test" and
# compares the result with testdata/expected.txt, then exports it. Needs `just up`.
set -eu
cd "$(dirname "$0")/.."

docker compose exec -T db psql -q -U mivport -d mivport -c "DROP DATABASE IF EXISTS mivport_test" -c "CREATE DATABASE mivport_test"
docker compose run --rm -T -e MIVPORT_DATABASE_URL=postgres://mivport:mivport@db:5432/mivport_test api migrate
# Our own marinas also keep shore amenities: an active one keeps node 3, a
# deleted one must not keep node 11. Linking an active place keeps node 13;
# a deleted place linked to node 11 must not. Our marina 55 m from OSM
# marina n1 and 64 m from OSM harbour n14 is flagged as a possible duplicate
# of both.
docker compose exec -T db psql -q -U mivport -d mivport_test -c "
  INSERT INTO core.place (kind, geom, status, rev) VALUES
    ('marina', ST_SetSRID(ST_MakePoint(11.0, 57.001), 4326), 'active', 1),
    ('marina', ST_SetSRID(ST_MakePoint(12.0, 58.001), 4326), 'deleted', 1),
    ('marina', ST_SetSRID(ST_MakePoint(10.0, 56.0005), 4326), 'active', 1);
  WITH c AS (INSERT INTO core.place (kind, status, rev) VALUES ('cafe', 'active', 1) RETURNING id)
  INSERT INTO link.place_osm (place_id, osm_type, osm_id) SELECT id, 'N', 13 FROM c;
  WITH s AS (INSERT INTO core.place (kind, status, rev) VALUES ('supermarket', 'deleted', 1) RETURNING id)
  INSERT INTO link.place_osm (place_id, osm_type, osm_id) SELECT id, 'N', 11 FROM s;"
docker compose run --rm -T -e PGDATABASE=mivport_test -e INPUT_FILES=/importer/testdata/fixture.osm \
  -e DATA_DIR=/tmp/work -v "$PWD/importer/testdata:/importer/testdata:ro" importer

got=$(docker compose exec -T db psql -At -U mivport -d mivport_test \
  -c "SELECT osm_type, osm_id, kind, class FROM osm.feature ORDER BY 1, 2")
if [ "$got" = "$(cat importer/testdata/expected.txt)" ]; then
  echo "importer test: OK"
else
  echo "importer test: FAILED"
  echo "$got" | diff importer/testdata/expected.txt - || true
  exit 1
fi

got=$(docker compose exec -T db psql -At -U mivport -d mivport_test \
  -c "SELECT string_agg(osm_type || osm_id, ' ' ORDER BY osm_id) FROM link.candidate WHERE status = 'open'")
[ "$got" = "N1 N14" ] || { echo "candidate test: FAILED, got '$got', want 'N1 N14'"; exit 1; }
echo "candidate test: OK"

# Export the fixture database and check the GeoPackage has every feature.
out=$(mktemp -d)
trap 'rm -rf "$out"' EXIT
docker compose run --rm -T -e PGDATABASE=mivport_test -v "$out:/exports" exporter >/dev/null
n=$(docker compose run --rm -T --entrypoint sh -v "$out:/x" exporter -c \
  'ogrinfo -q -ro /x/all.gpkg -sql "SELECT count(*) AS n FROM places" | grep -o "n (Integer) = [0-9]*" | grep -o "[0-9]*$"')
want=$(($(wc -l < importer/testdata/expected.txt) + 2)) # plus the active core marinas
for f in manifest.json all.pmtiles all.search.jsonl.gz dump/places.jsonl.gz LICENSE.txt; do
  [ -s "$out/$f" ] || { echo "export test: FAILED, missing $f"; exit 1; }
done
grep -q '"path": "all.search.jsonl.gz"' "$out/manifest.json" || { echo "export test: FAILED, search file not in manifest"; exit 1; }
s=$(gzip -dc "$out/all.search.jsonl.gz" | wc -l)
[ "$s" = "$want" ] || { echo "export test: FAILED, search file has $s places"; exit 1; }
gzip -dc "$out/all.search.jsonl.gz" | head -1 | grep -q '"lat":' || { echo "export test: FAILED, search line has no position"; exit 1; }
# The grid holds every place of "all" exactly once, each cell with its bbox.
g=$(cat "$out"/grid/*.geojsonl.gz | gzip -dc | wc -l)
a=$(gzip -dc "$out/all.geojsonl.gz" | wc -l)
[ "$g" = "$a" ] || { echo "export test: FAILED, grid has $g places, all has $a"; exit 1; }
grep -q '"path": "grid/10_56.geojsonl.gz", .*"bbox": \[10, 56, 12, 58\]' "$out/manifest.json" || { echo "export test: FAILED, grid cell 10_56 not in manifest"; exit 1; }
grep -q '"grid_deg": 2,' "$out/manifest.json" || { echo "export test: FAILED, no grid_deg in manifest"; exit 1; }
# OSM tags read into attr keys: in the full export, not in the slim search file.
n1=$(gzip -dc "$out/all.geojsonl.gz" | grep '"osm_id": 1,' | grep '"osm_type": "node"')
echo "$n1" | grep -q '"osm_attrs": {"website": "https://marina.example/"}' || { echo "export test: FAILED, osm_attrs of n1: $n1"; exit 1; }
! gzip -dc "$out/all.search.jsonl.gz" | grep -q osm_attrs || { echo "export test: FAILED, osm_attrs in search file"; exit 1; }
if [ "$n" = "$want" ]; then
  echo "export test: OK"
else
  echo "export test: FAILED, gpkg has $n places, want $want"
  exit 1
fi
