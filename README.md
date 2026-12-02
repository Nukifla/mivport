# mivport

An open database of places sailors need: harbours, marinas, anchorages,
fuel, toilets, showers, pump-outs and more. It's a PostGIS database with an
HTTP API. Apps (chart plotters, OpenCPN, web) are separate projects that use
the API. [mivport-client](https://github.com/Nukifla/mivport-client) is a web
client for browsing and editing the data.

- Our own data goes in schema `core` and is licensed ODbL 1.0.
- OpenStreetMap data lives in schema `osm`, a read-only mirror that is
  rebuilt by the importer. It is joined to our places only when a request
  comes in, through `link.place_osm`. Nothing is copied from `osm` into
  `core`. When OSM later gets a place we already have, the import flags the
  pair in `link.candidate` for a person to link (see
  [Moderation](#moderation)).
- Every API response includes the attribution text. Apps that show the data
  must show it too.

## Where it's used

- [mivport-client](https://github.com/Nukifla/mivport-client): a web client
  for browsing and editing places, reviews and photos. It runs at
  [mivport.nukifla.com](https://mivport.nukifla.com).
- [signalk-mivport](https://github.com/Nukifla/signalk-mivport): a
  [Signal K](https://signalk.org) server plugin that shows mivport places on
  Freeboard-SK and other chart plotters, and sends edits, reviews and photos
  made on board back to the database.
- [mivnav](https://github.com/Nukifla/mivnav): a browser-based chart plotter
  for sailing boats, run from a Raspberry Pi on board, that shows mivport
  places on its charts.

Using mivport somewhere else, or in a way we haven't thought of? We'd love to
hear about it: [open an issue](https://github.com/Nukifla/mivport/issues) and
tell us.

## Running it

You only need Docker and [just](https://github.com/casey/just). Go also runs
in a container.

```sh
just up            # PostGIS + API on http://localhost:8080 (applies migrations)
just import        # stream DK/NO/SE from Geofabrik, filter, load, swap in
just test-all      # Go unit + integration tests (needs `just up`)
just test-import   # importer + exporter test against importer/testdata/fixture.osm
just export        # build offline exports into data/exports (served at /exports/)
just psql          # SQL shell
docker compose run --rm api set-role <username> admin   # the only way to make moderators/admins; logged
```

To import other regions, set `REGIONS` to Geofabrik paths, for example
`REGIONS="europe/finland europe/estonia" just import`, or to `planet` for the
whole world. Inputs are streamed three times from the network and never
saved, so even the planet needs only a few hundred MB of disk (see
`importer/import.sh`). An import is skipped when the inputs have not changed
since the last one (`FORCE=1` to run anyway). Shore amenities are
kept only near a harbour-like feature or an anchorage, from OSM or our own
places: 300 m for toilets and showers, 500 m for food and drink, 1 km for
shops and banks, 5 km for hospitals (the `shore_radius` table in
`importer/postprocess.sql`). One that is linked to one of our places, say for
a review or photo, is always kept.

After each import, our places with no OSM link are compared with unlinked
OSM elements of a matching kind nearby (300 m for harbours and anchorages,
50 m for shore amenities, 100 m otherwise; `link.find_candidates()` in
`internal/db/migrations/0011_link_candidates.sql`). Matches become possible
duplicates for a person to link or dismiss; the import prints how many are
open.

Production setup: see [deploy/README.md](deploy/README.md).

## API

The full spec is served at `/openapi.yaml` (source:
`internal/api/openapi.yaml`). In short:

| | |
|---|---|
| `GET /v1/places?bbox=minlon,minlat,maxlon,maxlat&kind=a,b` | places in a box, most important first |
| `GET /v1/places/near?lat=&lon=&radius_m=` | nearest first, with `distance_m` |
| `GET /v1/places/{id}` | `id` = uuid or `osm:n123` / `osm:w123` / `osm:r123` |
| `GET /v1/places/{id}/history` | every revision of one of our places |
| `GET /v1/changes?since=<seq>` | sync feed of all revisions |
| `POST /v1/auth/register`, `POST /v1/auth/token` | accounts and bearer tokens |
| `GET/POST /v1/auth/tokens`, `DELETE /v1/auth/tokens/{id}` | list, make (API key for another app) and revoke your tokens |
| `POST /v1/auth/device` + page `/device` | log a plotter in by showing a code and approving it on a phone |
| `POST /v1/edits` | batch of create/modify/delete/restore edits (works offline, see below) |
| `GET/PUT /v1/places/{id}/review` | reviews (one per user per place) |
| `GET/POST /v1/places/{id}/photos` | photos: list, or upload two client-made JPEGs (see [Photos](#photos)) |
| `POST /v1/removal-requests` | ask moderators to remove a review, photo or place |
| `POST /v1/changesets/{id}/revert`, `POST /v1/places/{id}/revert` | undo vandalism (moderators / trusted users) |
| `GET /v1/conflicts`, `GET /v1/users/{name}`, `POST /v1/users/{name}/role`, `POST /v1/users/{name}/block` | moderation, see [Moderation](#moderation) |
| `GET /v1/link-candidates`, `POST /v1/link-candidates/{id}/decision` | possible duplicates of our places found by the OSM import; link or dismiss (trusted users and up) |
| `GET /exports/manifest.json` | offline files per region: `.gpkg`, `.pmtiles`, `.geojsonl.gz`, a slim `.search.jsonl.gz` for search indexes, `.geojsonl.gz` grid cells with their bbox (fetch just the cells an area touches), plus ODbL dumps |

### OSM data in a place

A place backed by OSM carries the element's raw tags in
`properties.osm.tags`, and the same read into our attribute keys in
`properties.osm.attrs` (the exports call them `osm_tags` and `osm_attrs`):
`description`, `website`, `phone`, `opening_hours`, `vhf`, `access`, `fee`,
`electricity`, `water`, `wifi`, `diesel`, `petrol`, plus OSM-only
`descriptions` (by language), `seamark_information`, `email`, `charge`,
`capacity`, and links to photos (`image`, `wikimedia_commons`, `panoramax`,
`mapillary`) and references (`wikidata`, `wikipedia`). Malformed values are
dropped and every link is http(s); the server never fetches them. Our own
`attrs` win: show `attrs.X` when set, else `osm.attrs.X`. All of `osm` is
© OpenStreetMap contributors (ODbL).

### Editing and offline sync

Each edit has these fields:

- `edit_id`: a uuid the client chooses, so resending is safe.
- `op`: `create`, `modify`, `delete` or `restore`.
- `place_id`: on `create`, the client may choose it, so later edits can refer
  to the new place.
- `base_rev`: the revision the user saw.
- `made_at`: when the user made the edit.
- `set`: the fields to change (`kind`, `name`, `geom`, `parent_id`, `osm`,
  `attrs`).

The server checks each field separately. If no one else changed a field since
`base_rev`, the edit applies. If someone did, the edit with the newest
`made_at` wins. The losing value is recorded in `core.edit_conflict` for a
moderator to check.

Rules for deletes:

- Only the place's creator or a trusted user can delete a place.
- A delete loses if someone improved the place after the delete was made.
- An offline edit that was made after a delete brings the place back.

### Photos

The client does all the image work. The server never decodes or resizes a
photo. It only checks the JPEG headers and strips metadata, and it keeps
just the two files the client sends.

**1. Prepare the image**

- Decode whatever the camera gave you (JPEG, HEIC, PNG, ...) and turn it
  upright using the EXIF orientation. The server keeps no orientation tag,
  so a sideways photo stays sideways.
- Before you throw the EXIF away, read the time taken and the GPS position
  from it if you want to send them (step 2).
- Make two JPEGs from it:

  | Part | Long edge | Max file size |
  |---|---|---|
  | `view` | at most 1600 px (smaller photos keep their own size) | 2 MB |
  | `thumb` | `view` scaled to 320 px, within ±2 px, same shape as `view` | 200 KB |

- Quality 80–85 is plenty. A typical 1600 px photo comes to 250–400 KB and
  a thumb to about 20 KB. Encoders like mozjpeg or jpegli make smaller files
  that still open everywhere. Only JPEG is accepted, so convert HEIC, PNG,
  WebP and the rest.
- No larger original is stored. Keep your own copy if you want one.

**2. Upload**

`POST /v1/places/{id}/photos` as `multipart/form-data`, with a bearer
token. `{id}` can be one of our uuids or an OSM id like `osm:w123`.

| Field | |
|---|---|
| `view`, `thumb` | the two JPEG files (required) |
| `caption` | optional, at most 500 characters |
| `taken_at` | optional, RFC 3339, e.g. `2026-07-01T12:00:00Z` |
| `lat`, `lon` | optional, both or neither, in degrees |

```sh
curl -H "Authorization: Bearer $TOKEN" \
  -F view=@view.jpg -F thumb=@thumb.jpg \
  -F caption="Fuel dock from the pier" -F taken_at=2026-07-01T12:00:00Z \
  -F lat=59.04 -F lon=18.39 \
  https://example.org/v1/places/osm:w123/photos
```

The server strips all metadata (EXIF, XMP, comments) from both files, so
camera details and GPS left in a file are never published. Only the fields
above are kept.

Responses:

- `201`: the photo, with its `id`, `urls.view` and `urls.thumb`.
- `400`: something about the files or fields is wrong; `error` says what.
- `409`: this exact photo is already on this place. If you are retrying an
  upload whose response you never got, treat this as success.
- `429`: the hourly limit of 60 photos per user is reached; try later.

Uploads are not part of `/v1/edits`. To upload while offline, queue the two
files and the fields, and send them when there is a connection.

**3. Licence and credit**

- Every photo is **CC BY-SA 4.0**; there is no other choice. Before the
  first upload, tell the user that the photo must be their own and that it
  is published under CC BY-SA 4.0 with their username as credit.
- Wherever you show a photo, show its `attribution` (e.g. "© anna, CC BY-SA
  4.0") with a link to `license_url`. Take both from the response instead
  of assuming the licence, since older photos may have a different one.
- Photos are not covered by the database's ODbL licence. Credit them
  separately from the map data.

**4. Removing photos**

- The uploader can delete their own photo with `DELETE /v1/photos/{id}`. It
  is gone for good, files included.
- Anyone else can ask for removal with `POST /v1/removal-requests`
  (`target_type: "photo"`). An admin decides.

### Moderation

What an admin or moderator panel needs to build. Everything is plain API
calls with the user's bearer token; there is no separate admin API.

**Roles.** `contributor` < `trusted` < `moderator` < `admin`. Read the
logged-in user's role from `GET /v1/me` and show only what that role can
use. Moderators and admins make users trusted, or contributors again,
through the API. Moderator and admin can only be given or taken away on the
server, with `docker compose run --rm api set-role <username> <role>`.

| Who | Can |
|---|---|
| contributor | edit, review, upload photos, ask for removals; delete only places they created |
| trusted | also delete any place, revert a place, link or dismiss possible duplicates |
| moderator | also revert whole changesets, resolve conflicts, decide removal requests, remove any review, make users trusted or not, block users; no hourly limits |
| admin | also remove photos, block moderators |

Every change a moderation action makes to a place (revert, delete, link,
resolving a conflict) is a normal revision under a changeset with client
`moderation`, so it shows in the history and can itself be reverted. Role
changes, blocks and unblocks go in the user log instead (screen 5).

Screens to build, roughly in order of how often they're needed:

**1. Removal requests** (moderators)
- `GET /v1/removal-requests?status=open|accepted|rejected`: each has
  `target_type` (`review`, `photo`, `place`), `target_id`, `reason`,
  `requested_by`. Fetch the target to show it next to the reason. For an
  OSM place, `target_id` is the uuid of our place linked to it; deleting
  that hides the OSM element.
- `POST /v1/removal-requests/{id}/decision {"accept": true|false}`.
  Accepting removes the target and closes every other open request for it.
  A place is deleted as a new revision, so it can be restored. Photos are
  deleted for good and need an admin (`403` otherwise). `409` means the
  place could not be deleted; `error` says why.

**2. Possible duplicates** (trusted and up)
- `GET /v1/link-candidates?status=open|linked|dismissed`: after each OSM
  import, our places that look like the same thing as a nearby OSM element
  (typically a marina added here that was later mapped in OSM). Each has
  `distance_m` and `place` / `osm`, each with `id`, `kind`, `name`, `lat`,
  `lon`. Show both on a map.
- `POST /v1/link-candidates/{id}/decision {"link": true|false}`. Linking
  sets the place's `osm` field (a normal, revertable edit) and the OSM
  element disappears behind our place. Dismissing means the pair is never
  proposed again. `409` means one side was linked or removed in the
  meantime: drop it from the list.

**3. Edit conflicts** (moderators)
- `GET /v1/conflicts`: open conflicts. Two users changed the same field;
  the one with the newer `made_at` won. Each has `place_id`, `field`,
  `incoming_value`, `current_value`, both `made_at`s, `incoming_won`, the
  incoming user and `changeset_id`.
- `POST /v1/conflicts/{id}/resolve {"use": "winner"|"loser"}`. `winner`
  just closes it; `loser` sets the field to the value that lost.

**4. Vandalism: history and reverts**
- `GET /v1/changes?since=<seq>`: feed of all revisions, for a "recent
  edits" view. `GET /v1/places/{id}/history`: one place's revisions.
- `GET /v1/users/{username}/changesets` and `GET /v1/changesets/{id}`: what
  one user did, and every revision in one changeset.
- `POST /v1/places/{id}/revert {"to_rev": n}` (trusted): the place looks
  exactly like revision `n` again.
- `POST /v1/changesets/{id}/revert` (moderators): undoes a whole changeset.
  Fields someone changed afterwards are kept, and places it created are
  deleted.

**5. Users** (moderators)
- `GET /v1/users/{username}`: role, `blocked_at`, number of changesets, and
  `log`: every role change, block and unblock, newest first, with `by`
  (who did it, or `(server)` for `set-role`), `old_role` / `new_role`,
  `reason` and `at`. Show it on the user page so it's clear why someone is
  trusted or blocked.
- `POST /v1/users/{username}/role {"role": "trusted"|"contributor",
  "reason": ".."}`: make someone trusted, or take it away. Moderators and
  admins are refused (`403`); they are changed on the server only.
- `POST /v1/users/{username}/block {"blocked": true|false, "reason": ".."}`:
  only admins can block moderators. Blocking ends all the user's sessions
  at once and stops them from logging in. Their edits stay; revert them via
  their changesets.
- `reason` is optional (up to 1000 characters) but worth asking for. Nobody
  can change their own account, and a call that changes nothing is not
  logged.
- `DELETE /v1/reviews/{id}`: moderators can remove any review directly.
  `DELETE /v1/photos/{id}`: admins can remove any photo directly. Both also
  close open removal requests for it.

## Layout

```
cmd/mivport/                binary: serve, migrate, set-role
internal/api/               HTTP handlers, SQL for the merged OSM + core view,
                            moderation (moderation.go, candidates.go)
internal/edit/              edit engine, attribute registry (attrs.go)
internal/auth/              argon2id passwords, bearer tokens
internal/media/             photo checks, metadata stripping, storage
internal/db/migrations/     SQL migrations, applied in order at startup
importer/                   osmium + osm2pgsql import (mivport.lua = tag mapping,
                            postprocess.sql = shore pruning, link checks, duplicates)
```

## Licence

The code is licensed under the GNU General Public License, version 2 only (see
[LICENSE](LICENSE)). The data is ODbL 1.0, and photos are CC BY-SA 4.0 (see
[Photos](#photos)).
