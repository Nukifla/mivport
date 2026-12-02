#!/bin/sh
# Builds offline exports and full dumps into $EXPORT_DIR, then swaps them in.
#
#   <region>.geojsonl.gz   merged places (ours + OSM), one GeoJSON Feature per line;
#                          osm_tags = the raw OSM tags, osm_attrs = the same read
#                          into our attr keys (link.osm_attrs)
#   <region>.gpkg          the same as a GeoPackage (layer "places")
#   <region>.pmtiles       vector tiles for drawing (layer "places", z4-14,
#                          id/kind/name/source only; details are in the .gpkg)
#   <region>.search.jsonl.gz  for search indexes: one {id, name, kind, lon,
#                          lat, source} per line, same places as the .gpkg
#   grid/<x>_<y>.geojsonl.gz  "all" cut into GRID_DEG x GRID_DEG degree cells
#                          (x, y = the cell's south-west corner; only cells
#                          with places), so a client downloads just the cells
#                          its area touches; the manifest gives each a bbox
#   dump/*.jsonl.gz        all of our own data (ODbL), no OSM data
#   manifest.json          file list, sizes, sha256, and the change-feed seq the
#                          exports include: clients then sync with
#                          GET /v1/changes?since=<core_seq>
#
# All queries run in one REPEATABLE READ transaction, so every file shows
# the database at the same moment.
set -eu

HERE=$(cd "$(dirname "$0")" && pwd)
EXPORT_DIR=${EXPORT_DIR:-/exports}
REGIONS_FILE=${REGIONS_FILE:-$HERE/regions.txt}
GRID_DEG=${GRID_DEG:-2}
case $GRID_DEG in ''|*[!0-9]*|0) echo "GRID_DEG must be a positive integer" >&2; exit 1 ;; esac
log() { echo "[export $(date -u +%H:%M:%S)] $*"; }

work="$EXPORT_DIR/.build-$$"
rm -rf "$work"
mkdir -p "$work/dump" "$work/grid"
trap 'rm -rf "$work"' EXIT

# One GeoJSON Feature per place, flat properties (GeoPackage friendly).
feature_sql() { # $1 = extra WHERE on point column "pt", $2 = text prefix per line
  cat <<SQL
SELECT ${2:-}jsonb_build_object('type', 'Feature',
  'geometry', ST_AsGeoJSON(pt, 7)::jsonb,
  'properties', jsonb_strip_nulls(props))::text
FROM (
  SELECT coalesce(p.geom, o.point) AS pt, k.sort, jsonb_build_object(
    'id', p.id, 'kind', p.kind, 'name', coalesce(p.name, o.name), 'source', 'core',
    'name_source', CASE WHEN p.name IS NOT NULL THEN 'core' WHEN o.name IS NOT NULL THEN 'osm' END,
    'geom_source', CASE WHEN p.geom IS NOT NULL THEN 'core' ELSE 'osm' END,
    'parent_id', p.parent_id, 'rev', p.rev, 'updated_at', p.updated_at,
    'attrs', CASE WHEN p.attrs = '{}' THEN NULL ELSE p.attrs END,
    'attrs_set_at', (SELECT jsonb_object_agg(substr(f.key, 7), f.value) FROM jsonb_each(p.field_made_at) f WHERE f.key IN ('attrs.diesel_price', 'attrs.petrol_price') AND p.attrs ? substr(f.key, 7)), -- as in internal/api/query.go
    'osm_type', CASE l.osm_type WHEN 'N' THEN 'node' WHEN 'W' THEN 'way' ELSE 'relation' END, 'osm_id', l.osm_id, 'osm_tags', o.tags,
    'osm_attrs', link.osm_attrs(p.kind, o.tags)) AS props -- as properties.osm.attrs in the API
  FROM core.place p
  JOIN core.kind k ON k.name = p.kind
  LEFT JOIN link.place_osm l ON l.place_id = p.id
  LEFT JOIN osm.feature o ON o.osm_type = l.osm_type AND o.osm_id = l.osm_id
  WHERE p.status = 'active'
  UNION ALL
  SELECT o.point, k.sort, jsonb_build_object(
    'id', 'osm:' || lower(o.osm_type) || o.osm_id, 'kind', o.kind, 'name', o.name, 'source', 'osm',
    'name_source', CASE WHEN o.name IS NOT NULL THEN 'osm' END, 'geom_source', 'osm',
    'osm_type', CASE o.osm_type WHEN 'N' THEN 'node' WHEN 'W' THEN 'way' ELSE 'relation' END, 'osm_id', o.osm_id, 'osm_tags', o.tags,
    'osm_attrs', link.osm_attrs(o.kind, o.tags))
  FROM osm.feature o
  JOIN core.kind k ON k.name = o.kind
  WHERE NOT EXISTS (SELECT 1 FROM link.place_osm x WHERE x.osm_type = o.osm_type AND x.osm_id = o.osm_id)
) f
WHERE pt IS NOT NULL $1
ORDER BY sort;
SQL
}

# One slim line per place for search indexes, the same places as
# feature_sql. The change feed's "search" field has the same shape.
search_sql() { # $1 = extra WHERE on point column "pt"
  cat <<SQL
SELECT jsonb_strip_nulls(jsonb_build_object('id', id, 'name', name, 'kind', kind,
  'lon', round(ST_X(pt)::numeric, 7), 'lat', round(ST_Y(pt)::numeric, 7), 'source', source))::text
FROM (
  SELECT p.id::text AS id, coalesce(p.name, o.name) AS name, p.kind, 'core' AS source,
    coalesce(p.geom, o.point) AS pt, k.sort
  FROM core.place p
  JOIN core.kind k ON k.name = p.kind
  LEFT JOIN link.place_osm l ON l.place_id = p.id
  LEFT JOIN osm.feature o ON o.osm_type = l.osm_type AND o.osm_id = l.osm_id
  WHERE p.status = 'active'
  UNION ALL
  SELECT 'osm:' || lower(o.osm_type) || o.osm_id, o.name, o.kind, 'osm', o.point, k.sort
  FROM osm.feature o
  JOIN core.kind k ON k.name = o.kind
  WHERE NOT EXISTS (SELECT 1 FROM link.place_osm x WHERE x.osm_type = o.osm_type AND x.osm_id = o.osm_id)
) f
WHERE pt IS NOT NULL $1
ORDER BY sort;
SQL
}

{
  echo "BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY;"
  echo "\\o $work/core_seq"
  echo "SELECT coalesce(max(seq), 0) FROM core.place_revision WHERE txid < pg_snapshot_xmin(pg_current_snapshot());"
  echo "\\o $work/osm_meta"
  echo "SELECT jsonb_build_object('imported_at', imported_at, 'data_timestamp', data_timestamp, 'regions', regions) FROM osm.meta;"
  # "all", each line prefixed with its grid cell and a tab (split below).
  echo "\\o $work/all.keyed"
  feature_sql "" "floor(ST_X(pt) / $GRID_DEG)::int * $GRID_DEG || '_' || floor(ST_Y(pt) / $GRID_DEG)::int * $GRID_DEG || E'\\t' || "
  echo "\\o $work/all.search.jsonl"
  search_sql ""
  grep -v '^#' "$REGIONS_FILE" | while read -r name x1 y1 x2 y2; do
    [ -n "$name" ] || continue
    box="AND pt && ST_MakeEnvelope($x1, $y1, $x2, $y2, 4326)"
    echo "\\o $work/$name.geojsonl"
    feature_sql "$box"
    echo "\\o $work/$name.search.jsonl"
    search_sql "$box"
  done
  # Full dumps of our own data. No emails, no password hashes.
  echo "\\o $work/dump/places.jsonl"
  echo "SELECT jsonb_strip_nulls(jsonb_build_object('id', p.id, 'kind', p.kind, 'name', p.name, 'status', p.status,
    'geom', CASE WHEN p.geom IS NULL THEN NULL ELSE jsonb_build_object('lat', ST_Y(p.geom), 'lon', ST_X(p.geom)) END,
    'parent_id', p.parent_id, 'attrs', p.attrs, 'rev', p.rev, 'created_at', p.created_at, 'updated_at', p.updated_at,
    'osm', CASE WHEN l.place_id IS NULL THEN NULL ELSE jsonb_build_object('type', CASE l.osm_type WHEN 'N' THEN 'node' WHEN 'W' THEN 'way' ELSE 'relation' END, 'id', l.osm_id) END))::text
    FROM core.place p LEFT JOIN link.place_osm l ON l.place_id = p.id ORDER BY p.created_at, p.id;"
  echo "\\o $work/dump/revisions.jsonl"
  echo "SELECT jsonb_strip_nulls(jsonb_build_object('place_id', r.place_id, 'rev', r.rev, 'seq', r.seq, 'kind', r.kind,
    'name', r.name, 'status', r.status, 'parent_id', r.parent_id, 'attrs', r.attrs, 'changed', r.changed,
    'geom', CASE WHEN r.geom IS NULL THEN NULL ELSE jsonb_build_object('lat', ST_Y(r.geom), 'lon', ST_X(r.geom)) END,
    'osm', CASE WHEN r.osm_type IS NULL THEN NULL ELSE jsonb_build_object('type', CASE r.osm_type WHEN 'N' THEN 'node' WHEN 'W' THEN 'way' ELSE 'relation' END, 'id', r.osm_id) END,
    'made_at', r.made_at, 'received_at', r.received_at, 'changeset_id', r.changeset_id, 'user', u.username))::text
    FROM core.place_revision r JOIN core.changeset c ON c.id = r.changeset_id JOIN core.app_user u ON u.id = c.user_id
    ORDER BY r.seq;"
  echo "\\o $work/dump/reviews.jsonl"
  echo "SELECT jsonb_strip_nulls(jsonb_build_object('id', v.id, 'place_id', v.place_id, 'user', u.username, 'stars', v.stars,
    'body', v.body, 'visited_on', v.visited_on, 'created_at', v.created_at, 'updated_at', v.updated_at))::text
    FROM core.review v JOIN core.app_user u ON u.id = v.user_id WHERE v.status = 'active' ORDER BY v.created_at;"
  echo "\\o $work/dump/photos.jsonl"
  echo "SELECT jsonb_strip_nulls(jsonb_build_object('id', p.id, 'place_id', p.place_id, 'user', u.username,
    'license', p.license, 'caption', p.caption, 'taken_at', p.taken_at, 'width', p.width, 'height', p.height,
    'geom', CASE WHEN p.geom IS NULL THEN NULL ELSE jsonb_build_object('lat', ST_Y(p.geom), 'lon', ST_X(p.geom)) END))::text
    FROM core.photo p JOIN core.app_user u ON u.id = p.user_id ORDER BY p.created_at;"
  echo "\\o"
  echo "COMMIT;"
} > "$work/export.sql"

log "query"
psql -q -At -v ON_ERROR_STOP=1 -f "$work/export.sql"
core_seq=$(cat "$work/core_seq")

log "grid"
tab=$(printf '\t')
cut -f2- "$work/all.keyed" > "$work/all.geojsonl"
LC_ALL=C sort -s -t "$tab" -k1,1 "$work/all.keyed" | awk -F "$tab" -v dir="$work/grid" '
  $1 != cell { if (out != "") close(out); cell = $1; out = dir "/" cell ".geojsonl" }
  { sub(/^[^\t]*\t/, ""); print > out }'
rm -f "$work/all.keyed"
set -- "$work"/grid/*.geojsonl
[ ! -e "$1" ] || gzip -9n "$@"

for f in "$work"/*.geojsonl; do
  name=$(basename "$f" .geojsonl)
  count=$(wc -l < "$f")
  log "build $name ($count places)"
  if [ "$count" = 0 ]; then # GDAL and tippecanoe cannot read an empty file
    gzip -9n "$f"
    continue
  fi
  ogr2ogr -q -f GPKG "$work/$name.gpkg" "GeoJSONSeq:$f" -nln places
  # Tiles are for drawing the map: no tags or attrs (the .gpkg has them).
  tippecanoe -q -o "$work/$name.pmtiles" -l places -Z4 -z14 -r1 --no-tile-size-limit \
    -x osm_tags -x osm_attrs -x attrs -x attrs_set_at -x updated_at -x rev \
    --attribution='© OpenStreetMap contributors (ODbL); © mivport contributors (ODbL)' "$f" 2>/dev/null
  gzip -9n "$f"
done
gzip -9n "$work"/*.search.jsonl "$work"/dump/*.jsonl

cat > "$work/LICENSE.txt" <<'TXT'
These files are made available under the Open Database License (ODbL) 1.0:
https://opendatacommons.org/licenses/odbl/1-0/

They combine OpenStreetMap data (© OpenStreetMap contributors, ODbL 1.0,
https://www.openstreetmap.org/copyright) with data from mivport contributors.
Records with "source": "osm", fields named osm_* (osm_tags, osm_attrs), and
fields marked "_source": "osm", come from OpenStreetMap. The dump/
directory holds mivport data only.

Photos are not covered by the ODbL. dump/photos.jsonl lists them with their
own licence (CC BY-SA 4.0); credit the uploader ("user") when showing one.

Show this attribution wherever the data is displayed:
  © OpenStreetMap contributors (ODbL); © mivport contributors (ODbL)
TXT

log "manifest"
{
  printf '{\n  "generated_at": "%s",\n  "core_seq": %s,\n  "osm": %s,\n' \
    "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$core_seq" "$(cat "$work/osm_meta")"
  printf '  "grid_deg": %s,\n' "$GRID_DEG"
  printf '  "license": "ODbL-1.0",\n  "attribution": "© OpenStreetMap contributors (ODbL); © mivport contributors (ODbL)",\n  "files": [\n'
  first=1
  cd "$work"
  for f in LICENSE.txt *.gz *.gpkg *.pmtiles dump/*.gz grid/*.gz; do
    [ -e "$f" ] || continue
    [ "$first" = 1 ] || printf ',\n'
    first=0
    printf '    {"path": "%s", "bytes": %s, "sha256": "%s"' "$f" "$(stat -c %s "$f")" "$(sha256sum "$f" | cut -d' ' -f1)"
    case $f in grid/*)
      cell=${f#grid/}; cell=${cell%.geojsonl.gz}; x=${cell%_*}; y=${cell#*_}
      printf ', "bbox": [%s, %s, %s, %s]' "$x" "$y" "$((x + GRID_DEG))" "$((y + GRID_DEG))" ;;
    esac
    printf '}'
  done
  printf '\n  ]\n}\n'
} > "$work/manifest.json.tmp"
mv "$work/manifest.json.tmp" "$work/manifest.json"
rm -f "$work/export.sql" "$work/core_seq" "$work/osm_meta"

# Swap in: replace files one by one (rename is atomic per file), manifest last.
cd "$work"
mkdir -p "$EXPORT_DIR/dump" "$EXPORT_DIR/grid"
for f in LICENSE.txt *.gz *.gpkg *.pmtiles dump/*.gz grid/*.gz; do
  [ -e "$f" ] || continue
  mv "$f" "$EXPORT_DIR/$f"
done
mv manifest.json "$EXPORT_DIR/manifest.json"
# Drop files from earlier runs that this run did not produce (e.g. a region
# that is now empty or was removed from regions.txt).
cd "$EXPORT_DIR"
for f in *.gz *.gpkg *.pmtiles dump/*.gz grid/*.gz; do
  [ -e "$f" ] || continue
  grep -q "\"path\": \"$f\"" manifest.json || rm -f "$f"
done
chmod -R a+rX "$EXPORT_DIR"
chown -R --reference="$EXPORT_DIR" "$EXPORT_DIR" 2>/dev/null || true
log "done: core_seq $core_seq"
