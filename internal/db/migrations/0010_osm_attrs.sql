-- link.osm_attrs(kind, tags) reads an OSM element's tags into our attribute
-- keys (internal/edit/attrs.go), plus a few OSM-only keys (descriptions,
-- photo and reference links). The API serves the result as
-- properties.osm.attrs and the exports as osm_attrs. It is computed when
-- read; nothing is stored, so nothing from OSM is copied into core.
--
-- Tag values are untrusted: only well-formed values pass, and links are
-- http(s) only. Keys from our registry are given only for the kinds the
-- registry allows them on (internal/edit/osm_attrs_test.go checks this).
-- To change the mapping, CREATE OR REPLACE it in a new migration.

-- Trimmed text, or NULL when empty or longer than maxlen characters.
CREATE FUNCTION link.osm_text(v text, maxlen integer) RETURNS text
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE AS $$
  SELECT CASE WHEN btrim(v) <> '' AND length(btrim(v)) <= maxlen THEN btrim(v) END
$$;

-- An http(s) URL without spaces, quotes or angle brackets, or NULL.
CREATE FUNCTION link.osm_url(v text, maxlen integer) RETURNS text
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE AS $$
  SELECT CASE WHEN btrim(v) ~* '^https?://[^\s/?#"<>]+[^\s"<>]*$' AND length(btrim(v)) <= maxlen THEN btrim(v) END
$$;

-- A wiki page title made safe for a URL path.
CREATE FUNCTION link.wiki_path(title text) RETURNS text
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE AS $$
  SELECT replace(replace(replace(replace(replace(btrim(title), '%', '%25'), ' ', '_'), '?', '%3F'), '"', '%22'), '#', '%23')
$$;

-- yes -> true, no -> false, anything else -> NULL.
CREATE FUNCTION link.osm_yesno(v text) RETURNS boolean
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE AS $$
  SELECT CASE v WHEN 'yes' THEN true WHEN 'no' THEN false END
$$;

CREATE FUNCTION link.osm_attrs(kind text, t jsonb) RETURNS jsonb
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE AS $$
WITH k AS (SELECT
  kind IN ('marina', 'harbour') AS harbour,
  kind IN ('marina', 'harbour',
           'fuel', 'harbour_office', 'customs', 'pump_out', 'waste_disposal', 'slipway',
           'boat_hoist', 'boatyard', 'sailmaker', 'chandlery', 'boat_shop', 'club',
           'supermarket', 'convenience', 'bakery', 'hardware', 'pharmacy', 'hospital',
           'post_office', 'bank', 'atm', 'restaurant', 'cafe', 'pub') AS contact,
  kind IN ('marina', 'harbour', 'mooring',
           'water', 'electricity', 'toilets', 'showers', 'laundry') AS access,
  kind IN ('marina', 'harbour', 'anchorage', 'mooring',
           'water', 'electricity', 'toilets', 'showers', 'laundry',
           'pump_out', 'waste_disposal', 'slipway', 'boat_hoist') AS fee,
  kind IN ('marina', 'harbour', 'harbour_office') AS vhf,
  kind IN ('marina', 'harbour', 'fuel') AS fuel)
SELECT nullif(jsonb_strip_nulls(jsonb_build_object(
  -- Same meaning as our attrs of the same name
  'description', link.osm_text(t->>'description', 5000),
  'website', CASE WHEN k.contact THEN coalesce(link.osm_url(t->>'website', 500),
             link.osm_url(t->>'contact:website', 500), link.osm_url(t->>'url', 500)) END,
  'phone', CASE WHEN k.contact THEN coalesce(link.osm_text(t->>'phone', 50), link.osm_text(t->>'contact:phone', 50)) END,
  'opening_hours', CASE WHEN k.contact THEN link.osm_text(t->>'opening_hours', 255) END,
  'vhf', CASE WHEN k.vhf THEN link.osm_text(t->>'vhf', 20) END,
  'access', CASE WHEN k.access THEN CASE t->>'access'
             WHEN 'yes' THEN 'public' WHEN 'permissive' THEN 'public'
             WHEN 'customers' THEN 'customers' WHEN 'members' THEN 'members'
             WHEN 'private' THEN 'private' END END,
  'fee', CASE WHEN k.fee THEN link.osm_yesno(t->>'fee') END,
  'electricity', CASE WHEN k.harbour THEN coalesce(
             CASE WHEN t->>'power_supply' ~ '^cee_' THEN true ELSE link.osm_yesno(t->>'power_supply') END,
             link.osm_yesno(t->>'harbour:electricity')) END,
  'water', CASE WHEN k.harbour THEN coalesce(link.osm_yesno(t->>'drinking_water'),
             link.osm_yesno(t->>'harbour:water_tap')) END,
  'wifi', CASE WHEN k.harbour THEN CASE t->>'internet_access'
             WHEN 'wlan' THEN true WHEN 'wifi' THEN true WHEN 'no' THEN false END END,
  'diesel', CASE WHEN k.fuel THEN link.osm_yesno(t->>'fuel:diesel') END,
  'petrol', CASE WHEN k.fuel THEN CASE
             WHEN 'yes' IN (t->>'fuel:octane_95', t->>'fuel:octane_98') THEN true
             WHEN 'no' IN (t->>'fuel:octane_95', t->>'fuel:octane_98') THEN false END END,

  -- OSM only, any kind
  'descriptions', (SELECT jsonb_object_agg(substr(e.key, 13), link.osm_text(e.value, 5000))
             FROM jsonb_each_text(t) e
             WHERE e.key ~ '^description:[a-z]{2,3}(-[A-Za-z0-9]{2,8})?$'
               AND link.osm_text(e.value, 5000) IS NOT NULL),
  'seamark_information', link.osm_text(t->>'seamark:information', 5000),
  'email', CASE WHEN coalesce(t->>'email', t->>'contact:email') ~ '^[^\s@;,<>"]+@[^\s@;,<>"]+\.[^\s@;,<>"]+$'
             AND length(coalesce(t->>'email', t->>'contact:email')) <= 254
             THEN coalesce(t->>'email', t->>'contact:email') END,
  'charge', link.osm_text(t->>'charge', 255),
  'capacity', CASE WHEN t->>'capacity' ~ '^[0-9]{1,5}$' THEN (t->>'capacity')::integer END,

  -- Photo links (OSM only, any kind)
  'image', link.osm_url(t->>'image', 2000),
  'wikimedia_commons', (SELECT 'https://commons.wikimedia.org/wiki/' || m[1] || ':' || link.wiki_path(m[2])
             FROM regexp_match(t->>'wikimedia_commons', '^\s*(File|Category):\s*([^\[\]{}|#<>]{1,240})$') m),
  'panoramax', (SELECT 'https://api.panoramax.xyz/#focus=pic&pic=' || m[1]
             FROM regexp_match(lower(btrim(t->>'panoramax')), '^([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})$') m),
  'mapillary', (SELECT 'https://www.mapillary.com/app/?pKey=' || m[1]
             FROM regexp_match(btrim(t->>'mapillary'), '^([0-9]{1,20})$') m),

  -- Reference links (OSM only, any kind)
  'wikidata', (SELECT 'https://www.wikidata.org/wiki/' || m[1]
             FROM regexp_match(btrim(t->>'wikidata'), '^(Q[1-9][0-9]{0,11})$') m),
  'wikipedia', (SELECT 'https://' || m[1] || '.wikipedia.org/wiki/' || link.wiki_path(m[2])
             FROM regexp_match(t->>'wikipedia', '^\s*([a-z]{2,3}(?:-[a-z]{2,8})*):\s*([^\[\]{}|#<>]{1,240})$') m)
)), '{}')
FROM k
$$;
