# Deploying

This runs on one small server, for example a Hetzner CX22 (2 vCPU, 4 GB RAM)
with Docker installed.

```sh
git clone <repo> /opt/mivport && cd /opt/mivport/deploy
cp .env.example .env            # set DOMAIN and POSTGRES_PASSWORD
docker compose up -d --build    # db, api, caddy (TLS via Let's Encrypt)
docker compose run --rm importer
docker compose run --rm exporter
crontab crontab.example         # nightly import, hourly export, backups
```

Point DNS for `$DOMAIN` at the server before the first start, so Caddy can
get a certificate.

Making the first admin: register through the API, then run
`docker compose run --rm api set-role <username> admin`.

What uses the server's resources:

- **API.** It uses about 20 MB of RAM. Most requests are a single indexed
  query.
- **Postgres.** Its memory settings are in `compose.yml`.
- **Photo uploads.** Clients resize photos; the server only checks JPEG
  headers and strips metadata, so uploads cost next to nothing.
- **Import and export.** These run from cron. Nothing heavy runs per request.
  The import streams its input and stores none of it, so `REGIONS=planet`
  fits on the disk. It reads the planet (about 95 GB) three times, so expect
  about 290 GB of incoming traffic and about 2.5 hours per run (measured
  2026-11-21: 588k features, 4.6 GB database, 16 GB disk in use in all,
  exports 4 minutes). Hetzner does
  not charge for incoming traffic.
- **Import memory.** The last import pass (`osmium getid` on way nodes)
  peaks at about 3.3 GB for a country and 4 GB for the planet: its ID sets
  are sized by the node ID range, not the number of IDs. On a 4 GB server
  add swap first
  (`fallocate -l 4G /swapfile && chmod 600 /swapfile && mkswap /swapfile &&
  swapon /swapfile`, plus an `/etc/fstab` line). The stream is sorted by ID,
  so swapping costs little.

Restoring a backup: run `pg_restore -d mivport backups/mivport-YYYYMMDD.dump` inside
the db container, then run the importer to rebuild the `osm` schema.
