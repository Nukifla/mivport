package edit

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"mivport/internal/testdb"
)

// Registry keys that link.osm_attrs (migration 0010) fills from OSM tags.
var osmMappedAttrs = []string{"description", "website", "phone", "opening_hours", "vhf", "access", "fee",
	"electricity", "water", "wifi", "diesel", "petrol"}

// Keys link.osm_attrs adds that are not ours.
var osmOnlyAttrs = []string{"descriptions", "seamark_information", "email", "charge", "capacity",
	"image", "wikimedia_commons", "panoramax", "mapillary", "wikidata", "wikipedia"}

// Tags that make link.osm_attrs fill every key it can.
const osmAllTags = `{
  "description": "Guest harbour with 40 berths", "description:en": "In English", "description:sv": "På svenska",
  "seamark:information": "Max 5 t", "website": "https://example.org/", "phone": "+45 12 34 56 78",
  "email": "harbour@example.org", "opening_hours": "Mo-Fr 08:00-16:00", "vhf": "12/16",
  "access": "permissive", "fee": "yes", "charge": "200 NOK/day", "capacity": "120",
  "power_supply": "cee_17_blue", "drinking_water": "yes", "internet_access": "wlan",
  "fuel:diesel": "yes", "fuel:octane_95": "no",
  "image": "https://example.org/a.jpg", "wikimedia_commons": "File:Some harbour.jpg",
  "panoramax": "c99bea50-9cb5-4b7a-8833-ddfedde286f4", "mapillary": "623357715727362",
  "wikidata": "Q15056709", "wikipedia": "en:Some Harbour"}`

// Every key from our registry that link.osm_attrs gives must pass our own
// validation for that kind, and must be given on every kind the registry
// allows it on, so osm.attrs.X can stand in for attrs.X.
func TestOSMAttrsMatchRegistry(t *testing.T) {
	pool := testdb.New(t)
	ctx := context.Background()
	for _, k := range osmOnlyAttrs {
		if _, ok := attrSpecs[k]; ok {
			t.Errorf("%s is in the registry; list it in osmMappedAttrs", k)
		}
	}
	rows, err := pool.Query(ctx, `SELECT k.name, link.osm_attrs(k.name, $1::jsonb) FROM core.kind k ORDER BY k.name`, osmAllTags)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var kind string
		var got map[string]json.RawMessage
		if err := rows.Scan(&kind, &got); err != nil {
			t.Fatal(err)
		}
		n++
		for key, raw := range got {
			if slices.Contains(osmOnlyAttrs, key) {
				continue
			}
			if !slices.Contains(osmMappedAttrs, key) {
				t.Errorf("%s: unexpected key %s", kind, key)
				continue
			}
			if err := validateAttr(kind, key, raw); err != nil {
				t.Errorf("%s: %v (value %s)", kind, err, raw)
			}
		}
		for _, key := range osmMappedAttrs {
			spec := attrSpecs[key]
			_, has := got[key]
			if want := spec.kinds == nil || slices.Contains(spec.kinds, kind); has != want {
				t.Errorf("%s: %s present = %v, want %v", kind, key, has, want)
			}
		}
		for _, key := range osmOnlyAttrs {
			if _, has := got[key]; !has {
				t.Errorf("%s: %s missing", kind, key)
			}
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if n < 10 {
		t.Fatalf("only %d kinds", n)
	}
}

// Tag values are untrusted: malformed ones are dropped, links are http(s).
func TestOSMAttrsValues(t *testing.T) {
	pool := testdb.New(t)
	ctx := context.Background()
	cases := []struct {
		kind, tags string
		want       string // the whole result, or "null" for nothing
	}{
		{"marina", `{"leisure": "marina"}`, `null`},
		{"marina", `{"website": "javascript:alert(1)"}`, `null`},
		{"marina", `{"website": "www.example.org"}`, `null`},
		{"marina", `{"website": "https://a.example/\"><script>"}`, `null`},
		{"marina", `{"website": "ftp://a.example/", "contact:website": "https://b.example/", "url": "https://c.example/"}`,
			`{"website": "https://b.example/"}`},
		{"marina", `{"website": "  HTTP://a.example/x?y=1  "}`, `{"website": "HTTP://a.example/x?y=1"}`},
		{"marina", `{"image": "data:image/png;base64,AAAA", "panoramax": "nope", "mapillary": "1;2", "wikidata": "Q0"}`, `null`},
		{"marina", `{"wikimedia_commons": "Category: Foo bar?"}`,
			`{"wikimedia_commons": "https://commons.wikimedia.org/wiki/Category:Foo_bar%3F"}`},
		{"marina", `{"wikimedia_commons": "https://evil.example/"}`, `null`},
		{"marina", `{"wikipedia": "sv:Ålö hamn"}`, `{"wikipedia": "https://sv.wikipedia.org/wiki/Ålö_hamn"}`},
		{"marina", `{"wikipedia": "evil.example/x:y"}`, `null`},
		{"marina", `{"email": "a@b.se;c@d.se", "contact:email": "x@y.no", "capacity": "lots", "fee": "50 NOK"}`, `null`},
		{"marina", `{"description": "   ", "description:EN": "x", "description:en": "Hi"}`, `{"descriptions": {"en": "Hi"}}`},
		{"marina", `{"access": "no", "power_supply": "no", "internet_access": "yes", "drinking_water": "no"}`,
			`{"electricity": false, "water": false}`},
		{"marina", `{"harbour:electricity": "yes", "harbour:water_tap": "yes"}`, `{"electricity": true, "water": true}`},
		// Not for this kind in our registry (toilets have no opening hours, water
		// points no "water" attribute), but OSM-only keys show on any kind.
		{"toilets", `{"opening_hours": "24/7", "drinking_water": "yes", "image": "https://example.org/t.jpg"}`,
			`{"image": "https://example.org/t.jpg"}`},
		{"fuel", `{"fuel:diesel": "no", "fuel:octane_98": "yes"}`, `{"diesel": false, "petrol": true}`},
	}
	for _, c := range cases {
		var got []byte
		if err := pool.QueryRow(ctx, `SELECT link.osm_attrs($1, $2::jsonb)::text`, c.kind, c.tags).Scan(&got); err != nil {
			t.Fatalf("%s: %v", c.tags, err)
		}
		if got == nil {
			got = []byte("null")
		}
		var g, w any
		if err := json.Unmarshal(got, &g); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(c.want), &w); err != nil {
			t.Fatal(err)
		}
		gb, _ := json.Marshal(g)
		wb, _ := json.Marshal(w)
		if string(gb) != string(wb) {
			t.Errorf("%s %s:\n got %s\nwant %s", c.kind, c.tags, gb, wb)
		}
	}
}
