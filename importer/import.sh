#!/bin/bash
# Imports the sailing subset of OSM into schema "osm" (full rebuild + swap).
#
# Inputs are streamed, never saved: each one is read three times straight
# from the network, so even the planet needs only a few hundred MB of disk.
#   1. tags-filter -R  objects with our tags (no referenced objects)
#   2. getid           ways that are members of the relations from pass 1
#   3. getid           nodes of the ways from passes 1 and 2
# "latest" URLs are resolved to their dated file first, so all three passes
# read the same data.
#
# Env:
#   REGIONS         Geofabrik paths, e.g. "europe/denmark europe/norway",
#                   or "planet" for the whole world
#   PLANET_URL      where "planet" is read from
#   INPUT_FILES     use these .osm/.pbf files instead of downloading (tests)
#   FORCE           1 = import even if the inputs have not changed
#   DATA_DIR        work directory (default /data)
#   PG*             libpq connection settings
set -euo pipefail

HERE=$(cd "$(dirname "$0")" && pwd)
DATA_DIR=${DATA_DIR:-/data}
REGIONS=${REGIONS:-"europe/denmark europe/norway europe/sweden"}
GEOFABRIK=${GEOFABRIK:-https://download.geofabrik.de}
PLANET_URL=${PLANET_URL:-https://planet.openstreetmap.org/pbf/planet-latest.osm.pbf}
FORCE=${FORCE:-0}

work="$DATA_DIR/work"
rm -rf "$work"
mkdir -p "$work"
trap 'rm -rf "$work"' EXIT
log() { echo "[import $(date -u +%H:%M:%S)] $*"; }

# The inputs: dated URLs, or local files.
sources=()
if [ -n "${INPUT_FILES:-}" ]; then
  read -ra sources <<< "$INPUT_FILES"
  REGIONS="files"
else
  for r in $REGIONS; do
    if [ "$r" = planet ]; then url=$PLANET_URL; else url="$GEOFABRIK/$r-latest.osm.pbf"; fi
    sources+=("$(curl -sSfIL -o /dev/null -w '%{url_effective}' "$url")")
  done
  # Planet and Geofabrik files get a new dated name when they change.
  if [ "$FORCE" != 1 ] && [ "$(cat "$DATA_DIR/last-sources" 2>/dev/null)" = "${sources[*]}" ]; then
    log "inputs unchanged since the last import, nothing to do (FORCE=1 to import anyway)"
    exit 0
  fi
fi

# stream SOURCE: write the source as PBF to stdout.
stream() {
  case $1 in
    http://* | https://*) curl -sSfL --retry 3 "$1" ;;
    *) osmium cat -f pbf -o - "$1" ;;
  esac
}

# run_pass SOURCE CMD...: stream SOURCE into CMD (reading "-" as PBF). Fails
# if the stream breaks. getid exits 1 when an ID is missing, which happens
# in extracts (a relation's member ways may lie outside it), so that is a
# warning there.
run_pass() {
  local src=$1
  shift
  set +e
  stream "$src" | "$@"
  local st=("${PIPESTATUS[@]}")
  set -e
  if [ "${st[0]}" != 0 ]; then
    log "reading $src failed (exit ${st[0]})"
    return 1
  fi
  if [ "${st[1]}" = 1 ] && [ "$2" = getid ]; then
    log "  some referenced objects are not in this input"
  elif [ "${st[1]}" != 0 ]; then
    return "${st[1]}"
  fi
}

# refs FILE: node ids of ways (n123) and way ids of relation members (w123).
refs() {
  osmium cat -f opl -o - "$1" | awk '
    $1 ~ /^w/ { for (i = 2; i <= NF; i++) if ($i ~ /^N/) {
      n = split(substr($i, 2), a, ","); for (j = 1; j <= n; j++) if (a[j] != "") print a[j] } }
    $1 ~ /^r/ { for (i = 2; i <= NF; i++) if ($i ~ /^M/) {
      n = split(substr($i, 2), a, ","); for (j = 1; j <= n; j++) {
        sub(/@.*/, "", a[j]); if (a[j] ~ /^[nw]/) print a[j] } } }'
}

data_ts=""
parts=()
i=0
for src in "${sources[@]}"; do
  i=$((i + 1))
  p="$work/$i"
  log "pass 1/3 $src: tags"
  run_pass "$src" osmium tags-filter -R -F pbf - -e "$HERE/filters.txt" -f pbf -o "$p-tagged.pbf"
  parts+=("$p-tagged.pbf")
  # The oldest input decides how fresh the combined data is.
  ts=$(osmium fileinfo -g header.option.osmosis_replication_timestamp "$p-tagged.pbf" 2>/dev/null || true)
  if [ -n "$ts" ] && { [ -z "$data_ts" ] || [ "$ts" \< "$data_ts" ]; }; then
    data_ts=$ts
  fi

  refs "$p-tagged.pbf" > "$p-refs"
  grep '^w' "$p-refs" > "$p-ways" || true
  grep '^n' "$p-refs" > "$p-nodes" || true
  if [ -s "$p-ways" ]; then
    log "pass 2/3 $src: $(wc -l < "$p-ways") relation member ways"
    run_pass "$src" osmium getid -F pbf - -i "$p-ways" -f pbf -o "$p-ways.pbf"
    parts+=("$p-ways.pbf")
    refs "$p-ways.pbf" >> "$p-nodes"
  fi
  if [ -s "$p-nodes" ]; then
    log "pass 3/3 $src: $(wc -l < "$p-nodes") way nodes"
    run_pass "$src" osmium getid -F pbf - -i "$p-nodes" -f pbf -o "$p-nodes.pbf"
    parts+=("$p-nodes.pbf")
  fi
  rm -f "$p-refs" "$p-ways" "$p-nodes"
done

merged="$work/merged.osm.pbf"
log "merge"
# Sorts and drops duplicates (objects found by several passes or inputs).
osmium merge --overwrite -o "$merged" "${parts[@]}"
rm -f "${parts[@]}"

log "load"
PGOPTIONS="${PGOPTIONS:-} -c client_min_messages=warning" psql -q -v ON_ERROR_STOP=1 -c "DROP SCHEMA IF EXISTS osm_import CASCADE; CREATE SCHEMA osm_import;"
# --slim --drop keeps node locations in Postgres, not RAM, and removes them
# afterwards, so a world-sized import fits on a small server.
MIVPORT_IMPORT_SCHEMA=osm_import osm2pgsql --create --slim --drop --output=flex \
  --style="$HERE/mivport.lua" --schema=osm_import --log-level=warn "$merged"

log "postprocess"
psql -q -v ON_ERROR_STOP=1 -v data_ts="$data_ts" \
  -v regions="$REGIONS" -f "$HERE/postprocess.sql"

[ -n "${INPUT_FILES:-}" ] || echo "${sources[*]}" > "$DATA_DIR/last-sources"

psql -At -c "SELECT 'done: ' || feature_count || ' features, data from ' || coalesce(data_timestamp::text, '?')
  || ', ' || (SELECT count(*) FROM link.candidate WHERE status = 'open') || ' possible duplicates open' FROM osm.meta"
