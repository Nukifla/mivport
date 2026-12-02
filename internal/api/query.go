package api

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/google/uuid"
)

// Places come from two sources:
//
//   core  our own places (possibly linked to an OSM element, which then fills
//         in the position and name when we have none of our own)
//   osm   OSM features that no core place links to
//
// Queries first select light rows (sort key + identity), apply ORDER BY and
// LIMIT, and only then build GeoJSON for the rows that are returned.

// osmTypeName turns the importer's N/W/R into OSM's own words.
func osmTypeName(col string) string {
	return fmt.Sprintf("CASE %s WHEN 'N' THEN 'node' WHEN 'W' THEN 'way' ELSE 'relation' END", col)
}

// attrsSetAtSQL gives, for attributes that go stale (fuel prices), when
// each was last set: the client clock of that edit, capped at receive time.
const attrsSetAtSQL = `(SELECT jsonb_object_agg(substr(f.key, 7), f.value) FROM jsonb_each(p.field_made_at) f WHERE f.key IN ('attrs.diesel_price', 'attrs.petrol_price') AND p.attrs ? substr(f.key, 7))`

// coreFeatureSQL builds a GeoJSON Feature for a core place p, its link l and
// linked OSM feature o. Every field taken from OSM is marked in "sources".
//
// osm.attrs is the OSM element's tags read into our attribute keys
// (link.osm_attrs, migration 0010), for the place's kind. Like name and
// geometry, our own value wins: clients show attrs.X when set, else
// osm.attrs.X. The two are never merged into one object, so editors never
// see OSM values as ours.
func coreFeatureSQL(detail bool) string {
	osmGeom := "NULL"
	if detail {
		osmGeom = "ST_AsGeoJSON(o.geom, 7)::jsonb"
	}
	return `jsonb_build_object(
  'type', 'Feature',
  'id', p.id::text,
  'geometry', ST_AsGeoJSON(coalesce(p.geom, o.point), 7)::jsonb,
  'properties', jsonb_strip_nulls(jsonb_build_object(
    'id', p.id::text,
    'kind', p.kind,
    'name', coalesce(p.name, o.name),
    'source', 'core',
    'sources', jsonb_strip_nulls(jsonb_build_object(
      'name', CASE WHEN p.name IS NOT NULL THEN 'core' WHEN o.name IS NOT NULL THEN 'osm' END,
      'geometry', CASE WHEN p.geom IS NOT NULL THEN 'core' WHEN o.point IS NOT NULL THEN 'osm' END)),
    'status', p.status,
    'parent_id', p.parent_id::text,
    'attrs', p.attrs,
    'attrs_set_at', ` + attrsSetAtSQL + `,
    'rev', p.rev,
    'updated_at', p.updated_at,
    'osm', CASE WHEN l.place_id IS NOT NULL THEN jsonb_strip_nulls(jsonb_build_object(
      'type', ` + osmTypeName("l.osm_type") + `,
      'id', l.osm_id,
      'link_status', l.status,
      'tags', o.tags,
      'attrs', link.osm_attrs(p.kind, o.tags),
      'geometry', ` + osmGeom + `)) END)))`
}

// osmFeatureSQL builds a GeoJSON Feature for an unlinked OSM feature o.
func osmFeatureSQL(alias string, detail bool) string {
	osmGeom := "NULL"
	if detail {
		osmGeom = "ST_AsGeoJSON(" + alias + ".geom, 7)::jsonb"
	}
	r := strings.NewReplacer("o.", alias+".")
	return r.Replace(`jsonb_build_object(
  'type', 'Feature',
  'id', 'osm:' || lower(o.osm_type) || o.osm_id,
  'geometry', ST_AsGeoJSON(o.point, 7)::jsonb,
  'properties', jsonb_strip_nulls(jsonb_build_object(
    'id', 'osm:' || lower(o.osm_type) || o.osm_id,
    'kind', o.kind,
    'name', o.name,
    'source', 'osm',
    'sources', jsonb_strip_nulls(jsonb_build_object(
      'name', CASE WHEN o.name IS NOT NULL THEN 'osm' END,
      'geometry', 'osm')),
    'osm', jsonb_strip_nulls(jsonb_build_object(
      'type', `+osmTypeName("o.osm_type")+`,
      'id', o.osm_id,
      'tags', o.tags,
      'attrs', link.osm_attrs(o.kind, o.tags),
      'geometry', `) + osmGeom + `)))))`
}

// spatial returns a WHERE fragment testing whether point column col matches.
type spatial func(col string) string

// listSQL builds a query returning one jsonb Feature per row.
//
// The spatial filter is applied in both branches so each can use its GiST
// index. extraSelect/order let the near query add and sort by distance.
// $1 is always the kind filter (text[] or NULL); limit is inlined.
func listSQL(where spatial, distance string, order string, limit int) string {
	dist := "NULL::float8"
	if distance != "" {
		dist = distance
	}
	ownDist := strings.ReplaceAll(dist, "{pt}", "p.geom")
	osmDist := strings.ReplaceAll(dist, "{pt}", "o.point")
	// Three branches, each able to use a GiST index:
	//   core places with their own position
	//   core places positioned by their linked OSM feature
	//   OSM features no core place links to
	return `WITH hits AS (
  SELECT k.sort AS h_sort, p.id AS h_pid, NULL::char(1) AS h_otype, NULL::bigint AS h_oid, ` + ownDist + ` AS h_dist
  FROM core.place p
  JOIN core.kind k ON k.name = p.kind
  WHERE p.status = 'active' AND p.geom IS NOT NULL
    AND ($1::text[] IS NULL OR p.kind = ANY($1))
    AND ` + where("p.geom") + `
  UNION ALL
  SELECT k.sort, p.id, NULL, NULL, ` + osmDist + `
  FROM osm.feature o
  JOIN link.place_osm l ON l.osm_type = o.osm_type AND l.osm_id = o.osm_id
  JOIN core.place p ON p.id = l.place_id
  JOIN core.kind k ON k.name = p.kind
  WHERE p.status = 'active' AND p.geom IS NULL
    AND ($1::text[] IS NULL OR p.kind = ANY($1))
    AND ` + where("o.point") + `
  UNION ALL
  SELECT k.sort, NULL, o.osm_type, o.osm_id, ` + osmDist + `
  FROM osm.feature o
  JOIN core.kind k ON k.name = o.kind
  WHERE ($1::text[] IS NULL OR o.kind = ANY($1))
    AND ` + where("o.point") + `
    AND NOT EXISTS (SELECT 1 FROM link.place_osm x
                    WHERE x.osm_type = o.osm_type AND x.osm_id = o.osm_id)
),
top AS (
  SELECT * FROM hits ORDER BY ` + order + ` LIMIT ` + strconv.Itoa(limit) + `
)
SELECT CASE WHEN h_dist IS NULL THEN f
            ELSE jsonb_set(f, '{properties,distance_m}', to_jsonb(round(h_dist::numeric, 1))) END
FROM (
  SELECT t.*, CASE WHEN t.h_pid IS NOT NULL THEN ` + coreFeatureSQL(false) + `
                   ELSE ` + osmFeatureSQL("o2", false) + ` END AS f
  FROM top t
  LEFT JOIN core.place p ON p.id = t.h_pid
  LEFT JOIN link.place_osm l ON l.place_id = p.id
  LEFT JOIN osm.feature o ON o.osm_type = l.osm_type AND o.osm_id = l.osm_id
  LEFT JOIN osm.feature o2 ON o2.osm_type = t.h_otype AND o2.osm_id = t.h_oid
) built
ORDER BY ` + order
}

// placeID is either a core uuid or an OSM element ("osm:n123").
type placeID struct {
	core    *uuid.UUID
	osmType string // N, W or R
	osmID   int64
}

func parsePlaceID(s string) (placeID, bool) {
	if rest, ok := strings.CutPrefix(s, "osm:"); ok {
		if len(rest) < 2 {
			return placeID{}, false
		}
		t := strings.ToUpper(rest[:1])
		if t != "N" && t != "W" && t != "R" {
			return placeID{}, false
		}
		id, err := strconv.ParseInt(rest[1:], 10, 64)
		if err != nil || id <= 0 {
			return placeID{}, false
		}
		return placeID{osmType: t, osmID: id}, true
	}
	u, err := uuid.Parse(s)
	if err != nil {
		return placeID{}, false
	}
	return placeID{core: &u}, true
}

// detailCoreSQL selects one core place by id ($1), any status.
func detailCoreSQL() string {
	return `SELECT ` + coreFeatureSQL(true) + `
FROM core.place p
LEFT JOIN link.place_osm l ON l.place_id = p.id
LEFT JOIN osm.feature o ON o.osm_type = l.osm_type AND o.osm_id = l.osm_id
WHERE p.id = $1`
}

// detailOSMSQL selects one OSM element ($1 type, $2 id). If a core place
// links to it, the core place is returned instead.
func detailOSMSQL() string {
	return `SELECT coalesce(
  (SELECT ` + coreFeatureSQL(true) + `
   FROM link.place_osm l
   JOIN core.place p ON p.id = l.place_id
   LEFT JOIN osm.feature o ON o.osm_type = l.osm_type AND o.osm_id = l.osm_id
   WHERE l.osm_type = $1 AND l.osm_id = $2),
  (SELECT ` + osmFeatureSQL("o", true) + `
   FROM osm.feature o WHERE o.osm_type = $1 AND o.osm_id = $2))`
}
