#!/bin/sh
# Nightly database backup, keeps 14 days. Run from deploy/ (see crontab.example).
# Photos live in the "media" volume: copy that off the server too
# (e.g. rsync or a Hetzner Storage Box).
set -eu
cd "$(dirname "$0")"
mkdir -p backups
f="mivport-$(date -u +%Y%m%d).dump"
# The osm schema is rebuilt from OpenStreetMap, so it is not backed up.
docker compose exec -T db pg_dump -U mivport -d mivport -Fc --exclude-schema=osm -f "/backups/$f"
find backups -name 'mivport-*.dump' -mtime +14 -delete
